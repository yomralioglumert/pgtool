// Package migrate keeps versioned schema changes as SQL files and records in
// each database which of them were applied. The file format is the one dbmate
// uses, so existing folders can be taken over.
package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// File is one migration on disk.
type File struct {
	Version string
	Name    string
	Path    string
	Up      Section
	Down    Section
}

// Section is the SQL for one direction.
type Section struct {
	SQL  string
	Line int  // line in the file where SQL starts, 1-based
	NoTx bool // run outside a transaction, statement by statement
}

func (s Section) empty() bool { return len(Split(s.SQL)) == 0 }

// Checksum identifies the up part. Line endings do not count, since Git may
// change them.
func (f *File) Checksum() string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(strings.ReplaceAll(f.Up.SQL, "\r\n", "\n"))))
	return hex.EncodeToString(sum[:])
}

var (
	fileRe   = regexp.MustCompile(`^(\d+)[_-]?(.*)\.sql$`)
	markerRe = regexp.MustCompile(`(?m)^--[ \t]*migrate:(up|down)\b([^\r\n]*)\r?$`)
)

// less orders versions by number without a size limit.
func less(a, b string) bool {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// Dir makes a folder path absolute; it accepts ~.
func Dir(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("the migrations folder is required")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	return filepath.Abs(p)
}

// ReadDir loads all migrations in order. A missing folder is empty.
func ReadDir(dir string) ([]*File, error) {
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*File
	seen := map[string]string{}
	for _, e := range es {
		m := fileRe.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		if other, ok := seen[m[1]]; ok {
			return nil, fmt.Errorf("%s and %s have the same version", other, e.Name())
		}
		seen[m[1]] = e.Name()
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		f, err := parse(string(b))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		f.Version, f.Name, f.Path = m[1], m[2], filepath.Join(dir, e.Name())
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i].Version, out[j].Version) })
	return out, nil
}

// parse splits a file at its "-- migrate:up" and "-- migrate:down" lines. A
// file without them is only an up migration.
func parse(s string) (*File, error) {
	s = strings.TrimPrefix(s, "\ufeff")
	f := &File{}
	ms := markerRe.FindAllStringSubmatchIndex(s, -1)
	if len(ms) == 0 {
		f.Up = Section{SQL: s, Line: 1}
		return f, nil
	}
	if len(Split(s[:ms[0][0]])) > 0 {
		return nil, errors.New("there is SQL before the first -- migrate: line")
	}
	seen := map[string]bool{}
	for i, m := range ms {
		end := len(s)
		if i+1 < len(ms) {
			end = ms[i+1][0]
		}
		sec := Section{SQL: s[m[1]:end], Line: 1 + strings.Count(s[:m[1]], "\n")}
		switch opt := strings.TrimSpace(s[m[4]:m[5]]); opt {
		case "":
		case "transaction:false":
			sec.NoTx = true
		case "transaction:true":
		default:
			return nil, fmt.Errorf("unknown option %q", opt)
		}
		dir := s[m[2]:m[3]]
		if seen[dir] {
			return nil, fmt.Errorf("more than one migrate:%s part", dir)
		}
		seen[dir] = true
		if dir == "up" {
			f.Up = sec
		} else {
			f.Down = sec
		}
	}
	return f, nil
}

var slugRe = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// Create writes a new migration file and returns its path.
func Create(dir, name, up, down string) (string, error) {
	slug := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(name), "_"), "_")
	if slug == "" {
		return "", errors.New("the migration needs a name")
	}
	if len(slug) > 120 {
		return "", errors.New("the migration name is too long")
	}
	files, err := ReadDir(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Always after the newest file, also for two within one second.
	at := time.Now().UTC()
	version := at.Format("20060102150405")
	for len(files) > 0 && !less(files[len(files)-1].Version, version) {
		if at = at.Add(time.Second); at.Sub(time.Now()) > time.Hour {
			return "", fmt.Errorf("%s has a version in the future", filepath.Base(files[len(files)-1].Path))
		}
		version = at.Format("20060102150405")
	}
	p := filepath.Join(dir, version+"_"+slug+".sql")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString("-- migrate:up\n" + strings.TrimRight(up, "\n") + "\n\n-- migrate:down\n" + strings.TrimRight(down, "\n") + "\n")
	return p, errors.Join(err, f.Close())
}
