package engine

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yomralioglumert/pgtool/internal/pg"
)

// flaky passes connections on to a server and cuts all of them once, after
// limit bytes came back. With stay it accepts no more connections after that.
func flaky(t *testing.T, url string, limit int64, stay bool) string {
	t.Helper()
	ci, err := pg.ParseConninfo(url)
	if err != nil {
		t.Fatal(err)
	}
	host, port := ci["host"], ci["port"]
	if host == "" || strings.HasPrefix(host, "/") {
		t.Skip("needs a TCP connection")
	}
	if port == "" {
		port = "5432"
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ctx, cut := context.WithCancel(context.Background())
	t.Cleanup(cut)
	var seen atomic.Int64
	var done atomic.Bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			far, err := net.Dial("tcp", net.JoinHostPort(host, port))
			if err != nil {
				c.Close()
				continue
			}
			end := func() { c.Close(); far.Close() }
			if !done.Load() {
				context.AfterFunc(ctx, end)
			}
			go func() { defer end(); io.Copy(far, c) }()
			go func() {
				defer end()
				b := make([]byte, 4096)
				for {
					n, err := far.Read(b)
					if seen.Add(int64(n)) > limit && !done.Swap(true) {
						if stay {
							ln.Close()
						}
						cut()
						return
					}
					if _, werr := c.Write(b[:n]); err != nil || werr != nil {
						return
					}
				}
			}()
		}
	}()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	return ci.With("host", "127.0.0.1").With("port", p).With("sslmode", "disable").String()
}

func TestLostConnection(t *testing.T) {
	a, b := testDBs(t)
	ctx := context.Background()
	for _, u := range []string{a, b} {
		execSQL(t, u, reset, `CREATE SCHEMA pgtool_test`)
		for i := range 8 {
			execSQL(t, u, fmt.Sprintf(`CREATE TABLE pgtool_test.t%d (id int PRIMARY KEY, v text)`, i))
		}
		defer execSQL(t, u, reset)
	}
	for i := range 8 {
		execSQL(t, a, fmt.Sprintf(`INSERT INTO pgtool_test.t%d SELECT g, 'x' FROM generate_series(1, 30000) g`, i))
	}
	o := Options{To: b, Data: true, Include: []string{"pgtool_test.*"}}

	// Comparing goes on after a break and counts nothing twice.
	var logs []string
	o.From = flaky(t, a, 2_000_000, false)
	r, err := Run(ctx, o, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range r.Data {
		if d.OnlyFrom != 30000 || d.Changed+d.OnlyTo != 0 {
			t.Errorf("%+v", d)
		}
	}
	if len(r.Data) != 8 || !strings.Contains(strings.Join(logs, "\n"), "comparing this table again") {
		t.Errorf("%d tables, the connection was not cut: %v", len(r.Data), logs)
	}

	// Writing is never repeated, and what was written before the break is gone.
	o.Apply = true
	o.From = flaky(t, a, 5_000_000, false)
	if _, err = Run(ctx, o, nil); err == nil || !strings.Contains(err.Error(), "were not saved") {
		t.Fatalf("got %v", err)
	}
	o.From, o.Apply = a, false
	if r, err = Run(ctx, o, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range r.Data {
		if d.OnlyFrom != 30000 {
			t.Errorf("rows were saved: %+v", d)
		}
	}
}
