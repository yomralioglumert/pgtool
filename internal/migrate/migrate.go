package migrate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// State of a migration in one database.
type State string

const (
	Applied State = "applied"
	Pending State = "pending"
	Changed State = "changed" // applied, but the file was edited since
	Missing State = "missing" // applied, but there is no file
)

// Entry is one line of the status.
type Entry struct {
	Version   string     `json:"version"`
	Name      string     `json:"name"`
	State     State      `json:"state"`
	AppliedAt *time.Time `json:"applied_at,omitempty"`
	Millis    int64      `json:"ms"`
	Late      bool       `json:"late,omitempty"` // pending, but older than an applied one
	CanUndo   bool       `json:"can_undo"`
	SQL       string     `json:"sql,omitempty"` // the whole up part
	DownSQL   string     `json:"down_sql,omitempty"`
	file      *File
}

const (
	createTable = `CREATE SCHEMA IF NOT EXISTS pgtool;
		CREATE TABLE IF NOT EXISTS pgtool.migrations (
			version text PRIMARY KEY, name text NOT NULL, checksum text NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now(), ms bigint NOT NULL DEFAULT 0)`
	insertRow = `INSERT INTO pgtool.migrations (version, name, checksum, ms) VALUES ($1, $2, $3, $4)`
	deleteRow = `DELETE FROM pgtool.migrations WHERE version = $1`
	lockKey   = 7164092311 // any constant shared by all pgtool versions
)

func connect(ctx context.Context, conn string, log func(string)) (*pgx.Conn, error) {
	ci, err := pg.ParseConninfo(conn)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(ci.String())
	if err != nil {
		return nil, errors.New("invalid connection string")
	}
	// Migrations are written for the normal search_path, so unlike pg.Connect
	// this keeps the server's settings.
	cfg.RuntimeParams["application_name"] = "pgtool"
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if log != nil && n.Severity != "NOTICE" {
			log(n.Severity + ": " + n.Message)
		}
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, pg.ExplainNoHost(conn, fmt.Errorf("connect %s: %w", ci.Display(), err))
	}
	return c, nil
}

func closeConn(c *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Close(ctx)
}

// Status compares the folder with a database. It writes nothing.
func Status(ctx context.Context, conn, dir string) ([]Entry, error) {
	files, err := ReadDir(dir)
	if err != nil {
		return nil, err
	}
	c, err := connect(ctx, conn, nil)
	if err != nil {
		return nil, err
	}
	defer closeConn(c)
	return status(ctx, c, files)
}

