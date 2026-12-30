package pg

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// connectTimeout applies per server address when a connection does not set
// connect_timeout. The driver itself would wait for minutes.
const connectTimeout = 10 * time.Second

// Keywords that only pgtool knows. They never reach the driver or pg_dump.
var ownKeys = []string{"query_timeout", "ssh_host", "ssh_port", "ssh_user", "ssh_key", "ssh_host_key", "ssh_password", "ssh_private_key"}

// Network keywords of libpq that the driver would send to the server as
// settings, which refuses them. pgtool always uses the keepalive below.
var libpqOnly = []string{"keepalives", "keepalives_idle", "keepalives_interval", "keepalives_count", "tcp_user_timeout", "gssencmode"}

// SecretKeys are the keywords whose values must not be shown or stored openly.
var SecretKeys = []string{"password", "ssh_password", "ssh_private_key"}

// dialer notices a dead connection after about 90 seconds. The probes also
// stop firewalls from dropping a connection whose query is quiet for long.
var dialer = net.Dialer{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 6}}

// without returns a copy that lacks some keywords.
func (c Conninfo) without(keys ...string) Conninfo {
	n := Conninfo{}
	for k, v := range c {
		n[k] = v
	}
	for _, k := range keys {
		delete(n, k)
	}
	return n
}

// seconds reads a keyword that holds a whole number of seconds; 0: not set.
func (c Conninfo) seconds(key string) (time.Duration, error) {
	s := c[key]
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 7*24*3600 {
		return 0, fmt.Errorf("%s must be a whole number of seconds", key)
	}
	return time.Duration(n) * time.Second, nil
}

// QueryTimeout is the limit for statements typed by a person; 0: none.
func (c Conninfo) QueryTimeout() (time.Duration, error) { return c.seconds("query_timeout") }

// Check finds mistakes in the settings that pgtool itself reads.
func (c Conninfo) Check() error {
	for _, k := range []string{"connect_timeout", "query_timeout"} {
		if _, err := c.seconds(k); err != nil {
			return err
		}
	}
	_, _, err := c.ssh()
	return err
}

// driverString is what the driver may see of c.
func (c Conninfo) driverString() string { return c.without(append(libpqOnly, ownKeys...)...).String() }

// configure sets how the driver reaches the server.
func (c Conninfo) configure(cfg *pgconn.Config) error {
	if err := c.Check(); err != nil {
		return err
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = connectTimeout
	}
	s, tunnel, err := c.ssh()
	if err != nil {
		return err
	}
	if !tunnel {
		cfg.DialFunc = dialer.DialContext
		return nil
	}
	cfg.DialFunc = s.dial
	// Only the SSH server may know the name.
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	return nil
}

// ParseConfig prepares a single connection for the driver.
func ParseConfig(conn string) (*pgx.ConnConfig, Conninfo, error) {
	ci, err := ParseConninfo(conn)
	if err != nil {
		return nil, nil, err
	}
	if err := ci.Check(); err != nil {
		return nil, nil, err
	}
	cfg, err := pgx.ParseConfig(ci.driverString())
	if err != nil {
		return nil, nil, ci.parseError()
	}
	return cfg, ci, ci.configure(&cfg.Config)
}

// parseError says what the driver dislikes about c. Its message quotes the
// settings, so it gets them without the password.
func (c Conninfo) parseError() error {
	if _, err := pgx.ParseConfig(c.without("password").driverString()); err != nil {
		return fmt.Errorf("invalid connection settings: %w", err)
	}
	return errors.New("invalid connection settings")
}

// Retry calls connect again when it failed for a reason that often passes by
// itself. Nothing was sent to a database yet, so this never repeats a change.
// A server that did not answer in time is not tried again: the network layer
// has already repeated its attempts.
func Retry[T any](ctx context.Context, connect func() (T, error)) (T, error) {
	return retry(ctx, []time.Duration{500 * time.Millisecond, time.Second}, unavailable, nil, connect)
}

// readDelays leaves time for a managed server to switch to its standby.
var readDelays = []time.Duration{time.Second, 3 * time.Second, 10 * time.Second}

// RetryRead calls read again after the connection was lost. Only for work
// that changes nothing. again is told about every new attempt.
func RetryRead[T any](ctx context.Context, again func(error), read func() (T, error)) (T, error) {
	return retry(ctx, readDelays, Lost, again, read)
}

func retry[T any](ctx context.Context, delays []time.Duration, when func(error) bool, again func(error), fn func() (T, error)) (T, error) {
	for _, d := range delays {
		v, err := fn()
		if err == nil || ctx.Err() != nil || !when(err) {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, err
		case <-time.After(d):
		}
		if again != nil {
			again(err)
		}
	}
	return fn()
}

