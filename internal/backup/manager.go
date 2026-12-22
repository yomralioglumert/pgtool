package backup

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/yomralioglumert/pgtool/internal/config"
)

// Op is the current or last operation of a job.
type Op struct {
	Kind     string     `json:"kind"` // backup | restore
	Phase    string     `json:"phase"`
	Bytes    int64      `json:"bytes"`
	Total    int64      `json:"total,omitempty"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	Message  string     `json:"message,omitempty"`
	Error    string     `json:"error,omitempty"`

	cancel context.CancelFunc
}

// Manager runs backups and restores in the background, one per job, and
// starts scheduled backups.
type Manager struct {
	ctx context.Context
	log func(string)
	wg  sync.WaitGroup

	mu    sync.Mutex
	ops   map[string]*Op
	sched map[string]*schedState
}

type schedState struct {
	base    time.Time // the next run is the first schedule time after this
	retryAt time.Time
	fails   int
}

const (
	retryDelay = 5 * time.Minute
	maxFails   = 3
)

// NewManager returns a manager whose work stops when ctx is cancelled.
func NewManager(ctx context.Context, log func(string)) *Manager {
	return &Manager{ctx: ctx, log: log, ops: map[string]*Op{}, sched: map[string]*schedState{}}
}

// Wait blocks until running operations have stopped and cleaned up.
func (m *Manager) Wait() { m.wg.Wait() }

// Op returns a copy of the job's current or last operation, or nil.
func (m *Manager) Op(job string) *Op {
	m.mu.Lock()
	defer m.mu.Unlock()
	op := m.ops[job]
	if op == nil {
		return nil
	}
	c := *op
	return &c
}

// Cancel stops the job's running operation.
func (m *Manager) Cancel(job string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if op := m.ops[job]; op != nil && op.Finished == nil {
		op.cancel()
	}
}

var ErrBusy = errors.New("this job already has a running operation")

func (m *Manager) start(j *Job, kind string, total int64, fn func(ctx context.Context, op *Op) (string, error), done func(error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	if op := m.ops[j.Name]; op != nil && op.Finished == nil {
		return ErrBusy
	}
	ctx, cancel := context.WithCancel(m.ctx)
	op := &Op{Kind: kind, Phase: "running", Total: total, Started: time.Now(), cancel: cancel}
	m.ops[j.Name] = op
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		msg, err := fn(ctx, op)
		cancelled := ctx.Err() != nil
		cancel()
		now := time.Now()
		m.mu.Lock()
		op.Finished, op.Message = &now, msg
		switch {
		case err == nil:
			m.log(fmt.Sprintf("%s %s: %s", kind, j.Name, msg))
		case cancelled:
			op.Error = "cancelled"
		default:
			op.Error = j.CleanError(err)
		}
		if op.Error != "" {
			m.log(fmt.Sprintf("%s %s failed: %s", kind, j.Name, op.Error))
		}
		m.mu.Unlock()
		if cancelled {
			err = nil // the user stopped it, so the scheduler must not retry
		}
		if done != nil {
			done(err)
		}
	}()
	return nil
}

func (m *Manager) set(fn func()) {
	m.mu.Lock()
	fn()
	m.mu.Unlock()
}

// StartBackup begins a backup and returns at once.
func (m *Manager) StartBackup(j *Job) error {
	return m.start(j, "backup", 0, func(ctx context.Context, op *Op) (string, error) {
		res, err := j.Run(ctx, func(n int64) { m.set(func() { op.Bytes = n }) })
		if err != nil {
			return "", err
		}
		return res.Summary(), nil
	}, func(err error) { m.finished(j.Name, err, time.Now()) })
}

// StartRestore begins a restore and returns at once.
func (m *Manager) StartRestore(j *Job, f File, o RestoreOptions) error {
	target, err := j.Target(o)
	if err != nil {
		return err
	}
	return m.start(j, "restore", f.Size, func(ctx context.Context, op *Op) (string, error) {
		err := j.Restore(ctx, f, o, func(p string) { m.set(func() { op.Phase = p }) },
			func(n int64) { m.set(func() { op.Bytes = n }) })
		if err != nil {
			return "", err
		}
		return f.Name + " restored into " + target, nil
	}, nil)
}

// Summary is a one line description for logs and the UI.
func (r *Result) Summary() string {
	s := fmt.Sprintf("%s (%s)", r.File.Name, Size(r.File.Size))
	if n := len(r.Pruned); n > 0 {
		s += fmt.Sprintf(", %d old removed", n)
	}
	if r.Warning != "" {
		s += ", warning: " + r.Warning
	}
	return s
}

// Size formats a byte count.
func Size(n int64) string {
	f, unit := float64(n), 0
	for f >= 1024 && unit < 4 {
		f, unit = f/1024, unit+1
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, []string{"B", "KB", "MB", "GB", "TB"}[unit])
}

func (m *Manager) finished(job string, err error, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.sched[job]
	if st == nil {
		return
	}
	if err != nil {
		if st.fails++; st.fails < maxFails {
			st.retryAt = now.Add(retryDelay)
			return
		}
		// Give up until the next scheduled time.
	}
	*st = schedState{base: now}
}

// due reports whether a scheduled run should start now. Runs missed while the
// computer was off or asleep are due as soon as it is back, once.
func (s *schedState) due(sch cron.Schedule, now time.Time) bool {
	next := sch.Next(s.base.Local()) // zero for dates that never come
	return !next.IsZero() && !now.Before(s.retryAt) && !next.After(now)
}

// Schedule starts due backups until the manager's context ends. The config is
// read again on every round, so changes apply without a restart.
func (m *Manager) Schedule() {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	lastErr := ""
	for {
		err := m.round(time.Now())
		if err != nil && err.Error() != lastErr {
			m.log("scheduler: " + err.Error())
		}
		if lastErr = ""; err != nil {
			lastErr = err.Error()
		}
		select {
		case <-m.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Manager) round(now time.Time) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	var errs []error
	for name, b := range c.Backups {
		if b.Schedule == "" {
			continue
		}
		sch, err := cron.ParseStandard(b.Schedule)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		j, err := OpenJob(c, name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := m.maybeRun(j, sch, now); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) maybeRun(j *Job, sch cron.Schedule, now time.Time) error {
	m.mu.Lock()
	st := m.sched[j.Name]
	m.mu.Unlock()
	if st == nil {
		// First sight of the job: continue from its newest stored backup.
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()
		fs, err := j.List(ctx)
		if err != nil {
			return err
		}
		st = &schedState{base: now}
		if len(fs) > 0 && fs[0].Time.Before(now) {
			st.base = fs[0].Time
		}
		m.set(func() { m.sched[j.Name] = st })
	}
	m.mu.Lock()
	due := st.due(sch, now)
	m.mu.Unlock()
	if !due {
		return nil
	}
	if err := m.StartBackup(j); err != nil && !errors.Is(err, ErrBusy) {
		return err
	}
	return nil
}

// Forget drops the scheduler state of a deleted job.
func (m *Manager) Forget(job string) { m.set(func() { delete(m.sched, job) }) }

// CheckStorage tries to reach a storage with its credentials.
func CheckStorage(ctx context.Context, s config.Storage) error {
	st, err := openStorage(s)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = st.List(ctx, "pgtool-check/")
	return err
}

// CheckConn validates the form of a connection string without connecting.
func CheckConn(s string) error {
	s, err := config.Expand(s)
	if err != nil {
		return err
	}
	_, err = parseConninfo(s)
	return err
}

// RedactConn shows a connection string without its password.
func RedactConn(s string) string {
	if config.IsRef(s) {
		return s
	}
	v, err := config.Expand(s)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	ci, err := parseConninfo(v)
	if err != nil {
		return "<invalid connection string>"
	}
	delete(ci, "password")
	host := ci["host"]
	if p := ci["port"]; p != "" {
		host += ":" + p
	}
	return ci["user"] + "@" + host + "/" + ci["dbname"]
}
