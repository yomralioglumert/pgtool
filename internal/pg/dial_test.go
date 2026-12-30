package pg

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/ssh"
)

func TestParseConfig(t *testing.T) {
	cfg, ci, err := ParseConfig("postgres://u:p@h/db?query_timeout=5&keepalives_idle=9&ssh_host=s&ssh_user=me&ssh_password=secret&statement_timeout=7")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RuntimeParams) != 1 || cfg.RuntimeParams["statement_timeout"] != "7" {
		t.Error("sent to the server:", cfg.RuntimeParams)
	}
	if d, _ := ci.QueryTimeout(); d != 5*time.Second || cfg.ConnectTimeout != connectTimeout {
		t.Error(d, cfg.ConnectTimeout)
	}
	if cfg, _, _ = ParseConfig("host=h connect_timeout=3"); cfg.ConnectTimeout != 3*time.Second {
		t.Error(cfg.ConnectTimeout)
	}
	for conn, want := range map[string]string{
		"host=h query_timeout=5s":                       "whole number",
		"host=h connect_timeout=-1":                     "whole number",
		"host=h ssh_user=x":                             "needs ssh_host",
		"host=h ssh_host=s":                             "ssh_user",
		"dbname=x ssh_host=s ssh_user=u":                "host name of the database",
		"host=h ssh_host=s ssh_user=u ssh_port=x":       "port number",
		"host=h ssh_host=s ssh_user=u ssh_host_key=abc": "SHA256:",
		`host=h password='se\'cr et' sslmode=nonsense`:  "sslmode",
		"host=h password=secret ssh_host=s ssh_user=u ssh_password=topsecret port=x": "port",
	} {
		_, _, err := ParseConfig(conn)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", conn, err, want)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "cr et") {
			t.Errorf("the error shows a password: %v", err)
		}
	}
	if s := Redact("postgres://u:pw@h/db?ssh_host=s&ssh_password=topsecret"); s != "u@h:5432/db" {
		t.Error(s)
	}
}

