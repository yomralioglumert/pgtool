// Package pg holds connection helpers shared by every feature.
package pg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Connect opens a small pool with session settings that make the text form of
// values identical on every server, which the data diff relies on.
func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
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
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, Explain(url, fmt.Errorf("connect %s: %w", Redact(url), err))
	}
	return pool, nil
}

// Explain puts the likely reason in front of a failed connect where the
// driver's own message does not show it.
func Explain(conn string, err error) error {
	if err == nil {
		return nil
	}
	// PgBouncer and similar poolers refuse settings they do not know. pgtool
	// needs those for the whole session, which a pooler cannot promise.
	if strings.Contains(err.Error(), "unsupported startup parameter") {
		return fmt.Errorf("this address is a connection pooler (PgBouncer), and pgtool needs a direct connection. Use the port and database name of the server itself, not those of the pool (on DigitalOcean usually port 25060)\n%w", err)
	}
	// Without a host the driver tries a local socket. An error from a server
	// that answered is left alone.
	if Code(err) != "" || os.Getenv("PGHOST") != "" || os.Getenv("PGSERVICE") != "" {
		return err
	}
	ci, perr := ParseConninfo(conn)
	if perr != nil || ci["host"] != "" || ci["service"] != "" {
		return err
	}
	return fmt.Errorf("the connection has no host, so a local socket was tried. Write it as postgres://user:password@localhost:5432/database\n%w", err)
}

// Probe connects once and returns the server version, such as "16.4".
func Probe(ctx context.Context, conn string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := Connect(ctx, conn)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	var v string
	err = pool.QueryRow(ctx, "SELECT split_part(current_setting('server_version'), ' ', 1)").Scan(&v)
	return v, err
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
func Redact(url string) string {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return "<invalid connection string>"
	}
	return fmt.Sprintf("%s@%s:%d/%s", cfg.User, cfg.Host, cfg.Port, cfg.Database)
}

// QuoteLiteral quotes a string as an SQL literal.
func QuoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