func status(ctx context.Context, c *pgx.Conn, files []*File) ([]Entry, error) {
	type row struct {
		Version, Name, Checksum string
		At                      time.Time
		Millis                  int64
	}
	applied := map[string]row{}
	var exists bool
	if err := c.QueryRow(ctx, `SELECT to_regclass('pgtool.migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, err
	}
	newest := ""
	if exists {
		rows, err := c.Query(ctx, `SELECT version, name, checksum, applied_at, ms FROM pgtool.migrations`)
		if err != nil {
			return nil, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return nil, err
		}
		for _, r := range list {
			applied[r.Version] = r
			if newest == "" || less(newest, r.Version) {
				newest = r.Version
			}
		}
	}
	out := []Entry{}
	for _, f := range files {
		e := Entry{Version: f.Version, Name: f.Name, State: Pending, SQL: strings.TrimSpace(f.Up.SQL), DownSQL: strings.TrimSpace(f.Down.SQL),
			CanUndo: !f.Down.empty(), file: f}
		if r, ok := applied[f.Version]; ok {
			delete(applied, f.Version)
			e.State, e.AppliedAt, e.Millis = Applied, &r.At, r.Millis
			if r.Checksum != f.Checksum() {
				e.State = Changed
			}
		} else {
			e.Late = newest != "" && less(f.Version, newest)
		}
		out = append(out, e)
	}
	for _, r := range applied {
		out = append(out, Entry{Version: r.Version, Name: r.Name, State: Missing, AppliedAt: &r.At, Millis: r.Millis})
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i].Version, out[j].Version) })
	return out, nil
}

// Options for Up and Down.
type Options struct {
	Steps       int           // most migrations to run; 0: all for Up, 1 for Down
	LockTimeout time.Duration // give up when a table stays locked this long
	Log         func(string)
}

// locked runs fn while no other pgtool migrates the same database.
func locked(ctx context.Context, conn, dir string, log func(string), fn func(*pgx.Conn, []Entry) error) error {
	files, err := ReadDir(dir)
	if err != nil {
		return err
	}
	c, err := connect(ctx, conn, log)
	if err != nil {
		return err
	}
	defer closeConn(c) // also releases the lock
	var ok bool
	if err := c.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(lockKey)).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("another migration is running on this database")
	}
	if _, err := c.Exec(ctx, createTable, pgx.QueryExecModeSimpleProtocol); err != nil {
		return fmt.Errorf("create the pgtool.migrations table: %w", err)
	}
	es, err := status(ctx, c, files)
	if err != nil {
		return err
	}
	return fn(c, es)
}

// Up applies pending migrations in order and returns the versions it applied,
// also when a later one fails.
func Up(ctx context.Context, conn, dir string, o Options) (done []string, err error) {
	err = locked(ctx, conn, dir, o.Log, func(_ *pgx.Conn, es []Entry) error {
		for _, e := range es {
			if e.State != Pending {
				continue
			}
			if o.Steps > 0 && len(done) == o.Steps {
				break
			}
			start := time.Now()
			err := run(ctx, conn, e.file, e.file.Up, o, func(tx execer) error {
				_, err := tx.Exec(ctx, insertRow, e.Version, e.Name, e.file.Checksum(), time.Since(start).Milliseconds())
				return err
			})
			if err != nil {
				return err
			}
			done = append(done, e.Version)
			o.log(fmt.Sprintf("applied %s %s (%s)", e.Version, e.Name, time.Since(start).Round(time.Millisecond)))
		}
		return nil
	})
	return done, err
}

// Down undoes the newest applied migrations.
func Down(ctx context.Context, conn, dir string, o Options) (done []string, err error) {
	err = locked(ctx, conn, dir, o.Log, func(_ *pgx.Conn, es []Entry) error {
		for i := len(es) - 1; i >= 0 && len(done) < max(1, o.Steps); i-- {
			e := es[i]
			switch {
			case e.State == Pending:
				continue
			case e.State == Missing:
				return fmt.Errorf("%s %s has no file, so it cannot be undone", e.Version, e.Name)
			case !e.CanUndo:
				return fmt.Errorf("%s has no SQL under -- migrate:down", filepath.Base(e.file.Path))
			}
			err := run(ctx, conn, e.file, e.file.Down, o, func(tx execer) error {
				_, err := tx.Exec(ctx, deleteRow, e.Version)
				return err
			})
			if err != nil {
				return err
			}
			done = append(done, e.Version)
			o.log(fmt.Sprintf("undone %s %s", e.Version, e.Name))
		}
		if len(done) == 0 {
			return errors.New("nothing to undo")
		}
		return nil
	})
	return done, err
}

// Mark records a migration as applied, or as not applied, without running it.
func Mark(ctx context.Context, conn, dir, version string, applied bool) error {
	return locked(ctx, conn, dir, nil, func(c *pgx.Conn, es []Entry) error {
		for _, e := range es {
			if e.Version != version {
				continue
			}
			if !applied {
				if e.State == Pending {
					return fmt.Errorf("%s is not applied", version)
				}
				_, err := c.Exec(ctx, deleteRow, version)
				return err
			}
			if e.State == Applied || e.State == Missing {
				return fmt.Errorf("%s is already applied", version)
			}
			// For an edited file this accepts the new content.
			_, err := c.Exec(ctx, `INSERT INTO pgtool.migrations (version, name, checksum) VALUES ($1, $2, $3)
				ON CONFLICT (version) DO UPDATE SET checksum = excluded.checksum, name = excluded.name`, e.Version, e.Name, e.file.Checksum())
			return err
		}
		return fmt.Errorf("there is no migration %s", version)
	})
}

func (o Options) log(s string) {
	if o.Log != nil {
		o.Log(s)
	}
}

type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

var (
	txControl = regexp.MustCompile(`^(begin|commit|end|abort|start transaction|prepare transaction|rollback)\b`)
	copyIn    = regexp.MustCompile(`(?is)\bfrom\s+stdin\b`)
)

func check(f *File, s Section) error {
	for _, stmt := range Split(s.SQL) {
		w := words(stmt, 2)
		if txControl.MatchString(w) && w != "rollback to" {
			return fmt.Errorf("%s: %q cannot be used in a migration. Each one already runs in a transaction; add transaction:false after -- migrate:up to run without one", filepath.Base(f.Path), strings.ToUpper(w))
		}
		if strings.HasPrefix(w, "copy") && copyIn.MatchString(stmt) {
			return fmt.Errorf("%s: COPY FROM STDIN cannot be used in a migration", filepath.Base(f.Path))
		}
	}
	return nil
}

// run executes one direction of a migration together with record, which
// updates the history. Each gets its own connection, so settings changed by
// one file do not reach the next.
func run(ctx context.Context, conn string, f *File, s Section, o Options, record func(execer) error) error {
	if err := check(f, s); err != nil {
		return err
	}
	c, err := connect(ctx, conn, o.Log)
	if err != nil {
		return err
	}
	defer closeConn(c)
	if o.LockTimeout > 0 {
		if _, err := c.Exec(ctx, "SELECT set_config('lock_timeout', $1, false)", fmt.Sprint(o.LockTimeout.Milliseconds())); err != nil {
			return err
		}
	}
	base := filepath.Base(f.Path)
	if s.NoTx {
		at := 0
		for i, stmt := range Split(s.SQL) {
			at += strings.Index(s.SQL[at:], stmt)
			if _, err := c.Exec(ctx, stmt, pgx.QueryExecModeSimpleProtocol); err != nil {
				err = locate(base, s, at, err)
				if i > 0 {
					err = fmt.Errorf("%w\nThis migration runs without a transaction: its first %d statements were kept, and it is still recorded as before", err, i)
				}
				return err
			}
			at += len(stmt)
		}
		return record(c)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if !s.empty() {
		if _, err := tx.Exec(ctx, s.SQL, pgx.QueryExecModeSimpleProtocol); err != nil {
			return locate(base, s, 0, err)
		}
	}
	if err := record(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// locate adds the file and line to a server error.
func locate(base string, s Section, offset int, err error) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", base, err)
	}
	line := s.Line + strings.Count(s.SQL[:offset], "\n")
	rest := s.SQL[offset:]
	for i := int32(1); i < pe.Position && rest != ""; i++ {
		r, n := utf8.DecodeRuneInString(rest)
		if r == '\n' {
			line++
		}
		rest = rest[n:]
	}
	msg := pe.Message
	if pe.Detail != "" {
		msg += "\nDETAIL: " + pe.Detail
	}
	if pe.Hint != "" {
		msg += "\nHINT: " + pe.Hint
	}
	if pe.Position > 0 {
		return fmt.Errorf("%s line %d: %s", base, line, msg)
	}
	return fmt.Errorf("%s: %s", base, msg)
}
