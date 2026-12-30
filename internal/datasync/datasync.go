// Package datasync finds row differences between two databases and copies
// rows between them.
//
// Both sides stream "primary key + md5(row)" ordered by the same key, and the
// two streams are merge-joined in Go. Memory use stays flat no matter how
// big the table is; only differing keys are kept, in batches.
package datasync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/catalog"
	"github.com/yomralioglumert/pgtool/internal/mask"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

type Mode string

const (
	OneWay Mode = "one-way"
	TwoWay Mode = "two-way"
)

// Options control a data run. "from" and "to" are the two databases; in
// one-way mode rows flow from -> to.
type Options struct {
	Mode      Mode
	Conflict  string // two-way only: from | to | skip | newer:<column>
	Delete    bool   // one-way only: delete rows that exist only in "to"
	Apply     bool   // false: only count differences
	BatchSize int
	Samples   int
	Parallel  int // tables compared at once when not applying

	Mask    mask.Set // one-way only: columns replaced while reading "from"
	MaskKey string
}

type Sample struct {
	Kind string            `json:"kind"` // only_from | only_to | changed
	Key  map[string]string `json:"key"`
}

type TableReport struct {
	Table    string `json:"table"`
	Skipped  string `json:"skipped,omitempty"`
	OnlyFrom int64  `json:"only_from"`
	OnlyTo   int64  `json:"only_to"`
	Changed  int64  `json:"changed"`

	InsertedTo   int64 `json:"inserted_to,omitempty"`
	UpdatedTo    int64 `json:"updated_to,omitempty"`
	DeletedTo    int64 `json:"deleted_to,omitempty"`
	InsertedFrom int64 `json:"inserted_from,omitempty"`
	UpdatedFrom  int64 `json:"updated_from,omitempty"`
	Conflicts    int64 `json:"conflicts_skipped,omitempty"`

	Samples  []Sample `json:"samples,omitempty"`
	Duration string   `json:"duration"`
}

func (r *TableReport) Differs() bool { return r.OnlyFrom+r.OnlyTo+r.Changed > 0 }

// Side is one database with its catalog and, when applying, its write tx.
type Side struct {
	Pool *pgxpool.Pool
	Cat  *catalog.Catalog
	Tx   pgx.Tx
}

// tablePair describes how one table is compared on both sides.
type tablePair struct {
	key      string
	ident    string
	pk       []string
	pkInt    []bool
	hashCols []string // common columns, sorted
	from, to *catalog.Table

	mask    map[string]string // column -> method, for reads from "from"
	maskKey string
}

// source returns the SQL for a column read from t, masked when t is the source
// side. The key goes into query parameter n.
func (p *tablePair) source(t *catalog.Table, col, ident string, n int) (sql string, keyed bool) {
	if t == p.from {
		if e, keyed := mask.Expr(p.mask[col], t.Column(col).Type, ident, fmt.Sprintf("$%d", n)); e != "" {
			return e, keyed
		}
	}
	return ident, false
}

