// Package engine ties schema and data sync together. The CLI and the web UI
// both call Run.
package engine

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/catalog"
	"github.com/yomralioglumert/pgtool/internal/datasync"
	"github.com/yomralioglumert/pgtool/internal/mask"
	"github.com/yomralioglumert/pgtool/internal/pg"
	"github.com/yomralioglumert/pgtool/internal/schemadiff"
)

type Options struct {
	From string `json:"from"` // connection string of the source (side A)
	To   string `json:"to"`   // connection string of the target (side B)

	Mode     datasync.Mode `json:"mode"`     // one-way | two-way
	Conflict string        `json:"conflict"` // two-way: from | to | skip | newer:<col>

	Schema bool `json:"schema"` // include schema
	Data   bool `json:"data"`   // include data

	Drop   bool `json:"drop"`   // one-way: also drop objects missing in source
	Delete bool `json:"delete"` // one-way: also delete rows missing in source
	Apply  bool `json:"apply"`  // false: plan only (diff / dry run)

	Include []string `json:"include"` // table globs like public.* or orders
	Exclude []string `json:"exclude"`
	// FireTriggers lets user triggers run while rows are written. By default
	// the writer uses session_replication_role=replica (when it is allowed),
	// so copied rows stay byte-identical and FK order does not matter.
	FireTriggers bool `json:"fire_triggers"`
	BatchSize    int  `json:"batch_size"`

	// Mask holds rules such as "users.email=email", see package mask.
	Mask    []string `json:"mask"`
	MaskKey string   `json:"-"`
}

type Report struct {
	From     string                  `json:"from"`
	To       string                  `json:"to"`
	Mode     datasync.Mode           `json:"mode"`
	Applied  bool                    `json:"applied"`
	ToTarget []schemadiff.Change     `json:"schema_to_target"`
	ToSource []schemadiff.Change     `json:"schema_to_source,omitempty"`
	Skipped  []schemadiff.Change     `json:"schema_skipped,omitempty"`
	Data     []*datasync.TableReport `json:"data,omitempty"`
	DataNote string                  `json:"data_note,omitempty"`
	Masked   []string                `json:"masked,omitempty"`   // rules in effect, one per column
	Unmasked []string                `json:"unmasked,omitempty"` // look like personal data but are copied as they are
	Duration string                  `json:"duration"`
}

func (o *Options) normalize() error {
	if o.From == "" || o.To == "" {
		return errors.New("both connection strings are required")
	}
	if o.Mode == "" {
		o.Mode = datasync.OneWay
	}
	if o.Mode != datasync.OneWay && o.Mode != datasync.TwoWay {
		return fmt.Errorf("mode must be one-way or two-way, got %q", o.Mode)
	}
	if o.Conflict == "" {
		o.Conflict = "from"
	}
	switch {
	case o.Conflict == "from", o.Conflict == "to", o.Conflict == "skip":
	case strings.HasPrefix(o.Conflict, "newer:") && len(o.Conflict) > 6:
	default:
		return fmt.Errorf("conflict must be from, to, skip or newer:<column>, got %q", o.Conflict)
	}
	if o.Mode == datasync.TwoWay && (o.Drop || o.Delete) {
		return errors.New("drop/delete are one-way only: two-way sync cannot tell a deleted row from a new one")
	}
	if o.Mode == datasync.TwoWay && len(o.Mask) > 0 {
		return errors.New("masking is one-way only: a two-way sync would write the masked values back to the source")
	}
	if !o.Schema && !o.Data {
		o.Schema, o.Data = true, true
	}
	return nil
}

func (o *Options) tableMatch(key string) bool {
	name := key[strings.IndexByte(key, '.')+1:]
	m := func(pats []string) bool {
		for _, p := range pats {
			if ok, _ := path.Match(p, key); ok {
				return true
			}
			if ok, _ := path.Match(p, name); ok && !strings.Contains(p, ".") {
				return true
			}
		}
		return false
	}
	if len(o.Include) > 0 && !m(o.Include) {
		return false
	}
	return !m(o.Exclude)
}

// changeTable returns the table a schema change belongs to, or "".
func changeTable(c schemadiff.Change) string {
	switch c.Object {
	case "table":
		return c.Name
	case "column", "constraint", "trigger":
		parts := strings.SplitN(c.Name, ".", 3)
		if len(parts) == 3 {
			return parts[0] + "." + parts[1]
		}
	case "index":
		return c.Detail
	}
	return ""
}

// schemaMatch reports whether non-table objects in schema s should be kept
// under the include list: "app.*" keeps schema app, a bare "orders" keeps all.
func (o *Options) schemaMatch(s string) bool {
	if len(o.Include) == 0 {
		return true
	}
	for _, p := range o.Include {
		i := strings.IndexByte(p, '.')
		if i < 0 {
			return true
		}
		if ok, _ := path.Match(p[:i], s); ok {
			return true
		}
	}
	return false
}

