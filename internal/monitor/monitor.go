// Package monitor reads live activity, slow queries and table sizes.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// Stats are server-wide numbers for the connected database. The counters only
// grow; rates come from the difference of two snapshots.
type Stats struct {
	Version     string    `json:"version"`
	Database    string    `json:"database"`
	Time        time.Time `json:"time"`
	Started     time.Time `json:"started"`
	Connections int       `json:"connections"` // of all databases, against Max
	Max         int       `json:"max_connections"`
	Size        int64     `json:"size"`
	Commits     int64     `json:"commits"`
	Rollbacks   int64     `json:"rollbacks"`
	Hits        int64     `json:"hits"`
	Reads       int64     `json:"reads"`
	Deadlocks   int64     `json:"deadlocks"`
	// FullView is false when other users' queries are hidden from us.
	FullView bool `json:"full_view"`
}

// Session is one client connection to the server.
type Session struct {
	PID       int     `json:"pid"`
	User      string  `json:"user"`
	Database  string  `json:"database"`
	App       string  `json:"app"`
	Client    string  `json:"client"`
	State     string  `json:"state"`
	Wait      string  `json:"wait,omitempty"`
	QuerySecs float64 `json:"query_secs"` // since the query started, or since it ended when idle
	XactSecs  float64 `json:"xact_secs"`  // 0 outside a transaction
	Query     string  `json:"query"`
	BlockedBy []int32 `json:"blocked_by"`
	Blocks    int     `json:"blocks"`              // sessions that wait for this one
	WaitsFor  string  `json:"waits_for,omitempty"` // the lock it wants
}

type Snapshot struct {
	Stats    Stats     `json:"stats"`
	Sessions []Session `json:"sessions"`
}

// Live reads the server numbers and all sessions, most interesting first.
func Live(ctx context.Context, db *pgxpool.Pool) (*Snapshot, error) {
	s := &Snapshot{Sessions: []Session{}}
	t := &s.Stats
	err := db.QueryRow(ctx, `
		SELECT split_part(current_setting('server_version'), ' ', 1), current_database(), clock_timestamp(), pg_postmaster_start_time(),
			(SELECT coalesce(sum(numbackends), 0) FROM pg_stat_database), current_setting('max_connections')::int,
			pg_database_size(current_database()), xact_commit, xact_rollback, blks_hit, blks_read, deadlocks,
			(SELECT rolsuper FROM pg_roles WHERE rolname = current_user) OR pg_has_role('pg_read_all_stats', 'USAGE')
		FROM pg_stat_database WHERE datname = current_database()`).Scan(&t.Version, &t.Database, &t.Time, &t.Started,
		&t.Connections, &t.Max, &t.Size, &t.Commits, &t.Rollbacks, &t.Hits, &t.Reads, &t.Deadlocks, &t.FullView)
	if err != nil {
		return nil, err
	}
	// pg_blocking_pids is not free, so it is only asked for lock waiters.
	rows, err := db.Query(ctx, `
		SELECT a.pid, coalesce(a.usename, ''), coalesce(a.datname, ''), coalesce(a.application_name, ''),
			coalesce(host(a.client_addr), CASE WHEN a.client_port = -1 THEN 'local' ELSE '' END), coalesce(a.state, ''),
			CASE WHEN a.state = 'active' THEN coalesce(a.wait_event_type || ': ' || a.wait_event, '') ELSE '' END,
			coalesce(greatest(extract(epoch FROM clock_timestamp() - CASE WHEN a.state = 'active' THEN a.query_start ELSE a.state_change END), 0), 0)::float8,
			coalesce(greatest(extract(epoch FROM clock_timestamp() - a.xact_start), 0), 0)::float8,
			coalesce(a.query, ''),
			CASE WHEN a.wait_event_type = 'Lock' THEN pg_blocking_pids(a.pid) ELSE '{}' END,
			coalesce((SELECT l.mode || CASE
					WHEN l.relation IS NOT NULL AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
						THEN ' on ' || l.relation::regclass::text
					WHEN l.locktype IN ('transactionid', 'tuple') THEN ' on a row changed by another transaction'
					ELSE ' on ' || l.locktype END
				FROM pg_locks l WHERE l.pid = a.pid AND NOT l.granted LIMIT 1), '')
		FROM pg_stat_activity a
		WHERE a.backend_type = 'client backend' AND a.pid <> pg_backend_pid()
		ORDER BY a.state = 'active' DESC NULLS LAST, a.state LIKE 'idle in transaction%' DESC NULLS LAST, a.xact_start NULLS LAST, a.pid`)
	if err != nil {
		return nil, err
	}
	s.Sessions, err = pgx.AppendRows(s.Sessions, rows, func(r pgx.CollectableRow) (x Session, err error) {
		err = r.Scan(&x.PID, &x.User, &x.Database, &x.App, &x.Client, &x.State, &x.Wait, &x.QuerySecs, &x.XactSecs, &x.Query, &x.BlockedBy, &x.WaitsFor)
		return
	})
	if err != nil {
		return nil, err
	}
	at := map[int32]int{}
	for i, x := range s.Sessions {
		at[int32(x.PID)] = i
	}
	for i := range s.Sessions {
		// Parallel workers can list the same blocker more than once.
		seen := map[int32]bool{}
		for _, b := range s.Sessions[i].BlockedBy {
			if k, ok := at[b]; ok && !seen[b] {
				s.Sessions[k].Blocks++
			}
			seen[b] = true
		}
	}
	return s, nil
}

