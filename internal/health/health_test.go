package health

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

func testURL(t *testing.T) string {
	url := os.Getenv("PGTOOL_TEST_A")
	if url == "" {
		t.Skip("PGTOOL_TEST_A not set")
	}
	return url
}

func exec(t *testing.T, sql string) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestCheck(t *testing.T) {
	ctx := context.Background()
	exec(t, `DROP SCHEMA IF EXISTS hc CASCADE; CREATE SCHEMA hc;
		CREATE TABLE hc.p (id int PRIMARY KEY, a int, b int, c text, d text, e int);
		CREATE INDEX p_a ON hc.p (a);                 -- covered by p_ab
		CREATE INDEX p_ab ON hc.p (a, b);             -- unused
		CREATE INDEX p_ab2 ON hc.p (a, b);            -- equal to p_ab, newer
		CREATE INDEX p_b_part ON hc.p (b) WHERE a > 0;
		CREATE INDEX p_b ON hc.p (b);
		CREATE INDEX p_c ON hc.p (c);
		CREATE INDEX p_c_like ON hc.p (c text_pattern_ops);
		CREATE INDEX p_c_low ON hc.p (lower(c));
		CREATE INDEX p_d_desc ON hc.p (d DESC);
		CREATE UNIQUE INDEX p_d ON hc.p (d);
		CREATE INDEX p_d2 ON hc.p (d);                -- covered by the unique one
		CREATE INDEX p_id ON hc.p (id);               -- covered by the primary key
		CREATE UNIQUE INDEX p_eb ON hc.p (e, b);
		CREATE UNIQUE INDEX p_e ON hc.p (e);          -- a rule of its own
		CREATE TABLE hc.r (x int REFERENCES hc.p, y int REFERENCES hc.p, z int REFERENCES hc.p, w int REFERENCES hc.p, v int REFERENCES hc.p, v2 text, FOREIGN KEY (v) REFERENCES hc.p (id));
		CREATE INDEX r_y ON hc.r (y);
		CREATE INDEX r_z ON hc.r (z) WHERE z IS NOT NULL;
		CREATE INDEX r_w ON hc.r (w) WHERE w > 5;
		CREATE TABLE hc.k (a int, b int, UNIQUE (a, b));
		CREATE TABLE hc.m (b int, a int, n int, FOREIGN KEY (a, b) REFERENCES hc.k (a, b), FOREIGN KEY (b, a) REFERENCES hc.k (a, b));
		CREATE INDEX m_ba ON hc.m (b, a, n);
		CREATE TABLE hc.part (id int, "P" int REFERENCES hc.p) PARTITION BY RANGE (id);
		CREATE TABLE hc.part1 PARTITION OF hc.part FOR VALUES FROM (0) TO (100);
		CREATE INDEX part_id ON hc.part (id);
		CREATE TABLE hc.dead (i int) WITH (autovacuum_enabled = off);
		INSERT INTO hc.dead SELECT generate_series(1, 1000);
		INSERT INTO hc.p SELECT g, g, g, g, g, g FROM generate_series(1, 100) g; INSERT INTO hc.r (x) VALUES (1); INSERT INTO hc.part VALUES (1, 1);`)
	defer exec(t, `DROP SCHEMA hc CASCADE`)
	exec(t, `DELETE FROM hc.dead WHERE i > 100`)
	// A failed concurrent build leaves an invalid index.
	exec(t, `CREATE TABLE hc.dup (i int); INSERT INTO hc.dup VALUES (1), (1)`)
	c, err := pgx.Connect(ctx, testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `CREATE UNIQUE INDEX CONCURRENTLY dup_i ON hc.dup (i)`); err == nil {
		t.Fatal("the build should fail")
	}

	db, err := pg.Connect(ctx, testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	limits := Limits{MinDead: 500}
	check := func() (got []string, r *Report) {
		t.Helper()
		if r, err = Check(ctx, db, limits); err != nil {
			t.Fatal(err)
		}
		for _, f := range r.Findings {
			if strings.HasPrefix(f.Object, "hc.") {
				got = append(got, f.key())
			}
		}
		slices.Sort(got)
		return got, r
	}
	want := []string{
		"duplicate index hc.p_a", "duplicate index hc.p_ab2", "duplicate index hc.p_d2", "duplicate index hc.p_id",
		"foreign key without index hc.part (P)", "foreign key without index hc.r (v)", "foreign key without index hc.r (w)", "foreign key without index hc.r (x)",
		"invalid index hc.dup_i", "needs vacuum hc.dead",
		"unused index hc.p_ab", "unused index hc.p_b", "unused index hc.p_b_part", "unused index hc.p_c", "unused index hc.p_c_like",
		"unused index hc.p_c_low", "unused index hc.p_d_desc", "unused index hc.r_w",
	}
	var got []string
	var r *Report
	for range 50 { // the row counters arrive a moment later
		if got, r = check(); slices.Equal(got, want) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The advice must solve the problems.
	for _, f := range r.Findings {
		if strings.HasPrefix(f.Object, "hc.") {
			if _, err := c.Exec(ctx, f.Fix); err != nil {
				t.Errorf("%s: %v", f.Fix, err)
			}
		}
	}
	for range 50 {
		if got, _ = check(); len(got) == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(got) != 0 {
		t.Errorf("after the fixes: %v", got)
	}

	// Young statistics say nothing about unused indexes.
	limits.MinAge = 1e6 * time.Hour
	if got, r := check(); len(got) != 0 || len(r.Notes) != 1 {
		t.Errorf("young statistics: %v %v", got, r.Notes)
	}
}

func finding(kind, obj string) Finding { return Finding{Kind: kind, Object: obj, Detail: "d"} }

func TestMessage(t *testing.T) {
	a, b, c := finding(Unused, "s.a"), finding(Vacuum, "s.b"), finding(Unused, "s.c")
	c.Critical = true
	rep := func(f ...Finding) *Report { return &Report{Findings: f} }
	for _, x := range []struct {
		name, subject, body string
		r                   Result
	}{
		{"nothing", "", "", Result{Report: rep()}},
		{"same", "", "", Result{Report: rep(a), Told: []Finding{a}}},
		{"new", "1 new problem in db", "2 older", Result{Report: rep(a, b, c), Told: []Finding{a, b}}},
		{"critical", "2 new problems in db", "CRITICAL", Result{Report: rep(a, c)}},
		{"solved", "1 solved in db", "Solved:", Result{Report: rep(a), Told: []Finding{a, b}}},
		{"failed", "db failed", "boom", Result{Error: "boom", Report: rep(a)}},
		{"still failed", "", "", Result{Error: "boom", ToldError: true}},
		{"works again", "works again", "", Result{Report: rep(a), Told: []Finding{a}, ToldError: true}},
	} {
		s, body := message("db", &x.r)
		if (s == "") != (x.subject == "") || !strings.Contains(s, x.subject) || !strings.Contains(body, x.body) {
			t.Errorf("%s: %q %q", x.name, s, body)
		}
	}
}

func setup(t *testing.T, fn func(*config.Config)) {
	t.Helper()
	t.Setenv("PGTOOL_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("PGTOOL_KEYCHAIN", "off")
	if err := config.Update(func(c *config.Config) error { fn(c); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestRun(t *testing.T) {
	ctx := context.Background()
	exec(t, `DROP TABLE IF EXISTS public.hc_run; CREATE TABLE public.hc_run (i int); INSERT INTO public.hc_run VALUES (1), (1)`)
	defer exec(t, `DROP TABLE public.hc_run`)
	var got []string
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Text string }
		json.NewDecoder(r.Body).Decode(&m)
		w.WriteHeader(status)
		if status == 200 {
			got = append(got, m.Text)
		}
	}))
	defer srv.Close()
	ci, err := pg.ParseConninfo(testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	pw := ci["password"]
	delete(ci, "password")
	setup(t, func(c *config.Config) {
		c.Connections["db"] = config.Connection{Params: ci, Password: pw}
		c.Channels["s"] = config.Channel{Type: "slack", Secret: srv.URL + "/topsecret"}
		c.Checks["db"] = config.Check{Conn: "@db", Notify: []string{"s"}}
	})
	run := func(retry bool, messages int) *Result {
		t.Helper()
		got = nil
		r, _ := Run(ctx, "db", retry)
		if r == nil || len(got) != messages {
			t.Fatalf("got %d messages %q, want %d (%+v)", len(got), got, messages, r)
		}
		return r
	}
	setPort := func(p string) {
		config.Update(func(c *config.Config) error {
			x := c.Connections["db"]
			x.Params["port"] = p
			c.Connections["db"] = x
			return nil
		})
	}
	Run(ctx, "db", false) // whatever else is in the test database
	run(false, 0)

	breakIt := func() {
		c, _ := pgx.Connect(ctx, testURL(t))
		c.Exec(ctx, `CREATE UNIQUE INDEX CONCURRENTLY "hc_run<!x>" ON public.hc_run (i)`)
		c.Close(ctx)
	}
	breakIt()
	status = 500
	if r := run(false, 0); !strings.Contains(r.Unsent, "500") || strings.Contains(r.Unsent, "topsecret") {
		t.Errorf("unsent: %q", r.Unsent)
	}
	status = 200
	run(false, 1) // told as soon as the channel works
	if !strings.Contains(got[0], "hc_run&lt;!x&gt;") || strings.Contains(got[0], "<!x>") {
		t.Errorf("not escaped: %s", got[0])
	}
	run(false, 0)
	port := ci["port"]
	setPort("1")
	run(true, 0) // will be tried again
	if r := run(false, 1); r.Error == "" || r.Report == nil {
		t.Errorf("%+v", r)
	}
	run(false, 0)
	setPort(port)
	run(false, 1)
	if !strings.Contains(got[0], "works again") {
		t.Error(got[0])
	}
	exec(t, `DROP INDEX public."hc_run<!x>"`)
	run(false, 1)
	if !strings.Contains(got[0], "solved") {
		t.Error(got[0])
	}
	// A server that is gone must not show the webhook in the error.
	srv.Close()
	if err := SendTest(ctx, config.Channel{Type: "slack", Secret: srv.URL + "/topsecret"}); err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("%v", err)
	}
	if err := Forget("db"); err != nil {
		t.Fatal(err)
	}
	if m, _ := Results(); len(m) != 0 {
		t.Errorf("%v", m)
	}
}

func TestMail(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	talk := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var log strings.Builder
		r := bufio.NewReader(c)
		fmt.Fprint(c, "220 hi\r\n")
		data := false
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				break
			}
			log.WriteString(l)
			switch {
			case data:
				if l == ".\r\n" {
					data = false
					fmt.Fprint(c, "250 ok\r\n")
				}
			case strings.HasPrefix(l, "EHLO"):
				fmt.Fprint(c, "250-hi\r\n250 AUTH PLAIN\r\n")
			case strings.HasPrefix(l, "AUTH"):
				fmt.Fprint(c, "235 ok\r\n")
			case strings.HasPrefix(l, "DATA"):
				data = true
				fmt.Fprint(c, "354 go\r\n")
			case strings.HasPrefix(l, "QUIT"):
				fmt.Fprint(c, "221 bye\r\n")
				talk <- log.String()
				return
			default:
				fmt.Fprint(c, "250 ok\r\n")
			}
		}
	}()
	ch := config.Channel{Type: "email", SMTP: ln.Addr().String(), From: "pgtool <a@example.com>", To: "b@example.com, Çağrı <c@example.com>", User: "u", Secret: "pw"}
	if err := Send(context.Background(), ch, "3 sorun\r\nBcc: x@example.com ş", strings.Repeat("satır ş\n", 40)); err != nil {
		t.Fatal(err)
	}
	s := <-talk
	for _, want := range []string{"AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00u\x00pw")), "MAIL FROM:<a@example.com>", "RCPT TO:<b@example.com>", "RCPT TO:<c@example.com>", "Subject: =?utf-8?q?"} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "\nBcc:") {
		t.Error("header injection")
	}
	_, body, _ := strings.Cut(s, "\r\n\r\n")
	body, _, _ = strings.Cut(body, ".\r\n")
	if b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body, "\r\n", "")); err != nil || !strings.HasPrefix(string(b), "satır ş\r\n") {
		t.Errorf("%v %q", err, b)
	}
}

