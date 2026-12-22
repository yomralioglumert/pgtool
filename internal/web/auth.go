package web

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yomralioglumert/pgtool/internal/auth"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
	"github.com/yomralioglumert/pgtool/internal/query"
)

const cookieName = "pgtool_session"

// accounts protects the UI with user accounts, roles and an audit log.
type accounts struct {
	store      *auth.Store
	audit      *auth.Audit
	log        func(string)
	setupCode  string // typed by whoever creates the first account
	trustProxy bool   // take client addresses from X-Forwarded-For
	origin     *http.CrossOriginProtection
}

// openAccounts prepares accounts next to the config file. The first admin
// comes from PGTOOL_ADMIN_USER and PGTOOL_ADMIN_PASSWORD, or is created in the
// browser with a code from the log, so that a stranger who finds a new
// server first cannot take it.
func openAccounts(log func(string)) (*accounts, error) {
	p, err := config.Path()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(p)
	st, err := auth.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open user accounts: %w", err)
	}
	a := &accounts{store: st, audit: auth.NewAudit(filepath.Join(dir, "audit.jsonl")), log: log,
		trustProxy: os.Getenv("PGTOOL_TRUST_PROXY") == "true", origin: http.NewCrossOriginProtection()}
	us, err := st.Users()
	if err != nil || len(us) > 0 {
		return a, err
	}
	if pw := os.Getenv("PGTOOL_ADMIN_PASSWORD"); pw != "" {
		name := cmp.Or(os.Getenv("PGTOOL_ADMIN_USER"), "admin")
		if err := st.AddFirst(name, pw); err != nil {
			return nil, fmt.Errorf("create the first admin from PGTOOL_ADMIN_PASSWORD: %w", err)
		}
		log("created the first admin: " + name)
		return a, nil
	}
	a.setupCode = rand.Text()
	log("no accounts yet, open the web UI and create the first admin with this setup code: " + a.setupCode)
	return a, nil
}

// rule says who may call an API path and what the audit log calls it. Calls
// without an action are not logged.
type rule struct {
	role   auth.Role
	action string
}

// rules lists every path that is not for admins only: a path missing here
// needs an admin and is logged, so a forgotten entry fails safe.
var rules = map[string]rule{
	"/api/connections":       {role: auth.Viewer},
	"/api/connections/parse": {role: auth.Admin},
	"/api/connections/test":  {auth.Admin, "connection.test"},
	"/api/connections/save":  {auth.Admin, "connection.save"},
	"/api/connections/delete": {auth.Admin,
		"connection.delete"},

	"/api/run":          {role: auth.Viewer}, // apply needs an editor, see runHandler
	"/api/mask/suggest": {role: auth.Viewer},

	"/api/monitor/live":    {role: auth.Viewer},
	"/api/monitor/slow":    {role: auth.Viewer},
	"/api/monitor/tables":  {role: auth.Viewer},
	"/api/monitor/indexes": {role: auth.Viewer},
	"/api/monitor/stop":    {auth.Editor, "session.stop"},

	"/api/health/check":  {role: auth.Viewer},
	"/api/health/state":  {role: auth.Viewer},
	"/api/health/run":    {auth.Editor, "health.run"},
	"/api/health/save":   {auth.Editor, "health.check.save"},
	"/api/health/delete": {auth.Editor, "health.check.delete"},
	// Channels make the server connect to any host, like connections.
	"/api/health/channel":        {auth.Admin, "channel.save"},
	"/api/health/channel/delete": {auth.Admin, "channel.delete"},
	"/api/health/channel/test":   {auth.Admin, "channel.test"},

	"/api/migrate/status": {role: auth.Viewer},
	"/api/migrate/new":    {auth.Editor, "migration.create"},
	"/api/migrate/up":     {auth.Editor, "migration.apply"},
	"/api/migrate/down":   {auth.Editor, "migration.undo"},
	"/api/migrate/mark":   {auth.Editor, "migration.mark"},

	// Viewers get no SQL: a read only session can be switched back to writing
	// by the query itself, so it is a guard rail and not a permission.
	"/api/query/run":           {auth.Editor, "query.run"},
	"/api/query/export":        {auth.Editor, "query.export"},
	"/api/query/schema":        {role: auth.Editor},
	"/api/query/history":       {role: auth.Editor},
	"/api/query/history/clear": {role: auth.Editor},

	"/api/backup/state":          {role: auth.Viewer},
	"/api/backup/files":          {role: auth.Viewer},
	"/api/backup/job":            {auth.Editor, "backup.job.save"},
	"/api/backup/job/delete":     {auth.Editor, "backup.job.delete"},
	"/api/backup/run":            {auth.Editor, "backup.run"},
	"/api/backup/cancel":         {auth.Editor, "backup.cancel"},
	"/api/backup/restore":        {auth.Editor, "backup.restore"},
	"/api/backup/storage":        {auth.Admin, "storage.save"},
	"/api/backup/storage/delete": {auth.Admin, "storage.delete"},

	"/api/auth/logout":   {auth.Viewer, "logout"},
	"/api/auth/password": {auth.Viewer, "password.change"},

	"/api/users":          {role: auth.Admin},
	"/api/users/add":      {auth.Admin, "user.add"},
	"/api/users/role":     {auth.Admin, "user.role"},
	"/api/users/password": {auth.Admin, "user.password"},
	"/api/users/delete":   {auth.Admin, "user.delete"},
	"/api/audit":          {role: auth.Admin},
}

