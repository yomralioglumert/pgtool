// Package auth keeps the web UI's user accounts, sessions and audit log in
// files next to the config, so a server needs no database of its own.
package auth

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Role is what a user may do. Each role includes the ones before it.
type Role string

const (
	Viewer Role = "viewer" // looks at things, changes nothing, runs no SQL
	Editor Role = "editor" // works with the connections an admin saved
	Admin  Role = "admin"  // also manages connections, storages and users
)

var levels = map[Role]int{Viewer: 1, Editor: 2, Admin: 3}

// Can reports whether r includes need. An unknown role can do nothing.
func (r Role) Can(need Role) bool { return levels[r] > 0 && levels[r] >= levels[need] }

type User struct {
	Name    string    `json:"name"`
	Role    Role      `json:"role"`
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
}

type session struct {
	User    string    `json:"user"`
	Expires time.Time `json:"expires"`
}

type data struct {
	Users    []User             `json:"users"`
	Sessions map[string]session `json:"sessions"` // by SHA-256 of the token
}

func (d *data) find(name string) *User {
	for i := range d.Users {
		if strings.EqualFold(d.Users[i].Name, name) {
			return &d.Users[i]
		}
	}
	return nil
}

func (d *data) endSessions(name, keep string) {
	for k, s := range d.Sessions {
		if s.User == name && k != keep {
			delete(d.Sessions, k)
		}
	}
}

const (
	// SessionAge is how long a login lasts.
	SessionAge = 7 * 24 * time.Hour

	minPassword = 10
	maxPassword = 72 // bcrypt ignores what comes after

	maxTries  = 5
	tryWindow = time.Minute
)

