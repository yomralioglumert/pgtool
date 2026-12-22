package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// Result is the last outcome of a saved check. It is kept in health.json next
// to the config, so that a message is only sent when something changed.
type Result struct {
	Time   time.Time `json:"time"`
	Error  string    `json:"error,omitempty"`
	Report *Report   `json:"report,omitempty"` // the last one that worked
	Conn   string    `json:"conn"`
	// Unsent is why the last message could not be delivered.
	Unsent string `json:"unsent,omitempty"`
	// Told is what the channels know: the problems, and the error.
	Told      []Finding `json:"told"`
	ToldError bool      `json:"told_error,omitempty"`
}

var (
	mu    sync.Mutex // guards health.json within this process
	runMu sync.Mutex // one run at a time, or both would send the same message
)

func resultsPath() (string, error) {
	p, err := config.Path()
	return filepath.Join(filepath.Dir(p), "health.json"), err
}

// Results reads the last outcome of every check.
func Results() (map[string]*Result, error) {
	m := map[string]*Result{}
	p, err := resultsPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return m, nil
}

func save(name string, r *Result) error {
	mu.Lock()
	defer mu.Unlock()
	m, err := Results()
	if err != nil {
		return err
	}
	if m[name] = r; r == nil {
		delete(m, name)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	p, err := resultsPath()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".health-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// Forget drops the result of a deleted check.
func Forget(name string) error { return save(name, nil) }

// Run does a saved check now and sends a message when the problems changed
// since the last message. The error covers the check and the delivery. With
// retry the caller tries again soon, so a failed check is not told yet.
func Run(ctx context.Context, name string, retry bool) (*Result, error) {
	runMu.Lock()
	defer runMu.Unlock()
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	ck, ok := c.Checks[name]
	if !ok {
		return nil, fmt.Errorf("unknown health check %q", name)
	}
	all, err := Results()
	if err != nil {
		return nil, err
	}
	old := all[name]
	if old == nil || old.Conn != ck.Conn {
		old = &Result{Told: []Finding{}} // another database, start over
	}
	res := &Result{Time: time.Now(), Conn: ck.Conn, Report: old.Report, Told: old.Told, ToldError: old.ToldError}
	rep, err := connectAndCheck(ctx, c, ck.Conn)
	if ctx.Err() != nil {
		return nil, ctx.Err() // stopping is not a problem of the database
	}
	if err != nil {
		res.Error = err.Error()
	} else {
		res.Report = rep
	}
	if res.Error != "" && retry {
		// Nothing to tell yet.
	} else if subject, body := message(name, res); subject != "" {
		var errs []error
		for _, n := range ck.Notify {
			if err := Send(ctx, c.Channels[n], subject, body); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", n, err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			res.Unsent = err.Error()
		}
		// One working channel is enough: repeating would tell it again.
		if len(errs) == 0 || len(errs) < len(ck.Notify) {
			if res.ToldError = res.Error != ""; !res.ToldError {
				res.Told = rep.Findings
			}
		}
	} else if res.Error == "" {
		res.Told = rep.Findings
	}
	if err := save(name, res); err != nil {
		return res, err
	}
	return res, errors.Join(nonEmpty(res.Error), nonEmpty(res.Unsent))
}

func nonEmpty(s string) error {
	if s == "" {
		return nil
	}
	return errors.New(s)
}

func connectAndCheck(ctx context.Context, c *config.Config, conn string) (*Report, error) {
	ci, err := c.Conn(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	db, err := pg.Connect(ctx, ci.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return Check(ctx, db, DefaultLimits)
}

// message compares the result with what was told before. The subject is empty
// when there is nothing new.
func message(name string, r *Result) (subject, body string) {
	if r.Error != "" {
		if r.ToldError {
			return "", ""
		}
		return "pgtool: health check of " + name + " failed", r.Error
	}
	was, is := map[string]bool{}, map[string]bool{}
	for _, f := range r.Told {
		was[f.key()] = true
	}
	var fresh, solved []Finding
	for _, f := range r.Report.Findings {
		is[f.key()] = true
		if !was[f.key()] {
			fresh = append(fresh, f)
		}
	}
	for _, f := range r.Told {
		if !is[f.key()] {
			solved = append(solved, f)
		}
	}
	switch {
	case len(fresh) == 1:
		subject = "pgtool: 1 new problem in " + name
	case len(fresh) > 1:
		subject = fmt.Sprintf("pgtool: %d new problems in %s", len(fresh), name)
	case len(solved) > 0:
		subject = fmt.Sprintf("pgtool: %d solved in %s", len(solved), name)
	case r.ToldError:
		return "pgtool: health check of " + name + " works again", "No new problems."
	default:
		return "", ""
	}
	var b strings.Builder
	list := func(fs []Finding, detail bool) {
		for i, f := range fs {
			if i == 20 {
				fmt.Fprintf(&b, "… and %d more\n", len(fs)-i)
				break
			}
			mark := "•"
			if f.Critical {
				mark = "‼ CRITICAL:"
			}
			fmt.Fprintf(&b, "%s %s: %s", mark, f.Kind, f.Object)
			if detail {
				fmt.Fprintf(&b, "\n   %s", f.Detail)
			}
			b.WriteByte('\n')
		}
	}
	list(fresh, true)
	if len(solved) > 0 {
		b.WriteString("\nSolved:\n")
		list(solved, false)
	}
	if n := len(r.Report.Findings) - len(fresh); n > 0 {
		fmt.Fprintf(&b, "\n%d older still open.\n", n)
	}
	return subject, strings.TrimSpace(b.String())
}

// Scheduler runs the saved checks inside pgtool serve.
type Scheduler struct {
	log   func(string)
	state map[string]*schedule
	run   func(context.Context, string, bool) (*Result, error)
}

const maxFails = 3 // then wait for the next scheduled time

type schedule struct {
	spec    string
	base    time.Time // the next run is the first schedule time after this
	retryAt time.Time
	fails   int
}

func NewScheduler(log func(string)) *Scheduler {
	return &Scheduler{log: log, state: map[string]*schedule{}, run: Run}
}

// Loop runs due checks one after the other until ctx ends. The config is read
// again on every round, so changes apply without a restart.
func (s *Scheduler) Loop(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	last := ""
	for {
		msg := ""
		if err := s.round(ctx, time.Now()); err != nil {
			msg = err.Error()
		}
		if msg != "" && msg != last && ctx.Err() == nil {
			s.log("health: " + msg)
		}
		last = msg
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Scheduler) round(ctx context.Context, now time.Time) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	var results map[string]*Result
	for name := range s.state {
		if _, ok := c.Checks[name]; !ok {
			delete(s.state, name)
		}
	}
	for name, ck := range c.Checks {
		if ck.Schedule == "" {
			delete(s.state, name)
			continue
		}
		sch, err := cron.ParseStandard(ck.Schedule)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		st := s.state[name]
		if st == nil || st.spec != ck.Schedule {
			if results == nil {
				if results, err = Results(); err != nil {
					return err
				}
			}
			known := st != nil
			st = &schedule{spec: ck.Schedule, base: now}
			// After a restart, catch up with a run that was missed, once.
			if r := results[name]; r != nil && !known && r.Time.Before(now) {
				st.base = r.Time
			}
			s.state[name] = st
		}
		next := sch.Next(st.base.Local())
		if next.IsZero() || next.After(now) || now.Before(st.retryAt) {
			continue
		}
		res, err := s.run(ctx, name, st.fails < maxFails-1)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			s.log("health check " + name + ": " + err.Error())
			if st.fails++; st.fails < maxFails {
				st.retryAt = now.Add(5 * time.Minute)
				continue
			}
		} else {
			s.log(fmt.Sprintf("health check %s: %d problems", name, len(res.Report.Findings)))
		}
		*st = schedule{spec: st.spec, base: now}
	}
	return nil
}
