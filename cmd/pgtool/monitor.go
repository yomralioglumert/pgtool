package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/backup"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/monitor"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

const monitorUsage = `Usage: pgtool monitor --conn @NAME [activity|slow|tables|indexes|cancel PID|kill PID] [flags]
`

func cmdMonitor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("monitor", flag.ExitOnError)
	conn := fs.String("conn", os.Getenv("PGTOOL_CONN"), "connection string or @name (or PGTOOL_CONN)")
	watch := fs.Duration("watch", 0, "refresh at this interval, e.g. 2s")
	limit := fs.Int("limit", 20, "most lines to show")
	sort := fs.String("sort", "total", "slow: total, mean, max or calls")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Usage = func() { fmt.Fprint(fs.Output(), monitorUsage); fs.PrintDefaults() }
	pos := parseMixed(fs, args)
	view := "activity"
	if len(pos) > 0 {
		view = pos[0]
	}
	if *conn == "" {
		return errors.New("--conn is required\n\n" + monitorUsage)
	}
	url, err := config.ResolveConn(*conn)
	if err != nil {
		return err
	}
	db, err := pg.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer db.Close()

	switch view {
	case "cancel", "kill":
		if len(pos) != 2 {
			return errors.New("give one process id")
		}
		pid, err := strconv.Atoi(pos[1])
		if err != nil {
			return fmt.Errorf("invalid process id %q", pos[1])
		}
		return monitor.Stop(ctx, db, pid, view == "kill")
	case "activity", "slow", "tables", "indexes":
	default:
		return fmt.Errorf("unknown view %q\n\n%s", view, monitorUsage)
	}
	for {
		data, text, err := monitorView(ctx, db, view, *sort, *limit)
		if err != nil {
			return err
		}
		if *asJSON {
			if err := json.NewEncoder(os.Stdout).Encode(data); err != nil {
				return err
			}
		} else {
			if *watch > 0 && color {
				fmt.Print("\033[H\033[2J")
			}
			fmt.Print(text)
		}
		if *watch <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*watch):
		}
	}
}

func monitorView(ctx context.Context, db *pgxpool.Pool, view, sort string, limit int) (any, string, error) {
	var b strings.Builder
	bloat := func(v *int64, size int64) string {
		if v == nil || size == 0 {
			return "-"
		}
		return fmt.Sprintf("%s (%d%%)", backup.Size(*v), 100**v/size)
	}
	switch view {
	case "slow":
		ss, err := monitor.Statements(ctx, db, sort, limit)
		if err != nil {
			return nil, "", err
		}
		fmt.Fprintln(&b, bold(fmt.Sprintf("%10s %10s %10s %10s %6s  %s", "TOTAL", "MEAN", "MAX", "CALLS", "TIME%", "QUERY")))
		for _, s := range ss {
			fmt.Fprintf(&b, "%10s %10s %10s %10d %5.1f%%  %s\n", millis(s.Total), millis(s.Mean), millis(s.Max), s.Calls, s.TimePct, oneLine(s.Query, 90))
		}
		return ss, b.String(), nil
	case "tables":
		ts, err := monitor.Tables(ctx, db, limit)
		if err != nil {
			return nil, "", err
		}
		fmt.Fprintln(&b, bold(fmt.Sprintf("%-40s %10s %10s %10s %12s %10s  %s", "TABLE", "TOTAL", "TABLE", "INDEXES", "ROWS", "DEAD", "BLOAT (EST.)")))
		for _, t := range ts {
			fmt.Fprintf(&b, "%-40s %10s %10s %10s %12d %10d  %s\n", t.Schema+"."+t.Name, backup.Size(t.Total), backup.Size(t.Heap), backup.Size(t.Indexes), t.Rows, t.Dead, bloat(t.Bloat, t.Heap))
		}
		return ts, b.String(), nil
	case "indexes":
		is, err := monitor.Indexes(ctx, db, limit)
		if err != nil {
			return nil, "", err
		}
		fmt.Fprintln(&b, bold(fmt.Sprintf("%-40s %-30s %10s %12s  %s", "INDEX", "TABLE", "SIZE", "SCANS", "BLOAT (EST.)")))
		for _, x := range is {
			fmt.Fprintf(&b, "%-40s %-30s %10s %12d  %s\n", x.Schema+"."+x.Name, x.Table, backup.Size(x.Size), x.Scans, bloat(x.Bloat, x.Size))
		}
		return is, b.String(), nil
	}
	s, err := monitor.Live(ctx, db)
	if err != nil {
		return nil, "", err
	}
	t := s.Stats
	fmt.Fprintf(&b, "%s  PostgreSQL %s, %d/%d connections, %s, up %s\n\n", bold(t.Database), t.Version, t.Connections, t.Max,
		backup.Size(t.Size), t.Time.Sub(t.Started).Round(time.Second))
	fmt.Fprintln(&b, bold(fmt.Sprintf("%8s %-12s %-12s %-20s %9s  %s", "PID", "USER", "DATABASE", "STATE", "FOR", "QUERY")))
	for i, x := range s.Sessions {
		if i == limit {
			fmt.Fprintln(&b, dim(fmt.Sprintf("%d more sessions", len(s.Sessions)-limit)))
			break
		}
		fmt.Fprintf(&b, "%8d %-12s %-12s %-20s %9s  %s\n", x.PID, x.User, x.Database, x.State, millis(x.QuerySecs*1000), oneLine(x.Query, 90))
		if len(x.BlockedBy) > 0 {
			fmt.Fprintln(&b, red(fmt.Sprintf("%8s waits for %v: %s", "", x.BlockedBy, x.WaitsFor)))
		}
	}
	return s, b.String(), nil
}

func millis(ms float64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%.1f ms", ms)
	case ms < 60000:
		return fmt.Sprintf("%.1f s", ms/1000)
	}
	return time.Duration(ms * float64(time.Millisecond)).Round(time.Second).String()
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
