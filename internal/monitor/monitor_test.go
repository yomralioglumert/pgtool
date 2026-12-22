package monitor

import (
	"context"
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

func open(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("PGTOOL_TEST_A")
	if url == "" {
		t.Skip("PGTOOL_TEST_A not set")
	}
	db, err := pg.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func exec(t *testing.T, db *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestLiveAndStop(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	exec(t, db, `DROP TABLE IF EXISTS public.pgtool_mon; CREATE TABLE public.pgtool_mon (id int); INSERT INTO public.pgtool_mon VALUES (1)`)
	t.Cleanup(func() { exec(t, db, `DROP TABLE public.pgtool_mon`) })

	connect := func() (*pgx.Conn, int) {
		c, err := pgx.Connect(ctx, os.Getenv("PGTOOL_TEST_A"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(ctx) })
		return c, int(c.PgConn().PID())
	}
	holder, hpid := connect()
	waiter, wpid := connect()
	if _, err := holder.Exec(ctx, "BEGIN; LOCK TABLE public.pgtool_mon"); err != nil {
		t.Fatal(err)
	}
	werr := make(chan error, 1)
	go func() { _, err := waiter.Exec(ctx, "SELECT * FROM public.pgtool_mon"); werr <- err }()

	var h, w *Session
	for range 50 {
		time.Sleep(50 * time.Millisecond)
		s, err := Live(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if s.Stats.Max < 1 || s.Stats.Size < 1 || !s.Stats.FullView || s.Stats.Connections < 3 {
			t.Fatalf("stats: %+v", s.Stats)
		}
		for i := range s.Sessions {
			switch s.Sessions[i].PID {
			case hpid:
				h = &s.Sessions[i]
			case wpid:
				w = &s.Sessions[i]
			}
		}
		if w != nil && len(w.BlockedBy) > 0 {
			break
		}
	}
	if h == nil || w == nil || len(w.BlockedBy) != 1 || int(w.BlockedBy[0]) != hpid || h.Blocks != 1 ||
		h.State != "idle in transaction" || h.XactSecs <= 0 || w.WaitsFor != "AccessShareLock on public.pgtool_mon" {
		t.Fatalf("holder %+v\nwaiter %+v", h, w)
	}

	if err := Stop(ctx, db, wpid, false); err != nil {
		t.Fatal(err)
	}
	if err := <-werr; pg.Code(err) != "57014" {
		t.Errorf("cancelled query returned %v", err)
	}
	if err := waiter.Ping(ctx); err != nil {
		t.Errorf("cancel must keep the session: %v", err)
	}
	if err := Stop(ctx, db, hpid, true); err != nil {
		t.Fatal(err)
	}
	if err := holder.Ping(ctx); err == nil {
		t.Error("the terminated session is still alive")
	}
	if err := Stop(ctx, db, hpid, true); err == nil {
		t.Error("want an error for a finished process")
	}
}

func TestStatements(t *testing.T) {
	db := open(t)
	if _, err := Statements(context.Background(), db, "total; DROP", 5); err == nil {
		t.Error("want an error for an unknown order")
	}
	ss, err := Statements(context.Background(), db, "mean", 5)
	if errors.Is(err, ErrNoStatements) {
		t.Skip("pg_stat_statements is not installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(ss); i++ {
		if ss[i].Mean > ss[i-1].Mean {
			t.Errorf("not sorted by mean: %v", ss)
		}
	}
}

// The estimate is checked against a table that is known to be half empty.
func TestBloat(t *testing.T) {
	db := open(t)
	exec(t, db, `DROP TABLE IF EXISTS public.pgtool_bloat;
		CREATE TABLE public.pgtool_bloat (id bigint PRIMARY KEY, name text, n int, at timestamptz);
		ALTER TABLE public.pgtool_bloat SET (autovacuum_enabled = off);
		INSERT INTO public.pgtool_bloat SELECT g, 'customer name ' || g, CASE WHEN g % 2 = 0 THEN g END, now() FROM generate_series(1, 100000) g`)
	t.Cleanup(func() { exec(t, db, `DROP TABLE public.pgtool_bloat`) })
	ratio := func(when string, want float64) {
		t.Helper()
		exec(t, db, `VACUUM ANALYZE public.pgtool_bloat`)
		ts, err := Tables(context.Background(), db, 1000)
		if err != nil {
			t.Fatal(err)
		}
		is, err := Indexes(context.Background(), db, 1000)
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		check := func(kind string, size int64, bloat *int64) {
			seen++
			if bloat == nil {
				t.Errorf("%s: no estimate for the %s", when, kind)
			} else if got := float64(*bloat) / float64(size); math.Abs(got-want) > 0.12 {
				t.Errorf("%s: %s bloat %.2f, want about %.2f", when, kind, got, want)
			}
		}
		for _, x := range ts {
			if x.Name == "pgtool_bloat" {
				check("table", x.Heap, x.Bloat)
				if x.LastVacuum == nil {
					t.Error("last vacuum is missing")
				}
			}
		}
		for _, x := range is {
			if x.Table == "pgtool_bloat" {
				check("index", x.Size, x.Bloat)
			}
		}
		if seen != 2 {
			t.Errorf("%s: found %d of 2 relations", when, seen)
		}
	}
	ratio("fresh", 0)
	exec(t, db, `DELETE FROM public.pgtool_bloat WHERE id % 2 = 0`)
	ratio("half deleted", 0.5)
}
