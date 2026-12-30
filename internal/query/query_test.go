package query

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yomralioglumert/pgtool/internal/pg"
)

func str(s string) *string { return &s }

func TestFormats(t *testing.T) {
	cols := []Column{{"n", 23}, {"n", 1700}, {"b", 16}, {"j", 3802}, {"t", 25}}
	rows := []Row{
		{str("1"), str("12345678901234567890.5"), str("t"), str(`{"a": 1}`), str("x,\"y\"\n<z>")},
		{nil, str("NaN"), str("f"), nil, str("")},
	}
	want := map[string]string{
		"csv":  "n,n,b,j,t\n1,12345678901234567890.5,t,\"{\"\"a\"\": 1}\",\"x,\"\"y\"\"\n<z>\"\n,NaN,f,,\n",
		"json": "[\n" + `{"n":1,"n_2":12345678901234567890.5,"b":true,"j":{"a": 1},"t":"x,\"y\"\n<z>"},` + "\n" + `{"n":null,"n_2":"NaN","b":false,"j":null,"t":""}` + "\n]\n",
	}
	for format, w := range want {
		var b strings.Builder
		out, err := NewWriter(&b, format)
		if err != nil {
			t.Fatal(err)
		}
		out.Header(cols)
		for _, r := range rows {
			if err := out.Row(r); err != nil {
				t.Fatal(err)
			}
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		if b.String() != w {
			t.Errorf("%s:\n got %s\nwant %s", format, b.String(), w)
		}
	}
}

func TestHistory(t *testing.T) {
	t.Setenv("PGTOOL_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	p, err := historyPath()
	if err != nil {
		t.Fatal(err)
	}
	seed := strings.Repeat(`{"sql":"seed"}`+"\n", historyMax+5) + `{"sql":"half wri`
	if err := os.WriteFile(p, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	Remember(Entry{SQL: "SELECT 'again'"})
	Remember(Entry{SQL: "SELECT 'again'", Millis: 7})
	Remember(Entry{SQL: "ALTER ROLE x PASSWORD 'hunter2'"})
	es, err := History("")
	if err != nil || len(es) != historyMax || es[0].Millis != 7 || es[1].SQL != "seed" {
		t.Fatalf("%v, %d entries, newest %+v", err, len(es), es[0])
	}
	if err := ClearHistory(""); err != nil {
		t.Fatal(err)
	}
	if es, err := History(""); err != nil || len(es) != 0 {
		t.Errorf("%v %v", es, err)
	}
	if err := ClearHistory(""); err != nil {
		t.Errorf("clearing twice: %v", err)
	}
}

func TestRun(t *testing.T) {
	url := os.Getenv("PGTOOL_TEST_A")
	if url == "" {
		t.Skip("PGTOOL_TEST_A not set")
	}
	ctx := context.Background()
	run := func(sql string, o Options) (*Report, error) { return Run(ctx, url, sql, o) }
	must := func(sql string, o Options) *Report {
		t.Helper()
		r, err := run(sql, o)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return r
	}
	w := Options{Write: true, MaxRows: 10}
	must("DROP TABLE IF EXISTS pgtool_q; CREATE TABLE pgtool_q (id int)", w)
	defer must("DROP TABLE pgtool_q", w)

	count := func() string { return *must("SELECT count(*) FROM pgtool_q", Options{}).Results[0].Rows[0][0] }

	r := must("SELECT 1 AS a, NULL AS b; SELECT 'x'", Options{})
	if len(r.Results) != 2 || r.Results[0].Columns[1].Name != "b" || r.Results[0].Rows[0][1] != nil || *r.Results[1].Rows[0][0] != "x" {
		t.Errorf("%+v", r.Results)
	}

	// Scripts with their own COMMIT must not get around read only mode.
	for _, s := range []string{"INSERT INTO pgtool_q VALUES (1)", "BEGIN; SELECT 1; COMMIT; INSERT INTO pgtool_q VALUES (1)"} {
		if _, err := run(s, Options{}); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Errorf("%s: %v", s, err)
		}
	}
	if count() != "0" {
		t.Error("read only mode wrote rows")
	}

	// A cut result must not undo the write that produced it.
	r = must("INSERT INTO pgtool_q SELECT generate_series(1, 5000) RETURNING id", w)
	if x := r.Results[0]; !x.Truncated || len(x.Rows) != 10 || x.Tag != "INSERT 0 5000" || count() != "5000" {
		t.Errorf("%+v, count %s", x.Tag, count())
	}
	if r = must("BEGIN; DELETE FROM pgtool_q", w); len(r.Notices) != 1 || count() != "5000" {
		t.Errorf("open transaction: %v", r.Notices)
	}

	// A huge read stops after the limit.
	start := time.Now()
	r = must("SELECT generate_series(1, 200000000), repeat('x', 100)", Options{MaxRows: 10})
	if !r.Results[0].Truncated || time.Since(start) > 3*time.Second {
		t.Errorf("took %v", time.Since(start))
	}

	r, err := run("SELECT 1; SELECT 'ü' || nope", Options{})
	if e, ok := err.(*Error); !ok || e.Position != 25 || len(r.Results) != 1 {
		t.Errorf("%#v, %d results", err, len(r.Results))
	}
	if _, err := run("COPY pgtool_q FROM STDIN", w); err == nil {
		t.Error("COPY FROM STDIN: want an error")
	}
	must("DO $$ BEGIN RAISE NOTICE 'hi'; END $$", Options{})

	// Cancelling reaches the server.
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := Run(cctx, url, "SELECT pg_sleep(30) /* pgtool_cancel */", Options{}); err == nil || err.Error() != "cancelled" {
		t.Errorf("cancel: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := *must("SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%pgtool_cancel%' AND pid <> pg_backend_pid()", Options{}).Results[0].Rows[0][0]; n != "0" {
		t.Error("the cancelled query still runs on the server")
	}

	ci, err := pg.ParseConninfo(url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, ci.With("query_timeout", "1").String(), "SELECT pg_sleep(10)", Options{}); err == nil || !strings.Contains(err.Error(), "query timeout of this connection") {
		t.Errorf("query timeout: %v", err)
	}

	var b strings.Builder
	out, _ := NewWriter(&b, "csv")
	if err := Export(ctx, url, "SELECT 1; SELECT id FROM pgtool_q", 1, false, out); err != nil || strings.Count(b.String(), "\n") != 5001 {
		t.Errorf("export: %v, %d lines", err, strings.Count(b.String(), "\n"))
	}
	if ts, err := Tables(ctx, url); err != nil || len(ts) == 0 {
		t.Errorf("tables: %v %v", ts, err)
	}
}