func TestRetry(t *testing.T) {
	delays := []time.Duration{1, 1}
	for _, c := range []struct {
		err   error
		when  func(error) bool
		calls int
	}{
		{syscall.ECONNREFUSED, unavailable, 3},
		{&net.OpError{Addr: &net.TCPAddr{IP: net.IPv6loopback}, Err: syscall.ECONNREFUSED}, unavailable, 1},
		{&pgconn.PgError{Code: "57P03"}, unavailable, 3},
		{&pgconn.PgError{Code: "28P01"}, unavailable, 1}, // a wrong password can lock the account
		{context.DeadlineExceeded, unavailable, 1},
		{&SSHError{HostKey: "x"}, Lost, 1},
		{io.ErrUnexpectedEOF, Lost, 3},
		{&pgconn.PgError{Code: "57P01"}, Lost, 3},
		{&pgconn.PgError{Code: "57014"}, Lost, 1}, // cancelled on purpose
		{&pgconn.PgError{Code: "08P01"}, Lost, 1}, // a pooler
	} {
		n := 0
		_, err := retry(context.Background(), delays, c.when, nil, func() (int, error) { n++; return 0, c.err })
		if n != c.calls || err != c.err {
			t.Errorf("%v: %d calls, want %d (%v)", c.err, n, c.calls, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	retry(ctx, delays, Lost, nil, func() (int, error) { n++; cancel(); return 0, io.EOF })
	if n != 1 {
		t.Error("tried again after the user stopped it")
	}
}

func TestReason(t *testing.T) {
	timeout := &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
	do := "postgres://u@x.db.ondigitalocean.com:2506/db"
	for _, c := range []struct {
		conn string
		err  error
		want string
	}{
		{do, timeout, "usually use port 25060, this connection uses 2506."},
		{strings.Replace(do, "2506", "25060", 1), timeout, "allowed addresses"},
		{"host=h", timeout, "h:5432 did not answer"},
		{"host=h", syscall.ECONNREFUSED, "nothing accepts connections"},
		{"host=h", &net.DNSError{Name: "h", IsNotFound: true}, "does not exist"},
		{"host=h", &pgconn.PgError{Code: "28P01"}, "password is wrong"},
		{"host=h", &pgconn.PgError{Code: "28000", Message: "no pg_hba.conf entry"}, "Allow the IP address"},
	} {
		if err := Explain(c.conn, c.err); !strings.Contains(err.Error(), c.want) || !errors.Is(err, c.err) {
			t.Errorf("%s: %v, want %q", c.conn, err, c.want)
		}
	}
	if s := Explain(strings.Replace(do, "2506", "25060", 1), timeout).Error(); strings.Contains(s, "usually") {
		t.Error("the right port is called wrong:", s)
	}
}

func last(d *Diagnosis) Step { return d.Steps[len(d.Steps)-1] }

func TestDiagnoseFailures(t *testing.T) {
	cleanHome(t)
	ctx := context.Background()
	web, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer web.Close()
	go func() {
		for {
			c, err := web.Accept()
			if err != nil {
				return
			}
			c.Read(make([]byte, 100))
			c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			c.Close()
		}
	}()
	_, webPort, _ := net.SplitHostPort(web.Addr().String())
	quiet := silent(t)
	d := startSSH(t, nil, true)
	for name, c := range map[string]struct{ conn, step, text string }{
		"settings": {"host=h connect_timeout=x", "Settings", "whole number"},
		"refused":  {"host=127.0.0.1 port=1", "Port", "Nothing accepts"},
		"silent":   {"host=127.0.0.1 port=" + quiet + " connect_timeout=1", "SSL", "did not answer in time"},
		"web":      {"host=127.0.0.1 port=" + webPort, "SSL", "not from PostgreSQL"},
		"ssh":      {d.through("db.internal", "1", nil).String(), "SSH server", "none found"},
		"new ssh":  {d.through("db.internal", "1", Conninfo{"ssh_password": "sshpw"}).String(), "SSH server", "is not known yet"},
		"behind": {d.through("db.internal", "1", Conninfo{"ssh_password": "sshpw", "ssh_host_key": ssh.FingerprintSHA256(d.key.PublicKey())}).String(),
			"Port", "cannot reach the database"},
		"silent behind": {d.through("db.internal", quiet, Conninfo{"ssh_password": "sshpw", "ssh_host_key": ssh.FingerprintSHA256(d.key.PublicKey()), "connect_timeout": "1"}).String(),
			"SSL", "did not answer in time"},
	} {
		got := Diagnose(ctx, c.conn)
		s := last(got)
		if got.OK || s.State != "bad" || s.Name != c.step || !strings.Contains(s.Detail+s.Hint, c.text) {
			t.Errorf("%s: %+v", name, got)
		}
		if (name == "new ssh") != (got.SSHHostKey != "") {
			t.Errorf("%s: host key %q", name, got.SSHHostKey)
		}
	}
}

// With a real server, directly and through a tunnel.
func TestServer(t *testing.T) {
	conn := os.Getenv("PGTOOL_TEST_A")
	if conn == "" {
		t.Skip("PGTOOL_TEST_A is not set")
	}
	ctx := context.Background()
	if d := Diagnose(ctx, conn); !d.OK || d.Version == "" || last(d).Name != "Permissions" {
		t.Fatalf("%+v", d)
	}
	wrong, _ := ParseConninfo(conn)
	if d := Diagnose(ctx, wrong.With("dbname", "no_such_db").String()); d.OK || last(d).Name != "Sign in" || !strings.Contains(last(d).Hint, "does not exist") {
		t.Errorf("%+v", d)
	}
	if h := wrong["host"]; h != "localhost" && h != "127.0.0.1" {
		t.Skip("the tunnel test needs a server on this computer")
	}

	cleanHome(t)
	s := startSSH(t, nil, true)
	ci := s.through("db.internal", wrong.port(), Conninfo{"ssh_password": "sshpw", "ssh_host_key": ssh.FingerprintSHA256(s.key.PublicKey())})
	for _, k := range []string{"user", "password", "dbname", "sslmode"} {
		if wrong[k] != "" {
			ci[k] = wrong[k]
		}
	}
	if d := Diagnose(ctx, ci.String()); !d.OK {
		t.Fatalf("tunnel: %+v", d)
	}
	pool, err := Connect(ctx, ci.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Stopping a query must also stop it on the server, through the tunnel.
	qctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := pool.Exec(qctx, "SELECT pg_sleep(20) /* tunnel */"); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("the query was not stopped: %v after %s", err, time.Since(start))
	}
	running := 1
	for range 50 {
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE query LIKE '%/* tunnel */%' AND state = 'active' AND pid <> pg_backend_pid()").Scan(&running); err != nil {
			t.Fatal(err)
		}
		if running == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if running != 0 {
		t.Error("the query still runs on the server")
	}
	// Much data in one go.
	var n int
	rows, _ := pool.Query(ctx, "SELECT repeat('x', 1000) FROM generate_series(1, 50000)")
	if _, err := pgx.ForEachRow(rows, []any{new(string)}, func() error { n++; return nil }); err != nil || n != 50000 {
		t.Error(n, err)
	}

	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skip("psql not found")
	}
	arg, env, done, err := ci.ForTool(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, secret := range []string{"sshpw", "ssh_"} {
		if strings.Contains(arg, secret) {
			t.Errorf("the process list would show %q: %s", secret, arg)
		}
	}
	cmd := exec.Command(psql, "-XAt", "--dbname="+arg, "-c", "SELECT 42")
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "42" {
		t.Errorf("psql: %s %v", out, err)
	}
}
