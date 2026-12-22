package pg

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestExplain(t *testing.T) {
	t.Setenv("PGHOST", "")
	t.Setenv("PGSERVICE", "")
	dial := errors.New("dial error")
	for conn, want := range map[string]bool{
		" ": true, "postgres://": true, "user=x": true, "dbname=shop": true,
		"postgres://u@localhost/db": false, "host=/tmp dbname=shop": false, "service=prod": false,
	} {
		err := Explain(conn, dial)
		if got := strings.Contains(err.Error(), "has no host"); got != want {
			t.Errorf("%q: explained = %v, want %v", conn, got, want)
		}
		if !errors.Is(err, dial) {
			t.Errorf("%q: the original error is lost", conn)
		}
	}
	if err := Explain("user=x", &pgconn.PgError{Code: "28P01"}); strings.Contains(err.Error(), "has no host") {
		t.Error("an answer from a server was explained as a missing host")
	}
	pooler := &pgconn.PgError{Code: "08P01", Message: "unsupported startup parameter: check_function_bodies"}
	if err := Explain("postgres://u@h:25061/pool", pooler); !strings.Contains(err.Error(), "connection pooler") || !errors.Is(err, pooler) {
		t.Errorf("pooler: %v", err)
	}
	t.Setenv("PGHOST", "db")
	if err := Explain("user=x", dial); err != dial {
		t.Error("PGHOST gives the host")
	}
}
