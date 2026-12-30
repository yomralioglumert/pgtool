package pg

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshd is a small SSH server that only knows tunnels.
type sshd struct {
	addr   string
	key    ssh.Signer
	logins atomic.Int32
	sawPw  atomic.Bool // a password was sent
	conns  chan net.Conn
}

func newKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := ssh.NewSignerFromKey(priv)
	b, _ := ssh.MarshalPrivateKey(priv, "")
	return s, string(pem.EncodeToMemory(b))
}

func startSSH(t *testing.T, allowed ssh.PublicKey, tunnels bool) *sshd {
	t.Helper()
	d := &sshd{conns: make(chan net.Conn, 100)}
	d.key, _ = newKey(t)
	conf := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if allowed == nil || string(k.Marshal()) != string(allowed.Marshal()) {
				return nil, errors.New("no")
			}
			return nil, nil
		},
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			d.sawPw.Store(true)
			if string(pw) != "sshpw" {
				return nil, errors.New("no")
			}
			return nil, nil
		},
	}
	conf.AddHostKey(d.key)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	d.addr = ln.Addr().String()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, conf)
				if err != nil {
					return
				}
				d.logins.Add(1)
				d.conns <- nc
				go func() {
					for r := range reqs {
						r.Reply(false, nil)
					}
				}()
				for ch := range chans {
					var to struct {
						Host  string
						Port  uint32
						From  string
						FPort uint32
					}
					ssh.Unmarshal(ch.ExtraData(), &to)
					if !tunnels {
						ch.Reject(ssh.Prohibited, "administratively prohibited")
						continue
					}
					// "db.internal" exists only behind this server.
					host := strings.Replace(to.Host, "db.internal", "127.0.0.1", 1)
					go func() {
						far, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(to.Port))))
						if err != nil {
							ch.Reject(ssh.ConnectionFailed, "Connection refused")
							return
						}
						c, rs, _ := ch.Accept()
						go ssh.DiscardRequests(rs)
						go func() { io.Copy(far, c); far.Close() }()
						io.Copy(c, far)
						c.Close()
					}()
				}
			}()
		}
	}()
	return d
}

// through returns connection settings that use d.
func (d *sshd) through(host, port string, more Conninfo) Conninfo {
	h, p, _ := net.SplitHostPort(d.addr)
	c := Conninfo{"host": host, "port": port, "ssh_host": h, "ssh_port": p, "ssh_user": "me"}
	for k, v := range more {
		c[k] = v
	}
	return c
}

func dialVia(t *testing.T, c Conninfo) (net.Conn, error) {
	t.Helper()
	s, ok, err := c.ssh()
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.dial(ctx, "tcp", net.JoinHostPort(c["host"], c["port"]))
}

// silent accepts connections and says nothing.
func silent(t *testing.T) (port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port
}

func cleanHome(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	os.Mkdir(filepath.Join(home, ".ssh"), 0o700)
	return home
}

func TestTunnelHostKey(t *testing.T) {
	home := cleanHome(t)
	d := startSSH(t, nil, true)
	port, fp := silent(t), ssh.FingerprintSHA256(d.key.PublicKey())

	_, err := dialVia(t, d.through("db.internal", port, Conninfo{"ssh_password": "sshpw"}))
	var se *SSHError
	if !errors.As(err, &se) || se.HostKey != fp {
		t.Fatalf("an unknown server must be refused with its fingerprint, got %v", err)
	}
	if d.sawPw.Load() {
		t.Error("the password was sent to an unknown server")
	}
	_, err = dialVia(t, d.through("db.internal", port, Conninfo{"ssh_password": "sshpw", "ssh_host_key": "SHA256:other"}))
	if err == nil || !strings.Contains(err.Error(), "not the expected one") {
		t.Errorf("a changed key: %v", err)
	}
	c, err := dialVia(t, d.through("db.internal", port, Conninfo{"ssh_password": "sshpw", "ssh_host_key": fp}))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	file := filepath.Join(home, ".ssh", "known_hosts")
	os.WriteFile(file, []byte(knownhosts.Line([]string{d.addr}, d.key.PublicKey())+"\n"), 0o600)
	if c, err = dialVia(t, d.through("db.internal", port, Conninfo{"ssh_password": "sshpw"})); err != nil {
		t.Fatal("known_hosts:", err)
	}
	c.Close()
	other, _ := newKey(t)
	os.WriteFile(file, []byte(knownhosts.Line([]string{d.addr}, other.PublicKey())+"\n"), 0o600)
	_, err = dialVia(t, d.through("db.internal", port, Conninfo{"ssh_password": "sshpw", "ssh_user": "you"}))
	if se = nil; !errors.As(err, &se) || se.HostKey != "" || !strings.Contains(err.Error(), "not the expected one") {
		t.Errorf("a server that differs from known_hosts: %v", err)
	}
}

