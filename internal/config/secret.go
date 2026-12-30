package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/pg"
	"github.com/zalando/go-keyring"
)

const (
	service   = "pgtool"
	refPrefix = "keychain:"
)

// Secret returns the value behind a secret field: a keychain entry, an
// encrypted value, a ${ENV} reference or the text itself.
func Secret(s string) (string, error) {
	if strings.HasPrefix(s, encPrefix) {
		return decrypt(s)
	}
	id, ok := strings.CutPrefix(s, refPrefix)
	if !ok {
		return Expand(s)
	}
	v, err := keyring.Get(service, id)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", fmt.Errorf("the saved password for %s is not in this computer's keychain, enter it again", idName(id))
	}
	if err != nil {
		return "", fmt.Errorf("read %s from the keychain: %w", idName(id), err)
	}
	return v, nil
}

func idName(id string) string { return id[:max(0, strings.LastIndexByte(id, '#'))] }

// eachSecret calls fn for every secret field; name is used in the keychain.
func (c *Config) eachSecret(fn func(name string, s *string)) {
	for n, v := range c.Connections {
		fn("connection "+n, &v.Password)
		fn("connection "+n+" SSH password", &v.SSHPassword)
		fn("connection "+n+" SSH key", &v.SSHKey)
		c.Connections[n] = v
	}
	for n, v := range c.Storages {
		fn("storage "+n+" access key", &v.AccessKey)
		fn("storage "+n+" secret key", &v.SecretKey)
		c.Storages[n] = v
	}
	for n, v := range c.Backups {
		fn("backup "+n+" password", &v.Password)
		fn("backup "+n+" passphrase", &v.Passphrase)
		c.Backups[n] = v
	}
	for n, v := range c.Channels {
		fn("channel "+n, &v.Secret)
		c.Channels[n] = v
	}
	fn("mask key", &c.MaskKey)
}

func (c *Config) keychainRefs() map[string]bool {
	refs := map[string]bool{}
	c.eachSecret(func(_ string, s *string) {
		if strings.HasPrefix(*s, refPrefix) {
			refs[*s] = true
		}
	})
	return refs
}

func plain(s string) bool {
	return s != "" && !strings.HasPrefix(s, refPrefix) && !strings.HasPrefix(s, encPrefix) && !envRe.MatchString(s)
}

// PlainSecrets counts the secrets that are stored as text in the config file.
func (c *Config) PlainSecrets() (n int) {
	c.eachSecret(func(_ string, s *string) {
		if plain(*s) {
			n++
		}
	})
	return n
}

// storeSecrets encrypts plain text secrets when PGTOOL_SECRET_KEY is set.
// Otherwise it moves them to the keychain and returns the new references. Every value gets a fresh entry, so a config that could not be
// saved never leaves the old file pointing at a changed secret.
func (c *Config) storeSecrets() (added []string, err error) {
	for n, p := range c.Connections {
		for k, to := range map[string]*string{"password": &p.Password, "ssh_password": &p.SSHPassword, "ssh_private_key": &p.SSHKey} {
			if v := p.Params[k]; v != "" {
				*to = v
			}
			delete(p.Params, k)
		}
		c.Connections[n] = p
	}
	for n, b := range c.Backups {
		if _, _, ok := profileRef(b.URL); ok || envRe.MatchString(b.URL) {
			continue
		}
		ci, err := pg.ParseConninfo(b.URL)
		if err != nil {
			return nil, fmt.Errorf("backup %s: %w", n, err)
		}
		if ci["ssh_password"]+ci["ssh_private_key"] != "" {
			return nil, fmt.Errorf("backup %s: save the connection first and use it as @name, so that the SSH password is stored safely", n)
		}
		if pw := ci["password"]; pw != "" {
			delete(ci, "password")
			b.URL, b.Password = ci.String(), pw
			c.Backups[n] = b
		}
	}
	if Encrypted() {
		c.eachSecret(func(_ string, s *string) {
			if err == nil && plain(*s) {
				var v string
				if v, err = encrypt(*s); err == nil {
					*s = v
				}
			}
		})
		return nil, err
	}
	if os.Getenv("PGTOOL_KEYCHAIN") == "off" {
		return nil, nil
	}
	c.eachSecret(func(name string, s *string) {
		if err != nil || !plain(*s) {
			return
		}
		id := name + "#" + rand.Text()[:10]
		if err = keyring.Set(service, id, *s); err == nil {
			added = append(added, refPrefix+id)
			var got string
			if got, err = keyring.Get(service, id); err == nil && got != *s {
				err = errors.New("the stored value reads back differently")
			}
		}
		if err == nil {
			*s = refPrefix + id
		}
	})
	if err == nil {
		return added, nil
	}
	if len(added) == 0 && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		// Servers usually have no keychain service. The file is 0600, and
		// callers tell the user through PlainSecrets.
		return nil, nil
	}
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		return added, errors.New("the SSH key is too long for the system keychain. Give the path of the key file instead of its text")
	}
	return added, fmt.Errorf("save to the keychain (PGTOOL_KEYCHAIN=off keeps passwords in the config file instead): %w", err)
}

