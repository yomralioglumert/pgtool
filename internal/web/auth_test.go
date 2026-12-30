package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yomralioglumert/pgtool/internal/auth"
	"github.com/yomralioglumert/pgtool/internal/backup"
	"github.com/yomralioglumert/pgtool/internal/config"
)

const pw = "correct horse"

type server struct {
	*httptest.Server
	t   *testing.T
	acc *accounts
	dir string
}

func start(t *testing.T) *server {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PGTOOL_CONFIG", filepath.Join(dir, "config.json"))
	t.Setenv("PGTOOL_KEYCHAIN", "off")
	acc, err := openAccounts(func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(Handler(backup.NewManager(context.Background(), func(string) {}), "", acc))
	t.Cleanup(s.Close)
	return &server{s, t, acc, dir}
}

type client struct {
	*http.Client
	s *server
}

func (s *server) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, s}
}

func (c *client) do(method, path, body string, header ...string) (int, string) {
	c.s.t.Helper()
	req, _ := http.NewRequest(method, c.s.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	r, err := c.Do(req)
	if err != nil {
		c.s.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

func (c *client) want(code int, method, path, body string, header ...string) string {
	c.s.t.Helper()
	got, b := c.do(method, path, body, header...)
	if got != code {
		c.s.t.Errorf("%s %s: got %d, want %d: %s", method, path, got, code, b)
	}
	return b
}

func (s *server) as(name string, role auth.Role) *client {
	s.t.Helper()
	if err := s.acc.store.Add(name, pw, role); err != nil {
		s.t.Fatal(err)
	}
	c := s.client()
	c.want(200, "POST", "/api/auth/login", `{"name":"`+name+`","password":"`+pw+`"}`)
	return c
}

func TestSetup(t *testing.T) {
	s := start(t)
	c := s.client()
	c.want(200, "GET", "/healthz", "")
	c.want(200, "GET", "/login.html", "")
	c.want(200, "GET", "/icon.svg", "")
	c.want(200, "GET", "/fonts/atkinson-next-latin.woff2", "")
	c.want(303, "GET", "/", "")
	c.want(401, "GET", "/api/connections", "")
	c.want(422, "POST", "/api/auth/setup", `{"name":"root","password":"`+pw+`","code":"guess"}`)
	c.want(200, "POST", "/api/auth/setup", `{"name":"root","password":"`+pw+`","code":"`+s.acc.setupCode+`"}`)
	c.want(200, "GET", "/", "")
	c.want(200, "GET", "/api/users", "")
	s.client().want(422, "POST", "/api/auth/setup", `{"name":"x","password":"`+pw+`","code":"`+s.acc.setupCode+`"}`)
	c.want(200, "POST", "/api/auth/logout", `{}`)
	c.want(401, "GET", "/api/users", "")
}

func TestAdminFromEnv(t *testing.T) {
	t.Setenv("PGTOOL_ADMIN_PASSWORD", pw)
	s := start(t)
	if s.acc.setupCode != "" {
		t.Error("setup is still open")
	}
	s.client().want(200, "POST", "/api/auth/login", `{"name":"admin","password":"`+pw+`"}`)
}

func TestRoles(t *testing.T) {
	s := start(t)
	admin, editor, viewer := s.as("root", auth.Admin), s.as("ed", auth.Editor), s.as("vic", auth.Viewer)
	admin.want(200, "POST", "/api/connections/save", `{"name":"db","params":{"host":"127.0.0.1","port":"1"},"password":"hunter2"}`)

	// 422 means the call was allowed and then failed on its input.
	for path, want := range map[string][3]int{ // admin, editor, viewer
		"/api/connections/save":    {422, 403, 403},
		"/api/backup/storage":      {422, 403, 403},
		"/api/users/add":           {422, 403, 403},
		"/api/health/channel":      {422, 403, 403},
		"/api/health/channel/test": {422, 403, 403},
		"/api/health/save":         {422, 422, 403},
		"/api/health/check":        {422, 422, 422},
		"/api/backup/job":          {422, 422, 403},
		"/api/backup/run":          {422, 422, 403},
		"/api/backup/restore":      {422, 422, 403},
		"/api/migrate/up":          {422, 422, 403},
		"/api/monitor/stop":        {422, 422, 403},
		"/api/query/run":           {422, 422, 403},
		"/api/query/export":        {422, 422, 403},
		"/api/monitor/live":        {422, 422, 422},
		"/api/some/new/feature":    {405, 403, 403}, // unlisted: admins only
	} {
		for i, c := range []*client{admin, editor, viewer} {
			if got, b := c.do("POST", path, `{"name":"","conn":"@nope"}`); got != want[i] {
				t.Errorf("%s as user %d: got %d, want %d: %s", path, i, got, want[i], b)
			}
		}
	}

	viewer.want(403, "POST", "/api/run", `{"from":"@db","to":"@db","schema":true,"apply":true}`)
	if b := viewer.want(422, "POST", "/api/run", `{"from":"@db","to":"@db","schema":true}`); strings.Contains(b, "role") {
		t.Error("a viewer cannot compare:", b)
	}

	// Connection strings reach any host, so only admins may type them.
	raw := `postgres://u:topsecret@127.0.0.1:1/x`
	for path, body := range map[string]string{
		"/api/run":            `{"from":"` + raw + `","to":"@db","schema":true}`,
		"/api/mask/suggest":   `{"from":"` + raw + `"}`,
		"/api/health/check":   `{"conn":"` + raw + `"}`,
		"/api/monitor/live":   `{"conn":"` + raw + `"}`,
		"/api/query/schema":   `{"conn":"` + raw + `"}`,
		"/api/migrate/status": `{"conn":"` + raw + `"}`,
		"/api/backup/job":     `{"name":"j","url":"` + raw + `"}`,
		"/api/backup/restore": `{"name":"j","file":"f","to":"` + raw + `"}`,
	} {
		if b := editor.want(422, "POST", path, body); !strings.Contains(b, "only admins") {
			t.Errorf("%s took a connection string from an editor: %s", path, b)
		}
		if _, b := admin.do("POST", path, body); strings.Contains(b, "only admins") {
			t.Errorf("%s refused an admin: %s", path, b)
		}
	}

	log := admin.want(200, "GET", "/api/audit", "")
	for _, secret := range []string{"hunter2", "topsecret", pw} {
		if strings.Contains(log, secret) {
			t.Errorf("the audit log contains %q", secret)
		}
	}
	var es []auth.Event
	json.Unmarshal([]byte(log), &es)
	found := false
	for _, e := range es {
		found = found || e.User == "vic" && e.Action == "sync" && e.Detail == "from=@db to=@db" && strings.Contains(e.Error, "editor")
	}
	if !found {
		t.Errorf("the refused sync is not in the log: %s", log)
	}

	s.acc.store.SetRole("ed", auth.Viewer)
	editor.want(403, "POST", "/api/backup/run", `{"name":"x"}`)
	s.acc.store.Remove("vic")
	viewer.want(401, "GET", "/api/connections", "")
}

func TestConnectionForm(t *testing.T) {
	s := start(t)
	c, viewer := s.as("root", auth.Admin), s.as("vic", auth.Viewer)
	ssh := `"params":{"host":"127.0.0.1","port":"1","ssh_host":"127.0.0.1","ssh_port":"1","ssh_user":"u","ssh_password":"INPARAMS"}`
	c.want(200, "POST", "/api/connections/save", `{"name":"db",`+ssh+`,"password":"DBPASS","ssh_auth":"text","ssh_private_key":"KEYTEXT","ssh_password":"PHRASE"}`)
	list := viewer.want(200, "GET", "/api/connections", "")
	for _, secret := range []string{"DBPASS", "KEYTEXT", "PHRASE", "INPARAMS"} {
		if strings.Contains(list, secret) {
			t.Errorf("%s went to the browser: %s", secret, list)
		}
	}
	saved := func() config.Connection {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Connections["db"]
	}
	c.want(200, "POST", "/api/connections/save", `{"name":"db",`+ssh+`,"ssh_auth":"text"}`)
	if v := saved(); v.SSHKey != "KEYTEXT" || v.SSHPassword != "PHRASE" || v.Password != "DBPASS" {
		t.Errorf("saving without typing lost a secret: %+v", v)
	}
	c.want(200, "POST", "/api/connections/save", `{"name":"db",`+ssh+`,"ssh_auth":"agent"}`)
	if v := saved(); v.SSHKey+v.SSHPassword != "" {
		t.Errorf("unused secrets stay: %+v", v)
	}

	// A test that fails is an answer with steps, and is in the audit log.
	b := c.want(200, "POST", "/api/connections/test", `{"name":"","params":{"host":"127.0.0.1","port":"1"}}`)
	if !strings.Contains(b, `"ok":false`) || !strings.Contains(b, "Nothing accepts connections at 127.0.0.1:1") {
		t.Error(b)
	}
	if log := c.want(200, "GET", "/api/audit", ""); !strings.Contains(log, "Nothing accepts connections") {
		t.Error("the failed test is not in the log")
	}
	viewer.want(403, "POST", "/api/connections/test", `{"name":"db"}`)
}

func TestCrossSite(t *testing.T) {
	s := start(t)
	c := s.as("root", auth.Admin)
	c.want(403, "POST", "/api/users/add", `{"name":"evil","password":"`+pw+`","role":"admin"}`, "Sec-Fetch-Site", "cross-site")
	c.want(200, "POST", "/api/users/add", `{"name":"good","password":"`+pw+`","role":"viewer"}`, "Sec-Fetch-Site", "same-origin")
}

func TestMigrationsStayInFolder(t *testing.T) {
	s := start(t)
	c := s.as("root", auth.Admin)
	c.want(200, "POST", "/api/connections/save", `{"name":"db","params":{"host":"127.0.0.1","port":"1"}}`)
	c.want(200, "POST", "/api/migrate/new", `{"conn":"@db","name":"first","dir":"app"}`)
	if m, _ := filepath.Glob(filepath.Join(s.dir, "migrations", "app", "*.sql")); len(m) != 1 {
		t.Errorf("files: %v", m)
	}
	for _, dir := range []string{"/etc", "../x", "a/../../x"} {
		if b := c.want(422, "POST", "/api/migrate/new", `{"conn":"@db","name":"x","dir":"`+dir+`"}`); !strings.Contains(b, "must be inside") {
			t.Errorf("%s: %s", dir, b)
		}
	}
}

func TestAddr(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.1:99"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 1.2.3.4")
	a := &accounts{}
	if got := a.addr(r); got != "10.0.0.1" {
		t.Error("the header was trusted:", got)
	}
	a.trustProxy = true
	if got := a.addr(r); got != "1.2.3.4" {
		t.Error(got)
	}
}

// Without accounts everything works as before, on this computer only.
func TestLocal(t *testing.T) {
	t.Setenv("PGTOOL_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	s := httptest.NewServer(Handler(backup.NewManager(context.Background(), func(string) {}), "", nil))
	defer s.Close()
	c := (&server{Server: s, t: t}).client()
	if b := c.want(200, "GET", "/api/auth/state", ""); !strings.Contains(b, `"accounts":false`) {
		t.Error(b)
	}
	c.want(200, "GET", "/api/connections", "")
	c.want(200, "GET", "/api/query/history", "")
	req := httptest.NewRequest("GET", "/api/connections", nil)
	req.Host = "evil.example"
	w := httptest.NewRecorder()
	Handler(backup.NewManager(context.Background(), func(string) {}), "", nil).ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Error(w.Code)
	}
	if _, err := os.Stat(os.Getenv("PGTOOL_CONFIG")); err == nil {
		t.Error("reading wrote a config file")
	}
}
