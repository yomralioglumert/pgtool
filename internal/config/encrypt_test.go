package config

import (
	"os"
	"strings"
	"testing"
)

func TestEncrypt(t *testing.T) {
	f := setup(t, `{"connections":{"a":{"params":{"host":"h"},"password":"s3cret"},"b":{"params":{"host":"h"},"password":"${PW}"}}}`)
	t.Setenv("PW", "from env")
	t.Setenv("PGTOOL_SECRET_KEY", "short")
	if EncryptSaved() == nil {
		t.Error("a short key was accepted")
	}
	t.Setenv("PGTOOL_SECRET_KEY", "0123456789abcdef")
	if err := EncryptSaved(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(f)
	if strings.Contains(string(raw), "s3cret") || !strings.Contains(string(raw), "${PW}") {
		t.Errorf("config file: %s", raw)
	}
	c := load(t)
	if c.PlainSecrets() != 0 {
		t.Error("encrypted secrets count as plain text")
	}
	for name, want := range map[string]string{"@a": "s3cret", "@b": "from env"} {
		if ci, err := c.Conn(name); err != nil || ci["password"] != want {
			t.Errorf("%s: %q %v", name, ci["password"], err)
		}
	}
	// Saving again must not encrypt twice.
	update(t, func(*Config) {})
	if ci, err := load(t).Conn("@a"); err != nil || ci["password"] != "s3cret" {
		t.Error(ci, err)
	}
	for _, k := range []string{"", "another key 0123456789"} {
		t.Setenv("PGTOOL_SECRET_KEY", k)
		if _, err := load(t).Conn("@a"); err == nil || !strings.Contains(err.Error(), "PGTOOL_SECRET_KEY") {
			t.Errorf("key %q: %v", k, err)
		}
	}
}
