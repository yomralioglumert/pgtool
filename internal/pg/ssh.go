package pg

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshServer describes the SSH server a database is reached through.
type sshServer struct {
	addr     string // host:port
	user     string
	keyFile  string // path of a private key
	key      string // or the key itself
	password string // of the user, or the passphrase of the key
	hostKey  string // SHA256:... that the server must show; empty: known_hosts
}

// SSHError is a failure on the way through an SSH server, in plain words.
type SSHError struct {
	msg     string
	retry   bool // may pass by itself
	timeout bool
	changed bool // the server shows another key than expected

	// HostKey is the fingerprint of a server that nobody confirmed yet.
	HostKey string
}

func (e *SSHError) Error() string { return e.msg }

// ssh returns the SSH server of c; ok is false for a direct connection.
func (c Conninfo) ssh() (s sshServer, ok bool, err error) {
	host := c["ssh_host"]
	if host == "" {
		for _, k := range ownKeys {
			if strings.HasPrefix(k, "ssh_") && c[k] != "" {
				return s, false, fmt.Errorf("%s needs ssh_host too", k)
			}
		}
		return s, false, nil
	}
	port := c["ssh_port"]
	if port == "" {
		port = "22"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return s, false, errors.New("ssh_port must be a port number")
	}
	if c["ssh_user"] == "" {
		return s, false, errors.New("an SSH tunnel needs the user name on the SSH server (ssh_user)")
	}
	if c["ssh_host_key"] != "" && !strings.HasPrefix(c["ssh_host_key"], "SHA256:") {
		return s, false, errors.New("the fingerprint of the SSH server (ssh_host_key) must start with SHA256:")
	}
	if h := c["host"]; h == "" || strings.HasPrefix(h, "/") {
		return s, false, errors.New("an SSH tunnel needs the host name of the database as the SSH server sees it; use localhost when both are the same computer")
	}
	return sshServer{addr: net.JoinHostPort(host, port), user: c["ssh_user"], keyFile: c["ssh_key"],
		key: c["ssh_private_key"], password: c["ssh_password"], hostKey: c["ssh_host_key"]}, true, nil
}

// hop is an open SSH connection that all database connections through the same
// server share, also those of other pools.
type hop struct {
	busy   chan struct{} // held while connecting
	client *ssh.Client   // nil: not connected
	users  int
	idle   *time.Timer
}

var (
	hopMu sync.Mutex // guards hops and the fields of each hop
	hops  = map[sshServer]*hop{}
)

// hopIdle keeps a hop for the next query of the same person.
const hopIdle = 30 * time.Second

// client returns the shared SSH connection. release must be called once.
func (s sshServer) client(ctx context.Context) (c *ssh.Client, release func(), err error) {
	hopMu.Lock()
	h := hops[s]
	if h == nil {
		h = &hop{busy: make(chan struct{}, 1)}
		hops[s] = h
	}
	h.users++
	if h.idle != nil {
		h.idle.Stop()
	}
	hopMu.Unlock()
	leave := sync.OnceFunc(func() {
		hopMu.Lock()
		defer hopMu.Unlock()
		if h.users--; h.users == 0 {
			h.idle = time.AfterFunc(hopIdle, func() { s.closeIdle(h) })
		}
	})
	defer func() {
		if err != nil {
			leave()
		}
	}()

	select {
	case h.busy <- struct{}{}:
		defer func() { <-h.busy }()
	case <-ctx.Done():
		return nil, nil, s.explain(ctx.Err())
	}
	hopMu.Lock()
	c = h.client
	hopMu.Unlock()
	if c != nil {
		return c, leave, nil
	}
	if c, err = s.connect(ctx); err != nil {
		return nil, nil, err
	}
	hopMu.Lock()
	h.client = c
	hopMu.Unlock()
	gone := make(chan struct{})
	go func() {
		c.Wait()
		close(gone)
		hopMu.Lock()
		defer hopMu.Unlock()
		if h.client == c {
			h.client = nil
		}
	}()
	go keepAlive(c, gone)
	return c, leave, nil
}

func (s sshServer) closeIdle(h *hop) {
	hopMu.Lock()
	defer hopMu.Unlock()
	if h.users > 0 {
		return
	}
	if hops[s] == h {
		delete(hops, s)
	}
	if h.client != nil {
		go h.client.Close()
	}
}