// Run diffs (and optionally syncs) the given tables. Tables are processed
// in FK order; deletes run at the end in reverse order.
func Run(ctx context.Context, from, to *Side, tables []string, opt Options, log func(string)) ([]*TableReport, error) {
	if opt.BatchSize <= 0 {
		opt.BatchSize = 2000
	}
	if opt.Samples == 0 {
		opt.Samples = 5
	}
	order := from.Cat.TableOrder()
	want := map[string]bool{}
	for _, t := range tables {
		want[t] = true
	}
	var reports []*TableReport
	type pending struct {
		p    *tablePair
		keys [][]string
		r    *TableReport
	}
	var deletes []pending
	var logMu sync.Mutex
	logf := func(m string) {
		if log != nil {
			logMu.Lock()
			log(m)
			logMu.Unlock()
		}
	}
	// One table: compare and, when applying, write. Returns keys to delete.
	process := func(ctx context.Context, k string, r *TableReport) ([][]string, *tablePair, error) {
		ft, tt := from.Cat.Tables[k], to.Cat.Tables[k]
		if tt == nil {
			r.Skipped = "table missing in target"
			return nil, nil, nil
		}
		p, why := pair(ft, tt)
		if p == nil {
			r.Skipped = why
			return nil, nil, nil
		}
		if opt.Mask.Any(k) {
			p.mask, p.maskKey = opt.Mask[k], opt.MaskKey
			// Generated columns follow the masked ones only in the target.
			p.hashCols = slices.DeleteFunc(p.hashCols, func(c string) bool { return tt.Column(c).Generated != "" })
		}
		start := time.Now()
		var del [][]string
		err := compare(ctx, from.Pool, to.Pool, p, opt.BatchSize, func(onlyFrom, onlyTo, changed [][]string) error {
			r.OnlyFrom += int64(len(onlyFrom))
			r.OnlyTo += int64(len(onlyTo))
			r.Changed += int64(len(changed))
			r.addSamples(p, opt.Samples, onlyFrom, onlyTo, changed)
			if !opt.Apply {
				return nil
			}
			return applyBatch(ctx, from, to, p, opt, r, onlyFrom, onlyTo, changed, &del)
		})
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", k, err)
		}
		if opt.Apply {
			if err := fixSequences(ctx, to.Tx, tt); err != nil {
				return nil, nil, fmt.Errorf("%s: sequence: %w", k, err)
			}
			if opt.Mode == TwoWay {
				if err := fixSequences(ctx, from.Tx, ft); err != nil {
					return nil, nil, fmt.Errorf("%s: sequence: %w", k, err)
				}
			}
		}
		r.Duration = time.Since(start).Round(time.Millisecond).String()
		logf(fmt.Sprintf("%-40s only-from=%d only-to=%d changed=%d (%s)", k, r.OnlyFrom, r.OnlyTo, r.Changed, r.Duration))
		return del, p, nil
	}
	for _, k := range order {
		if want[k] {
			reports = append(reports, &TableReport{Table: k})
		}
	}
	if !opt.Apply {
		// Read-only: compare several tables at once. A table whose connection
		// breaks starts again; when that does not help, the server is gone and
		// the other tables need not find out one by one.
		outer := ctx
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		par := max(opt.Parallel, 1)
		sem := make(chan struct{}, par)
		errs := make([]error, len(reports))
		var wg sync.WaitGroup
		for i, r := range reports {
			sem <- struct{}{}
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			go func() {
				defer func() { <-sem; wg.Done() }()
				_, err := pg.RetryRead(ctx, func(err error) {
					logf(fmt.Sprintf("%s: the connection was lost, comparing this table again (%v)", r.Table, err))
				}, func() (struct{}, error) {
					*r = TableReport{Table: r.Table}
					_, _, err := process(ctx, r.Table, r)
					return struct{}{}, err
				})
				if ctx.Err() != nil && outer.Err() == nil {
					return // stopped by the failure of another table
				}
				errs[i] = err
				if pg.Lost(err) {
					cancel()
				}
			}()
		}
		wg.Wait()
		return reports, errors.Join(append(errs, outer.Err())...)
	}
	// Writing: one table at a time in FK order, inside the caller's tx.
	for _, r := range reports {
		del, p, err := process(ctx, r.Table, r)
		if err != nil {
			return reports, err
		}
		if len(del) > 0 {
			deletes = append(deletes, pending{p, del, r})
		}
	}
	for i := len(deletes) - 1; i >= 0; i-- {
		d := deletes[i]
		for s := 0; s < len(d.keys); s += opt.BatchSize {
			e := min(s+opt.BatchSize, len(d.keys))
			n, err := deleteRows(ctx, to.Tx, d.p, d.p.to, d.keys[s:e])
			if err != nil {
				return reports, fmt.Errorf("%s: delete: %w", d.p.key, err)
			}
			d.r.DeletedTo += n
		}
	}
	return reports, nil
}

