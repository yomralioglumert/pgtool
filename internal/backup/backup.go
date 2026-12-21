// Package backup dumps databases with pg_dump into local or S3 storage and
// restores them. Files are plain pg_dump custom format archives, optionally
// wrapped in age encryption, so they stay usable without pgtool.
package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// File is one stored backup.
type File struct {
	Job       string    `json:"job"`
	Name      string    `json:"name"`
	Time      time.Time `json:"time"`
	Size      int64     `json:"size"`
	Encrypted bool      `json:"encrypted"`
}

const stampLayout = "20060102T150405Z"

var fileRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_-]*)-(\d{8}T\d{6}Z)\.dump(\.age)?$`)

// parseName rejects every name pgtool did not create itself. Retention and
// restore rely on it, so foreign files are never touched.
func parseName(job, name string) (File, bool) {
	m := fileRe.FindStringSubmatch(name)
	if m == nil || m[1] != job {
		return File{}, false
	}
	t, err := time.Parse(stampLayout, m[2])
	if err != nil {
		return File{}, false
	}
	return File{Job: job, Name: name, Time: t, Encrypted: m[3] != ""}, true
}

// Job is a configured backup with its storage opened.
type Job struct {
	Name string
	conf config.Backup
	st   storage
}

func OpenJob(c *config.Config, name string) (*Job, error) {
	b, ok := c.Backups[name]
	if !ok {
		return nil, fmt.Errorf("unknown backup job %q", name)
	}
	s, ok := c.Storages[b.Storage]
	if !ok {
		return nil, fmt.Errorf("backup %s: unknown storage %q", name, b.Storage)
	}
	st, err := openStorage(s)
	if err != nil {
		return nil, fmt.Errorf("storage %s: %w", b.Storage, err)
	}
	return &Job{Name: name, conf: b, st: st}, nil
}

// List returns the job's backups, newest first.
func (j *Job) List(ctx context.Context) ([]File, error) {
	objs, err := j.st.List(ctx, j.Name+"/")
	if err != nil {
		return nil, err
	}
	out := []File{}
	for _, o := range objs {
		if path.Dir(o.Key) != j.Name {
			continue
		}
		if f, ok := parseName(j.Name, path.Base(o.Key)); ok {
			f.Size = o.Size
			out = append(out, f)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Time.After(out[b].Time) })
	return out, nil
}

// Find resolves a file name; "" and "latest" mean the newest backup.
func (j *Job) Find(ctx context.Context, name string) (File, error) {
	fs, err := j.List(ctx)
	if err != nil {
		return File{}, err
	}
	if len(fs) == 0 {
		return File{}, fmt.Errorf("%s has no backups yet", j.Name)
	}
	if name == "" || name == "latest" {
		return fs[0], nil
	}
	for _, f := range fs {
		if f.Name == name {
			return f, nil
		}
	}
	return File{}, fmt.Errorf("%s has no backup named %q", j.Name, name)
}

type counter struct {
	r  io.Reader
	n  int64
	fn func(int64)
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.fn != nil {
		c.fn(c.n)
	}
	return n, err
}

type server struct {
	major int
	size  int64
}

func inspect(ctx context.Context, conn string) (server, error) {
	var s server
	pool, err := pg.Connect(ctx, conn)
	if err != nil {
		return s, err
	}
	defer pool.Close()
	var num int
	err = pool.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, pg_database_size(current_database())`).Scan(&num, &s.size)
	s.major = num / 10000
	return s, err
}

// Result describes a finished backup run.
type Result struct {
	File    File     `json:"file"`
	Pruned  []string `json:"pruned,omitempty"`
	Warning string   `json:"warning,omitempty"`
}

// Run makes one backup and then applies the retention rules. progress gets
// the number of bytes written so far.
func (j *Job) Run(ctx context.Context, progress func(int64)) (*Result, error) {
	conn, err := config.Expand(j.conf.URL)
	if err != nil {
		return nil, err
	}
	ci, err := parseConninfo(conn)
	if err != nil {
		return nil, err
	}
	pass, err := config.Expand(j.conf.Passphrase)
	if err != nil {
		return nil, err
	}
	if j.conf.Passphrase != "" && pass == "" {
		return nil, errors.New("the passphrase is empty, refusing to write an unencrypted backup")
	}
	srv, err := inspect(ctx, ci.String())
	if err != nil {
		return nil, err
	}
	tools, err := toolsFor(ctx, srv.major)
	if err != nil {
		return nil, err
	}

	name := j.Name + "-" + time.Now().UTC().Format(stampLayout) + ".dump"
	if pass != "" {
		name += ".age"
	}
	f, _ := parseName(j.Name, name)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	dumped := make(chan struct{})
	go func() {
		defer close(dumped)
		// A dump error reaches Put as a read error, which discards the upload.
		pw.CloseWithError(dump(ctx, tools[0], ci, pass, pw))
	}()
	cnt := &counter{r: pr, fn: progress}
	err = j.st.Put(ctx, j.Name+"/"+name, cnt, srv.size)
	cancel()
	pr.CloseWithError(errors.New("storage stopped reading"))
	<-dumped
	if err != nil {
		return nil, err
	}
	f.Size = cnt.n

	res := &Result{File: f}
	res.Pruned, err = j.prune(context.WithoutCancel(ctx))
	if err != nil {
		// The backup itself is safe; do not report it as failed.
		res.Warning = "old backups could not be removed: " + err.Error()
	}
	return res, nil
}

