package migrate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestSplit(t *testing.T) {
	for in, want := range map[string][]string{
		"a; b ;; -- c; d\n /* e; /* f; */ */ ":    {"a;", "b ;"},
		`select 'x;''y', "a;b", E'q\';', 'n\'; z`: {`select 'x;''y', "a;b", E'q\';', 'n\';`, "z"},
		"do $$ a; $b$ ; $$; select $1; x$y$z; w":  {"do $$ a; $b$ ; $$;", "select $1;", "x$y$z;", "w"},
		"do $fn$ a; $$ ; $fn$ language x; y":      {"do $fn$ a; $$ ; $fn$ language x;", "y"},
		"create function f() begin atomic select case when a then b end; select 2; end; next": {
			"create function f() begin atomic select case when a then b end; select 2; end;", "next"},
		"-- only a comment;": nil,
	} {
		if got := Split(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%s\n got %q\nwant %q", in, got, want)
		}
	}
}

func write(t *testing.T, dir, name, s string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadDir(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "10_b.sql", "-- hi\r\n-- migrate:up transaction:false\r\nselect 1;\r\n-- migrate:down\r\nselect 2;\r\n")
	write(t, dir, "9_a.sql", "select 0;")
	write(t, dir, "notes.md", "x")
	fs, err := ReadDir(dir)
	if err != nil || len(fs) != 2 || fs[0].Name != "a" || !fs[1].Up.NoTx || strings.TrimSpace(fs[1].Up.SQL) != "select 1;" || strings.TrimSpace(fs[1].Down.SQL) != "select 2;" {
		t.Fatalf("%v %+v", err, fs)
	}
	crlf := fs[1].Checksum()
	write(t, dir, "10_b.sql", "-- migrate:up transaction:false\nselect 1;\n-- migrate:down\nselect 3;\n")
	if fs, _ = ReadDir(dir); fs[1].Checksum() != crlf {
		t.Error("line endings and the down part must not change the checksum")
	}
	for name, s := range map[string]string{"two ups": "-- migrate:up\n-- migrate:up\n", "stray": "select 1;\n-- migrate:up\n", "option": "-- migrate:up nope\n"} {
		if _, err := parse(s); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	write(t, dir, "10_c.sql", "")
	if _, err := ReadDir(dir); err == nil {
		t.Error("want an error for a repeated version")
	}
}

func TestCreate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	a, err := Create(dir, "Add ../Şehir & note!", "select 1;", "")
	if err != nil || filepath.Dir(a) != dir || !strings.HasSuffix(a, "_add_şehir_note.sql") {
		t.Fatalf("%s %v", a, err)
	}
	b, err := Create(dir, "second", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if fs, err := ReadDir(dir); err != nil || len(fs) != 2 || fs[1].Path != b {
		t.Errorf("%v %+v", err, fs)
	}
	if _, err := Create(dir, "../..", "", ""); err == nil {
		t.Error("want an error for an empty name")
	}
}

func TestMigrate(t *testing.T) {
	url := os.Getenv("PGTOOL_TEST_A")
	if url == "" {
		t.Skip("PGTOOL_TEST_A not set")
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	clean := func() {
		if _, err := c.Exec(ctx, "DROP SCHEMA IF EXISTS pgtool CASCADE; DROP TABLE IF EXISTS mig_a, mig_b, mig_c"); err != nil {
			t.Fatal(err)
		}
	}
	clean()
	defer clean()
	exists := func(name string) (ok bool) {
		c.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok)
		return
	}
	dir := t.TempDir()
	states := func() string {
		t.Helper()
		es, err := Status(ctx, url, dir)
		if err != nil {
			t.Fatal(err)
		}
		var s []string
		for _, e := range es {
			s = append(s, e.Version+":"+string(e.State))
		}
		return strings.Join(s, " ")
	}
	want := func(w string) {
		t.Helper()
		if got := states(); got != w {
			t.Errorf("got %s, want %s", got, w)
		}
	}
	write(t, dir, "1_a.sql", "-- migrate:up\nCREATE TABLE mig_a (id int);\nSET search_path = '';\n-- migrate:down\nDROP TABLE mig_a;\n")
	write(t, dir, "2_b.sql", "-- migrate:up transaction:false\nCREATE INDEX CONCURRENTLY ia ON mig_a (id);\nVACUUM mig_a;\n-- migrate:down\n")
	write(t, dir, "3_c.sql", "-- migrate:up\nCREATE TABLE mig_c (id int);\n\nSELECT 'ü',\n  nope;\n")
	want("1:pending 2:pending 3:pending")
	if exists("pgtool.migrations") {
		t.Error("status must not write")
	}

	// The failing third one is rolled back, the first two stay.
	done, err := Up(ctx, url, dir, Options{})
	if len(done) != 2 || err == nil || !strings.Contains(err.Error(), "3_c.sql line 5:") {
		t.Errorf("%v %v", done, err)
	}
	if exists("mig_c") || !exists("mig_a") {
		t.Error("the failed migration was not rolled back alone")
	}
	want("1:applied 2:applied 3:pending")

	// Own COMMIT is refused before anything runs.
	write(t, dir, "3_c.sql", "CREATE TABLE mig_c (id int);\nCOMMIT;")
	if _, err := Up(ctx, url, dir, Options{}); err == nil || exists("mig_c") {
		t.Errorf("COMMIT: %v", err)
	}

	// Without a transaction the error says what was kept.
	write(t, dir, "3_c.sql", "-- migrate:up transaction:false\nCREATE TABLE mig_c (id int);\nSELECT\n nope;")
	if _, err := Up(ctx, url, dir, Options{}); err == nil || !strings.Contains(err.Error(), "line 4") || !strings.Contains(err.Error(), "first 1 statements were kept") {
		t.Errorf("transaction:false: %v", err)
	}
	want("1:applied 2:applied 3:pending")
	if err := Mark(ctx, url, dir, "3", true); err != nil {
		t.Fatal(err)
	}

	os.Remove(filepath.Join(dir, "3_c.sql"))
	write(t, dir, "1_a.sql", "-- migrate:up\nCREATE TABLE mig_a (id bigint);\n-- migrate:down\nDROP TABLE mig_a;\n")
	want("1:changed 2:applied 3:missing")
	if _, err := Down(ctx, url, dir, Options{}); err == nil || !strings.Contains(err.Error(), "no file") {
		t.Errorf("down of a missing file: %v", err)
	}
	if err := Mark(ctx, url, dir, "3", false); err != nil {
		t.Fatal(err)
	}
	if _, err := Down(ctx, url, dir, Options{}); err == nil || !strings.Contains(err.Error(), "migrate:down") {
		t.Errorf("down without SQL: %v", err)
	}
	Mark(ctx, url, dir, "2", false)
	if done, err := Down(ctx, url, dir, Options{}); err != nil || len(done) != 1 || exists("mig_a") {
		t.Errorf("down: %v %v", done, err)
	}
	want("1:pending 2:pending")

	// Two runs at once.
	if _, err := c.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(lockKey)); err != nil {
		t.Fatal(err)
	}
	if _, err := Up(ctx, url, dir, Options{}); err == nil || !strings.Contains(err.Error(), "another migration") {
		t.Errorf("parallel run: %v", err)
	}
	c.Exec(ctx, "SELECT pg_advisory_unlock_all()")

	// Lock timeout.
	c.Exec(ctx, "CREATE TABLE mig_b (id int)")
	tx, _ := c.Begin(ctx)
	tx.Exec(ctx, "LOCK TABLE mig_b")
	os.Remove(filepath.Join(dir, "2_b.sql"))
	write(t, dir, "1_a.sql", "ALTER TABLE mig_b ADD x int")
	start := time.Now()
	if _, err := Up(ctx, url, dir, Options{LockTimeout: 200 * time.Millisecond}); err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("lock timeout: %v after %v", err, time.Since(start))
	}
	tx.Rollback(ctx)
}