func pair(ft, tt *catalog.Table) (*tablePair, string) {
	if len(ft.PK) == 0 {
		return nil, "no primary key in source"
	}
	if strings.Join(ft.PK, ",") != strings.Join(tt.PK, ",") {
		return nil, "primary keys differ"
	}
	p := &tablePair{key: ft.Key(), ident: pg.Ident(ft.Schema, ft.Name), pk: ft.PK, from: ft, to: tt}
	for _, k := range ft.PK {
		fc, tc := ft.Column(k), tt.Column(k)
		if fc.Type != tc.Type {
			return nil, "primary key types differ"
		}
		p.pkInt = append(p.pkInt, fc.TypeOID == 20 || fc.TypeOID == 21 || fc.TypeOID == 23)
	}
	for _, c := range ft.Columns {
		if tt.Column(c.Name) != nil {
			p.hashCols = append(p.hashCols, c.Name)
		}
	}
	sort.Strings(p.hashCols)
	return p, ""
}

func (r *TableReport) addSamples(p *tablePair, max int, onlyFrom, onlyTo, changed [][]string) {
	add := func(kind string, keys [][]string) {
		for _, k := range keys {
			if len(r.Samples) >= max {
				return
			}
			m := map[string]string{}
			for i, c := range p.pk {
				m[c] = k[i]
			}
			r.Samples = append(r.Samples, Sample{Kind: kind, Key: m})
		}
	}
	add("only_from", onlyFrom)
	add("only_to", onlyTo)
	add("changed", changed)
}

// streamSQL selects key columns as text plus a row hash, ordered so that Go
// can reproduce the order: integers numerically, everything else by bytes.
func streamSQL(p *tablePair, t *catalog.Table) (string, []any) {
	var args []any
	var sel, ord []string
	for i, k := range p.pk {
		// Qualify with the alias: a bare name in ORDER BY would pick the
		// text output column instead of the real column.
		id := "t." + pg.Ident(k)
		sel = append(sel, id+"::text")
		if p.pkInt[i] {
			ord = append(ord, id)
		} else {
			ord = append(ord, id+`::text COLLATE "C"`)
		}
	}
	cols := make([]string, len(p.hashCols))
	for i, c := range p.hashCols {
		var keyed bool
		if cols[i], keyed = p.source(t, c, "t."+pg.Ident(c), 1); keyed {
			args = []any{p.maskKey}
		}
	}
	return fmt.Sprintf("SELECT %s, md5(ROW(%s)::text) FROM %s t ORDER BY %s",
		strings.Join(sel, ", "), strings.Join(cols, ", "), p.ident, strings.Join(ord, ", ")), args
}

type stream struct {
	rows pgx.Rows
	cur  [][]byte
	ok   bool
}

func (s *stream) next() error {
	s.ok = s.rows.Next()
	if s.ok {
		s.cur = s.rows.RawValues()
	}
	return s.rows.Err()
}