// public paths work without a login.
var public = map[string]bool{
	"/login.html": true, "/style.css": true, "/common.js": true, "/icon.svg": true,
	"/fonts/atkinson-next-latin.woff2": true, "/fonts/atkinson-next-latin-ext.woff2": true,
	"/fonts/atkinson-mono-latin.woff2": true, "/fonts/atkinson-mono-latin-ext.woff2": true,
	"/api/auth/state": true, "/api/auth/login": true, "/api/auth/setup": true,
}

// request is what the guard knows about the current request.
type request struct {
	user  *auth.User
	event auth.Event
}

type ctxKey struct{}

func requestOf(ctx context.Context) *request {
	r, _ := ctx.Value(ctxKey{}).(*request)
	return r
}

// can reports whether the user has a role. Without accounts everybody who
// passed the guard may do everything.
func can(ctx context.Context, role auth.Role) bool {
	r := requestOf(ctx)
	return r == nil || r.user != nil && r.user.Role.Can(role)
}

func userName(ctx context.Context) string {
	if r := requestOf(ctx); r != nil && r.user != nil {
		return r.user.Name
	}
	return ""
}

var errConnString = errors.New("only admins can use a connection string: choose a saved connection")

// checkConn keeps connection strings for admins. They can point the server at
// any host in its network and name files on its disk.
func checkConn(ctx context.Context, s string) error {
	if strings.HasPrefix(strings.TrimSpace(s), "@") || can(ctx, auth.Admin) {
		return nil
	}
	return errConnString
}

// resolveConn is config.ResolveConn for a connection chosen in the browser.
func resolveConn(ctx context.Context, s string) (string, error) {
	if err := checkConn(ctx, s); err != nil {
		return "", err
	}
	return config.ResolveConn(s)
}

