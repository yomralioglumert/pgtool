package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func setup(t *testing.T, content string) (file string) {
	t.Helper()
	file = filepath.Join(t.TempDir(), "config.json")
	t.Setenv("PGTOOL_CONFIG", file)
	if content != "" {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return file
}

func load(t *testing.T) *Config {
	t.Helper()
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func update(t *testing.T, fn func(*Config)) {
	t.Helper()
	if err := Update(func(c *Config) error { fn(c); return nil }); err != nil {
		t.Fatal(err)
	}
}

// A config written by the first backup release, with everything in plain text.
const old = `{
  "storages": {"r2": {"type": "s3", "bucket": "bkt", "access_key": "AKID", "secret_key": "S3SECRET"}},
  "backups": {
    "prod": {"url": "postgres://u:DBPASS@h/db?sslmode=require", "storage": "r2", "passphrase": "PHRASE"},
    "env": {"url": "${PROD_URL}", "storage": "r2", "passphrase": "${PHRASE}"}
  }
}`

func TestOldConfigMovesToKeychain(t *testing.T) {
	keyring.MockInit()
	file := setup(t, old)
	t.Setenv("PROD_URL", "postgres://e:envpw@h2/db2")

	check := func(when string) {
		t.Helper()
		c := load(t)
		ci, err := c.BackupConn(c.Backups["prod"])
		if err != nil || ci["password"] != "DBPASS" || ci["sslmode"] != "require" || ci["dbname"] != "db" {
			t.Errorf("%s: prod: %v %v", when, ci, err)
		}
		if ci, err := c.BackupConn(c.Backups["env"]); err != nil || ci["password"] != "envpw" {
			t.Errorf("%s: env: %v %v", when, ci, err)
		}
		if v, err := Secret(c.Backups["prod"].Passphrase); err != nil || v != "PHRASE" {
			t.Errorf("%s: passphrase: %q %v", when, v, err)
		}
		if v, err := Secret(c.Storages["r2"].SecretKey); err != nil || v != "S3SECRET" {
			t.Errorf("%s: secret key: %q %v", when, v, err)
		}
	}
	check("before")
	update(t, func(*Config) {})
	check("after")
	b, _ := os.ReadFile(file)
	for _, s := range []string{"DBPASS", "PHRASE\"", "S3SECRET", "AKID"} {
		if strings.Contains(string(b), s) {
			t.Errorf("%s is still in the file:\n%s", s, b)
		}
	}
	if !strings.Contains(string(b), "${PROD_URL}") || !strings.Contains(string(b), "${PHRASE}") {
		t.Errorf("environment references must stay as they are:\n%s", b)
	}
}

func TestReplacedAndFailedSecrets(t *testing.T) {
	keyring.MockInit()
	setup(t, "")
	set := func(pw string) func(*Config) {
		return func(c *Config) { c.Connections["a"] = Connection{Params: map[string]string{"host": "h"}, Password: pw} }
	}
	update(t, set("one"))
	first := load(t).Connections["a"].Password
	update(t, set("two"))
	if v, err := Secret(load(t).Connections["a"].Password); v != "two" {
		t.Errorf("got %q %v", v, err)
	}
	if _, err := Secret(first); err == nil {
		t.Error("the replaced password is still in the keychain")
	}
	// A rejected change keeps the old secret.
	if err := Update(func(c *Config) error { set("three")(c); return errors.New("no") }); err == nil {
		t.Fatal("want an error")
	}
	second := load(t).Connections["a"].Password
	if v, _ := Secret(second); v != "two" {
		t.Errorf("got %q", v)
	}
	update(t, func(c *Config) { delete(c.Connections, "a") })
	if _, err := Secret(second); err == nil {
		t.Error("a removed connection left its password behind")
	}
}

func TestNoKeychain(t *testing.T) {
	setup(t, "")
	t.Setenv("PGTOOL_KEYCHAIN", "off")
	update(t, func(c *Config) {
		c.Connections["a"] = Connection{Params: map[string]string{"host": "h", "dbname": "d"}, Password: "pw"}
	})
	c := load(t)
	if ci, err := c.Conn("@a"); err != nil || ci["password"] != "pw" || c.PlainSecrets() != 1 {
		t.Errorf("%v %v", ci, err)
	}
}

func TestConn(t *testing.T) {
	c := &Config{Connections: map[string]Connection{"a": {Params: map[string]string{"host": "h", "dbname": "d"}, Password: "p$x"}}}
	if ci, err := c.Conn("@a/other"); err != nil || ci["dbname"] != "other" || ci["password"] != "p$x" {
		t.Errorf("%v %v", ci, err)
	}
	if ci, err := c.Conn("@a"); err != nil || ci["dbname"] != "d" {
		t.Errorf("the override leaked into the profile: %v %v", ci, err)
	}
	if _, err := c.Conn("@nope"); err == nil {
		t.Error("want an error for an unknown profile")
	}
	c.Storages = map[string]Storage{"s": {Type: "local", Path: "/x"}}
	c.Backups = map[string]Backup{"b": {URL: "@a", Storage: "s"}}
	if err := c.Validate(); err != nil {
		t.Error(err)
	}
	delete(c.Connections, "a")
	if err := c.Validate(); err == nil {
		t.Error("a connection in use by a backup must not be removable")
	}
}

func TestMaskKey(t *testing.T) {
	keyring.MockInit()
	f := setup(t, "")
	a, err := MaskKey()
	if err != nil || len(a) < 20 {
		t.Fatalf("%q %v", a, err)
	}
	if b, err := MaskKey(); err != nil || b != a {
		t.Errorf("the key changed: %q %v", b, err)
	}
	if raw, _ := os.ReadFile(f); strings.Contains(string(raw), a) {
		t.Error("the key is in the config file")
	}
	t.Setenv("PGTOOL_MASK_KEY", "env")
	if b, _ := MaskKey(); b != "env" {
		t.Errorf("got %q", b)
	}
}

func TestValidateHealth(t *testing.T) {
	setup(t, "")
	t.Setenv("PGTOOL_KEYCHAIN", "off")
	mail := Channel{Type: "email", SMTP: "h:25", From: "a@example.com", To: "b@example.com"}
	try := func(fn func(*Config)) error {
		return Update(func(c *Config) error {
			c.Connections["p"] = Connection{Params: map[string]string{"host": "h"}}
			c.Channels["m"] = mail
			fn(c)
			return nil
		})
	}
	bad := mail
	bad.User = "u"
	for want, fn := range map[string]func(*Config){
		"saved connection":     func(c *Config) { c.Checks["x"] = Check{Conn: "postgres://u:pw@h/db"} },
		"would not exist":      func(c *Config) { c.Checks["x"] = Check{Conn: "@p", Notify: []string{"nope"}} },
		"schedule":             func(c *Config) { c.Checks["x"] = Check{Conn: "@p", Schedule: "often"} },
		"password is required": func(c *Config) { c.Channels["y"] = bad },
		"https://":             func(c *Config) { c.Channels["y"] = Channel{Type: "slack", Secret: "hooks.slack.com/x"} },
		"slack or email":       func(c *Config) { c.Channels["y"] = Channel{Type: "sms"} },
	} {
		if err := try(fn); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "pw") {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if err := try(func(c *Config) { c.Checks["x"] = Check{Conn: "@p/db", Schedule: "@daily", Notify: []string{"m"}} }); err != nil {
		t.Error(err)
	}
}

func TestSSHSecrets(t *testing.T) {
	keyring.MockInit()
	file := setup(t, "")
	params := func() map[string]string {
		return map[string]string{"host": "h", "ssh_host": "s", "ssh_user": "u", "ssh_password": "SSHPASS", "ssh_private_key": "KEYTEXT"}
	}
	update(t, func(c *Config) { c.Connections["a"] = Connection{Params: params(), Password: "DBPASS"} })
	b, _ := os.ReadFile(file)
	for _, s := range []string{"SSHPASS", "KEYTEXT", "DBPASS"} {
		if strings.Contains(string(b), s) {
			t.Errorf("%s is in the file:\n%s", s, b)
		}
	}
	ci, err := load(t).Conn("@a/x")
	if err != nil || ci["ssh_password"] != "SSHPASS" || ci["ssh_private_key"] != "KEYTEXT" || ci["password"] != "DBPASS" || ci["dbname"] != "x" {
		t.Errorf("%v %v", ci, err)
	}
	for name, fn := range map[string]func(*Config){
		"whole number": func(c *Config) {
			c.Connections["b"] = Connection{Params: map[string]string{"host": "h", "query_timeout": "soon"}}
		},
		"ssh_user": func(c *Config) {
			c.Connections["b"] = Connection{Params: map[string]string{"host": "h", "ssh_host": "s"}}
		},
		"use it as @name": func(c *Config) {
			c.Storages["d"] = Storage{Type: "local", Path: "/x"}
			c.Backups["b"] = Backup{URL: "host=h ssh_host=s ssh_user=u ssh_password=SSHPASS", Storage: "d"}
		},
	} {
		if err := Update(func(c *Config) error { fn(c); return nil }); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("want %q, got %v", name, err)
		}
	}
}