func cmpKeys(p *tablePair, a, b [][]byte) int {
	for i := range p.pk {
		if p.pkInt[i] {
			x, _ := strconv.ParseInt(string(a[i]), 10, 64)
			y, _ := strconv.ParseInt(string(b[i]), 10, 64)
			if x != y {
				if x < y {
					return -1
				}
				return 1
			}
			continue
		}
		if c := bytes.Compare(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

func copyKey(n int, raw [][]byte) []string {
	k := make([]string, n)
	for i := 0; i < n; i++ {
		k[i] = string(raw[i])
	}
	return k
}

// compare merge-joins both streams and calls emit for every batch of
// differing keys.
func compare(ctx context.Context, fromPool, toPool *pgxpool.Pool, p *tablePair, batch int,
	emit func(onlyFrom, onlyTo, changed [][]string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	open := func(pool *pgxpool.Pool, t *catalog.Table) (*stream, func(), error) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return nil, nil, err
		}
		sql, args := streamSQL(p, t)
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			conn.Release()
			return nil, nil, err
		}
		return &stream{rows: rows}, func() { rows.Close(); conn.Release() }, nil
	}
	a, closeA, err := open(fromPool, p.from)
	if err != nil {
		return err
	}
	defer closeA()
	b, closeB, err := open(toPool, p.to)
	if err != nil {
		return err
	}
	defer closeB()

	var onlyFrom, onlyTo, changed [][]string
	flush := func(force bool) error {
		if !force && len(onlyFrom)+len(onlyTo)+len(changed) < batch {
			return nil
		}
		if len(onlyFrom)+len(onlyTo)+len(changed) == 0 {
			return nil
		}
		err := emit(onlyFrom, onlyTo, changed)
		onlyFrom, onlyTo, changed = nil, nil, nil
		return err
	}
	n := len(p.pk)
	if err := a.next(); err != nil {
		return err
	}
	if err := b.next(); err != nil {
		return err
	}
	for a.ok || b.ok {
		var c int
		switch {
		case !b.ok:
			c = -1
		case !a.ok:
			c = 1
		default:
			c = cmpKeys(p, a.cur, b.cur)
		}
		switch {
		case c < 0:
			onlyFrom = append(onlyFrom, copyKey(n, a.cur))
			err = a.next()
		case c > 0:
			onlyTo = append(onlyTo, copyKey(n, b.cur))
			err = b.next()
		default:
			if !bytes.Equal(a.cur[n], b.cur[n]) {
				changed = append(changed, copyKey(n, a.cur))
			}
			if err = a.next(); err == nil {
				err = b.next()
			}
		}
		if err != nil {
			return err
		}
		if err := flush(false); err != nil {
			return err
		}
	}
	return flush(true)
}

// keyArrays turns row keys into one text array per key column.
func keyArrays(n int, keys [][]string) []any {
	arrs := make([]any, n)
	for i := 0; i < n; i++ {
		col := make([]string, len(keys))
		for j, k := range keys {
			col[j] = k[i]
		}
		arrs[i] = col
	}
	return arrs
}

// keyFilter returns "(k1, k2) IN (SELECT u1::type, u2::type FROM unnest($1::text[], $2::text[]) u(u1, u2))".
func keyFilter(p *tablePair, t *catalog.Table, firstParam int) string {
	var cols, casts, params, names []string
	for i, k := range p.pk {
		cols = append(cols, pg.Ident(k))
		u := fmt.Sprintf("u%d", i)
		names = append(names, u)
		casts = append(casts, u+"::"+t.Column(k).Type)
		params = append(params, fmt.Sprintf("$%d::text[]", firstParam+i))
	}
	return fmt.Sprintf("(%s) IN (SELECT %s FROM unnest(%s) AS u(%s))",
		strings.Join(cols, ", "), strings.Join(casts, ", "), strings.Join(params, ", "), strings.Join(names, ", "))
}

// writeCols are the columns we can write in dst: common and not generated.
func writeCols(p *tablePair, dst *catalog.Table) []string {
	var out []string
	for _, c := range p.hashCols {
		if dc := dst.Column(c); dc != nil && dc.Generated == "" {
			out = append(out, c)
		}
	}
	return out
}

// copyRows reads rows by key from src and upserts them into dst.
func copyRows(ctx context.Context, src *pgxpool.Pool, srcT *catalog.Table, dst pgx.Tx, dstT *catalog.Table, p *tablePair, keys [][]string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	cols := writeCols(p, dstT)
	sel := make([]string, len(cols))
	qargs := keyArrays(len(p.pk), keys)
	for i, c := range cols {
		e, keyed := p.source(srcT, c, pg.Ident(c), len(p.pk)+1)
		if keyed && len(qargs) == len(p.pk) {
			qargs = append(qargs, p.maskKey)
		}
		sel[i] = "(" + e + ")::text"
	}
	q := fmt.Sprintf("SELECT %s FROM %s WHERE %s", strings.Join(sel, ", "), p.ident, keyFilter(p, srcT, 1))
	rows, err := src.Query(ctx, q, qargs...)
	if err != nil {
		return 0, err
	}
	data := make([][]*string, len(cols))
	for rows.Next() {
		raw := rows.RawValues()
		for i := range cols {
			if raw[i] == nil {
				data[i] = append(data[i], nil)
			} else {
				s := string(raw[i])
				data[i] = append(data[i], &s)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(data) == 0 || len(data[0]) == 0 {
		return 0, nil
	}
	var idents, casts, params, names, sets []string
	args := make([]any, len(cols))
	isPK := map[string]bool{}
	for _, k := range p.pk {
		isPK[k] = true
	}
	overriding := ""
	for i, c := range cols {
		dc := dstT.Column(c)
		if dc.Identity == "a" {
			overriding = " OVERRIDING SYSTEM VALUE"
		}
		u := fmt.Sprintf("u%d", i)
		idents = append(idents, pg.Ident(c))
		names = append(names, u)
		casts = append(casts, u+"::"+dc.Type)
		params = append(params, fmt.Sprintf("$%d::text[]", i+1))
		args[i] = data[i]
		if !isPK[c] {
			sets = append(sets, fmt.Sprintf("%s = EXCLUDED.%s", pg.Ident(c), pg.Ident(c)))
		}
	}
	pkIdents := make([]string, len(p.pk))
	for i, k := range p.pk {
		pkIdents[i] = pg.Ident(k)
	}
	conflict := "DO NOTHING"
	if len(sets) > 0 {
		conflict = "DO UPDATE SET " + strings.Join(sets, ", ")
	}
	ins := fmt.Sprintf("INSERT INTO %s (%s)%s SELECT %s FROM unnest(%s) AS u(%s) ON CONFLICT (%s) %s",
		p.ident, strings.Join(idents, ", "), overriding, strings.Join(casts, ", "), strings.Join(params, ", "),
		strings.Join(names, ", "), strings.Join(pkIdents, ", "), conflict)
	tag, err := dst.Exec(ctx, ins, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func deleteRows(ctx context.Context, tx pgx.Tx, p *tablePair, t *catalog.Table, keys [][]string) (int64, error) {
	tag, err := tx.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE %s", p.ident, keyFilter(p, t, 1)), keyArrays(len(p.pk), keys)...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// newerSplit decides, for changed rows, which side has the newer value in col.
func newerSplit(ctx context.Context, from, to *Side, p *tablePair, col string, keys [][]string) (fromWins, toWins [][]string, ties int64, err error) {
	read := func(pool *pgxpool.Pool, t *catalog.Table) (map[string]float64, error) {
		c := t.Column(col)
		if c == nil {
			return nil, fmt.Errorf("column %q not found for newer:%s", col, col)
		}
		expr := pg.Ident(col) + "::float8"
		if strings.Contains(c.Type, "time") || c.Type == "date" {
			expr = "extract(epoch from " + pg.Ident(col) + ")::float8"
		}
		sel := make([]string, len(p.pk))
		for i, k := range p.pk {
			sel[i] = pg.Ident(k) + "::text"
		}
		rows, err := pool.Query(ctx, fmt.Sprintf("SELECT %s, coalesce(%s, '-infinity'::float8) FROM %s WHERE %s",
			strings.Join(sel, ", "), expr, p.ident, keyFilter(p, t, 1)), keyArrays(len(p.pk), keys)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]float64{}
		for rows.Next() {
			raw := rows.RawValues()
			parts := make([]string, len(p.pk))
			for i := range p.pk {
				parts[i] = string(raw[i])
			}
			var v float64
			vals, err := rows.Values()
			if err != nil {
				return nil, err
			}
			v, _ = vals[len(p.pk)].(float64)
			out[strings.Join(parts, "\x00")] = v
		}
		return out, rows.Err()
	}
	fv, err := read(from.Pool, p.from)
	if err != nil {
		return nil, nil, 0, err
	}
	tv, err := read(to.Pool, p.to)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, k := range keys {
		id := strings.Join(k, "\x00")
		switch a, b := fv[id], tv[id]; {
		case a > b:
			fromWins = append(fromWins, k)
		case b > a:
			toWins = append(toWins, k)
		default:
			ties++
		}
	}
	return
}

func applyBatch(ctx context.Context, from, to *Side, p *tablePair, opt Options, r *TableReport,
	onlyFrom, onlyTo, changed [][]string, del *[][]string) error {
	n, err := copyRows(ctx, from.Pool, p.from, to.Tx, p.to, p, onlyFrom)
	if err != nil {
		return fmt.Errorf("insert into target: %w", err)
	}
	r.InsertedTo += n
	if opt.Mode == OneWay {
		n, err := copyRows(ctx, from.Pool, p.from, to.Tx, p.to, p, changed)
		if err != nil {
			return fmt.Errorf("update target: %w", err)
		}
		r.UpdatedTo += n
		if opt.Delete {
			*del = append(*del, onlyTo...)
		}
		return nil
	}
	// Two-way: rows missing on the source side flow back.
	n, err = copyRows(ctx, to.Pool, p.to, from.Tx, p.from, p, onlyTo)
	if err != nil {
		return fmt.Errorf("insert into source: %w", err)
	}
	r.InsertedFrom += n
	var fromWins, toWins [][]string
	switch {
	case opt.Conflict == "from" || opt.Conflict == "":
		fromWins = changed
	case opt.Conflict == "to":
		toWins = changed
	case opt.Conflict == "skip":
		r.Conflicts += int64(len(changed))
	case strings.HasPrefix(opt.Conflict, "newer:"):
		col := strings.TrimPrefix(opt.Conflict, "newer:")
		if len(changed) == 0 {
			break
		}
		if p.from.Column(col) == nil || p.to.Column(col) == nil {
			// Without the column we cannot tell who is newer: leave the rows alone.
			r.Conflicts += int64(len(changed))
			break
		}
		var ties int64
		fromWins, toWins, ties, err = newerSplit(ctx, from, to, p, col, changed)
		if err != nil {
			return err
		}
		r.Conflicts += ties
	default:
		return fmt.Errorf("unknown conflict strategy %q", opt.Conflict)
	}
	if n, err = copyRows(ctx, from.Pool, p.from, to.Tx, p.to, p, fromWins); err != nil {
		return fmt.Errorf("update target: %w", err)
	}
	r.UpdatedTo += n
	if n, err = copyRows(ctx, to.Pool, p.to, from.Tx, p.from, p, toWins); err != nil {
		return fmt.Errorf("update source: %w", err)
	}
	r.UpdatedFrom += n
	return nil
}

// fixSequences moves serial/identity sequences of t past the max value in
// the table, so new inserts do not collide with copied rows.
func fixSequences(ctx context.Context, tx pgx.Tx, t *catalog.Table) error {
	if tx == nil {
		return nil
	}
	for _, c := range t.Columns {
		if c.Identity == "" && !strings.HasPrefix(c.Default, "nextval(") {
			continue
		}
		var seq *string
		if err := tx.QueryRow(ctx, "SELECT pg_get_serial_sequence($1, $2)", pg.Ident(t.Schema, t.Name), c.Name).Scan(&seq); err != nil {
			return err
		}
		if seq == nil {
			continue
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`SELECT setval($1, m) FROM (SELECT max(%s)::bigint AS m FROM %s) x
			WHERE m IS NOT NULL AND m > (SELECT CASE WHEN is_called THEN last_value ELSE last_value - 1 END FROM %s)`,
			pg.Ident(c.Name), pg.Ident(t.Schema, t.Name), *seq), *seq)
		if err != nil {
			return err
		}
	}
	return nil
}