// recorder remembers how a request ended, for the audit log.
type recorder struct {
	http.ResponseWriter
	code int
	body bytes.Buffer // the start of an error response
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	if r.code >= 400 && r.body.Len() < 4<<10 {
		r.body.Write(b[:min(len(b), 4<<10)])
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) error() string {
	if r.code < 400 {
		return ""
	}
	var e struct {
		Error string `json:"error"`
	}
	json.Unmarshal(r.body.Bytes(), &e)
	return cmp.Or(e.Error, strings.TrimSpace(r.body.String()), http.StatusText(r.code))
}

func (a *accounts) addr(r *http.Request) string {
	if a.trustProxy {
		// The proxy in front appends the address it saw; the ones before it
		// come from the client and can be made up.
		if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
			hops := strings.Split(v[len(v)-1], ",")
			if ip := strings.TrimSpace(hops[len(hops)-1]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *accounts) record(e auth.Event) {
	e.Time = time.Now().UTC()
	line := fmt.Sprintf("audit user=%q addr=%s action=%s", e.User, e.Addr, e.Action)
	if e.Detail != "" {
		line += fmt.Sprintf(" detail=%q", e.Detail)
	}
	if e.Error != "" {
		line += fmt.Sprintf(" error=%q", e.Error)
	}
	a.log(line)
	if err := a.audit.Add(e); err != nil {
		a.log("the audit log cannot be written: " + err.Error())
	}
}

func (a *accounts) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := a.origin.Check(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")

		u, err := a.store.Session(token(r))
		if err != nil {
			fail(w, err)
			return
		}
		rq := &request{user: u, event: auth.Event{Addr: a.addr(r)}}
		if u != nil {
			rq.event.User = u.Name
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, rq))
		if public[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		api := strings.HasPrefix(r.URL.Path, "/api/")
		if api {
			h.Set("Cache-Control", "no-store")
		}
		if u == nil {
			if api {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in first"})
			} else {
				http.Redirect(w, r, "/login.html", http.StatusSeeOther)
			}
			return
		}
		if !api {
			next.ServeHTTP(w, r)
			return
		}
		ru, ok := rules[r.URL.Path]
		if !ok {
			ru = rule{auth.Admin, strings.TrimPrefix(r.URL.Path, "/api/")}
		}
		rec := &recorder{ResponseWriter: w}
		rq.event.Action = ru.action
		defer func() {
			if rq.event.Action == "" {
				return
			}
			p := recover()
			rq.event.Error = cmp.Or(rq.event.Error, rec.error())
			if p != nil {
				rq.event.Error = cmp.Or(rq.event.Error, "stopped half way")
			}
			a.record(rq.event)
			if p != nil {
				panic(p)
			}
		}()
		if !u.Role.Can(ru.role) {
			forbid(rec, ru.role)
			return
		}
		next.ServeHTTP(rec, r)
	})
}

func forbid(w http.ResponseWriter, need auth.Role) {
	writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("this needs the %s role", need)})
}

// note adds what a request is about to its audit event. Only known fields are
// taken, so passwords never get there.
func note(ctx context.Context, body []byte) {
	rq := requestOf(ctx)
	if rq == nil {
		return
	}
	var in map[string]any
	if json.Unmarshal(body, &in) != nil {
		return
	}
	var out []string
	for _, k := range []string{"name", "role", "conn", "from", "to", "url", "storage", "file", "new_db", "dir", "version", "pid", "sql"} {
		var v string
		switch x := in[k].(type) {
		case string:
			v = x
		case float64:
			v = fmt.Sprint(int64(x))
		}
		if v == "" {
			continue
		}
		switch k {
		case "conn", "from", "to", "url":
			if !strings.HasPrefix(strings.TrimSpace(v), "@") {
				ci, err := pg.ParseConninfo(v)
				if err != nil {
					v = "(connection string)"
				} else {
					v = ci.Display()
				}
			}
		case "sql":
			if query.Sensitive(v) {
				v = "(may contain a password)"
			} else if len(v) > 2000 {
				v = strings.ToValidUTF8(v[:2000], "") + "…"
			}
		}
		out = append(out, k+"="+v)
	}
	for _, k := range []string{"write", "overwrite", "terminate", "drop", "delete"} {
		if in[k] == true {
			out = append(out, k)
		}
	}
	rq.event.Detail = strings.Join(out, " ")
}

