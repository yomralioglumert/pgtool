package web

import (
	"cmp"
	"maps"
	"net/http"
	"slices"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

type connView struct {
	Name        string            `json:"name"`
	Params      map[string]string `json:"params"`
	HasPassword bool              `json:"has_password"`
}

type connInput struct {
	Name     string            `json:"name"`
	Params   map[string]string `json:"params"`
	Password string            `json:"password"` // empty: keep the saved one
}

// merge returns the connection the form describes, with the saved password
// when none was typed.
func (in connInput) merge(c *config.Config) config.Connection {
	maps.DeleteFunc(in.Params, func(_, v string) bool { return v == "" })
	delete(in.Params, "password")
	return config.Connection{Params: in.Params, Password: cmp.Or(in.Password, c.Connections[in.Name].Password)}
}

func connRoutes(mux *http.ServeMux, p *pools) {
	mux.HandleFunc("GET /api/connections", func(w http.ResponseWriter, r *http.Request) {
		c, err := config.Load()
		if err != nil {
			fail(w, err)
			return
		}
		out := []connView{}
		for n, v := range c.Connections {
			out = append(out, connView{n, v.Params, v.Password != ""})
		}
		slices.SortFunc(out, func(a, b connView) int { return cmp.Compare(a.Name, b.Name) })
		writeJSON(w, http.StatusOK, map[string]any{"connections": out, "plain_secrets": c.PlainSecrets(), "encrypted": config.Encrypted()})
	})

	// parse splits a pasted connection string into the form's fields.
	mux.HandleFunc("POST /api/connections/parse", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			URL string `json:"url"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		ci, err := pg.ParseConninfo(in.URL)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ci)
	})

	mux.HandleFunc("POST /api/connections/test", func(w http.ResponseWriter, r *http.Request) {
		var in connInput
		if !readJSON(w, r, &in) {
			return
		}
		c, err := config.Load()
		if err != nil {
			fail(w, err)
			return
		}
		c.Connections[in.Name] = in.merge(c)
		ci, err := c.Conn("@" + in.Name)
		if err != nil {
			fail(w, err)
			return
		}
		v, err := pg.Probe(r.Context(), ci.String())
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"version": v})
	})

	mux.HandleFunc("POST /api/connections/save", func(w http.ResponseWriter, r *http.Request) {
		var in connInput
		if readJSON(w, r, &in) {
			defer p.reset()
			reply(w, config.Update(func(c *config.Config) error {
				c.Connections[in.Name] = in.merge(c)
				return nil
			}))
		}
	})

	mux.HandleFunc("POST /api/connections/delete", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		if readJSON(w, r, &in) {
			defer p.reset()
			reply(w, config.Update(func(c *config.Config) error {
				delete(c.Connections, in.Name)
				return nil
			}))
		}
	})
}
