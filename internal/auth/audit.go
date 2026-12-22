package auth

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"
)

// Event is one line of the audit log.
type Event struct {
	Time   time.Time `json:"time"`
	User   string    `json:"user"`
	Addr   string    `json:"addr"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
	Error  string    `json:"error,omitempty"`
}

const (
	auditSize = 20 << 20 // then the file becomes audit.jsonl.1
	auditShow = 500
)

// Audit is an append-only log of what users did.
type Audit struct {
	path string
	mu   sync.Mutex
}

// NewAudit logs to path.
func NewAudit(path string) *Audit { return &Audit{path: path} }

// Add appends an event.
func (a *Audit) Add(e Event) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if fi, err := os.Stat(a.path); err == nil && fi.Size() > auditSize {
		if err := os.Rename(a.path, a.path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

// Recent returns the last events, newest first.
func (a *Audit) Recent() ([]Event, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []Event{}
	for _, p := range []string{a.path + ".1", a.path} {
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var e Event
			if json.Unmarshal(sc.Bytes(), &e) == nil { // skip a half written line
				if out = append(out, e); len(out) > 2*auditShow {
					out = append(out[:0], out[len(out)-auditShow:]...)
				}
			}
		}
		err = errors.Join(sc.Err(), f.Close())
		if err != nil {
			return nil, err
		}
	}
	out = out[max(0, len(out)-auditShow):]
	slices.Reverse(out)
	return out, nil
}