func (o *Options) filterChanges(cs []schemadiff.Change) []schemadiff.Change {
	if len(o.Include) == 0 && len(o.Exclude) == 0 {
		return cs
	}
	var out []schemadiff.Change
	for _, c := range cs {
		if t := changeTable(c); t != "" {
			if !o.tableMatch(t) {
				continue
			}
		} else if c.Object != "extension" {
			s := c.Name
			if c.Object != "schema" {
				s = s[:strings.IndexByte(s, '.')]
			}
			if !o.schemaMatch(s) {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// Run plans and, when opt.Apply is set, executes a sync.
func Run(ctx context.Context, opt Options, log func(string)) (*Report, error) {
	if log == nil {
		log = func(string) {}
	}
	if err := opt.normalize(); err != nil {
		return nil, err
	}
	start := time.Now()
	rep := &Report{From: pg.Redact(opt.From), To: pg.Redact(opt.To), Mode: opt.Mode, Applied: opt.Apply}
	defer func() { rep.Duration = time.Since(start).Round(time.Millisecond).String() }()

	from, err := pg.Connect(ctx, opt.From)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	defer from.Close()
	to, err := pg.Connect(ctx, opt.To)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	defer to.Close()

	log("reading schemas")
	fromCat, toCat, err := loadBoth(ctx, from, to)
	if err != nil {
		return nil, err
	}

	// Before anything is written, so that a wrong rule changes nothing.
	masks, err := planMask(ctx, &opt, rep, from, fromCat)
	if err != nil {
		return nil, err
	}

	if opt.Schema {
		planSchema(&opt, rep, fromCat, toCat)
		if opt.Apply && len(rep.ToTarget)+len(rep.ToSource) > 0 {
			log(fmt.Sprintf("applying %d schema changes to target", len(rep.ToTarget)))
			if err := execChanges(ctx, to, rep.ToTarget); err != nil {
				return rep, fmt.Errorf("target schema: %w", err)
			}
			if len(rep.ToSource) > 0 {
				log(fmt.Sprintf("applying %d schema changes to source", len(rep.ToSource)))
				if err := execChanges(ctx, from, rep.ToSource); err != nil {
					return rep, fmt.Errorf("source schema: %w", err)
				}
			}
			if fromCat, toCat, err = loadBoth(ctx, from, to); err != nil {
				return rep, err
			}
		}
	}

	if opt.Data {
		if !opt.Apply && opt.Schema && len(rep.ToTarget)+len(rep.ToSource) > 0 {
			rep.DataNote = "data was compared on the current schemas; tables or columns that the schema step would add are not counted yet"
		}
		var tables []string
		for _, k := range fromCat.TableOrder() {
			if opt.tableMatch(k) {
				tables = append(tables, k)
			}
		}
		if err := runData(ctx, &opt, rep, from, to, fromCat, toCat, tables, masks, log); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func loadBoth(ctx context.Context, a, b *pgxpool.Pool) (*catalog.Catalog, *catalog.Catalog, error) {
	type res struct {
		c   *catalog.Catalog
		err error
	}
	ch := make(chan res, 1)
	load := func(p *pgxpool.Pool) (*catalog.Catalog, error) {
		return pg.RetryRead(ctx, nil, func() (*catalog.Catalog, error) { return catalog.Load(ctx, p) })
	}
	go func() { c, err := load(b); ch <- res{c, err} }()
	ca, err := load(a)
	rb := <-ch
	if err != nil {
		return nil, nil, fmt.Errorf("source catalog: %w", err)
	}
	if rb.err != nil {
		return nil, nil, fmt.Errorf("target catalog: %w", rb.err)
	}
	return ca, rb.c, nil
}

func planMask(ctx context.Context, opt *Options, rep *Report, from *pgxpool.Pool, cat *catalog.Catalog) (mask.Set, error) {
	rules, err := mask.Parse(opt.Mask)
	if err != nil {
		return nil, err
	}
	if len(rules) > 0 && opt.MaskKey == "" {
		return nil, errors.New("masking needs a key")
	}
	// Tables without a primary key are never copied.
	set, err := mask.Resolve(cat, rules, func(t string) bool { return opt.tableMatch(t) && len(cat.Tables[t].PK) > 0 })
	if err != nil || !opt.Data || opt.Mode != datasync.OneWay {
		return set, err
	}
	if len(set) > 0 {
		rows, err := from.Query(ctx, mask.ForeignKeysSQL)
		if err != nil {
			return nil, err
		}
		fks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[mask.ForeignKey])
		if err != nil {
			return nil, err
		}
		if err := set.CheckForeignKeys(slices.DeleteFunc(fks, func(f mask.ForeignKey) bool {
			return !opt.tableMatch(f.Table) || !opt.tableMatch(f.RefTable)
		})); err != nil {
			return nil, err
		}
	}
	for t, cols := range set {
		for c, m := range cols {
			if m != mask.Keep {
				rep.Masked = append(rep.Masked, mask.Rule{Pattern: t + "." + c, Method: m}.String())
			}
		}
	}
	slices.Sort(rep.Masked)
	for _, f := range mask.Detect(cat) {
		if set[f.Table][f.Column] == "" && opt.tableMatch(f.Table) && len(cat.Tables[f.Table].PK) > 0 {
			rep.Unmasked = append(rep.Unmasked, f.Table+"."+f.Column)
		}
	}
	return set, nil
}

// SuggestMask returns rules for the columns that look like personal data.
func SuggestMask(ctx context.Context, conn string) ([]string, error) {
	pool, err := pg.Connect(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	cat, err := catalog.Load(ctx, pool)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, f := range mask.Detect(cat) {
		switch {
		case len(cat.Tables[f.Table].PK) == 0: // not copied
		case f.PK:
			out = append(out, "# part of the primary key, cannot be masked: "+f.Table+"."+f.Column)
		default:
			out = append(out, f.Rule().String())
		}
	}
	return out, nil
}

func planSchema(opt *Options, rep *Report, fromCat, toCat *catalog.Catalog) {
	fwd := opt.filterChanges(schemadiff.Diff(fromCat, toCat))
	if opt.Mode == datasync.OneWay {
		if opt.Drop {
			rep.ToTarget = fwd
		} else {
			rep.ToTarget = schemadiff.Filter(fwd, schemadiff.Add, schemadiff.Modify)
			rep.Skipped = schemadiff.Filter(fwd, schemadiff.Remove)
		}
		return
	}
	rev := opt.filterChanges(schemadiff.Diff(toCat, fromCat))
	rep.ToTarget = schemadiff.Filter(fwd, schemadiff.Add)
	rep.ToSource = schemadiff.Filter(rev, schemadiff.Add)
	switch opt.Conflict {
	case "from":
		rep.ToTarget = schemadiff.Merge(rep.ToTarget, schemadiff.Filter(fwd, schemadiff.Modify))
	case "to":
		rep.ToSource = schemadiff.Merge(rep.ToSource, schemadiff.Filter(rev, schemadiff.Modify))
	default:
		rep.Skipped = schemadiff.Filter(fwd, schemadiff.Modify)
	}
}

func execChanges(ctx context.Context, pool *pgxpool.Pool, cs []schemadiff.Change) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for _, c := range cs {
			for _, s := range c.SQL {
				if _, err := tx.Exec(ctx, s); err != nil {
					return fmt.Errorf("%s %s: %w\n%s", c.Object, c.Name, err, s)
				}
			}
		}
		return nil
	})
}

func runData(ctx context.Context, opt *Options, rep *Report, from, to *pgxpool.Pool, fromCat, toCat *catalog.Catalog, tables []string, masks mask.Set, log func(string)) error {
	fs := &datasync.Side{Pool: from, Cat: fromCat}
	ts := &datasync.Side{Pool: to, Cat: toCat}
	dopt := datasync.Options{Mode: opt.Mode, Conflict: opt.Conflict, Delete: opt.Delete, Apply: opt.Apply,
		BatchSize: opt.BatchSize, Parallel: 4, Mask: masks, MaskKey: opt.MaskKey}
	if opt.Apply {
		var err error
		if ts.Tx, err = beginWrite(ctx, to, opt.FireTriggers, "target", log); err != nil {
			return fmt.Errorf("target: %w", err)
		}
		defer ts.Tx.Rollback(ctx)
		if opt.Mode == datasync.TwoWay {
			if fs.Tx, err = beginWrite(ctx, from, opt.FireTriggers, "source", log); err != nil {
				return fmt.Errorf("source: %w", err)
			}
			defer fs.Tx.Rollback(ctx)
		}
	}
	log(fmt.Sprintf("comparing data in %d tables", len(tables)))
	reports, err := datasync.Run(ctx, fs, ts, tables, dopt, log)
	rep.Data = reports
	if err != nil {
		if opt.Apply && pg.Lost(err) {
			return fmt.Errorf("the connection was lost. The data changes of this run were not saved, so it is safe to run it again: %w", err)
		}
		return err
	}
	if opt.Apply {
		if err := ts.Tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit target: %w", unsure(err))
		}
		if fs.Tx != nil {
			if err := fs.Tx.Commit(ctx); err != nil {
				return fmt.Errorf("commit source (target already committed): %w", unsure(err))
			}
		}
	}
	return nil
}

// unsure explains a commit whose answer got lost.
func unsure(err error) error {
	if !pg.Lost(err) {
		return err
	}
	return fmt.Errorf("the connection was lost during the commit, so the changes may or may not be saved. Compare again to see: %w", err)
}

func beginWrite(ctx context.Context, pool *pgxpool.Pool, fireTriggers bool, side string, log func(string)) (pgx.Tx, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// The target waits idle while a large table without differences is read.
	if _, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout = 0"); err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	if fireTriggers {
		return tx, nil
	}
	// Replica mode needs superuser (or a granted role on PG15+). Try it in a
	// savepoint so a refusal does not abort the transaction.
	if _, err := tx.Exec(ctx, "SAVEPOINT pgtool_srr"); err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgtool_srr"); err != nil {
			tx.Rollback(ctx)
			return nil, err
		}
		log(side + ": cannot switch off triggers (needs superuser), user triggers will fire and FK order is used")
	}
	return tx, nil
}