// forget removes keychain entries; a leftover entry is harmless.
func forget(refs []string) {
	for _, r := range refs {
		keyring.Delete(service, strings.TrimPrefix(r, refPrefix))
	}
}

// profileRef splits "@name" or "@name/database".
func profileRef(s string) (name, db string, ok bool) {
	s, ok = strings.CutPrefix(strings.TrimSpace(s), "@")
	name, db, _ = strings.Cut(s, "/")
	return name, db, ok
}

// params resolves a connection string or @profile without touching secrets
// that a profile keeps in the keychain; those are still unresolved in saved.
func (c *Config) params(s string) (ci pg.Conninfo, saved Connection, err error) {
	name, db, ok := profileRef(s)
	if !ok {
		if s, err = Expand(s); err != nil {
			return nil, saved, err
		}
		ci, err = pg.ParseConninfo(s)
		return ci, saved, err
	}
	p, ok := c.Connections[name]
	if !ok {
		return nil, saved, fmt.Errorf("unknown connection %q", name)
	}
	ci = pg.Conninfo{}
	for k, v := range p.Params {
		if ci[k], err = Expand(v); err != nil {
			return nil, saved, err
		}
	}
	if db != "" {
		ci["dbname"] = db
	}
	return ci, p, nil
}

// Conn resolves a connection string, "@profile" or "@profile/database" to
// everything needed to connect.
func (c *Config) Conn(s string) (pg.Conninfo, error) {
	ci, saved, err := c.params(s)
	if err != nil {
		return ci, err
	}
	for k, v := range map[string]string{"password": saved.Password, "ssh_password": saved.SSHPassword, "ssh_private_key": saved.SSHKey} {
		if v == "" {
			continue
		}
		if ci[k], err = Secret(v); err != nil {
			return ci, err
		}
	}
	return ci, nil
}

// BackupConn is Conn for a backup job, whose password is kept separately.
func (c *Config) BackupConn(b Backup) (pg.Conninfo, error) {
	ci, err := c.Conn(b.URL)
	if err != nil || b.Password == "" {
		return ci, err
	}
	ci["password"], err = Secret(b.Password)
	return ci, err
}

// Display shows a connection without its password and without reading secrets.
func (c *Config) Display(s string) string {
	ci, _, err := c.params(s)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return ci.Display()
}

// ResolveConn loads the config only when s names a profile, so plain
// connection strings work without one.
func ResolveConn(s string) (string, error) {
	if _, _, ok := profileRef(s); !ok {
		return s, nil
	}
	c, err := Load()
	if err != nil {
		return "", err
	}
	ci, err := c.Conn(s)
	if err != nil {
		return "", err
	}
	return ci.String(), nil
}

// MaskKey returns the secret that makes masked values impossible to guess. It
// is created on first use and has to stay the same: with another key every
// masked row looks changed.
func MaskKey() (string, error) {
	if k := os.Getenv("PGTOOL_MASK_KEY"); k != "" {
		return k, nil
	}
	c, err := Load()
	if err != nil {
		return "", err
	}
	if c.MaskKey == "" {
		k := rand.Text()
		err := Update(func(c *Config) error {
			if c.MaskKey == "" {
				c.MaskKey = k
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		if c, err = Load(); err != nil {
			return "", err
		}
	}
	k, err := Secret(c.MaskKey)
	if err != nil {
		return "", fmt.Errorf("mask key: %w (or delete mask_key from the config file to start with a new one)", err)
	}
	return k, nil
}
