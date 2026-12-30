package pg

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Step is one part of a connection test.
type Step struct {
	Name   string `json:"name"`
	State  string `json:"state"` // ok | warn | bad
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
	Millis int64  `json:"ms"`
}

// Diagnosis is a connection test. It ends at the first step that fails.
type Diagnosis struct {
	OK      bool   `json:"ok"`
	Version string `json:"version,omitempty"`
	Steps   []Step `json:"steps"`
	// SSHHostKey is set when the SSH server has to be confirmed first.
	SSHHostKey string `json:"ssh_host_key,omitempty"`
}

// Failure returns the step that failed as an error.
func (d *Diagnosis) Failure() error {
	if d.OK {
		return nil
	}
	s := d.Steps[len(d.Steps)-1]
	msg := s.Name + ": " + s.Detail
	if s.Hint != "" {
		msg += ". " + s.Hint
	}
	return errors.New(msg)
}

// Diagnose connects step by step and reports how far it gets. It reads only
// catalogs and changes nothing.
func Diagnose(ctx context.Context, conn string) *Diagnosis {
	d := &Diagnosis{Steps: []Step{}}
	d.OK = d.run(ctx, conn)
	return d
}

// step runs fn and records it. The error of a failed fn becomes the detail,
// explained by why.
func (d *Diagnosis) step(name string, why func(error) string, fn func(*Step) error) bool {
	s := Step{Name: name, State: "ok"}
	start := time.Now()
	err := fn(&s)
	s.Millis = time.Since(start).Milliseconds()
	if err != nil {
		s.State, s.Detail = "bad", brief(err)
		if s.Hint = why(err); s.Hint != "" {
			s.Hint = strings.ToUpper(s.Hint[:1]) + s.Hint[1:]
		}
	}
	d.Steps = append(d.Steps, s)
	return err == nil
}

// brief shortens a driver error to what the server or the network said.
func brief(err error) string {
	var pe *pgconn.PgError
	var op *net.OpError
	switch {
	case errors.As(err, &pe):
		return pe.Severity + ": " + pe.Message
	case timedOut(err):
		return "no answer in time"
	case errors.As(err, &op):
		return op.Err.Error()
	}
	return err.Error()
}