// keepAlive closes c when the server stops answering, which ends every
// database connection in it instead of leaving them hanging.
func keepAlive(c *ssh.Client, gone <-chan struct{}) {
	const every = 20 * time.Second
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-gone:
			return
		case <-t.C:
		}
		answer := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			answer <- err
		}()
		select {
		case err := <-answer:
			if err == nil {
				continue
			}
		case <-time.After(2 * every):
		case <-gone:
			return
		}
		c.Close()
		return
	}
}

// connect logs in to the SSH server.
func (s sshServer) connect(ctx context.Context) (*ssh.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second) // callers usually have a shorter limit
	defer cancel()
	auth, done, err := s.auth()
	if err != nil {
		return nil, err
	}
	defer done()
	check, algos, err := s.hostKeys()
	if err != nil {
		return nil, err
	}
	c, err := s.handshake(ctx, auth, check, algos)
	if s.hostKey == "" {
		return c, err
	}
	// The fingerprint may be that of another key of the same server: ask for
	// its other types before calling it a different one.
	for _, algos := range [][]string{ecdsaKeys, rsaKeys} {
		var se *SSHError
		if !errors.As(err, &se) || !se.changed {
			break
		}
		if other, oerr := s.handshake(ctx, auth, check, algos); oerr == nil {
			return other, nil
		}
	}
	return c, err
}

var (
	ecdsaKeys = []string{ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521}
	rsaKeys   = []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	// allKeys starts with the type that ssh shows people first.
	allKeys = slices.Concat([]string{ssh.KeyAlgoED25519}, ecdsaKeys, rsaKeys)
)

func (s sshServer) handshake(ctx context.Context, auth []ssh.AuthMethod, check ssh.HostKeyCallback, algos []string) (*ssh.Client, error) {
	nc, err := dialer.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, s.explain(err)
	}
	// The handshake knows no context: closing the socket ends it.
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()
	var keyErr error // kept here, the handshake may not wrap it
	conn, chans, reqs, err := ssh.NewClientConn(nc, s.addr, &ssh.ClientConfig{User: s.user, Auth: auth, HostKeyAlgorithms: algos,
		HostKeyCallback: func(host string, remote net.Addr, key ssh.PublicKey) error {
			keyErr = check(host, remote, key)
			return keyErr
		}})
	if err != nil {
		nc.Close()
		switch {
		case keyErr != nil:
			return nil, keyErr
		case ctx.Err() != nil:
			return nil, s.explain(ctx.Err())
		}
		return nil, s.explain(err)
	}
	return ssh.NewClient(conn, chans, reqs), nil
}

func (s sshServer) explain(err error) error {
	e := &SSHError{msg: "SSH server " + s.addr + ": "}
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &dns) && dns.IsNotFound:
		e.msg += "the address does not exist, check it for typing mistakes"
	case refused(err):
		e.msg, e.retry = e.msg+"nothing accepts connections there. It is not running, or it uses another port", true
	case timedOut(err):
		e.msg, e.timeout = e.msg+"no answer in time. The address or port is wrong, or a firewall drops the connection", true
	case strings.Contains(err.Error(), "unable to authenticate"):
		e.msg += "it does not accept user " + s.user + " with this key or password"
	default:
		e.msg, e.retry = e.msg+err.Error(), cut(err)
	}
	return e
}

func (s sshServer) auth() (methods []ssh.AuthMethod, done func(), err error) {
	done = func() {}
	fail := func(format string, a ...any) ([]ssh.AuthMethod, func(), error) {
		return nil, nil, &SSHError{msg: "SSH key: " + fmt.Sprintf(format, a...)}
	}
	var signers []ssh.Signer
	useAgent := func() {
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock == "" {
			return
		}
		c, err := net.Dial("unix", sock)
		if err != nil {
			return
		}
		done = func() { c.Close() }
		if ks, err := agent.NewClient(c).Signers(); err == nil {
			signers = append(signers, ks...)
		}
	}
	isPassphrase := false
	home, _ := os.UserHomeDir()
	switch {
	case s.key != "" || s.keyFile != "":
		pem, name := []byte(s.key), "the saved key"
		if s.key == "" {
			name = s.keyFile
			if rest, ok := strings.CutPrefix(name, "~/"); ok {
				name = filepath.Join(home, rest)
			}
			if pem, err = os.ReadFile(name); err != nil {
				return fail("%v", err)
			}
		}
		k, err := ssh.ParsePrivateKey(pem)
		var locked *ssh.PassphraseMissingError
		if errors.As(err, &locked) {
			if s.password == "" {
				// The usual case on a desktop: the agent holds the open key.
				if useAgent(); len(signers) == 0 {
					return fail("%s is protected by a passphrase, enter it as the SSH password", name)
				}
				break
			}
			isPassphrase = true
			if k, err = ssh.ParsePrivateKeyWithPassphrase(pem, []byte(s.password)); err != nil {
				return fail("the passphrase of %s is wrong", name)
			}
		}
		if err != nil {
			return fail("%s is not a private key that can be read: %v", name, err)
		}
		signers = append(signers, k)
	case s.password == "":
		useAgent()
		for _, n := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			if pem, err := os.ReadFile(filepath.Join(home, ".ssh", n)); err == nil {
				if k, err := ssh.ParsePrivateKey(pem); err == nil {
					signers = append(signers, k)
				}
			}
		}
		if len(signers) == 0 {
			return fail("none found in the SSH agent or in ~/.ssh. Set a key or a password for the SSH server")
		}
	}
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	// A passphrase protects a local file and must not be sent to the server.
	if s.password != "" && !isPassphrase {
		methods = append(methods, ssh.Password(s.password), ssh.KeyboardInteractive(
			func(_, _ string, questions []string, _ []bool) ([]string, error) {
				return slices.Repeat([]string{s.password}, len(questions)), nil
			}))
	}
	return methods, done, nil
}

