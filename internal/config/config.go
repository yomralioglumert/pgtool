// Package config stores connection profiles, storages and backup jobs in one
// JSON file that the CLI, the web UI and the scheduler share. Secrets go to the
// system keychain where there is one.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/robfig/cron/v3"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

type Config struct {
	Connections map[string]Connection `json:"connections"`
	Storages    map[string]Storage    `json:"storages"`
	Backups     map[string]Backup     `json:"backups"`
	Channels    map[string]Channel    `json:"channels"`
	Checks      map[string]Check      `json:"checks"`
	MaskKey     string                `json:"mask_key,omitempty"`
}

// Connection is a saved server. Params are libpq keywords such as host, port,
// user, dbname and sslmode.
type Connection struct {
	Params   map[string]string `json:"params"`
	Password string            `json:"password,omitempty"`

	// For servers that are reached through SSH (ssh_host and others in Params).
	SSHPassword string `json:"ssh_password,omitempty"` // or the passphrase of the key
	SSHKey      string `json:"ssh_private_key,omitempty"`
}

// Storage is a place backups are written to.
type Storage struct {
	Type string `json:"type"` // local | s3
	Path string `json:"path,omitempty"`

	Endpoint  string `json:"endpoint,omitempty"` // empty: AWS
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
}

// Backup is one database to back up.
type Backup struct {
	URL        string `json:"url"`                // connection string or @profile
	Password   string `json:"password,omitempty"` // moved out of URL when saved
	Storage    string `json:"storage"`
	Schedule   string `json:"schedule,omitempty"` // 5 field cron or @daily; empty: manual only
	Passphrase string `json:"passphrase,omitempty"`
	KeepLast   int    `json:"keep_last,omitempty"`
	KeepDays   int    `json:"keep_days,omitempty"`
}

// Channel is a place that messages are sent to.
type Channel struct {
	Type   string `json:"type"`             // slack | email
	Secret string `json:"secret,omitempty"` // webhook address, or SMTP password
	SMTP   string `json:"smtp,omitempty"`   // host:port
	User   string `json:"user,omitempty"`
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"` // comma separated
}

// Check is a database whose health is looked at on a schedule.
type Check struct {
	Conn     string   `json:"conn"`               // @name or @name/database
	Schedule string   `json:"schedule,omitempty"` // like Backup.Schedule
	Notify   []string `json:"notify,omitempty"`   // channel names
}

// Path returns the config file location: PGTOOL_CONFIG or the user config dir.
func Path() (string, error) {
	if p := os.Getenv("PGTOOL_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find config dir (set PGTOOL_CONFIG): %w", err)
	}
	return filepath.Join(dir, "pgtool", "config.json"), nil
}

// Load reads the config; a missing file is an empty config.
func Load() (*Config, error) {
	c := &Config{}
	p, err := Path()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
	}
	if c.Connections == nil {
		c.Connections = map[string]Connection{}
	}
	if c.Storages == nil {
		c.Storages = map[string]Storage{}
	}
	if c.Backups == nil {
		c.Backups = map[string]Backup{}
	}
	if c.Channels == nil {
		c.Channels = map[string]Channel{}
	}
	if c.Checks == nil {
		c.Checks = map[string]Check{}
	}
	return c, nil
}

var mu sync.Mutex

// Update loads the config, applies fn, validates and saves it atomically.
// Secrets that are still plain text move to the keychain on the way.
func Update(fn func(*Config) error) error {
	mu.Lock()
	defer mu.Unlock()
	c, err := Load()
	if err != nil {
		return err
	}
	before := c.keychainRefs()
	if err := fn(c); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	added, err := c.storeSecrets()
	if err == nil {
		err = save(c)
	}
	if err != nil {
		forget(added)
		return err
	}
	// Remove replaced secrets only now, when nothing refers to them any more.
	after := c.keychainRefs()
	for ref := range before {
		if !after[ref] {
			forget([]string{ref})
		}
	}
	return nil
}

