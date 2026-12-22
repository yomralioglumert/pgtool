package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

func query(t *testing.T, conn, sql string) (out string) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	rows, err := c.Query(ctx, sql, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	for rows.Next() {
		if err := rows.Scan(&out); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return out
}

// Needs PGTOOL_TEST_A like the engine test; it creates and drops its own
// databases on that server.
func TestBackupRestore(t *testing.T) {
	url := os.Getenv("PGTOOL_TEST_A")
	if url == "" {
		t.Skip("PGTOOL_TEST_A not set")
	}
	ctx := context.Background()
	const srcDB, newDB = "pgtool_test_src", "pgtool_test_new"
	drop := func() {
		query(t, url, "DROP DATABASE IF EXISTS "+srcDB)
		query(t, url, "DROP DATABASE IF EXISTS "+newDB)
	}
	drop()
	t.Cleanup(drop)
	query(t, url, "CREATE DATABASE "+srcDB)
	ci, err := pg.ParseConninfo(url)
	if err != nil {
		t.Fatal(err)
	}
	src, dst := ci.With("dbname", srcDB).String(), ci.With("dbname", newDB).String()
	query(t, src, `CREATE TABLE a (id int PRIMARY KEY, v text);
		CREATE TABLE b (id serial PRIMARY KEY, a_id int REFERENCES a);
		INSERT INTO a SELECT g, md5(g::text) FROM generate_series(1, 20000) g;
		INSERT INTO b (a_id) SELECT id FROM a`)
	const sum = `SELECT md5(string_agg(id || v, ',' ORDER BY id)) || (SELECT count(*) FROM b) FROM a`
	want := query(t, src, sum)

	dir := t.TempDir()
	open := func(b config.Backup) *Job {
		t.Helper()
		b.URL, b.Storage = src, "disk"
		c := &config.Config{Storages: map[string]config.Storage{"disk": {Type: "local", Path: dir}}, Backups: map[string]config.Backup{"job": b}}
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		j, err := OpenJob(c, "job")
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	nophase := func(string) {}

	j := open(config.Backup{Passphrase: "s3cret", KeepLast: 1})
	// An older backup that retention must remove, and a file it must not.
	os.MkdirAll(filepath.Join(dir, "job"), 0o700)
	os.WriteFile(filepath.Join(dir, "job", "job-20200101T000000Z.dump"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "job", "notes.txt"), nil, 0o600)
	res, err := j.Run(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pruned) != 1 || res.Pruned[0] != "job-20200101T000000Z.dump" {
		t.Errorf("pruned %v", res.Pruned)
	}
	if _, err := os.Stat(filepath.Join(dir, "job", "notes.txt")); err != nil {
		t.Error("retention touched a foreign file")
	}
	path := filepath.Join(dir, "job", res.File.Name)
	raw, err := os.ReadFile(path)
	if err != nil || int64(len(raw)) != res.File.Size || !bytes.HasPrefix(raw, []byte("age-encryption.org/v1\n")) {
		t.Fatalf("stored file: %v, %d bytes, reported %d", err, len(raw), res.File.Size)
	}
	if err := j.Verify(ctx, res.File, "", nil); err != nil {
		t.Fatal(err)
	}

	// New database.
	if err := j.Restore(ctx, res.File, RestoreOptions{NewDB: newDB}, nophase, nil); err != nil {
		t.Fatal(err)
	}
	if got := query(t, dst, sum); got != want {
		t.Error("new database differs from the source")
	}
	if err := j.Restore(ctx, res.File, RestoreOptions{NewDB: newDB}, nophase, nil); err == nil {
		t.Error("an existing database must not be reused")
	}
	if got := query(t, dst, sum); got != want {
		t.Error("the refused restore damaged the existing database")
	}

	// Overwrite.
	query(t, src, `DELETE FROM b; UPDATE a SET v = 'broken'`)
	if err := j.Restore(ctx, res.File, RestoreOptions{Overwrite: true}, nophase, nil); err != nil {
		t.Fatal(err)
	}
	if got := query(t, src, sum); got != want {
		t.Error("overwritten database differs from the backup")
	}

	// A failing overwrite rolls back: the extra view blocks DROP TABLE.
	query(t, src, `DELETE FROM b; CREATE VIEW blocker AS SELECT * FROM a`)
	changed := query(t, src, sum)
	if err := j.Restore(ctx, res.File, RestoreOptions{Overwrite: true}, nophase, nil); err == nil || !strings.Contains(err.Error(), "blocker") {
		t.Errorf("want an error about the view, got %v", err)
	}
	if got := query(t, src, sum); got != changed {
		t.Error("the failed restore was not rolled back")
	}

	// Damaged or undecryptable files never reach the database.
	if err := j.Verify(ctx, res.File, "wrong", nil); err == nil || !strings.Contains(err.Error(), "wrong passphrase") {
		t.Errorf("wrong passphrase: %v", err)
	}
	raw[len(raw)/2] ^= 1
	os.WriteFile(path, raw, 0o600)
	if err := j.Restore(ctx, res.File, RestoreOptions{Overwrite: true}, nophase, nil); err == nil || !strings.Contains(err.Error(), "read backup") {
		t.Errorf("damaged file: %v", err)
	}
}

// A dump that dies half way must not leave anything that looks like a backup.
func TestCancelledBackupLeavesNothing(t *testing.T) {
	url := os.Getenv("PGTOOL_TEST_A")
	if url == "" {
		t.Skip("PGTOOL_TEST_A not set")
	}
	dir := t.TempDir()
	j := &Job{Name: "job", cfg: &config.Config{}, conf: config.Backup{URL: url}, st: localStorage{dir}}
	query(t, url, "CREATE TABLE IF NOT EXISTS pgtool_test_lock ()")
	t.Cleanup(func() { query(t, url, "DROP TABLE pgtool_test_lock") })
	// pg_dump waits for this lock until the timeout kills it.
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "LOCK TABLE pgtool_test_lock IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := j.Run(rctx, nil); err == nil {
		t.Fatal("want an error")
	}
	es, _ := os.ReadDir(filepath.Join(dir, "job"))
	if len(es) != 0 {
		t.Errorf("left behind: %v", es)
	}
}
