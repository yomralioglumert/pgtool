package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// toolset is a directory with pg_dump, pg_restore and psql of one version.
type toolset struct {
	dir   string
	major int
}

func (t toolset) bin(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(t.dir, name)
}

func (t toolset) cmd(ctx context.Context, name string, env []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, t.bin(name), args...)
	c.Env = append(append(os.Environ(), "PGAPPNAME=pgtool"), env...)
	c.WaitDelay = 10 * time.Second
	return c
}

var toolGlobs = []string{
	"/usr/lib/postgresql/*/bin",
	"/usr/pgsql-*/bin",
	"/opt/homebrew/opt/postgresql*/bin",
	"/opt/homebrew/opt/libpq/bin",
	"/usr/local/opt/postgresql*/bin",
	"/usr/local/opt/libpq/bin",
	"/Applications/Postgres.app/Contents/Versions/*/bin",
	"/Library/PostgreSQL/*/bin",
	`C:\Program Files\PostgreSQL\*\bin`,
}

var versionRe = regexp.MustCompile(`\) (\d+)`)

// findTools lists installed client tools, oldest first. PGTOOL_PG_BIN, when
// set, is the only place searched.
func findTools(ctx context.Context) []toolset {
	var dirs []string
	if d := os.Getenv("PGTOOL_PG_BIN"); d != "" {
		dirs = filepath.SplitList(d)
	} else {
		if p, err := exec.LookPath("pg_dump"); err == nil {
			dirs = append(dirs, filepath.Dir(p))
		}
		for _, g := range toolGlobs {
			m, _ := filepath.Glob(g)
			dirs = append(dirs, m...)
		}
	}
	var out []toolset
	seen := map[int]bool{}
	for _, d := range dirs {
		t := toolset{dir: d}
		b, err := exec.CommandContext(ctx, t.bin("pg_dump"), "--version").Output()
		if err != nil {
			continue
		}
		m := versionRe.FindSubmatch(b)
		if m == nil {
			continue
		}
		t.major, _ = strconv.Atoi(string(m[1]))
		if !seen[t.major] {
			seen[t.major] = true
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].major < out[j].major })
	return out
}

// toolsFor returns the tools that can talk to a server, closest version first:
// pg_dump refuses servers newer than itself.
func toolsFor(ctx context.Context, server int) ([]toolset, error) {
	all := findTools(ctx)
	for i, t := range all {
		if t.major >= server {
			return all[i:], nil
		}
	}
	hint := fmt.Sprintf("install the PostgreSQL %d client tools (macOS: brew install postgresql@%d, Debian/Ubuntu: apt install postgresql-client-%d) or set PGTOOL_PG_BIN", server, server, server)
	if len(all) == 0 {
		return nil, fmt.Errorf("pg_dump not found: %s", hint)
	}
	return nil, fmt.Errorf("the server is PostgreSQL %d but the newest pg_dump found is %d: %s", server, all[len(all)-1].major, hint)
}

// tail keeps the last part of a tool's stderr for error messages.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	const max = 8 << 10
	t.b = append(t.b, p...)
	if len(t.b) > max {
		t.b = append([]byte(nil), t.b[len(t.b)-max:]...)
	}
	return len(p), nil
}

func (t *tail) wrap(name string, err error) error {
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(bytes.ToValidUTF8(t.b, nil)))
	if msg == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %w\n%s", name, err, msg)
}
