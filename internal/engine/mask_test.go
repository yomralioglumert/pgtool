package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/yomralioglumert/pgtool/internal/datasync"
)

func TestMask(t *testing.T) {
	a, b := testDBs(t)
	ctx := context.Background()
	execSQL(t, a, reset, `CREATE SCHEMA pgtool_test`,
		`CREATE TABLE pgtool_test.users (id int PRIMARY KEY, email varchar(60) UNIQUE, email_lower text GENERATED ALWAYS AS (lower(email)) STORED,
			phone text, full_name text NOT NULL, iban char(26), birth_date date, password text, ref uuid, ip inet, doc jsonb, note text, plain text)`,
		`INSERT INTO pgtool_test.users (id, email, phone, full_name, iban, birth_date, password, ref, ip, doc, note, plain)
			SELECT g, 'Real'||g||'@corp.test', '0555'||g, 'Real Person '||g, 'TR3300061005197864578413'||(g%90+10), '1990-05-17', 'pw', md5(g::text)::uuid, '10.1.2.3', '{"real":1}', 'real', 'x'||g
			FROM generate_series(1, 3000) g`,
		`INSERT INTO pgtool_test.users (id, full_name) VALUES (9999, 'Nobody')`,
		`CREATE TABLE pgtool_test.orders (id int PRIMARY KEY, buyer varchar(60) REFERENCES pgtool_test.users(email))`,
		`INSERT INTO pgtool_test.orders SELECT g, 'Real'||g||'@corp.test' FROM generate_series(1, 100) g`)
	defer execSQL(t, a, reset)
	defer execSQL(t, b, reset)
	execSQL(t, b, reset)

	o := Options{From: a, To: b, Include: []string{"pgtool_test.*"}, MaskKey: "k1",
		Mask: []string{"auto", "users.ref=hash", "users.doc=fixed:{}", "users.note=null", "orders.buyer=email"}}
	run := func(o Options) *Report {
		t.Helper()
		r, err := Run(ctx, o, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	apply := func(o Options) *Report { o.Apply = true; return run(o) }

	// A wrong rule stops the run before the schema step writes.
	bad := o
	for want, rules := range map[string][]string{"mask both": {"users.email=email"}, "matches no column": {"users.nope=hash"}, "NOT NULL": {"users.full_name=null"}} {
		bad.Mask, bad.Apply = rules, true
		if _, err := Run(ctx, bad, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v", rules, err)
		}
	}
	bad = o
	bad.Mode = datasync.TwoWay
	if _, err := Run(ctx, bad, nil); err == nil {
		t.Error("two-way: want an error")
	}
	execSQL(t, b, `SELECT 1/(to_regnamespace('pgtool_test') IS NULL)::int`)

	// First the real rows, as in a dev database that was filled before.
	plain := o
	plain.Mask = nil
	if r := apply(plain); len(r.Unmasked) < 6 || len(r.Masked) != 0 {
		t.Errorf("unmasked columns: %v", r.Unmasked)
	}
	if r := apply(o); len(r.Unmasked) != 0 || r.Data[0].UpdatedTo+r.Data[1].UpdatedTo != 3101 {
		t.Errorf("masking existing rows: %v %+v %+v", r.Unmasked, r.Data[0], r.Data[1])
	}
	check := func() {
		t.Helper()
		execSQL(t, b,
			`SELECT 1/(count(*) = 0)::int FROM pgtool_test.users u WHERE u::text ~* 'real|corp|\m0555|\mpw\M|10\.1\.2|05-17|TR33'`,
			`SELECT 1/(count(*) = 3000 AND count(DISTINCT email) = 3000 AND count(DISTINCT ref) = 3000 AND count(DISTINCT full_name) > 700
				AND bool_and(email ~ '^user_[0-9a-f]{16}@example.com$' AND email_lower = email AND phone ~ '^\+999\d{11}$' AND full_name ~ '^\w+ \w+$'
				AND iban ~ '^\*{22}\d{4}$' AND birth_date = '1990-01-01' AND password ~ '^[0-9a-f]{32}$' AND ip = '0.0.0.0' AND doc = '{}' AND note IS NULL AND plain = 'x'||id))::int
				FROM pgtool_test.users WHERE id < 9999`,
			`SELECT 1/(email IS NULL AND phone IS NULL AND ip IS NULL AND doc IS NULL)::int FROM pgtool_test.users WHERE id = 9999`,
			`SELECT 1/(count(*) = 100)::int FROM pgtool_test.orders o JOIN pgtool_test.users u ON u.email = o.buyer AND u.id = o.id`)
	}
	check()
	if r := run(o); differs(r) {
		t.Errorf("not stable: %+v", r.Data[0])
	}

	// Only real changes are copied, and an empty target gives the same rows.
	execSQL(t, a, `UPDATE pgtool_test.users SET email = 'new@corp.test' WHERE id = 500`)
	if r := apply(o); r.Data[0].UpdatedTo+r.Data[1].UpdatedTo != 1 {
		t.Errorf("one change: %+v", r.Data)
	}
	execSQL(t, b, reset)
	apply(o)
	check()
	o.MaskKey = "k2"
	if r := run(o); r.Data[0].Changed+r.Data[1].Changed < 3000 {
		t.Error("the key is not used")
	}
	execSQL(t, a, `SELECT 1/(count(*) = 2999)::int FROM pgtool_test.users WHERE email LIKE 'Real%'`)
}
