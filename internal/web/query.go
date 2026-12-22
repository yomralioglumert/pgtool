package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/query"
)

const editorRows = 1000

// firstWrite reports whether anything was sent, after which an error can no
// longer be a normal response.
type firstWrite struct {
	http.ResponseWriter
	sent bool
}

func (f *firstWrite) Write(b []byte) (int, error) {
	f.sent = true
	return f.ResponseWriter.Write(b)
}

func connLabel(s string) (string, error) {
	c, err := config.Load()
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(s, "@") {
		return s, nil
	}
	return c.Display(s), nil
}

func queryRoutes(mux *http.ServeMux) {
	type input struct {
		Conn  string `json:"conn"`
		SQL   string `json:"sql"`
		Write bool   `json:"write"`
	}

	mux.HandleFunc("POST /api/query/run", func(w http.ResponseWriter, r *http.Request) {
		var in input
		if !readJSON(w, r, &in) {
			return
		}
		conn, err := resolveConn(r.Context(), in.Conn)
		if err != nil {
			fail(w, err)
			return
		}
		start := time.Now()
		// The request context ends when the browser aborts, which cancels
		// the query on the server too.
		rep, err := query.Run(r.Context(), conn, in.SQL, query.Options{Write: in.Write, MaxRows: editorRows})
		e := query.Entry{User: userName(r.Context()), Time: start, SQL: in.SQL, Millis: rep.Millis}
		resp := map[string]any{"report": rep}
		if err != nil {
			e.Error = err.Error()
			resp["error"] = err.Error()
			if rq := requestOf(r.Context()); rq != nil {
				rq.event.Error = err.Error()
			}
			var qe *query.Error
			if errors.As(err, &qe) {
				resp["position"] = qe.Position
			}
		}
		if e.Conn, err = connLabel(in.Conn); err == nil {
			err = query.Remember(e)
		}
		if err != nil {
			rep.Notices = append(rep.Notices, "WARNING: the query could not be added to the history: "+err.Error())
		}
		// A failed statement is a normal answer: the results before it count.
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("POST /api/query/schema", func(w http.ResponseWriter, r *http.Request) {
		var in input
		if !readJSON(w, r, &in) {
			return
		}
		conn, err := resolveConn(r.Context(), in.Conn)
		if err != nil {
			fail(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		ts, err := query.Tables(ctx, conn)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ts)
	})

	// export formats the rows the browser already has when Result is set, and
	// runs the query again, read only, when it only has the first rows.
	mux.HandleFunc("POST /api/query/export", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		var in struct {
			input
			Index  int           `json:"index"`
			Format string        `json:"format"`
			Result *query.Result `json:"result"`
		}
		// The browser sends back at most what Run gave it, plus JSON escaping.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<20)).Decode(&in); err != nil {
			fail(w, err)
			return
		}
		if b, err := json.Marshal(in.input); err == nil {
			note(r.Context(), b)
		}
		fw := &firstWrite{ResponseWriter: w}
		out, err := query.NewWriter(fw, in.Format)
		if err == nil {
			w.Header().Set("Content-Type", map[string]string{"csv": "text/csv; charset=utf-8", "json": "application/json"}[in.Format])
			if in.Result != nil {
				err = writeResult(out, in.Result)
			} else {
				var conn string
				if conn, err = resolveConn(r.Context(), in.Conn); err == nil {
					err = query.Export(r.Context(), conn, in.SQL, in.Index, false, out)
				}
			}
		}
		if err == nil {
			return
		}
		if fw.sent {
			// Break the connection, so half a file is not taken for a whole one.
			panic(http.ErrAbortHandler)
		}
		fail(w, err)
	})

	mux.HandleFunc("GET /api/query/history", func(w http.ResponseWriter, r *http.Request) {
		es, err := query.History(userName(r.Context()))
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, es)
	})
	mux.HandleFunc("POST /api/query/history/clear", func(w http.ResponseWriter, r *http.Request) {
		var in struct{}
		if readJSON(w, r, &in) {
			reply(w, query.ClearHistory(userName(r.Context())))
		}
	})
}

func writeResult(w query.Writer, res *query.Result) error {
	if err := w.Header(res.Columns); err != nil {
		return err
	}
	for _, row := range res.Rows {
		if len(row) != len(res.Columns) {
			return errors.New("rows and columns do not match")
		}
		if err := w.Row(row); err != nil {
			return err
		}
	}
	return w.Close()
}