func TestScheduler(t *testing.T) {
	setup(t, func(c *config.Config) {
		c.Connections["db"] = config.Connection{Params: map[string]string{"host": "x"}}
		c.Checks["a"] = config.Check{Conn: "@db", Schedule: "0 9 * * *"}
		c.Checks["manual"] = config.Check{Conn: "@db"}
	})
	var runs []string
	var fail error
	s := NewScheduler(func(string) {})
	s.run = func(_ context.Context, n string, retry bool) (*Result, error) {
		runs = append(runs, fmt.Sprint(n, retry))
		return &Result{Report: &Report{}}, fail
	}
	day := func(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, time.Local) }
	at := func(now time.Time, want ...string) {
		t.Helper()
		runs = nil
		if err := s.round(context.Background(), now); err != nil || !slices.Equal(runs, want) {
			t.Errorf("%v: %v %v, want %v", now, runs, err, want)
		}
	}
	at(day(1, 10, 0)) // a new check waits for its time
	at(day(2, 8, 59))
	at(day(2, 9, 0), "atrue")
	at(day(2, 9, 1))
	fail = errors.New("x")
	at(day(3, 9, 0), "atrue")
	at(day(3, 9, 1))
	at(day(3, 9, 5), "atrue")
	at(day(3, 9, 10), "afalse")
	at(day(3, 9, 30))
	fail = nil
	at(day(4, 9, 0), "atrue")
	// A restart catches up with what was missed.
	if err := save("a", &Result{Time: day(4, 9, 0)}); err != nil {
		t.Fatal(err)
	}
	log := s.log
	s2 := NewScheduler(log)
	s2.run = s.run
	s = s2
	at(day(5, 12, 0), "atrue")
	at(day(5, 12, 1))
	// A changed schedule counts from now.
	config.Update(func(c *config.Config) error {
		c.Checks["a"] = config.Check{Conn: "@db", Schedule: "0 11 * * *"}
		return nil
	})
	at(day(5, 12, 2))
	at(day(6, 11, 0), "atrue")
}