func token(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

func setCookie(w http.ResponseWriter, r *http.Request, value string, age time.Duration) {
	maxAge := int(age.Seconds())
	if value == "" {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

func (a *accounts) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/state", func(w http.ResponseWriter, r *http.Request) {
		us, err := a.store.Users()
		if err != nil {
			fail(w, err)
			return
		}
		resp := map[string]any{"accounts": true, "setup": len(us) == 0}
		if u := requestOf(r.Context()).user; u != nil {
			resp["user"], resp["role"] = u.Name, u.Role
		}
		writeJSON(w, http.StatusOK, resp)
	})

	type login struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	signIn := func(w http.ResponseWriter, r *http.Request, in login) {
		e := requestOf(r.Context()).event
		e.User, e.Action = in.Name[:min(len(in.Name), 100)], "login"
		t, u, err := a.store.Login(in.Name, in.Password, e.Addr)
		if err != nil {
			e.Error = err.Error()
			a.record(e)
			code := http.StatusUnprocessableEntity
			switch {
			case errors.Is(err, auth.ErrLogin):
				code = http.StatusUnauthorized
			case errors.Is(err, auth.ErrTooMany):
				code = http.StatusTooManyRequests
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		e.User = u.Name
		a.record(e)
		setCookie(w, r, t, auth.SessionAge)
		writeJSON(w, http.StatusOK, struct{}{})
	}
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var in login
		if readJSON(w, r, &in) {
			signIn(w, r, in)
		}
	})
	mux.HandleFunc("POST /api/auth/setup", func(w http.ResponseWriter, r *http.Request) {
		var in login
		if !readJSON(w, r, &in) {
			return
		}
		if a.setupCode == "" {
			fail(w, auth.ErrSetup)
			return
		}
		if !auth.SameCode(strings.TrimSpace(in.Code), a.setupCode) {
			fail(w, errors.New("wrong setup code: it is in the server's log"))
			return
		}
		if err := a.store.AddFirst(in.Name, in.Password); err != nil {
			fail(w, err)
			return
		}
		e := requestOf(r.Context()).event
		e.User, e.Action = in.Name, "setup"
		a.record(e)
		signIn(w, r, in)
	})
	mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		var in struct{}
		if readJSON(w, r, &in) {
			setCookie(w, r, "", 0)
			reply(w, a.store.Logout(token(r)))
		}
	})
	mux.HandleFunc("POST /api/auth/password", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Old string `json:"old"`
			New string `json:"new"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		rq := requestOf(r.Context())
		if _, err := a.store.Check(rq.user.Name, in.Old, rq.event.Addr); err != nil {
			if errors.Is(err, auth.ErrLogin) {
				err = errors.New("the current password is wrong")
			}
			fail(w, err)
			return
		}
		reply(w, a.store.SetPassword(rq.user.Name, in.New, token(r)))
	})

	type userView struct {
		Name    string    `json:"name"`
		Role    auth.Role `json:"role"`
		Created time.Time `json:"created"`
	}
	mux.HandleFunc("GET /api/users", func(w http.ResponseWriter, r *http.Request) {
		us, err := a.store.Users()
		if err != nil {
			fail(w, err)
			return
		}
		out := []userView{}
		for _, u := range us {
			out = append(out, userView{u.Name, u.Role, u.Created})
		}
		writeJSON(w, http.StatusOK, out)
	})
	manage := func(path string, fn func(name, password string, role auth.Role) error) {
		mux.HandleFunc("POST /api/users/"+path, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Name     string    `json:"name"`
				Password string    `json:"password"`
				Role     auth.Role `json:"role"`
			}
			if readJSON(w, r, &in) {
				reply(w, fn(in.Name, in.Password, in.Role))
			}
		})
	}
	manage("add", a.store.Add)
	manage("role", func(name, _ string, role auth.Role) error { return a.store.SetRole(name, role) })
	manage("password", func(name, pw string, _ auth.Role) error { return a.store.SetPassword(name, pw, "") })
	manage("delete", func(name, _ string, _ auth.Role) error { return a.store.Remove(name) })

	mux.HandleFunc("GET /api/audit", func(w http.ResponseWriter, r *http.Request) {
		es, err := a.audit.Recent()
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, es)
	})
}