// Stop cancels the running query of a session, or ends the whole session.
func Stop(ctx context.Context, db *pgxpool.Pool, pid int, terminate bool) error {
	fn := "pg_cancel_backend"
	if terminate {
		fn = "pg_terminate_backend"
	}
	var ok bool
	if err := db.QueryRow(ctx, "SELECT "+fn+"($1::int)", pid).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("process %d is not running any more", pid)
	}
	return nil
}

// Statement is a line of pg_stat_statements. Times are in milliseconds.
type Statement struct {
	Query   string  `json:"query"`
	User    string  `json:"user"`
	Calls   int64   `json:"calls"`
	Total   float64 `json:"total_ms"`
	Mean    float64 `json:"mean_ms"`
	Max     float64 `json:"max_ms"`
	Rows    int64   `json:"rows"`
	HitPct  float64 `json:"hit_pct"`  // blocks found in shared buffers
	TimePct float64 `json:"time_pct"` // share of all statement time in this database
}

// ErrNoStatements explains how to get slow query data.
var ErrNoStatements = errors.New(`pg_stat_statements is not set up on this database. Add it to shared_preload_libraries in postgresql.conf, restart the server and run: CREATE EXTENSION pg_stat_statements; (hosted services usually need only the last step)`)

// Statements lists queries of this database by total, mean, max or calls.
func Statements(ctx context.Context, db *pgxpool.Pool, by string, limit int) ([]Statement, error) {
	order, ok := map[string]string{"": "total", "total": "total", "mean": "mean", "max": "max", "calls": "calls"}[by]
	if !ok {
		return nil, fmt.Errorf("sort by total, mean, max or calls, not %q", by)
	}
	var schema string
	var newNames bool
	err := db.QueryRow(ctx, `
		SELECT n.nspname, EXISTS (SELECT 1 FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
			WHERE c.relname = 'pg_stat_statements' AND c.relnamespace = n.oid AND a.attname = 'total_exec_time')
		FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pg_stat_statements'`).Scan(&schema, &newNames)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoStatements
	}
	if err != nil {
		return nil, err
	}
	pre := "" // before version 1.8 (PostgreSQL 13)
	if newNames {
		pre = "exec_"
	}
	rows, err := db.Query(ctx, fmt.Sprintf(`
		SELECT coalesce(s.query, ''), coalesce(r.rolname, ''), s.calls, s.total_%[1]stime AS total, s.mean_%[1]stime AS mean, s.max_%[1]stime AS max, s.rows,
			coalesce(100.0 * s.shared_blks_hit / nullif(s.shared_blks_hit + s.shared_blks_read, 0), 100)::float8,
			coalesce(100 * s.total_%[1]stime / nullif(sum(s.total_%[1]stime) OVER (), 0), 0)::float8
		FROM %[2]s s LEFT JOIN pg_roles r ON r.oid = s.userid
		WHERE s.dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
		ORDER BY %[3]s DESC LIMIT $1`, pre, pg.Ident(schema, "pg_stat_statements"), order), limit)
	if err == nil {
		var out []Statement
		out, err = pgx.AppendRows([]Statement{}, rows, func(r pgx.CollectableRow) (x Statement, err error) {
			err = r.Scan(&x.Query, &x.User, &x.Calls, &x.Total, &x.Mean, &x.Max, &x.Rows, &x.HitPct, &x.TimePct)
			return
		})
		if err == nil {
			return out, nil
		}
	}
	if pg.Code(err) == "55000" { // created but not preloaded
		return nil, ErrNoStatements
	}
	return nil, err
}
