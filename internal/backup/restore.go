package backup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// RestoreOptions says where a backup goes. Exactly one of NewDB and Overwrite
// must be set, so overwriting a database is never the default.
type RestoreOptions struct {
	To         string `json:"to"`     // connection string or @profile; empty: the job's own server and database
	NewDB      string `json:"new_db"` // create this database and restore into it
	Overwrite  bool   `json:"overwrite"`
	NoOwner    bool   `json:"no_owner"` // skip ownership and grants, for servers without the same roles
	Jobs       int    `json:"jobs"`     // >1: parallel, but no longer a single transaction
	Passphrase string `json:"passphrase"`
}

func (o RestoreOptions) check() error {
	if (o.NewDB != "") == o.Overwrite {
		return errors.New("choose either a new database name or overwrite")
	}
	return nil
}

// Target returns the database a restore would write to, for confirmations.
func (j *Job) Target(o RestoreOptions) (string, error) {
	ci, err := j.target(o)
	if err != nil {
		return "", err
	}
	return ci.Display(), nil
}

func (j *Job) target(o RestoreOptions) (pg.Conninfo, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	var ci pg.Conninfo
	var err error
	if o.To != "" {
		ci, err = j.cfg.Conn(o.To)
	} else {
		ci, err = j.cfg.BackupConn(j.conf)
	}
	if err != nil {
		return nil, err
	}
	if o.NewDB != "" {
		ci = ci.With("dbname", o.NewDB)
	}
	return ci, nil
}

// Restore loads f into a database. The archive is downloaded and decrypted
// completely first. A failed restore leaves an overwritten database as it was
// (unless Jobs > 1) and removes a newly created one. phase reports the steps.
func (j *Job) Restore(ctx context.Context, f File, o RestoreOptions, phase func(string), progress func(int64)) (err error) {
	ci, err := j.target(o)
	if err != nil {
		return err
	}
	// Check the server before a download that may take long.
	admin := ci
	if o.NewDB != "" {
		if admin, err = j.adminConn(ctx, ci, o); err != nil {
			return err
		}
	}
	srv, err := inspect(ctx, admin.String())
	if err != nil {
		return err
	}
	tools, err := toolsFor(ctx, srv.major)
	if err != nil {
		return err
	}
	phase("downloading")
	file, cleanup, err := j.fetch(ctx, f, o.Passphrase, progress)
	if err != nil {
		return err
	}
	defer cleanup()
	t, err := readable(ctx, tools, file)
	if err != nil {
		return err
	}

	phase("restoring")
	if o.NewDB != "" {
		if err := adminExec(ctx, admin, "CREATE DATABASE "+pg.Ident(o.NewDB)+" TEMPLATE template0"); err != nil {
			return err
		}
		defer func() {
			if err == nil {
				return
			}
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			q := "DROP DATABASE " + pg.Ident(o.NewDB)
			if srv.major >= 13 {
				q += " WITH (FORCE)"
			}
			if derr := adminExec(dctx, admin, q); derr != nil {
				err = fmt.Errorf("%w (and the half restored database %s could not be removed: %v)", err, o.NewDB, derr)
			}
		}()
	}

	args := []string{"--exit-on-error"}
	if o.Overwrite {
		args = append(args, "--clean", "--if-exists")
	}
	if o.NoOwner {
		args = append(args, "--no-owner", "--no-privileges")
	}
	arg, env, done, err := ci.ForTool(ctx)
	if err != nil {
		return err
	}
	defer done()
	if t.major >= 17 && srv.major < 17 {
		return restoreViaPsql(ctx, t, arg, env, append(args, file))
	}
	args = append(args, "--no-password", "--dbname="+arg)
	if o.Jobs > 1 {
		args = append(args, "--jobs="+strconv.Itoa(o.Jobs))
	} else {
		args = append(args, "--single-transaction")
	}
	var errOut tail
	cmd := t.cmd(ctx, "pg_restore", env, append(args, file)...)
	cmd.Stderr = &errOut
	return errOut.wrap("pg_restore", cmd.Run())
}

// restoreViaPsql handles pg_restore 17+ against older servers: it always sends
// "SET transaction_timeout", which they reject, so the script is piped through
// psql without that line.
func restoreViaPsql(ctx context.Context, t toolset, arg string, env, args []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var dumpErr, psqlErr tail
	gen := t.cmd(ctx, "pg_restore", nil, append(args, "--file=-")...)
	gen.Stderr = &dumpErr
	script, err := gen.StdoutPipe()
	if err != nil {
		return err
	}
	psql := t.cmd(ctx, "psql", env, "--no-psqlrc", "--quiet", "--no-password", "--single-transaction",
		"--set=ON_ERROR_STOP=1", "--dbname="+arg)
	psql.Stderr = &psqlErr
	in, err := psql.StdinPipe()
	if err != nil {
		return err
	}
	if err := psql.Start(); err != nil {
		return err
	}
	if err := gen.Start(); err != nil {
		cancel()
		psql.Wait()
		return err
	}
	copyErr := copyScript(in, script)
	if copyErr != nil {
		// psql stopped reading, usually because a statement failed.
		// Closing its input lets it exit with its own message.
		in.Close()
		perr := psqlErr.wrap("psql", psql.Wait())
		cancel()
		gen.Wait()
		if perr != nil {
			return perr
		}
		return copyErr
	}
	// psql commits at end of input, so it may only see it after pg_restore
	// has finished cleanly; otherwise kill it, which rolls back.
	if err := dumpErr.wrap("pg_restore", gen.Wait()); err != nil {
		cancel()
		psql.Wait()
		return err
	}
	in.Close()
	return psqlErr.wrap("psql", psql.Wait())
}

func copyScript(w io.Writer, r io.Reader) error {
	br := bufio.NewReaderSize(r, 64<<10)
	// The settings come first; stop looking early so table data is not touched.
	for range 100 {
		line, err := br.ReadString('\n')
		if line == "SET transaction_timeout = 0;\n" {
			break
		}
		if _, werr := io.WriteString(w, line); werr != nil {
			return werr
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
	_, err := io.Copy(w, br)
	return err
}

// adminConn finds a database to run CREATE DATABASE from: the original one,
// or "postgres" when the original is gone.
func (j *Job) adminConn(ctx context.Context, ci pg.Conninfo, o RestoreOptions) (pg.Conninfo, error) {
	o.NewDB, o.Overwrite = "", true
	orig, err := j.target(o)
	if err != nil {
		return nil, err
	}
	_, err = inspect(ctx, orig.String())
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "3D000" {
		return ci.With("dbname", "postgres"), nil
	}
	return orig, err
}

func adminExec(ctx context.Context, ci pg.Conninfo, sql string) error {
	pool, err := pg.Connect(ctx, ci.String())
	if err != nil {
		return err
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, sql)
	return err
}