func (d *Diagnosis) run(ctx context.Context, conn string) bool {
	var ci Conninfo
	var cfg *pgconn.Config
	none := func(error) string { return "" }
	if !d.step("Settings", none, func(s *Step) error {
		c, i, err := ParseConfig(conn)
		if err != nil {
			return err
		}
		ci, cfg = i, &c.Config
		s.Detail = ci.Display()
		return nil
	}) {
		return false
	}
	limit := cfg.ConnectTimeout
	why := func(err error) string { return ci.reason(err) }

	srv, tunnel, _ := ci.ssh() // checked by ParseConfig
	dial := cfg.DialFunc
	if tunnel {
		// A new login every time, not the shared connection: the test is about
		// the settings as they are now.
		var release func()
		if !d.step("SSH server", none, func(s *Step) error {
			sctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			c, err := srv.connect(sctx)
			var se *SSHError
			if errors.As(err, &se) {
				d.SSHHostKey = se.HostKey
			}
			if err != nil {
				return err
			}
			release = func() { c.Close() }
			dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialBehind(ctx, c, srv.addr, network, addr)
			}
			s.Detail = "signed in to " + srv.addr + " as " + srv.user
			return nil
		}) {
			return false
		}
		defer release()
	}

	// A connection can name several hosts; the first that answers is used.
	all := append([]*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port, TLSConfig: cfg.TLSConfig}}, cfg.Fallbacks...)
	socket := strings.HasPrefix(cfg.Host, "/")
	if !tunnel && !socket && net.ParseIP(cfg.Host) == nil {
		if !d.step("Address", why, func(s *Step) error {
			sctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			var first error
			var found []string
			for _, h := range hostsOf(all) {
				ips, err := net.DefaultResolver.LookupHost(sctx, h)
				if err != nil && first == nil {
					first = err
				}
				if err == nil {
					found = append(found, h+" is "+strings.Join(ips, ", "))
				}
			}
			if len(found) == 0 {
				return first
			}
			s.Detail = strings.Join(found, "; ")
			if first != nil {
				s.State, s.Hint = "warn", brief(first)
			}
			return nil
		}) {
			return false
		}
	}

	var nc net.Conn
	var at *pgconn.FallbackConfig
	if !d.step("Port", why, func(s *Step) error {
		var first error
		tried := map[string]bool{}
		for _, f := range all {
			network, addr := pgconn.NetworkAddress(f.Host, f.Port)
			if tried[addr] {
				continue
			}
			tried[addr] = true
			sctx, cancel := context.WithTimeout(ctx, limit)
			c, err := dial(sctx, network, addr)
			cancel()
			if err == nil {
				nc, at, s.Detail = c, f, addr+" answers"
				if first != nil {
					s.State, s.Hint = "warn", "Another host of this connection failed: "+brief(first)
				}
				return nil
			}
			if first == nil {
				first = err
			}
		}
		return first
	}) {
		return false
	}
	defer nc.Close()

	if !socket && !d.step("SSL", why, func(s *Step) error {
		// The driver tries these in order: with "prefer" both are there.
		var conf *tls.Config
		plain := false
		for _, f := range all {
			if f.Host == at.Host && f.Port == at.Port {
				if f.TLSConfig == nil {
					plain = true
				} else if conf == nil {
					conf = f.TLSConfig
				}
			}
		}
		if conf == nil {
			s.State, s.Detail = "warn", "switched off, passwords and data are not encrypted"
			if tunnel {
				s.State, s.Detail = "ok", "off, the SSH tunnel encrypts the way to the SSH server"
			} else if ip := net.ParseIP(at.Host); at.Host == "localhost" || ip != nil && ip.IsLoopback() {
				s.State, s.Detail = "ok", "off, not needed on the same computer"
			}
			return nil
		}
		// Tunnel channels have no deadline, closing the connection ends the wait.
		sctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		defer context.AfterFunc(sctx, func() { nc.Close() })()
		late := func(err error) error {
			if sctx.Err() != nil {
				return sctx.Err()
			}
			return err
		}
		if cfg.SSLNegotiation != "direct" {
			answer := make([]byte, 1)
			if _, err := nc.Write([]byte{0, 0, 0, 8, 4, 210, 22, 47}); err != nil { // SSLRequest
				return late(err)
			}
			if _, err := io.ReadFull(nc, answer); err != nil {
				if err = late(err); cut(err) {
					return errors.New("the connection was closed without an answer, this may not be PostgreSQL, or its firewall accepts only some addresses")
				}
				return err
			}
			switch {
			case answer[0] == 'N' && plain:
				s.State, s.Detail = "warn", "the server does not offer it, passwords and data are not encrypted"
				if tunnel {
					s.State, s.Detail = "ok", "the server does not offer it, the SSH tunnel encrypts the way to the SSH server"
				}
				return nil
			case answer[0] == 'N':
				return errors.New("server refused TLS connection")
			case answer[0] != 'S':
				return errors.New("the answer is not from PostgreSQL, check the port")
			}
		}
		t := tls.Client(nc, conf.Clone())
		if err := t.HandshakeContext(sctx); err != nil {
			return late(err)
		}
		s.Detail = tls.VersionName(t.ConnectionState().Version)
		if conf.InsecureSkipVerify && conf.VerifyPeerCertificate == nil && conf.VerifyConnection == nil {
			s.Detail += ", the certificate is not checked"
		} else {
			s.Detail += ", the certificate is valid"
		}
		return nil
	}) {
		return false
	}
	nc.Close()

	// The real thing, with the same settings as every other use.
	var info struct {
		version            string
		super, standby, ro bool
		tables, hidden, rw int
	}
	var trip time.Duration
	var pool *pgxpool.Pool
	if !d.step("Sign in", why, func(s *Step) (err error) {
		if pool, err = Connect(ctx, conn); err != nil {
			return err
		}
		if err := pool.QueryRow(ctx, "SELECT split_part(current_setting('server_version'), ' ', 1)").Scan(&info.version); err != nil {
			return err
		}
		start := time.Now()
		if _, err := pool.Exec(ctx, "SELECT 1"); err != nil {
			return err
		}
		trip = time.Since(start)
		s.Detail = fmt.Sprintf("PostgreSQL %s as %s, %s per round trip", info.version, cfg.User, max(trip, 100*time.Microsecond).Round(100*time.Microsecond))
		return nil
	}) {
		if pool != nil {
			pool.Close()
		}
		return false
	}
	defer pool.Close()
	d.Version = info.version

	return d.step("Permissions", why, func(s *Step) error {
		qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		err := pool.QueryRow(qctx, `
			SELECT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user), pg_is_in_recovery(),
				current_setting('default_transaction_read_only') = 'on', count(*),
				count(*) FILTER (WHERE NOT (u AND has_table_privilege(oid, 'SELECT'))),
				count(*) FILTER (WHERE u AND has_table_privilege(oid, 'INSERT') AND has_table_privilege(oid, 'UPDATE'))
			FROM (SELECT c.oid, has_schema_privilege(n.oid, 'USAGE') AS u
				FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE c.relkind IN ('r', 'p') AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema') t`).
			Scan(&info.super, &info.standby, &info.ro, &info.tables, &info.hidden, &info.rw)
		if err != nil {
			return err
		}
		switch {
		case info.standby:
			s.Detail = "the server is a read only replica, usable as a source"
		case info.ro:
			s.Detail = "this user is read only by default, usable as a source"
		case info.tables == 0:
			s.Detail = "the database has no tables yet"
		case info.super:
			s.Detail = "superuser, " + count(info.tables)
		default:
			s.Detail = fmt.Sprintf("%s, %d readable, %d writable", count(info.tables), info.tables-info.hidden, info.rw)
		}
		if info.hidden > 0 {
			s.State = "warn"
			s.Hint = fmt.Sprintf("%s cannot be read, a comparison or backup that includes them fails. An administrator can allow it with GRANT pg_read_all_data TO %s (PostgreSQL 14 and later)", count(info.hidden), Ident(cfg.User))
		}
		return nil
	})
}

func hostsOf(all []*pgconn.FallbackConfig) []string {
	var out []string
	for _, f := range all {
		if !strings.HasPrefix(f.Host, "/") && !slices.Contains(out, f.Host) {
			out = append(out, f.Host)
		}
	}
	return out
}

func count(tables int) string {
	if tables == 1 {
		return "1 table"
	}
	return fmt.Sprintf("%d tables", tables)
}