func refused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.Errno(10061)) // WSAECONNREFUSED
}

func cut(err error) bool {
	for _, e := range []error{syscall.ECONNRESET, syscall.EPIPE, syscall.Errno(10053), syscall.Errno(10054), io.EOF, io.ErrUnexpectedEOF} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func timedOut(err error) bool {
	var ne net.Error
	return pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}

// unavailable reports a failed connect that is worth another attempt.
func unavailable(err error) bool {
	switch Code(err) {
	case "57P03", "53300": // starting up, too many connections
		return true
	case "":
	default:
		return false
	}
	var se *SSHError
	if errors.As(err, &se) {
		return se.retry
	}
	// On this computer a closed port means that nothing runs there.
	var op *net.OpError
	if refused(err) && errors.As(err, &op) {
		if a, ok := op.Addr.(*net.TCPAddr); ok && a.IP.IsLoopback() {
			return false
		}
	}
	var de *net.DNSError
	return refused(err) || cut(err) || errors.As(err, &de) && de.IsTemporary && !de.IsNotFound
}

// Lost reports that the connection broke, not that the server refused
// something.
func Lost(err error) bool {
	switch Code(err) {
	case "57P01", "57P02", "08000", "08003", "08006": // shut down, crashed, connection failures
		return true
	case "":
		var se *SSHError
		if errors.As(err, &se) {
			return se.retry || se.timeout
		}
		return err != nil && (unavailable(err) || refused(err) || timedOut(err) || errors.Is(err, pgconn.ErrConnClosed) || errors.Is(err, net.ErrClosed) ||
			errors.Is(err, syscall.ETIMEDOUT))
	}
	return unavailable(err)
}

// digitalOcean gives the usual mistake with DigitalOcean's ports, or "".
func (c Conninfo) digitalOcean() string {
	if strings.HasSuffix(c["host"], ".ondigitalocean.com") && c["port"] != "25060" {
		return " DigitalOcean databases usually use port 25060, this connection uses " + c.port() + "."
	}
	return ""
}

func (c Conninfo) port() string {
	if c["port"] == "" {
		return "5432"
	}
	return c["port"]
}

// reason explains a failed connect and says what to do, or returns "" when
// the error is clear by itself.
func (c Conninfo) reason(err error) string {
	at := c["host"] + ":" + c.port()
	if c["host"] == "" {
		at = "the server"
	}
	var dns *net.DNSError
	var unknownCA x509.UnknownAuthorityError
	var badHost x509.HostnameError
	var expired x509.CertificateInvalidError
	var notTLS tls.RecordHeaderError
	switch code := Code(err); {
	// PgBouncer and similar poolers refuse settings they do not know. pgtool
	// needs those for the whole session, which a pooler cannot promise.
	case strings.Contains(err.Error(), "unsupported startup parameter"):
		return "this address is a connection pooler (PgBouncer), and pgtool needs a direct connection. Use the port and database name of the server itself, not those of the pool (on DigitalOcean usually port 25060)"
	case code == "28P01":
		return "the user name or password is wrong"
	case code == "28000" && strings.Contains(err.Error(), "pg_hba.conf"):
		return "the server does not accept this user from this address (pg_hba.conf). Allow the IP address of the computer that runs pgtool; if the message below says \"no encryption\", also set SSL to required"
	case code == "3D000":
		return "this database does not exist on the server, check the database name"
	case code == "53300":
		return "the server has no free connections. Close some sessions or raise max_connections"
	case code == "57P03":
		return "the server is starting up or shutting down, try again in a moment"
	case code != "":
		return ""
	case errors.As(err, &unknownCA):
		return "the server's certificate is signed by an authority this computer does not know. Download the CA certificate from your provider and set it as sslrootcert"
	case errors.As(err, &badHost):
		return "the server's certificate is for another host name. Connect with the name in the certificate, or set SSL to verify-ca"
	case errors.As(err, &expired):
		return "the server's certificate is not valid (often expired)"
	case errors.As(err, &notTLS):
		return "the server at " + at + " did not answer with SSL, it may not be PostgreSQL"
	case strings.Contains(err.Error(), "server refused TLS connection"):
		return "the server does not offer SSL. Switch it on there, or set SSL to off if the network is trusted"
	case errors.As(err, &dns) && dns.IsNotFound:
		return "the address " + dns.Name + " does not exist, check it for typing mistakes"
	case refused(err):
		return "nothing accepts connections at " + at + ". The server is not running, or it uses another port." + c.digitalOcean()
	case timedOut(err):
		return at + " did not answer in time. The port is wrong, or a firewall drops the connection." + c.digitalOcean() +
			" If the port is right, add the IP address of the computer that runs pgtool to the server's allowed addresses, or connect through an SSH server that has access"
	}
	return ""
}
