package query

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/yomralioglumert/pgtool/internal/config"
)

// Entry is one query in the history.
type Entry struct {
	Time   time.Time `json:"time"`
	Conn   string    `json:"conn"` // @profile, or user@host/db without the password
	SQL    string    `json:"sql"`
	Millis int64     `json:"ms"`
	Error  string    `json:"error,omitempty"`
	User   string    `json:"user,omitempty"` // set when the web UI has accounts
}

const historyMax = 500

var historyMu sync.Mutex

// ALTER ROLE ... PASSWORD 'x' and the like must not end up in a file.
var secretRe = regexp.MustCompile(`(?i)\bpassword\b|\bpgp_sym_|\buser\s+mapping\b`)

// Sensitive reports whether a query may contain a password.
func Sensitive(sql string) bool { return secretRe.MatchString(sql) }

func historyPath() (string, error) {
	p, err := config.Path()
	return filepath.Join(filepath.Dir(p), "history.jsonl"), err
}

// History returns the user's saved queries, newest first. Without accounts the
// user is empty.
func History(user string) ([]Entry, error) {
	historyMu.Lock()
	defer historyMu.Unlock()
	es, err := readHistory()
	es = slices.DeleteFunc(es, func(e Entry) bool { return e.User != user })
	slices.Reverse(es)
	return es, err
}

func readHistory() ([]Entry, error) {
	out := []Entry{}
	p, err := historyPath()
	if err != nil {
		return out, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil { // skip a half written line
			out = append(out, e)
		}
	}
	return out[max(0, len(out)-historyMax):], sc.Err()
}

// Remember appends a query. Running the newest one again only updates it.
func Remember(e Entry) error {
	if Sensitive(e.SQL) || len(e.SQL) > 1<<20 {
		return nil
	}
	historyMu.Lock()
	defer historyMu.Unlock()
	es, err := readHistory()
	if err != nil {
		return err
	}
	if n := len(es); n > 0 && es[n-1].SQL == e.SQL && es[n-1].Conn == e.Conn && es[n-1].User == e.User {
		es = es[:n-1]
	}
	return writeHistory(append(es, e))
}

func writeHistory(es []Entry) error {
	p, err := historyPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".history-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, e := range es {
		enc.Encode(e) // write errors show up in Flush
	}
	if err := errors.Join(w.Flush(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// ClearHistory removes the user's entries.
func ClearHistory(user string) error {
	historyMu.Lock()
	defer historyMu.Unlock()
	es, err := readHistory()
	if err != nil {
		return err
	}
	return writeHistory(slices.DeleteFunc(es, func(e Entry) bool { return e.User == user }))
}