func save(c *Config) error {
	p, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	// CreateTemp makes the file 0600: it holds credentials.
	f, err := os.CreateTemp(filepath.Dir(p), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

func (c *Config) Validate() error {
	for name, p := range c.Connections {
		if !nameRe.MatchString(name) {
			return fmt.Errorf("connection name %q: use letters, digits, - and _", name)
		}
		if p.Params["host"] == "" {
			return fmt.Errorf("connection %s: host is required", name)
		}
		if !p.usesEnv() {
			if err := pg.Conninfo(p.Params).Check(); err != nil {
				return fmt.Errorf("connection %s: %w", name, err)
			}
		}
	}
	for name, s := range c.Storages {
		if !nameRe.MatchString(name) {
			return fmt.Errorf("storage name %q: use letters, digits, - and _", name)
		}
		switch s.Type {
		case "local":
			if s.Path == "" {
				return fmt.Errorf("storage %s: path is required", name)
			}
		case "s3":
			if s.Bucket == "" || s.AccessKey == "" || s.SecretKey == "" {
				return fmt.Errorf("storage %s: bucket, access key and secret key are required", name)
			}
		default:
			return fmt.Errorf("storage %s: type must be local or s3, got %q", name, s.Type)
		}
	}
	for name, b := range c.Backups {
		if !nameRe.MatchString(name) {
			return fmt.Errorf("backup name %q: use letters, digits, - and _", name)
		}
		if b.URL == "" {
			return fmt.Errorf("backup %s: connection string is required", name)
		}
		if p, _, ok := profileRef(b.URL); ok {
			if _, ok := c.Connections[p]; !ok {
				return fmt.Errorf("backup %s uses connection %q, which would not exist", name, p)
			}
		}
		if _, ok := c.Storages[b.Storage]; !ok {
			return fmt.Errorf("backup %s: unknown storage %q", name, b.Storage)
		}
		if b.KeepLast < 0 || b.KeepDays < 0 {
			return fmt.Errorf("backup %s: retention cannot be negative", name)
		}
		if b.Schedule != "" {
			if _, err := cron.ParseStandard(b.Schedule); err != nil {
				return fmt.Errorf("backup %s: schedule: %w", name, err)
			}
		}
	}
	for name, ch := range c.Channels {
		if !nameRe.MatchString(name) {
			return fmt.Errorf("channel name %q: use letters, digits, - and _", name)
		}
		if err := ch.validate(); err != nil {
			return fmt.Errorf("channel %s: %w", name, err)
		}
	}
	for name, k := range c.Checks {
		if !nameRe.MatchString(name) {
			return fmt.Errorf("health check name %q: use letters, digits, - and _", name)
		}
		p, _, ok := profileRef(k.Conn)
		if _, exists := c.Connections[p]; !ok || !exists {
			return fmt.Errorf("health check %s needs a saved connection, got %q", name, pg.Redact(k.Conn))
		}
		for _, n := range k.Notify {
			if _, ok := c.Channels[n]; !ok {
				return fmt.Errorf("health check %s uses channel %q, which would not exist", name, n)
			}
		}
		if k.Schedule != "" {
			if _, err := cron.ParseStandard(k.Schedule); err != nil {
				return fmt.Errorf("health check %s: schedule: %w", name, err)
			}
		}
	}
	return nil
}

// usesEnv: some settings are only known when the connection is used.
func (c Connection) usesEnv() bool {
	for _, v := range c.Params {
		if envRe.MatchString(v) {
			return true
		}
	}
	return false
}

func (ch Channel) validate() error {
	switch ch.Type {
	case "slack":
		if ch.Secret == "" {
			return errors.New("the webhook address is required")
		}
		if u, err := url.Parse(ch.Secret); plain(ch.Secret) && (err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "") {
			return errors.New("the webhook address must start with https://")
		}
	case "email":
		if _, _, err := net.SplitHostPort(ch.SMTP); err != nil {
			return errors.New("the mail server must be host:port, e.g. smtp.example.com:587")
		}
		if _, err := mail.ParseAddress(ch.From); err != nil {
			return errors.New("the sender is not a valid e-mail address")
		}
		if _, err := mail.ParseAddressList(ch.To); err != nil {
			return errors.New("the recipients are not valid e-mail addresses")
		}
		if ch.User != "" && ch.Secret == "" {
			return errors.New("the password is required")
		}
	default:
		return fmt.Errorf("type must be slack or email, got %q", ch.Type)
	}
	return nil
}

var envRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Expand resolves ${NAME} from the environment. A plain $ is left alone since
// passwords often contain one.
func Expand(s string) (string, error) {
	var err error
	out := envRe.ReplaceAllStringFunc(s, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := os.LookupEnv(name)
		if !ok {
			err = fmt.Errorf("environment variable %s is not set", name)
		}
		return v
	})
	return out, err
}
