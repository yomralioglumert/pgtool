// Package pg holds connection helpers shared by every feature.
package pg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Connect opens a small pool with session settings that make the text form of
// values identical on every server, which the data diff relies on.
func Connect(ctx context.Context, conn string) (*pgxpool.Pool, error) {
	all, err := parse(conn)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
	}
	cfg, err := pgxpool.ParseConfig(all.driverString())
	if err != nil {
		return nil, all.parseError()
	}
	if err := all.configure(&cfg.ConnConfig.Config); err != nil {
		return nil, err
	}
	if cfg.MaxConns < 8 {
		cfg.MaxConns = 8 // 4 parallel table streams + catalog/writer connections
	}
	rp := cfg.ConnConfig.RuntimeParams
	rp["TimeZone"] = "UTC"
	rp["DateStyle"] = "ISO, YMD"
	rp["IntervalStyle"] = "postgres"
	rp["extra_float_digits"] = "3"
	rp["bytea_output"] = "hex"
	rp["check_function_bodies"] = "off"
	// Empty search_path makes pg_get_*def() output fully schema-qualified,
	// so generated DDL works no matter the target's search_path.
	rp["search_path"] = ""
	rp["application_name"] = "pgtool"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if _, err := Retry(ctx, func() (struct{}, error) { return struct{}{}, pool.Ping(ctx) }); err != nil {
		pool.Close()
		return nil, Explain(conn, fmt.Errorf("connect %s: %w", Redact(conn), err))
	}
	return pool, nil
}

// Explain puts the likely reason in front of a failed connect where the
// driver's own message does not show it.
func Explain(conn string, err error) error {
	if err == nil {
		return nil
	}
	ci, perr := ParseConninfo(conn)
	var se *SSHError
	if perr == nil && errors.As(err, &se) {
		// The driver repeats it for every address it tried.
		return fmt.Errorf("connect %s through SSH: %w", ci.Display(), se)
	}
	// Without a host the driver tries a local socket. An error from a server
	// that answered is left alone.
	known := Code(err) != "" || os.Getenv("PGHOST") != "" || os.Getenv("PGSERVICE") != ""
	if perr != nil || known || ci["host"] != "" || ci["service"] != "" {
		if r := ci.reason(err); r != "" && (known || !strings.HasPrefix(ci["host"], "/")) {
			return fmt.Errorf("%s\n%w", r, err)
		}
		return err
	}
	return fmt.Errorf("the connection has no host, so a local socket was tried. Write it as postgres://user:password@localhost:5432/database\n%w", err)
}

// Code returns the SQLSTATE of a server error, or "".
func Code(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// Ident quotes a possibly schema-qualified identifier.
func Ident(parts ...string) string { return pgx.Identifier(parts).Sanitize() }

// Redact hides the password in a connection string for logs.
func Redact(conn string) string {
	ci, err := parse(conn)
	if err != nil {
		return "<invalid connection string>"
	}
	cfg, err := pgx.ParseConfig(ci.driverString())
	if err != nil {
		return "<invalid connection string>"
	}
	return fmt.Sprintf("%s@%s:%d/%s", cfg.User, cfg.Host, cfg.Port, cfg.Database)
}

// QuoteLiteral quotes a string as an SQL literal.
func QuoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