var (
	ErrLogin   = errors.New("wrong user name or password")
	ErrTooMany = errors.New("too many failed logins, wait a minute and try again")
	ErrSetup   = errors.New("the first account already exists, sign in instead")
	nameRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,99}$`)
)

// Store reads its file on every call, so accounts changed on the command line
// work at once in a running server.
type Store struct {
	path string
	mu   sync.Mutex

	hashing chan struct{} // bounds the CPU that logins can use
	dummy   []byte

	tryMu sync.Mutex
	tries map[string]*attempts
}

type attempts struct {
	n     int
	reset time.Time
}

// Open uses auth.json in dir, which it creates when needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dummy, err := bcrypt.GenerateFromPassword([]byte(rand.Text()), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "auth.json"), hashing: make(chan struct{}, 2), dummy: dummy, tries: map[string]*attempts{}}
	// Fail at start, not at the first login, when the folder is read only.
	return s, s.update(func(*data) error { return nil })
}

func (s *Store) load() (*data, error) {
	d := &data{}
	b, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, d); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
	}
	if d.Sessions == nil {
		d.Sessions = map[string]session{}
	}
	return d, nil
}

func (s *Store) update(fn func(*data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return err
	}
	if err := fn(d); err != nil {
		return err
	}
	for k, v := range d.Sessions {
		if time.Now().After(v.Expires) {
			delete(d.Sessions, k)
		}
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".auth-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

// Users returns all accounts, by name.
func (s *Store) Users() ([]User, error) {
	d, err := s.load()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(d.Users, func(a, b User) int { return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return d.Users, nil
}

func (s *Store) hash(password string) (string, error) {
	if len([]rune(password)) < minPassword {
		return "", fmt.Errorf("the password needs at least %d characters", minPassword)
	}
	if len(password) > maxPassword {
		return "", fmt.Errorf("the password can be at most %d bytes long", maxPassword)
	}
	s.hashing <- struct{}{}
	defer func() { <-s.hashing }()
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(b), err
}

func (s *Store) verify(hash []byte, password string) bool {
	s.hashing <- struct{}{}
	defer func() { <-s.hashing }()
	return bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil
}

func (s *Store) add(name, password string, role Role, first bool) error {
	if !nameRe.MatchString(name) {
		return errors.New("user name: use letters, digits and . _ @ + -")
	}
	if levels[role] == 0 {
		return fmt.Errorf("role must be %s, %s or %s, got %q", Admin, Editor, Viewer, role)
	}
	h, err := s.hash(password)
	if err != nil {
		return err
	}
	return s.update(func(d *data) error {
		if first && len(d.Users) > 0 {
			return ErrSetup
		}
		if d.find(name) != nil {
			return fmt.Errorf("user %s already exists", name)
		}
		d.Users = append(d.Users, User{Name: name, Role: role, Hash: h, Created: time.Now().UTC()})
		return nil
	})
}

// Add creates an account.
func (s *Store) Add(name, password string, role Role) error {
	return s.add(name, password, role, false)
}

// AddFirst creates the first admin and fails when any account exists.
func (s *Store) AddFirst(name, password string) error { return s.add(name, password, Admin, true) }

func (s *Store) change(name string, fn func(*data, *User) error) error {
	return s.update(func(d *data) error {
		u := d.find(name)
		if u == nil {
			return fmt.Errorf("unknown user %q", name)
		}
		if err := fn(d, u); err != nil {
			return err
		}
		if !slices.ContainsFunc(d.Users, func(u User) bool { return u.Role == Admin }) {
			return errors.New("this is the last admin, make someone else an admin first")
		}
		return nil
	})
}

// SetRole changes what a user may do, from their next request on.
func (s *Store) SetRole(name string, role Role) error {
	if levels[role] == 0 {
		return fmt.Errorf("role must be %s, %s or %s, got %q", Admin, Editor, Viewer, role)
	}
	return s.change(name, func(_ *data, u *User) error { u.Role = role; return nil })
}

// SetPassword changes a password and signs the user out everywhere, except in
// the session whose token is keep.
func (s *Store) SetPassword(name, password, keep string) error {
	h, err := s.hash(password)
	if err != nil {
		return err
	}
	return s.change(name, func(d *data, u *User) error {
		u.Hash = h
		d.endSessions(u.Name, tokenKey(keep))
		return nil
	})
}

// Remove deletes an account and its sessions.
func (s *Store) Remove(name string) error {
	return s.change(name, func(d *data, u *User) error {
		n := u.Name
		d.endSessions(n, "")
		d.Users = slices.DeleteFunc(d.Users, func(u User) bool { return u.Name == n })
		return nil
	})
}

// Check verifies a password. Failures count per user name and address, so
// guessing is slow and cannot lock the real user out from elsewhere.
func (s *Store) Check(name, password, addr string) (*User, error) {
	key := strings.ToLower(name) + "\x00" + addr
	if !s.try(key) {
		return nil, ErrTooMany
	}
	d, err := s.load()
	if err != nil {
		return nil, err
	}
	u, hash := d.find(name), s.dummy
	if u != nil {
		hash = []byte(u.Hash)
	}
	// Unknown users take as long as known ones.
	if ok := s.verify(hash, password); !ok || u == nil {
		return nil, ErrLogin
	}
	s.tryMu.Lock()
	delete(s.tries, key)
	s.tryMu.Unlock()
	return u, nil
}

// try counts an attempt before the slow check, so parallel guesses count too.
func (s *Store) try(key string) bool {
	s.tryMu.Lock()
	defer s.tryMu.Unlock()
	now := time.Now()
	for k, a := range s.tries {
		if now.After(a.reset) {
			delete(s.tries, k)
		}
	}
	a := s.tries[key]
	if a == nil {
		a = &attempts{reset: now.Add(tryWindow)}
		s.tries[key] = a
	}
	a.n++
	return a.n <= maxTries
}

func tokenKey(token string) string {
	if token == "" {
		return ""
	}
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Login checks the password and starts a session. Only a hash of the token is
// stored.
func (s *Store) Login(name, password, addr string) (token string, u *User, err error) {
	if u, err = s.Check(name, password, addr); err != nil {
		return "", nil, err
	}
	token = rand.Text() + rand.Text()
	err = s.update(func(d *data) error {
		// The account may have changed while the password was checked.
		if now := d.find(name); now == nil || now.Hash != u.Hash {
			return ErrLogin
		}
		d.Sessions[tokenKey(token)] = session{User: u.Name, Expires: time.Now().Add(SessionAge).UTC()}
		return nil
	})
	return token, u, err
}

// Session returns the user a token belongs to, or nil.
func (s *Store) Session(token string) (*User, error) {
	if token == "" {
		return nil, nil
	}
	d, err := s.load()
	if err != nil {
		return nil, err
	}
	v, ok := d.Sessions[tokenKey(token)]
	if !ok || time.Now().After(v.Expires) {
		return nil, nil
	}
	return d.find(v.User), nil
}

// Logout ends a session.
func (s *Store) Logout(token string) error {
	return s.update(func(d *data) error {
		delete(d.Sessions, tokenKey(token))
		return nil
	})
}

// SameCode compares setup codes in constant time.
func SameCode(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}
