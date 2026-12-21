package engine

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/yomralioglumert/pgtool/internal/datasync"
)

// Integration test. Needs two empty, throwaway databases:
//
//	PGTOOL_TEST_A=postgres://... PGTOOL_TEST_B=postgres://... go test ./...
func testDBs(t *testing.T) (string, string) {
	a, b := os.Getenv("PGTOOL_TEST_A"), os.Getenv("PGTOOL_TEST_B")
	if a == "" || b == "" {
		t.Skip("PGTOOL_TEST_A / PGTOOL_TEST_B not set")
	}
	return a, b
}

func execSQL(t *testing.T, url string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	for _, s := range stmts {
		if _, err := c.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

const reset = `DROP SCHEMA IF EXISTS pgtool_test CASCADE`

func differs(r *Report) bool {
	if len(r.ToTarget)+len(r.ToSource) > 0 {
		return true
	}
	for _, d := range r.Data {
		if d.Differs() {
			return true
		}
	}
	return false
}

func TestOneWayAndTwoWay(t *testing.T) {
	a, b := testDBs(t)
	ctx := context.Background()
	execSQL(t, a, reset, `CREATE SCHEMA pgtool_test`,
		`CREATE TYPE pgtool_test.mood AS ENUM ('ok','sad')`,
		`CREATE TABLE pgtool_test.p (id serial PRIMARY KEY, name text NOT NULL, m pgtool_test.mood, updated_at timestamptz)`,
		`CREATE TABLE pgtool_test.c (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, p_id int REFERENCES pgtool_test.p(id), v numeric(8,2), doc jsonb)`,
		`CREATE TABLE pgtool_test.k (a text, b uuid, PRIMARY KEY (a, b))`,
		`CREATE INDEX ON pgtool_test.c (v)`,
		`CREATE VIEW pgtool_test.pv AS SELECT id, name FROM pgtool_test.p`,
		`INSERT INTO pgtool_test.p (name, m, updated_at) SELECT 'n'||g, 'ok', '2026-01-01' FROM generate_series(1,500) g`,
		`INSERT INTO pgtool_test.c (p_id, v, doc) SELECT (g%500)+1, g/3.0, jsonb_build_object('g', g) FROM generate_series(1,2000) g`,
		`INSERT INTO pgtool_test.k SELECT 'Ä'||g, md5(g::text)::uuid FROM generate_series(1,100) g`)
	execSQL(t, b, reset)

	base := Options{From: a, To: b, Include: []string{"pgtool_test.*"}}
	run := func(o Options) *Report {
		t.Helper()
		r, err := Run(ctx, o, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// One-way into an empty target, then nothing should differ.
	o := base
	o.Apply = true
	run(o)
	if r := run(base); differs(r) {
		t.Fatalf("one-way: still differs: %+v", r)
	}

	// Inserting into the target must not collide with copied ids.
	execSQL(t, b, `INSERT INTO pgtool_test.p (name) VALUES ('fresh')`, `INSERT INTO pgtool_test.c (v) VALUES (1)`)

	// Diverge both sides, then two-way sync with newer-wins.
	execSQL(t, a, `UPDATE pgtool_test.p SET name = 'A', updated_at = '2026-02-01' WHERE id IN (1, 2)`,
		`INSERT INTO pgtool_test.p (id, name) VALUES (9000, 'only A')`)
	execSQL(t, b, `UPDATE pgtool_test.p SET name = 'B', updated_at = '2026-03-01' WHERE id = 2`,
		`DELETE FROM pgtool_test.c WHERE id = 5`)
	o = base
	o.Mode, o.Conflict, o.Apply = datasync.TwoWay, "newer:updated_at", true
	run(o)
	o.Apply = false
	if r := run(o); differs(r) {
		for _, d := range r.Data {
			t.Logf("%+v", d)
		}
		t.Fatal("two-way: still differs")
	}
	// One-way with --delete must remove rows that exist only in target.
	execSQL(t, b, `INSERT INTO pgtool_test.k VALUES ('extra', gen_random_uuid())`)
	o = base
	o.Apply, o.Delete = true, true
	r := run(o)
	var deleted int64
	for _, d := range r.Data {
		deleted += d.DeletedTo
	}
	if deleted != 1 {
		t.Fatalf("want 1 deleted row, got %d", deleted)
	}
	execSQL(t, a, reset)
	execSQL(t, b, reset)
}
