package web

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/health"
)

type checkView struct {
	Name string `json:"name"`
	config.Check
	Next   *time.Time     `json:"next,omitempty"`
	Result *health.Result `json:"result,omitempty"`
}

type channelView struct {
	Name string `json:"name"`
	config.Channel
}

func healthRoutes(mux *http.ServeMux, p *pools) {
	mux.HandleFunc("POST /api/health/check", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Conn string `json:"conn"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		if err := checkConn(ctx, in.Conn); err != nil { // before the shared pools
			fail(w, err)
			return
		}
		db, err := p.get(ctx, in.Conn)
		if err != nil {
			fail(w, err)
			return
		}
		rep, err := health.Check(ctx, db, health.DefaultLimits)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rep)
	})

	mux.HandleFunc("GET /api/health/state", func(w http.ResponseWriter, r *http.Request) {
		c, err := config.Load()
		if err != nil {
			fail(w, err)
			return
		}
		results, err := health.Results()
		if err != nil {
			fail(w, err)
			return
		}
		checks, channels := []checkView{}, []channelView{}
		for n, k := range c.Checks {
			v := checkView{Name: n, Check: k, Result: results[n]}
			if v.Result != nil && v.Result.Conn != k.Conn {
				v.Result = nil
			}
			if s, err := cron.ParseStandard(k.Schedule); k.Schedule != "" && err == nil {
				if t := s.Next(time.Now()); !t.IsZero() {
					v.Next = &t
				}
			}
			checks = append(checks, v)
		}
		for n, ch := range c.Channels {
			ch.Secret = "" // never goes to the browser
			channels = append(channels, channelView{n, ch})
		}
		slices.SortFunc(checks, func(a, b checkView) int { return cmp.Compare(a.Name, b.Name) })
		slices.SortFunc(channels, func(a, b channelView) int { return cmp.Compare(a.Name, b.Name) })
		writeJSON(w, http.StatusOK, map[string]any{"checks": checks, "channels": channels})
	})

	type ref struct {
		Name string `json:"name"`
	}
	mux.HandleFunc("POST /api/health/run", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if !readJSON(w, r, &in) {
			return
		}
		// Finish when the tab is closed: a message may already be on its way.
		res, err := health.Run(context.WithoutCancel(r.Context()), in.Name, false)
		if res == nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res) // with its own error fields
	})
	mux.HandleFunc("POST /api/health/save", func(w http.ResponseWriter, r *http.Request) {
		var in checkView
		if readJSON(w, r, &in) {
			reply(w, config.Update(func(c *config.Config) error {
				c.Checks[in.Name] = in.Check
				return nil
			}))
		}
	})
	mux.HandleFunc("POST /api/health/delete", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if !readJSON(w, r, &in) {
			return
		}
		err := config.Update(func(c *config.Config) error {
			delete(c.Checks, in.Name)
			return nil
		})
		if err == nil {
			err = health.Forget(in.Name)
		}
		reply(w, err)
	})
	mux.HandleFunc("POST /api/health/channel", func(w http.ResponseWriter, r *http.Request) {
		var in channelView
		if readJSON(w, r, &in) {
			reply(w, config.Update(func(c *config.Config) error {
				// An empty secret means unchanged. It is kept only for the same
				// server, so that the page cannot send it somewhere else.
				if old := c.Channels[in.Name]; in.Secret == "" && old.Type == in.Type && old.SMTP == in.SMTP && old.User == in.User {
					in.Secret = old.Secret
				}
				c.Channels[in.Name] = in.Channel
				return nil
			}))
		}
	})
	mux.HandleFunc("POST /api/health/channel/delete", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if readJSON(w, r, &in) {
			reply(w, config.Update(func(c *config.Config) error {
				delete(c.Channels, in.Name)
				return nil
			}))
		}
	})
	mux.HandleFunc("POST /api/health/channel/test", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if !readJSON(w, r, &in) {
			return
		}
		c, err := config.Load()
		if err == nil {
			err = health.SendTest(r.Context(), c.Channels[in.Name])
		}
		reply(w, err)
	})
}
