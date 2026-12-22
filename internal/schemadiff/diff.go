// Package schemadiff compares two catalogs and produces the DDL that makes
// one database's schema match the other.
package schemadiff

import (
	"fmt"
	"sort"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/catalog"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// Category says what a change does to the target.
type Category string

const (
	Add    Category = "add"    // object exists only in the source
	Modify Category = "modify" // object exists in both but differs
	Remove Category = "remove" // object exists only in the target
)

// Phases order the statements so dependencies are created first.
const (
	phDropTrigger = iota
	phDropView
	phDropFK
	phDropConstraint
	phDropIndex
	phSchema
	phExtension
	phEnum
	phSequence
	phFunction
	phTable
	phColumn
	phAlterColumn
	phSequenceOwner
	phConstraint
	phFK
	phIndex
	phView
	phTrigger
	phDropColumn
	phDropTable
	phDropSequence
	phDropFunction
	phDropEnum
)

type Change struct {
	Category Category `json:"category"`
	Object   string   `json:"object"` // table, column, index...
	Name     string   `json:"name"`
	Detail   string   `json:"detail,omitempty"`
	SQL      []string `json:"sql"`
	phase    int
}

func (c Change) Symbol() string {
	switch c.Category {
	case Add:
		return "+"
	case Remove:
		return "-"
	}
	return "~"
}

// Diff returns the changes that make `to` look like `from`, ordered for
// execution. Every category is returned; callers filter what they apply.
func Diff(from, to *catalog.Catalog) []Change {
	d := &differ{}
	d.schemas(from, to)
	d.extensions(from, to)
	d.enums(from, to)
	d.sequences(from, to)
	d.functions(from, to)
	d.tables(from, to)
	d.indexes(from, to)
	d.views(from, to)
	d.triggers(from, to)
	sort.SliceStable(d.out, func(i, j int) bool { return d.out[i].phase < d.out[j].phase })
	return d.out
}

// Filter keeps only the given categories.
func Filter(changes []Change, cats ...Category) []Change {
	var out []Change
	for _, c := range changes {
		for _, k := range cats {
			if c.Category == k {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

type differ struct{ out []Change }

func (d *differ) add(phase int, cat Category, obj, name, detail string, sql ...string) {
	d.out = append(d.out, Change{Category: cat, Object: obj, Name: name, Detail: detail, SQL: sql, phase: phase})
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func split(key string) (string, string) {
	i := strings.IndexByte(key, '.')
	return key[:i], key[i+1:]
}

func (d *differ) schemas(from, to *catalog.Catalog) {
	for _, s := range sortedKeys(from.Schemas) {
		if !to.Schemas[s] {
			d.add(phSchema, Add, "schema", s, "", "CREATE SCHEMA IF NOT EXISTS "+pg.Ident(s)+";")
		}
	}
	for _, s := range sortedKeys(to.Schemas) {
		if !from.Schemas[s] {
			d.add(phDropEnum+1, Remove, "schema", s, "", "DROP SCHEMA "+pg.Ident(s)+";")
		}
	}
}

func (d *differ) extensions(from, to *catalog.Catalog) {
	for _, k := range sortedKeys(from.Extensions) {
		if _, ok := to.Extensions[k]; !ok {
			e := from.Extensions[k]
			d.add(phExtension, Add, "extension", k, "", fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s SCHEMA %s;", pg.Ident(e.Name), pg.Ident(e.Schema)))
		}
	}
	for _, k := range sortedKeys(to.Extensions) {
		if _, ok := from.Extensions[k]; !ok {
			d.add(phDropEnum, Remove, "extension", k, "", "DROP EXTENSION "+pg.Ident(k)+";")
		}
	}
}

func (d *differ) enums(from, to *catalog.Catalog) {
	for _, k := range sortedKeys(from.Enums) {
		e := from.Enums[k]
		name := pg.Ident(e.Schema, e.Name)
		te, ok := to.Enums[k]
		if !ok {
			labels := make([]string, len(e.Labels))
			for i, l := range e.Labels {
				labels[i] = pg.QuoteLiteral(l)
			}
			d.add(phEnum, Add, "type", k, "enum", fmt.Sprintf("CREATE TYPE %s AS ENUM (%s);", name, strings.Join(labels, ", ")))
			continue
		}
		have := map[string]bool{}
		for _, l := range te.Labels {
			have[l] = true
		}
		var stmts []string
		prev := ""
		for _, l := range e.Labels {
			if !have[l] {
				s := fmt.Sprintf("ALTER TYPE %s ADD VALUE IF NOT EXISTS %s", name, pg.QuoteLiteral(l))
				if prev != "" {
					s += " AFTER " + pg.QuoteLiteral(prev)
				}
				stmts = append(stmts, s+";")
			}
			prev = l
		}
		if len(stmts) > 0 {
			// Adding enum values never breaks the target, so it counts as an add.
			d.add(phEnum, Add, "type", k, "new enum values", stmts...)
		}
	}
	for _, k := range sortedKeys(to.Enums) {
		if _, ok := from.Enums[k]; !ok {
			s, n := split(k)
			d.add(phDropEnum, Remove, "type", k, "enum", "DROP TYPE "+pg.Ident(s, n)+";")
		}
	}
}

func seqDDL(s *catalog.Sequence, create bool) string {
	verb := "ALTER"
	if create {
		verb = "CREATE"
	}
	cycle := "NO CYCLE"
	if s.Cycle {
		cycle = "CYCLE"
	}
	ifNot := ""
	if create {
		ifNot = "IF NOT EXISTS "
	}
	return fmt.Sprintf("%s SEQUENCE %s%s AS %s INCREMENT BY %d MINVALUE %d MAXVALUE %d START WITH %d CACHE %d %s;",
		verb, ifNot, pg.Ident(s.Schema, s.Name), s.Type, s.Increment, s.Min, s.Max, s.Start, s.Cache, cycle)
}

func ownedBy(s *catalog.Sequence) string {
	if s.OwnedBy == "" {
		return fmt.Sprintf("ALTER SEQUENCE %s OWNED BY NONE;", pg.Ident(s.Schema, s.Name))
	}
	parts := strings.SplitN(s.OwnedBy, ".", 3)
	return fmt.Sprintf("ALTER SEQUENCE %s OWNED BY %s.%s;", pg.Ident(s.Schema, s.Name), pg.Ident(parts[0], parts[1]), pg.Ident(parts[2]))
}

func (d *differ) sequences(from, to *catalog.Catalog) {
	for _, k := range sortedKeys(from.Sequences) {
		s := from.Sequences[k]
		t, ok := to.Sequences[k]
		if !ok {
			d.add(phSequence, Add, "sequence", k, "", seqDDL(s, true))
			if s.OwnedBy != "" {
				d.add(phSequenceOwner, Add, "sequence", k, "owned by "+s.OwnedBy, ownedBy(s))
			}
			continue
		}
		if s.Type != t.Type || s.Increment != t.Increment || s.Min != t.Min || s.Max != t.Max || s.Start != t.Start || s.Cache != t.Cache || s.Cycle != t.Cycle {
			d.add(phSequence, Modify, "sequence", k, "options differ", seqDDL(s, false))
		}
		if s.OwnedBy != t.OwnedBy {
			d.add(phSequenceOwner, Modify, "sequence", k, fmt.Sprintf("owned by %q -> %q", t.OwnedBy, s.OwnedBy), ownedBy(s))
		}
	}
	for _, k := range sortedKeys(to.Sequences) {
		if _, ok := from.Sequences[k]; !ok {
			s := to.Sequences[k]
			// IF EXISTS: a sequence owned by a dropped column or table is already gone.
			d.add(phDropSequence, Remove, "sequence", k, "", "DROP SEQUENCE IF EXISTS "+pg.Ident(s.Schema, s.Name)+";")
		}
	}
}

func dropFunction(f *catalog.Function) string {
	kw := "FUNCTION"
	if f.Kind == "p" {
		kw = "PROCEDURE"
	}
	return fmt.Sprintf("DROP %s %s(%s);", kw, pg.Ident(f.Schema, f.Name), f.Args)
}

func (d *differ) functions(from, to *catalog.Catalog) {
	for _, k := range sortedKeys(from.Functions) {
		f := from.Functions[k]
		t, ok := to.Functions[k]
		def := strings.TrimRight(f.Def, "\n ") + ";"
		if !ok {
			d.add(phFunction, Add, "function", k, "", def)
		} else if strings.TrimSpace(t.Def) != strings.TrimSpace(f.Def) {
			// CREATE OR REPLACE cannot change the return type, so drop first.
			d.add(phFunction, Modify, "function", k, "definition differs", dropFunction(t), def)
		}
	}
	for _, k := range sortedKeys(to.Functions) {
		if _, ok := from.Functions[k]; !ok {
			d.add(phDropFunction, Remove, "function", k, "", dropFunction(to.Functions[k]))
		}
	}
}

func columnDef(c *catalog.Column) string {
	var b strings.Builder
	b.WriteString(pg.Ident(c.Name) + " " + c.Type)
	if c.Collation != "" {
		b.WriteString(" COLLATE " + pg.Ident(c.Collation))
	}
	switch {
	case c.Generated != "":
		b.WriteString(" GENERATED ALWAYS AS (" + c.Generated + ") STORED")
	case c.Identity == "a":
		b.WriteString(" GENERATED ALWAYS AS IDENTITY")
	case c.Identity == "d":
		b.WriteString(" GENERATED BY DEFAULT AS IDENTITY")
	case c.Default != "":
		b.WriteString(" DEFAULT " + c.Default)
	}
	if c.NotNull {
		b.WriteString(" NOT NULL")
	}
	return b.String()
}

func isFK(c *catalog.Constraint) bool { return c.Type == "f" }

func (d *differ) tables(from, to *catalog.Catalog) {
	for _, k := range sortedKeys(from.Tables) {
		ft := from.Tables[k]
		name := pg.Ident(ft.Schema, ft.Name)
		tt, ok := to.Tables[k]
		if !ok {
			cols := make([]string, len(ft.Columns))
			for i, c := range ft.Columns {
				cols[i] = "    " + columnDef(c)
			}
			ddl := fmt.Sprintf("CREATE TABLE %s (\n%s\n)", name, strings.Join(cols, ",\n"))
			if ft.Partitioned != "" {
				ddl += " PARTITION BY " + ft.Partitioned
			}
			d.add(phTable, Add, "table", k, "", ddl+";")
			for _, con := range ft.Constraints {
				ph := phConstraint
				if isFK(con) {
					ph = phFK
				}
				d.add(ph, Add, "constraint", k+"."+con.Name, con.Def, fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s;", name, pg.Ident(con.Name), con.Def))
			}
			continue
		}
		// Columns
		for _, fc := range ft.Columns {
			tc := tt.Column(fc.Name)
			ck := k + "." + fc.Name
			if tc == nil {
				d.add(phColumn, Add, "column", ck, fc.Type, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s;", name, columnDef(fc)))
				continue
			}
			col := pg.Ident(fc.Name)
			var stmts, what []string
			if fc.Type != tc.Type || fc.Collation != tc.Collation {
				s := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s", name, col, fc.Type)
				if fc.Collation != "" {
					s += " COLLATE " + pg.Ident(fc.Collation)
				}
				stmts = append(stmts, s+fmt.Sprintf(" USING %s::%s;", col, fc.Type))
				what = append(what, fmt.Sprintf("type %s -> %s", tc.Type, fc.Type))
			}
			if fc.Identity != tc.Identity || fc.Generated != tc.Generated {
				what = append(what, "identity/generated differs (manual change needed)")
			} else if fc.Default != tc.Default {
				if fc.Default == "" {
					stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT;", name, col))
				} else {
					stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s;", name, col, fc.Default))
				}
				what = append(what, fmt.Sprintf("default %q -> %q", tc.Default, fc.Default))
			}
			if fc.NotNull != tc.NotNull {
				if fc.NotNull {
					stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;", name, col))
					what = append(what, "set not null")
				} else {
					stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL;", name, col))
					what = append(what, "drop not null")
				}
			}
			if len(what) > 0 {
				d.add(phAlterColumn, Modify, "column", ck, strings.Join(what, ", "), stmts...)
			}
		}
		for _, tc := range tt.Columns {
			if ft.Column(tc.Name) == nil {
				d.add(phDropColumn, Remove, "column", k+"."+tc.Name, tc.Type, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", name, pg.Ident(tc.Name)))
			}
		}
		// Constraints
		for _, fc := range ft.Constraints {
			tc := tt.Constraint(fc.Name)
			ph, dropPh := phConstraint, phDropConstraint
			if isFK(fc) {
				ph, dropPh = phFK, phDropFK
			}
			add := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s;", name, pg.Ident(fc.Name), fc.Def)
			if tc == nil {
				d.add(ph, Add, "constraint", k+"."+fc.Name, fc.Def, add)
			} else if tc.Def != fc.Def {
				drop := fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s;", name, pg.Ident(fc.Name))
				d.add(dropPh, Modify, "constraint", k+"."+fc.Name, "definition differs (drop)", drop)
				d.add(ph, Modify, "constraint", k+"."+fc.Name, fmt.Sprintf("%s -> %s", tc.Def, fc.Def), add)
			}
		}
		for _, tc := range tt.Constraints {
			if ft.Constraint(tc.Name) == nil {
				ph := phDropConstraint
				if isFK(tc) {
					ph = phDropFK
				}
				d.add(ph, Remove, "constraint", k+"."+tc.Name, tc.Def, fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s;", name, pg.Ident(tc.Name)))
			}
		}
	}
	for _, k := range sortedKeys(to.Tables) {
		if _, ok := from.Tables[k]; !ok {
			t := to.Tables[k]
			d.add(phDropTable, Remove, "table", k, "", "DROP TABLE "+pg.Ident(t.Schema, t.Name)+";")
		}
	}
}

func (d *differ) indexes(from, to *catalog.Catalog) {
	for _, k := range sortedKeys(from.Indexes) {
		fi := from.Indexes[k]
		ti, ok := to.Indexes[k]
		if !ok {
			d.add(phIndex, Add, "index", k, fi.Table, fi.Def+";")
		} else if ti.Def != fi.Def {
			d.add(phDropIndex, Modify, "index", k, "definition differs (drop)", "DROP INDEX "+pg.Ident(ti.Schema, ti.Name)+";")
			d.add(phIndex, Modify, "index", k, fi.Def, fi.Def+";")
		}
	}
	for _, k := range sortedKeys(to.Indexes) {
		if _, ok := from.Indexes[k]; !ok {
			ti := to.Indexes[k]
			d.add(phDropIndex, Remove, "index", k, ti.Table, "DROP INDEX "+pg.Ident(ti.Schema, ti.Name)+";")
		}
	}
}

func viewDrop(v *catalog.View) string {
	if v.Materialized {
		return "DROP MATERIALIZED VIEW " + pg.Ident(v.Schema, v.Name) + ";"
	}
	return "DROP VIEW " + pg.Ident(v.Schema, v.Name) + ";"
}

func viewCreate(v *catalog.View) string {
	kw := "VIEW"
	if v.Materialized {
		kw = "MATERIALIZED VIEW"
	}
	return fmt.Sprintf("CREATE %s %s AS\n%s", kw, pg.Ident(v.Schema, v.Name), strings.TrimRight(strings.TrimSpace(v.Def), ";")) + ";"
}

func (d *differ) views(from, to *catalog.Catalog) {
	// Create in the source's creation (oid) order so view-on-view works.
	keys := sortedKeys(from.Views)
	sort.SliceStable(keys, func(i, j int) bool { return from.Views[keys[i]].Order < from.Views[keys[j]].Order })
	for _, k := range keys {
		fv := from.Views[k]
		tv, ok := to.Views[k]
		if !ok {
			d.add(phView, Add, "view", k, "", viewCreate(fv))
		} else if tv.Def != fv.Def || tv.Materialized != fv.Materialized {
			d.add(phDropView, Modify, "view", k, "definition differs (drop)", viewDrop(tv))
			d.add(phView, Modify, "view", k, "definition differs (recreate)", viewCreate(fv))
		}
	}
	for _, k := range sortedKeys(to.Views) {
		if _, ok := from.Views[k]; !ok {
			d.add(phDropView, Remove, "view", k, "", viewDrop(to.Views[k]))
		}
	}
}

func (d *differ) triggers(from, to *catalog.Catalog) {
	drop := func(t *catalog.Trigger) string {
		return fmt.Sprintf("DROP TRIGGER %s ON %s;", pg.Ident(t.Name), pg.Ident(t.Schema, t.Table))
	}
	for _, k := range sortedKeys(from.Triggers) {
		ft := from.Triggers[k]
		tt, ok := to.Triggers[k]
		if !ok {
			d.add(phTrigger, Add, "trigger", k, "", ft.Def+";")
		} else if tt.Def != ft.Def {
			d.add(phDropTrigger, Modify, "trigger", k, "definition differs (drop)", drop(tt))
			d.add(phTrigger, Modify, "trigger", k, "definition differs (recreate)", ft.Def+";")
		}
	}
	for _, k := range sortedKeys(to.Triggers) {
		if _, ok := from.Triggers[k]; !ok {
			d.add(phDropTrigger, Remove, "trigger", k, "", drop(to.Triggers[k]))
		}
	}
}

// Merge joins change lists and restores execution order.
func Merge(lists ...[]Change) []Change {
	var out []Change
	for _, l := range lists {
		out = append(out, l...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].phase < out[j].phase })
	return out
}
