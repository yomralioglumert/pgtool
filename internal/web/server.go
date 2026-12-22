// Package web serves the browser UI and a small JSON API on top of engine.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"time"

	"github.com/yomralioglumert/pgtool/internal/auth"
	"github.com/yomralioglumert/pgtool/internal/backup"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/engine"
	"github.com/yomralioglumert/pgtool/internal/health"
)

//go:embed static
var static embed.FS

// Handler returns the HTTP handler. It is protected by accounts when acc is
// set, otherwise by password, otherwise it only answers on loopback.
func Handler(m *backup.Manager, password string, acc *accounts) http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.HandleFunc("POST /api/run", runHandler)
	mux.HandleFunc("POST /api/mask/suggest", suggestHandler)
	p := &pools{m: map[string]*poolEntry{}}
	connRoutes(mux, p)
	monitorRoutes(mux, p)
	migrateRoutes(mux)
	healthRoutes(mux, p)
	queryRoutes(mux)
	backupRoutes(mux, m)
	var h http.Handler
	if acc != nil {
		acc.routes(mux)
		h = acc.guard(mux)
	} else {
		mux.HandleFunc("GET /api/auth/state", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]bool{"accounts": false})
		})
		h = guard(mux, password)
	}
	// Health checks come from the container platform, without a login.
	outer := http.NewServeMux()
	outer.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	outer.Handle("/", h)
	return outer
}

// guard protects the API, which can use stored credentials. With a password it
// asks for basic auth. Without one only loopback host names are accepted, so a
// web site cannot reach the API by pointing its own domain at 127.0.0.1.
func guard(next http.Handler, password string) http.Handler {
	want := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if password != "" {
			_, pw, _ := r.BasicAuth()
			got := sha256.Sum256([]byte(pw))
			if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="pgtool"`)
				http.Error(w, "password required", http.StatusUnauthorized)
				return
			}
		} else if !isLoopback(r.Host) {
			http.Error(w, "open pgtool through localhost, or set PGTOOL_PASSWORD", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	if len(host) > 1 && host[0] == '[' {
		host = host[1 : len(host)-1]
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// readJSON decodes a request body, or answers with an error and returns false.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	// Reject cross-site form posts: browsers send this header with fetch().
	if r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false
	}
	note(r.Context(), b)
	return true
}

func runHandler(w http.ResponseWriter, r *http.Request) {
	var opt engine.Options
	if !readJSON(w, r, &opt) {
		return
	}
	if opt.Apply {
		if rq := requestOf(r.Context()); rq != nil {
			rq.event.Action = "sync"
		}
		if !can(r.Context(), auth.Editor) {
			forbid(w, auth.Editor)
			return
		}
	}
	for _, s := range []*string{&opt.From, &opt.To} {
		v, err := resolveConn(r.Context(), *s)
		if err != nil {
			fail(w, err)
			return
		}
		*s = v
	}
	if len(opt.Mask) > 0 {
		var err error
		if opt.MaskKey, err = config.MaskKey(); err != nil {
			fail(w, err)
			return
		}
	}
	var logs []string
	rep, err := engine.Run(r.Context(), opt, func(s string) { logs = append(logs, s) })
	resp := map[string]any{"report": rep, "log": logs}
	if err != nil {
		resp["error"] = err.Error()
		writeJSON(w, http.StatusUnprocessableEntity, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func suggestHandler(w http.ResponseWriter, r *http.Request) {
	var in struct {
		From string `json:"from"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	conn, err := resolveConn(r.Context(), in.From)
	if err != nil {
		fail(w, err)
		return
	}
	rules, err := engine.SuggestMask(r.Context(), conn)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Serve runs the UI and the backup scheduler until ctx is cancelled. With
// login, or on an address other computers can reach, people sign in with user
// accounts, unless one shared password is set.
func Serve(ctx context.Context, addr, password string, login bool, log func(string)) error {
	if login && password != "" {
		return errors.New("user accounts and PGTOOL_PASSWORD cannot be used together: unset one")
	}
	if err := config.EncryptSaved(); err != nil {
		return err
	}
	// Listen first: a second pgtool on the same port must not start a
	// second scheduler.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	var acc *accounts
	if login || password == "" && !isLoopback(addr) {
		if acc, err = openAccounts(log); err != nil {
			ln.Close()
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := backup.NewManager(ctx, log)
	srv := &http.Server{Handler: Handler(m, password, acc), ReadHeaderTimeout: 10 * time.Second}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	go m.Schedule()
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		health.NewScheduler(log).Loop(ctx)
	}()
	log("pgtool web UI on http://" + ln.Addr().String())
	err = srv.Serve(ln)
	cancel()
	<-stopped
	m.Wait()
	<-healthDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
