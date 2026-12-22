package web

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/monitor"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// pools keeps monitoring connections open between polls, so that watching a
// server does not mean a new login every two seconds.
type pools struct {
	mu sync.Mutex
	m  map[string]*poolEntry
}

type poolEntry struct {
	db    *pgxpool.Pool
	timer *time.Timer
}

const poolIdle = 30 * time.Second

func (p *pools) get(ctx context.Context, name string) (*pgxpool.Pool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.m[name]; e != nil {
		e.timer.Reset(poolIdle)
		return e.db, nil
	}
	conn, err := config.ResolveConn(name)
	if err != nil {
		return nil, err
	}
	db, err := pg.Connect(ctx, conn)
	if err != nil {
		return nil, err
	}
	e := &poolEntry{db: db}
	e.timer = time.AfterFunc(poolIdle, func() { p.drop(name, e) })
	p.m[name] = e
	return db, nil
}

func (p *pools) drop(name string, e *poolEntry) {
	p.mu.Lock()
	if p.m[name] == e {
		delete(p.m, name)
	}
	p.mu.Unlock()
	e.db.Close() // waits for queries that still use it
}

// reset forgets all pools, because a saved connection has changed.
func (p *pools) reset() {
	p.mu.Lock()
	old := p.m
	p.m = map[string]*poolEntry{}
	p.mu.Unlock()
	for _, e := range old {
		e.timer.Stop()
		go e.db.Close()
	}
}

func monitorRoutes(mux *http.ServeMux, p *pools) {
	type input struct {
		Conn      string `json:"conn"`
		Sort      string `json:"sort"`
		PID       int    `json:"pid"`
		Terminate bool   `json:"terminate"`
	}
	handle := func(path string, fn func(context.Context, *pgxpool.Pool, input) (any, error)) {
		mux.HandleFunc("POST /api/monitor/"+path, func(w http.ResponseWriter, r *http.Request) {
			var in input
			if !readJSON(w, r, &in) {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			if err := checkConn(ctx, in.Conn); err != nil { // before the shared pools
				fail(w, err)
				return
			}
			db, err := p.get(ctx, in.Conn)
			if err != nil {
				fail(w, err)
				return
			}
			v, err := fn(ctx, db, in)
			if err != nil {
				fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, v)
		})
	}
	handle("live", func(ctx context.Context, db *pgxpool.Pool, _ input) (any, error) { return monitor.Live(ctx, db) })
	handle("slow", func(ctx context.Context, db *pgxpool.Pool, in input) (any, error) {
		return monitor.Statements(ctx, db, in.Sort, 100)
	})
	handle("tables", func(ctx context.Context, db *pgxpool.Pool, _ input) (any, error) { return monitor.Tables(ctx, db, 200) })
	handle("indexes", func(ctx context.Context, db *pgxpool.Pool, _ input) (any, error) {
		return monitor.Indexes(ctx, db, 200)
	})
	handle("stop", func(ctx context.Context, db *pgxpool.Pool, in input) (any, error) {
		return struct{}{}, monitor.Stop(ctx, db, in.PID, in.Terminate)
	})
}
