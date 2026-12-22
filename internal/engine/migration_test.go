package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/yomralioglumert/pgtool/internal/migrate"
)

func TestMigrationRoundTrip(t *testing.T) {
	a, b := testDBs(t)
	ctx := context.Background()
	drop := `DROP SCHEMA IF EXISTS pgtool, pgtool_test CASCADE`
	defer execSQL(t, a, drop)
	defer execSQL(t, b, drop)
	old := []string{drop, `CREATE SCHEMA pgtool_test`,
		`CREATE TYPE pgtool_test.mood AS ENUM ('ok')`,
		`CREATE TABLE pgtool_test.p (id int PRIMARY KEY, name varchar(10), gone text)`,
		`CREATE INDEX pi ON pgtool_test.p (gone)`,
		`CREATE FUNCTION pgtool_test.f() RETURNS int LANGUAGE sql AS 'select 1; '`,
		`CREATE VIEW pgtool_test.v AS SELECT id FROM pgtool_test.p`}
	execSQL(t, b, append(old, `INSERT INTO pgtool_test.p VALUES (1, 'a', 'x')`)...)
	execSQL(t, a, drop, `CREATE SCHEMA pgtool_test`,
		`CREATE TYPE pgtool_test.mood AS ENUM ('ok', 'sad;')`,
		`CREATE TABLE pgtool_test.p (id int PRIMARY KEY, name text NOT NULL DEFAULT 'x;y', note text CHECK (note <> ''))`,
		`COMMENT ON TABLE pgtool_test.p IS 'it''s; fine'`,
		`CREATE TABLE pgtool_test.c (id bigserial PRIMARY KEY, p int REFERENCES pgtool_test.p)`,
		`CREATE INDEX ON pgtool_test.c (p)`,
		`CREATE FUNCTION pgtool_test.f() RETURNS int LANGUAGE plpgsql AS $$ begin perform 1; return 2; end $$`,
		`CREATE FUNCTION pgtool_test.g() RETURNS bigint LANGUAGE sql AS 'select count(*) from pgtool_test.c'`,
		`CREATE VIEW pgtool_test.v AS SELECT id, name FROM pgtool_test.p`)

	o := Options{From: a, To: b, Include: []string{"pgtool_test.*"}, Drop: true}
	diff := func() string {
		t.Helper()
		p, err := PlanMigration(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		return p.Up
	}

	// Without Drop nothing is lost, in either direction.
	o.Drop = false
	keep, err := PlanMigration(ctx, o)
	if err != nil || len(keep.Skipped) == 0 || strings.Contains(keep.Up, "gone") || strings.Contains(keep.Down, "ADD COLUMN gone") {
		t.Fatalf("%v\n%s\n--- down\n%s", err, keep.Up, keep.Down)
	}
	o.Drop = true
	p, err := PlanMigration(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Down, "cannot remove the new values of enum") {
		t.Error("the down part does not mention the enum:\n" + p.Down)
	}
	dir := t.TempDir()
	if _, err := migrate.Create(dir, "all", p.Up, p.Down); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Up(ctx, b, dir, migrate.Options{}); err != nil {
		t.Fatalf("%v\n%s", err, p.Up)
	}
	// The history table in b must not show up here.
	if s := diff(); s != "" {
		t.Error("still different after up:\n" + s)
	}
	o.Include = nil
	if s := diff(); strings.Contains(s, "pgtool.") {
		t.Error("the history table is in the diff:\n" + s)
	}
	o.Include = []string{"pgtool_test.*"}

	if _, err := migrate.Down(ctx, b, dir, migrate.Options{}); err != nil {
		t.Fatalf("%v\n%s", err, p.Down)
	}
	execSQL(t, a, old...)
	if s := diff(); s != "" {
		t.Error("not back to the start:\n" + s)
	}
	execSQL(t, b, `SELECT 1/count(*) FROM pgtool_test.p WHERE name = 'a'`)
}
