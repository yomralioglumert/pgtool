// Package query runs ad hoc SQL for the editor and the CLI.
package query

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

type Options struct {
	Write   bool // allow changes; the default session is read only
	MaxRows int  // per result; 0: no limit
}

type Column struct {
	Name string `json:"name"`
	OID  uint32 `json:"oid"`
}

// Row holds the text form of each value; nil is NULL.
type Row []*string

type Result struct {
	Columns   []Column `json:"columns"` // empty for statements without rows
	Rows      []Row    `json:"rows"`
	Tag       string   `json:"tag"` // e.g. "UPDATE 3"
	Truncated bool     `json:"truncated,omitempty"`
}

type Report struct {
	Results []*Result `json:"results"`
	Notices []string  `json:"notices,omitempty"`
	Millis  int64     `json:"ms"`
}

// Error is a server error with the place in the SQL it points to.
type Error struct {
	Message  string `json:"message"`
	Position int    `json:"position,omitempty"` // 1-based, in characters
}

func (e *Error) Error() string { return e.Message }

// maxBytes bounds the memory one interactive run can use.
const maxBytes = 32 << 20

func connect(ctx context.Context, conn string, write bool, notice func(string)) (*pgconn.PgConn, error) {
	pcfg, ci, err := pg.ParseConfig(conn)
	if err != nil {
		return nil, err
	}
	limit, err := ci.QueryTimeout()
	if err != nil {
		return nil, err
	}
	cfg := &pcfg.Config
	cfg.RuntimeParams["application_name"] = "pgtool"
	if limit > 0 {
		cfg.RuntimeParams["statement_timeout"] = strconv.FormatInt(limit.Milliseconds(), 10)
	}
	if !write {
		// Unlike BEGIN READ ONLY this also covers scripts that contain their
		// own COMMIT.
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
	}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if notice != nil {
			notice(n.Severity + ": " + n.Message)
		}
	}
	c, err := pg.Retry(ctx, func() (*pgconn.PgConn, error) { return pgconn.ConnectConfig(ctx, cfg) })
	if err != nil {
		return nil, pg.Explain(conn, fmt.Errorf("connect %s: %w", ci.Display(), err))
	}
	return c, nil
}

func wrap(ctx context.Context, err error) error {
	var pe *pgconn.PgError
	switch {
	case ctx.Err() != nil:
		return errors.New("cancelled")
	case !errors.As(err, &pe):
		return err
	}
	e := &Error{Message: pe.Severity + ": " + pe.Message, Position: int(pe.Position)}
	if pe.Detail != "" {
		e.Message += "\nDETAIL: " + pe.Detail
	}
	if pe.Hint != "" {
		e.Message += "\nHINT: " + pe.Hint
	}
	if pe.Code == "57014" && strings.Contains(pe.Message, "statement timeout") {
		e.Message += "\nHINT: The query took longer than the query timeout of this connection (or the statement_timeout of the server) allows."
	}
	if pe.Code == "25006" {
		e.Message += "\nHINT: Writes are switched off for this query. Allow them to run it."
	}
	return e
}

func closeConn(c *pgconn.PgConn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Close(ctx)
}

// Run executes one or more statements on a new connection. On an error the
// report still holds the results before it.
func Run(ctx context.Context, conn, sql string, o Options) (*Report, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rep := &Report{Results: []*Result{}}
	if err := unsupported(sql); err != nil {
		return rep, err
	}
	c, err := connect(ctx, conn, o.Write, func(s string) {
		if len(rep.Notices) < 200 {
			rep.Notices = append(rep.Notices, s)
		}
	})
	if err != nil {
		return rep, err
	}
	defer closeConn(c)
	start := time.Now()
	defer func() { rep.Millis = time.Since(start).Milliseconds() }()

	size := 0
	mr := c.Exec(ctx, sql)
	for mr.NextResult() {
		rr := mr.ResultReader()
		res := &Result{Columns: columns(rr), Rows: []Row{}}
		rep.Results = append(rep.Results, res)
		for rr.NextRow() {
			if res.Truncated {
				continue
			}
			if o.MaxRows > 0 && len(res.Rows) >= o.MaxRows || size > maxBytes {
				res.Truncated = true
				if o.Write {
					// Stopping now would roll back the statement, so
					// read on and drop the rest.
					continue
				}
				res.Tag = fmt.Sprintf("first %d rows", len(res.Rows))
				if moreRe.MatchString(sql) {
					rep.Notices = append(rep.Notices, "The script stopped at the row limit, statements after this result were not run.")
				}
				// Without this, closing waits for the server to finish sending.
				c.CancelRequest(ctx)
				return rep, nil
			}
			row := copyRow(rr.Values())
			for _, v := range row {
				if v != nil {
					size += len(*v)
				}
			}
			res.Rows = append(res.Rows, row)
		}
		tag, err := rr.Close()
		if err != nil {
			rep.Results = rep.Results[:len(rep.Results)-1]
			break // mr.Close returns the same error
		}
		res.Tag = tag.String()
	}
	if err := mr.Close(); err != nil {
		return rep, wrap(ctx, err)
	}
	if c.TxStatus() != 'I' {
		rep.Notices = append(rep.Notices, "WARNING: the transaction was still open and has been rolled back. Add COMMIT to keep the changes.")
	}
	return rep, nil
}

// moreRe finds text after a semicolon, which may be another statement.
var moreRe = regexp.MustCompile(`;\s*[^\s;]`)

var copyInRe = regexp.MustCompile(`(?is)(?:^|[;\n])\s*copy\b[^;]*\bfrom\s+stdin\b`)

// unsupported rejects COPY FROM STDIN: the server would wait for data forever.
func unsupported(sql string) error {
	if copyInRe.MatchString(sql) {
		return errors.New("COPY FROM STDIN cannot be used here")
	}
	return nil
}

func columns(rr *pgconn.ResultReader) []Column {
	out := []Column{}
	for _, f := range rr.FieldDescriptions() {
		out = append(out, Column{f.Name, f.DataTypeOID})
	}
	return out
}

func copyRow(vals [][]byte) Row {
	row := make(Row, len(vals))
	for i, v := range vals {
		if v != nil {
			s := string(v)
			row[i] = &s
		}
	}
	return row
}

// Table is a table or view for the editor's sidebar.
type Table struct {
	Schema  string   `json:"schema"`
	Name    string   `json:"name"`
	Kind    string   `json:"kind"` // r, p, v, m, f as in pg_class.relkind
	Columns []string `json:"columns"`
}

// Tables lists what the user can read, without system schemas.
func Tables(ctx context.Context, conn string) ([]Table, error) {
	const q = `SELECT n.nspname, c.relname, c.relkind,
		(SELECT string_agg(a.attname || chr(9) || format_type(a.atttypid, a.atttypmod), chr(10) ORDER BY a.attnum)
		 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped)
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE c.relkind IN ('r','p','v','m','f') AND NOT c.relispartition
	  AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
	  AND has_schema_privilege(n.oid, 'USAGE')
	ORDER BY n.nspname <> 'public', 1, 2 LIMIT 5000`
	rep, err := Run(ctx, conn, q, Options{})
	if err != nil {
		return nil, err
	}
	out := []Table{}
	for _, r := range rep.Results[0].Rows {
		t := Table{Schema: *r[0], Name: *r[1], Kind: *r[2], Columns: []string{}}
		if r[3] != nil {
			t.Columns = strings.Split(*r[3], "\n")
		}
		out = append(out, t)
	}
	return out, nil
}
