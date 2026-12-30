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
	HasSSHKey   bool              `json:"has_ssh_key"`
	HasSSHPass  bool              `json:"has_ssh_password"`
}

type connInput struct {
	Name     string            `json:"name"`
	Params   map[string]string `json:"params"`
	Password string            `json:"password"` // empty: keep the saved one, like the next two
	SSHPass  string            `json:"ssh_password"`
	SSHKey   string            `json:"ssh_private_key"`
	SSHAuth  string            `json:"ssh_auth"` // agent | password | file | text; decides which saved secrets go away
}

// merge returns the connection the form describes, with the saved secrets
// where none was typed.
func (in connInput) merge(c *config.Config) config.Connection {
	maps.DeleteFunc(in.Params, func(_, v string) bool { return v == "" })
	for _, k := range pg.SecretKeys {
		delete(in.Params, k)
	}
	old := c.Connections[in.Name]
	out := config.Connection{Params: in.Params, Password: cmp.Or(in.Password, old.Password)}
	if in.Params["ssh_host"] == "" {
		return out
	}
	out.SSHPassword, out.SSHKey = cmp.Or(in.SSHPass, old.SSHPassword), cmp.Or(in.SSHKey, old.SSHKey)
	switch in.SSHAuth {
	case "agent":
		out.SSHPassword, out.SSHKey = "", ""
	case "password", "file":
		out.SSHKey = ""
	}
	if in.SSHAuth != "file" && in.SSHAuth != "" {
		delete(in.Params, "ssh_key")
	}
	return out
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
			out = append(out, connView{n, v.Params, v.Password != "", v.SSHKey != "", v.SSHPassword != ""})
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
		// A failed test is a normal answer: the steps say what is wrong.
		d := pg.Diagnose(r.Context(), ci.String())
		if rq := requestOf(r.Context()); rq != nil && !d.OK {
			rq.event.Error = d.Failure().Error()
		}
		writeJSON(w, http.StatusOK, d)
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
