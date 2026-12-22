package query

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Writer formats rows as they arrive.
type Writer interface {
	Header([]Column) error
	Row(Row) error
	Close() error
}

func NewWriter(w io.Writer, format string) (Writer, error) {
	switch format {
	case "csv":
		return &csvWriter{w: csv.NewWriter(w)}, nil
	case "json":
		return &jsonWriter{w: bufio.NewWriter(w)}, nil
	}
	return nil, fmt.Errorf("format must be csv or json, got %q", format)
}

type csvWriter struct{ w *csv.Writer }

func (c *csvWriter) Header(cols []Column) error {
	rec := make([]string, len(cols))
	for i, col := range cols {
		rec[i] = col.Name
	}
	return c.w.Write(rec)
}

func (c *csvWriter) Row(r Row) error {
	rec := make([]string, len(r))
	for i, v := range r {
		if v != nil {
			rec[i] = *v
		}
	}
	return c.w.Write(rec)
}

func (c *csvWriter) Close() error { c.w.Flush(); return c.w.Error() }

type jsonWriter struct {
	w    *bufio.Writer
	keys []string
	oids []uint32
	n    int
}

func (j *jsonWriter) Header(cols []Column) error {
	seen := map[string]bool{}
	for _, c := range cols {
		// Two columns can share a name, object keys should not.
		name := c.Name
		for i := 2; seen[name]; i++ {
			name = c.Name + "_" + strconv.Itoa(i)
		}
		seen[name] = true
		k, err := marshal(name)
		if err != nil {
			return err
		}
		j.keys, j.oids = append(j.keys, k), append(j.oids, c.OID)
	}
	_, err := j.w.WriteString("[")
	return err
}

func (j *jsonWriter) Row(r Row) error {
	if j.n++; j.n > 1 {
		j.w.WriteString(",")
	}
	j.w.WriteString("\n{")
	for i, v := range r {
		if i > 0 {
			j.w.WriteString(",")
		}
		s := "null"
		if v != nil {
			var err error
			if s, err = jsonValue(j.oids[i], *v); err != nil {
				return err
			}
		}
		j.w.WriteString(j.keys[i] + ":" + s)
	}
	_, err := j.w.WriteString("}") // bufio keeps the first error
	return err
}

func (j *jsonWriter) Close() error {
	j.w.WriteString("\n]\n")
	return j.w.Flush()
}

// jsonValue keeps numbers, booleans and JSON as such; NaN and Infinity have no
// JSON form and stay text.
func jsonValue(oid uint32, s string) (string, error) {
	switch oid {
	case 16: // bool
		return strconv.FormatBool(s == "t"), nil
	case 20, 21, 23, 26, 700, 701, 1700, 114, 3802: // integers, oid, floats, numeric, json, jsonb
		if json.Valid([]byte(s)) {
			return s, nil
		}
	}
	return marshal(s)
}

func marshal(s string) (string, error) {
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(s)
	return strings.TrimSuffix(b.String(), "\n"), err
}

// Export runs sql and streams the result with the given index, without
// a row limit.
func Export(ctx context.Context, conn, sql string, index int, write bool, w Writer) error {
	if err := unsupported(sql); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c, err := connect(ctx, conn, write, nil)
	if err != nil {
		return err
	}
	defer closeConn(c)
	mr := c.Exec(ctx, sql)
	found := false
	for i := 0; mr.NextResult(); i++ {
		rr := mr.ResultReader()
		if i != index {
			rr.Close() // skip its rows; mr.Close returns any error
			continue
		}
		cols := columns(rr)
		if len(cols) == 0 {
			break
		}
		found = true
		if err := w.Header(cols); err != nil {
			return err
		}
		for rr.NextRow() {
			if err := w.Row(copyRow(rr.Values())); err != nil {
				return err
			}
		}
		rr.Close()
	}
	if err := mr.Close(); err != nil {
		return wrap(ctx, err)
	}
	if !found {
		return errors.New("the statement returns no rows to export")
	}
	return w.Close()
}
