package web

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/yomralioglumert/pgtool/internal/backup"
	"github.com/yomralioglumert/pgtool/internal/config"
)

// jobView and storageView are what the browser sees: no secrets.
type jobView struct {
	Name      string     `json:"name"`
	Conn      string     `json:"conn"`
	Profile   string     `json:"profile,omitempty"` // @name, when the job uses a saved connection
	Storage   string     `json:"storage"`
	Schedule  string     `json:"schedule"`
	Encrypted bool       `json:"encrypted"`
	KeepLast  int        `json:"keep_last"`
	KeepDays  int        `json:"keep_days"`
	Next      *time.Time `json:"next,omitempty"`
	Op        *backup.Op `json:"op,omitempty"`
}

type storageView struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Path     string `json:"path,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Region   string `json:"region,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
}

func fail(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
}

func reply(w http.ResponseWriter, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// openJob loads the config and opens a job, or answers with an error.
func openJob(w http.ResponseWriter, name string) *backup.Job {
	c, err := config.Load()
	if err == nil {
		var j *backup.Job
		if j, err = backup.OpenJob(c, name); err == nil {
			return j
		}
	}
	fail(w, err)
	return nil
}

func backupRoutes(mux *http.ServeMux, m *backup.Manager) {
	mux.HandleFunc("GET /api/backup/state", func(w http.ResponseWriter, r *http.Request) {
		c, err := config.Load()
		if err != nil {
			fail(w, err)
			return
		}
		jobs, stores := []jobView{}, []storageView{}
		for n, b := range c.Backups {
			v := jobView{Name: n, Conn: c.Display(b.URL), Storage: b.Storage, Schedule: b.Schedule,
				Encrypted: b.Passphrase != "", KeepLast: b.KeepLast, KeepDays: b.KeepDays, Op: m.Op(n)}
			if strings.HasPrefix(b.URL, "@") {
				v.Profile = b.URL
			}
			if b.Schedule != "" {
				if s, err := cron.ParseStandard(b.Schedule); err == nil {
					if t := s.Next(time.Now()); !t.IsZero() {
						v.Next = &t
					}
				}
			}
			jobs = append(jobs, v)
		}
		for n, s := range c.Storages {
			stores = append(stores, storageView{n, s.Type, s.Path, s.Endpoint, s.Region, s.Bucket, s.Prefix})
		}
		slices.SortFunc(jobs, func(a, b jobView) int { return cmp.Compare(a.Name, b.Name) })
		slices.SortFunc(stores, func(a, b storageView) int { return cmp.Compare(a.Name, b.Name) })
		writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "storages": stores})
	})

	mux.HandleFunc("GET /api/backup/files", func(w http.ResponseWriter, r *http.Request) {
		j := openJob(w, r.FormValue("job"))
		if j == nil {
			return
		}
		files, err := j.List(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, files)
	})

	mux.HandleFunc("POST /api/backup/storage", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
			config.Storage
		}
		if !readJSON(w, r, &in) {
			return
		}
		reply(w, config.Update(func(c *config.Config) error {
			// Empty secrets mean unchanged: the browser never receives them.
			old := c.Storages[in.Name]
			in.AccessKey = cmp.Or(in.AccessKey, old.AccessKey)
			in.SecretKey = cmp.Or(in.SecretKey, old.SecretKey)
			c.Storages[in.Name] = in.Storage
			if err := c.Validate(); err != nil {
				return err
			}
			return backup.CheckStorage(r.Context(), in.Storage)
		}))
	})

	mux.HandleFunc("POST /api/backup/job", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name    string `json:"name"`
			Encrypt bool   `json:"encrypt"`
			config.Backup
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.URL != "" {
			if err := checkConn(r.Context(), in.URL); err != nil {
				fail(w, err)
				return
			}
		}
		reply(w, config.Update(func(c *config.Config) error {
			old := c.Backups[in.Name]
			in.Password = ""
			if in.URL == "" {
				in.URL, in.Password = old.URL, old.Password
			}
			if !in.Encrypt {
				in.Passphrase = ""
			} else if in.Passphrase = cmp.Or(in.Passphrase, old.Passphrase); in.Passphrase == "" {
				return errors.New("a passphrase is required for encryption")
			}
			c.Backups[in.Name] = in.Backup
			if err := c.Validate(); err != nil {
				return err
			}
			_, err := c.Conn(in.URL)
			return err
		}))
	})

	type ref struct {
		Name string `json:"name"`
	}
	mux.HandleFunc("POST /api/backup/storage/delete", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if readJSON(w, r, &in) {
			reply(w, config.Update(func(c *config.Config) error {
				delete(c.Storages, in.Name)
				return nil
			}))
		}
	})
	mux.HandleFunc("POST /api/backup/job/delete", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if readJSON(w, r, &in) {
			err := config.Update(func(c *config.Config) error {
				delete(c.Backups, in.Name)
				return nil
			})
			if err == nil {
				m.Forget(in.Name)
			}
			reply(w, err)
		}
	})

	mux.HandleFunc("POST /api/backup/run", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if !readJSON(w, r, &in) {
			return
		}
		if j := openJob(w, in.Name); j != nil {
			reply(w, m.StartBackup(j))
		}
	})
	mux.HandleFunc("POST /api/backup/cancel", func(w http.ResponseWriter, r *http.Request) {
		var in ref
		if readJSON(w, r, &in) {
			m.Cancel(in.Name)
			reply(w, nil)
		}
	})
	mux.HandleFunc("POST /api/backup/restore", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
			File string `json:"file"`
			backup.RestoreOptions
		}
		if !readJSON(w, r, &in) {
			return
		}
		if in.To != "" {
			if err := checkConn(r.Context(), in.To); err != nil {
				fail(w, err)
				return
			}
		}
		j := openJob(w, in.Name)
		if j == nil {
			return
		}
		if in.File == "" {
			fail(w, errors.New("choose a backup file"))
			return
		}
		f, err := j.Find(r.Context(), in.File)
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, m.StartRestore(j, f, in.RestoreOptions))
	})
}