// hostKeys returns the check of the server's identity, and the key types to
// ask for when some are known already. An unknown server is an error that
// carries its fingerprint, it is never accepted silently.
func (s sshServer) hostKeys() (ssh.HostKeyCallback, []string, error) {
	fingerprint := func(key ssh.PublicKey) string {
		if c, ok := key.(*ssh.Certificate); ok {
			key = c.Key
		}
		return ssh.FingerprintSHA256(key)
	}
	changed := func(key ssh.PublicKey) error {
		return &SSHError{changed: true, msg: fmt.Sprintf("SSH server %s: its key is not the expected one, it shows %s. Someone may be intercepting the connection, or the server was reinstalled. Ask whoever runs it before you trust the new key",
			s.addr, fingerprint(key))}
	}
	if s.hostKey != "" {
		return func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if fingerprint(key) != s.hostKey {
				return changed(key)
			}
			return nil
		}, allKeys, nil
	}
	files := []string{"/etc/ssh/ssh_known_hosts"}
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".ssh", "known_hosts"))
	}
	files = slices.DeleteFunc(files, func(f string) bool { _, err := os.Stat(f); return err != nil })
	known, err := knownhosts.New(files...)
	if err != nil {
		return nil, nil, &SSHError{msg: "read known_hosts: " + err.Error()}
	}
	// A server has several keys. Ask for the type that is in the file, or an
	// honest server looks like a changed one.
	var algos []string
	var ke *knownhosts.KeyError
	probe, _ := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if errors.As(known(s.addr, &net.TCPAddr{}, probe), &ke) {
		for _, w := range ke.Want {
			if t := w.Key.Type(); t == ssh.KeyAlgoRSA {
				algos = append(algos, rsaKeys...)
			} else {
				algos = append(algos, t)
			}
		}
	}
	if algos == nil {
		// Also certificates, known_hosts can name the authority that signs them.
		for _, a := range ssh.SupportedAlgorithms().HostKeys {
			if strings.Contains(a, "-cert-") {
				algos = append(algos, a)
			}
		}
		algos = append(algos, allKeys...)
	}
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		err := known(host, remote, key)
		var ke *knownhosts.KeyError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &ke) && len(ke.Want) > 0:
			return changed(key)
		case errors.As(err, &ke):
			fp := fingerprint(key)
			return &SSHError{HostKey: fp, msg: fmt.Sprintf("SSH server %s is not known yet. It shows the %s key %s. Compare that with what ssh-keygen -l prints for the key files in /etc/ssh on the server, then confirm it with a connection test or set ssh_host_key",
				s.addr, key.Type(), fp)}
		}
		return &SSHError{msg: "SSH server " + s.addr + ": " + err.Error()}
	}, algos, nil
}

// dial opens a connection to a database through the SSH server.
func (s sshServer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, release, err := s.client(ctx)
	if err != nil {
		return nil, err
	}
	nc, err := dialBehind(ctx, c, s.addr, network, addr)
	if err != nil {
		release()
		return nil, err
	}
	return newTunnelConn(nc, addr, release), nil
}