func dump(ctx context.Context, t toolset, ci conninfo, pass string, w io.Writer) error {
	out := w
	var enc io.WriteCloser
	if pass != "" {
		rcpt, err := age.NewScryptRecipient(pass)
		if err != nil {
			return err
		}
		if enc, err = age.Encrypt(w, rcpt); err != nil {
			return err
		}
		out = enc
	}
	arg, env := ci.forTool()
	cmd := t.cmd(ctx, "pg_dump", env, "--format=custom", "--no-password", "--dbname="+arg)
	var errOut tail
	cmd.Stdout, cmd.Stderr = out, &errOut
	if err := errOut.wrap("pg_dump", cmd.Run()); err != nil {
		return err
	}
	if enc != nil {
		return enc.Close()
	}
	return nil
}

// expired picks the files retention removes. fs must be newest first. With
// both rules set a file must fail both, and the newest one always stays.
func expired(fs []File, keepLast, keepDays int, now time.Time) []File {
	if keepLast <= 0 && keepDays <= 0 {
		return nil
	}
	var out []File
	for i, f := range fs {
		if i == 0 || i < keepLast {
			continue
		}
		if keepDays > 0 && now.Sub(f.Time) <= time.Duration(keepDays)*24*time.Hour {
			continue
		}
		out = append(out, f)
	}
	return out
}

func (j *Job) prune(ctx context.Context) ([]string, error) {
	if j.conf.KeepLast <= 0 && j.conf.KeepDays <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	fs, err := j.List(ctx)
	if err != nil {
		return nil, err
	}
	var gone []string
	for _, f := range expired(fs, j.conf.KeepLast, j.conf.KeepDays, time.Now()) {
		if err := j.st.Delete(ctx, j.Name+"/"+f.Name); err != nil {
			return gone, err
		}
		gone = append(gone, f.Name)
	}
	return gone, nil
}

// fetch downloads and decrypts a backup into a private temp file. The whole
// file is checked before a restore writes anything to a database.
func (j *Job) fetch(ctx context.Context, f File, pass string, progress func(int64)) (file string, cleanup func(), err error) {
	if pass == "" {
		pass = j.conf.Passphrase
	}
	if pass, err = config.Expand(pass); err != nil {
		return "", nil, err
	}
	if f.Encrypted && pass == "" {
		return "", nil, errors.New("this backup is encrypted: a passphrase is required")
	}
	rc, err := j.st.Get(ctx, j.Name+"/"+f.Name)
	if err != nil {
		return "", nil, err
	}
	defer rc.Close()
	cnt := &counter{r: rc, fn: progress}
	var r io.Reader = cnt
	if f.Encrypted {
		id, err := age.NewScryptIdentity(pass)
		if err != nil {
			return "", nil, err
		}
		if r, err = age.Decrypt(cnt, id); err != nil {
			var no *age.NoIdentityMatchError
			if errors.As(err, &no) {
				return "", nil, errors.New("wrong passphrase for this backup")
			}
			return "", nil, fmt.Errorf("decrypt: %w", err)
		}
	}
	tmp, err := os.CreateTemp("", "pgtool-restore-*.dump")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { os.Remove(tmp.Name()) }
	_, err = io.Copy(tmp, r)
	if err == nil && cnt.n != f.Size {
		err = fmt.Errorf("got %d of %d bytes", cnt.n, f.Size)
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("read backup: %w", err)
	}
	return tmp.Name(), cleanup, nil
}

// readable returns the first toolset that can read the archive.
func readable(ctx context.Context, ts []toolset, file string) (toolset, error) {
	err := errors.New("pg_restore not found")
	for _, t := range ts {
		var errOut tail
		cmd := t.cmd(ctx, "pg_restore", nil, "--list", file)
		cmd.Stderr = &errOut
		if err = errOut.wrap("pg_restore", cmd.Run()); err == nil {
			return t, nil
		}
	}
	return toolset{}, err
}

// Verify downloads a backup, decrypts it and reads every byte of the archive
// without touching any database.
func (j *Job) Verify(ctx context.Context, f File, pass string, progress func(int64)) error {
	file, cleanup, err := j.fetch(ctx, f, pass, progress)
	if err != nil {
		return err
	}
	defer cleanup()
	t, err := readable(ctx, findTools(ctx), file)
	if err != nil {
		return err
	}
	var errOut tail
	cmd := t.cmd(ctx, "pg_restore", nil, "--file="+os.DevNull, file)
	cmd.Stderr = &errOut
	return errOut.wrap("pg_restore", cmd.Run())
}

// CleanError drops connection secrets that a tool might have echoed.
func (j *Job) CleanError(err error) string {
	msg := err.Error()
	if conn, e := config.Expand(j.conf.URL); e == nil {
		if ci, e := parseConninfo(conn); e == nil && len(ci["password"]) > 3 {
			msg = strings.ReplaceAll(msg, ci["password"], "***")
		}
	}
	return msg
}