func TestTunnelSignIn(t *testing.T) {
	home := cleanHome(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	key, _ := ssh.NewSignerFromKey(priv)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("phrase"))
	if err != nil {
		t.Fatal(err)
	}
	locked := string(pem.EncodeToMemory(block))
	d := startSSH(t, key.PublicKey(), true)
	port := silent(t)
	pin := Conninfo{"ssh_host_key": ssh.FingerprintSHA256(d.key.PublicKey())}
	try := func(more Conninfo) error {
		t.Helper()
		for k, v := range pin {
			more[k] = v
		}
		c, err := dialVia(t, d.through("db.internal", port, more))
		if err == nil {
			c.Close()
		}
		return err
	}
	want := func(name string, err error, text string) {
		t.Helper()
		if text == "" && err != nil || text != "" && (err == nil || !strings.Contains(err.Error(), text)) {
			t.Errorf("%s: got %v, want %q", name, err, text)
		}
	}
	want("no key", try(Conninfo{}), "none found")
	want("locked", try(Conninfo{"ssh_private_key": locked}), "protected by a passphrase")
	want("wrong passphrase", try(Conninfo{"ssh_private_key": locked, "ssh_password": "x"}), "is wrong")
	want("passphrase", try(Conninfo{"ssh_private_key": locked, "ssh_password": "phrase"}), "")
	if d.sawPw.Load() {
		t.Error("the passphrase of a key was sent to the server")
	}
	os.WriteFile(filepath.Join(home, "k"), []byte(locked), 0o600)
	want("file", try(Conninfo{"ssh_key": "~/k", "ssh_password": "phrase"}), "")
	want("no file", try(Conninfo{"ssh_key": "~/none"}), "no such file")
	want("bad key", try(Conninfo{"ssh_private_key": "nonsense"}), "not a private key")
	want("wrong password", try(Conninfo{"ssh_password": "x"}), "does not accept user me")

	port = "1"
	want("closed port", try(Conninfo{"ssh_password": "sshpw"}), "works, but cannot reach the database")
	d = startSSH(t, nil, false)
	pin["ssh_host_key"] = ssh.FingerprintSHA256(d.key.PublicKey())
	want("no tunnels", try(Conninfo{"ssh_password": "sshpw"}), "does not allow tunnels")
}

func TestTunnelConn(t *testing.T) {
	cleanHome(t)
	d := startSSH(t, nil, true)
	c := d.through("db.internal", silent(t), Conninfo{"ssh_password": "sshpw", "ssh_host_key": ssh.FingerprintSHA256(d.key.PublicKey())})
	a, err := dialVia(t, c)
	if err != nil {
		t.Fatal(err)
	}
	b, err := dialVia(t, c)
	if err != nil {
		t.Fatal(err)
	}
	if n := d.logins.Load(); n != 1 {
		t.Errorf("%d logins for two connections, want a shared one", n)
	}
	if got := a.RemoteAddr().String(); got != net.JoinHostPort("db.internal", c["port"]) {
		t.Error("the driver needs the address to cancel queries, got", got)
	}
	a.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := a.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("deadline:", err)
	}
	a.Close()

	// A broken SSH connection ends what runs in it, and the next one signs in again.
	(<-d.conns).Close()
	b.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := b.Read(make([]byte, 1)); !Lost(err) || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("after the SSH connection broke:", err)
	}
	if a, err = Retry(context.Background(), func() (net.Conn, error) { return dialVia(t, c) }); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if n := d.logins.Load(); n != 2 {
		t.Errorf("%d logins, want 2", n)
	}
}
