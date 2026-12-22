package auth

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pw = "correct horse"

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRoles(t *testing.T) {
	if !Admin.Can(Editor) || !Editor.Can(Viewer) || Viewer.Can(Editor) || Role("").Can(Viewer) || Role("x").Can("") {
		t.Error("wrong role order")
	}
}

func TestAccounts(t *testing.T) {
	s, dir := open(t)
	if err := s.AddFirst("root", "short"); err == nil {
		t.Error("a short password was accepted")
	}
	must(t, s.AddFirst("root", pw))
	if err := s.AddFirst("second", pw); !errors.Is(err, ErrSetup) {
		t.Errorf("a second first admin: %v", err)
	}
	must(t, s.Add("Ann@example.com", pw, Viewer))
	if s.Add("ann@example.com", pw, Viewer) == nil {
		t.Error("names must be unique whatever their case")
	}
	if s.Add("bob", pw, "owner") == nil {
		t.Error("an unknown role was accepted")
	}
	if s.SetRole("root", Editor) == nil || s.Remove("root") == nil {
		t.Error("the last admin must stay")
	}

	tok, _, err := s.Login("ann@EXAMPLE.com", pw, "1.1.1.1")
	must(t, err)
	if u, _ := s.Session(tok); u == nil || u.Name != "Ann@example.com" || u.Role != Viewer {
		t.Fatalf("session: %+v", u)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "auth.json"))
	if strings.Contains(string(raw), tok) || strings.Contains(string(raw), pw) {
		t.Error("the file holds a usable secret")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "auth.json")); fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v", fi.Mode())
	}

	// A second store on the same folder is what the command line uses.
	cli, err := Open(dir)
	must(t, err)
	must(t, cli.SetRole("ann@example.com", Editor))
	if u, _ := s.Session(tok); u.Role != Editor {
		t.Error("the new role is not used at once")
	}
	other, _, err := s.Login("ann@example.com", pw, "1.1.1.1")
	must(t, err)
	must(t, s.SetPassword("ann@example.com", "another password", tok))
	if u, _ := s.Session(other); u != nil {
		t.Error("other sessions must end when the password changes")
	}
	if u, _ := s.Session(tok); u == nil {
		t.Error("the session that changed the password must stay")
	}
	must(t, s.Logout(tok))
	if u, _ := s.Session(tok); u != nil {
		t.Error("still signed in after logout")
	}
	tok, _, err = s.Login("ann@example.com", "another password", "1.1.1.1")
	must(t, err)
	must(t, s.Remove("ann@example.com"))
	if u, _ := s.Session(tok); u != nil {
		t.Error("a removed user is still signed in")
	}
}

func TestLoginLimit(t *testing.T) {
	s, _ := open(t)
	must(t, s.AddFirst("root", pw))
	for range maxTries {
		if _, _, err := s.Login("root", "wrong", "6.6.6.6"); !errors.Is(err, ErrLogin) {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Login("root", pw, "6.6.6.6"); !errors.Is(err, ErrTooMany) {
		t.Errorf("guessing is not limited: %v", err)
	}
	if _, _, err := s.Login("root", pw, "1.1.1.1"); err != nil {
		t.Errorf("the real user is locked out: %v", err)
	}
	if _, _, err := s.Login("nobody", pw, "1.1.1.1"); !errors.Is(err, ErrLogin) {
		t.Errorf("unknown user: %v", err)
	}
}

func TestAudit(t *testing.T) {
	a := NewAudit(filepath.Join(t.TempDir(), "audit.jsonl"))
	if es, err := a.Recent(); err != nil || len(es) != 0 {
		t.Fatal(es, err)
	}
	for _, x := range []string{"one", "two"} {
		must(t, a.Add(Event{Action: x}))
	}
	must(t, os.Rename(a.path, a.path+".1"))
	must(t, a.Add(Event{Action: "three"}))
	es, err := a.Recent()
	must(t, err)
	if len(es) != 3 || es[0].Action != "three" || es[2].Action != "one" {
		t.Errorf("%+v", es)
	}
}