func dialBehind(ctx context.Context, c *ssh.Client, server, network, addr string) (net.Conn, error) {
	nc, err := c.DialContext(ctx, network, addr)
	if err == nil || errors.Is(err, context.Canceled) {
		return nc, err
	}
	e := &SSHError{}
	var oe *ssh.OpenChannelError
	switch {
	case errors.As(err, &oe) && oe.Reason == ssh.Prohibited:
		e.msg = "SSH server " + server + " does not allow tunnels to " + addr + " (AllowTcpForwarding or PermitOpen in its sshd_config)"
	case errors.As(err, &oe):
		e.msg = "SSH server " + server + " works, but cannot reach the database at " + addr + ": " + oe.Message
		e.retry = strings.Contains(oe.Message, "refused")
	case timedOut(err):
		e.msg = "SSH server " + server + " works, but the database at " + addr + " did not answer it in time. Check the host and port, and that the database accepts connections from the SSH server"
		e.timeout = true
	default:
		e.msg, e.retry = "SSH server "+server+": the connection was lost: "+err.Error(), true
	}
	return nil, e
}

// tunnelConn gives an SSH channel the deadlines it lacks. The driver needs
// them to cancel queries and to keep its timeouts.
type tunnelConn struct {
	net.Conn
	addr tunnelAddr
}

// tunnelAddr is the database as the SSH server sees it. The driver dials it
// again to cancel a query.
type tunnelAddr string

func (tunnelAddr) Network() string         { return "tcp" }
func (a tunnelAddr) String() string        { return string(a) }
func (c *tunnelConn) RemoteAddr() net.Addr { return c.addr }

func newTunnelConn(ch net.Conn, addr string, release func()) net.Conn {
	near, far := net.Pipe()
	go func() {
		join(far, ch)
		release()
	}()
	return &tunnelConn{near, tunnelAddr(addr)}
}

// join copies both ways until one side ends, then closes both.
func join(a, b net.Conn) {
	var wg sync.WaitGroup
	for _, p := range [][2]net.Conn{{a, b}, {b, a}} {
		wg.Go(func() {
			io.Copy(p[0], p[1])
			a.Close()
			b.Close()
		})
	}
	wg.Wait()
}

// ForTool prepares c for pg_dump, pg_restore and psql: a printable argument
// and the environment with secrets. With an SSH server it opens a port on this
// computer for as long as the tool runs. done must always be called.
func (c Conninfo) ForTool(ctx context.Context) (arg string, env []string, done func(), err error) {
	done = func() {}
	s, tunnel, err := c.ssh()
	if err != nil {
		return "", nil, done, err
	}
	pub := Conninfo{"connect_timeout": strconv.Itoa(int(connectTimeout.Seconds())),
		"keepalives_idle": "30", "keepalives_interval": "10", "keepalives_count": "6"}
	for k, v := range c.without(append(ownKeys, "password")...) {
		pub[k] = v
	}
	password := c["password"]
	if tunnel {
		cfg, err := pgconn.ParseConfig(c.driverString())
		if err != nil {
			return "", nil, done, err
		}
		if password == "" {
			password = cfg.Password // from ~/.pgpass, where the tool would look for the local port
		}
		if done, err = s.forward(ctx, c, pub); err != nil {
			return "", nil, func() {}, err
		}
	}
	if password != "" {
		env = append(env, "PGPASSWORD="+password)
	}
	return pub.String(), env, done, nil
}

// forward listens on a local port for every database host and points pub at
// them. The host names stay, they are what a certificate is checked against.
func (s sshServer) forward(ctx context.Context, c, pub Conninfo) (done func(), err error) {
	ctx, cancel := context.WithCancel(ctx)
	hosts, ports := strings.Split(c["host"], ","), strings.Split(c.port(), ",")
	var addrs, local []string
	var wg sync.WaitGroup
	for i, host := range hosts {
		port := ports[min(i, len(ports)-1)]
		if port == "" {
			port = "5432"
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			cancel()
			return nil, err
		}
		context.AfterFunc(ctx, func() { ln.Close() })
		_, lp, _ := net.SplitHostPort(ln.Addr().String())
		addrs, local = append(addrs, "127.0.0.1"), append(local, lp)
		wg.Go(func() {
			for {
				near, err := ln.Accept()
				if err != nil {
					return
				}
				wg.Go(func() {
					defer near.Close()
					dctx, stop := context.WithTimeout(ctx, connectTimeout)
					far, err := s.dial(dctx, "tcp", net.JoinHostPort(host, port))
					stop()
					if err != nil {
						return
					}
					end := context.AfterFunc(ctx, func() { near.Close() })
					defer end()
					join(near, far)
				})
			}
		})
	}
	pub["hostaddr"], pub["port"] = strings.Join(addrs, ","), strings.Join(local, ",")
	return func() { cancel(); wg.Wait() }, nil
}
