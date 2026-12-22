// Package catalog reads the user-defined schema of a PostgreSQL database
// into plain Go structs that can be compared.
package catalog

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Column struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	NotNull   bool   `json:"not_null"`
	Default   string `json:"default,omitempty"`
	Identity  string `json:"identity,omitempty"`  // "a" always, "d" by default
	Generated string `json:"generated,omitempty"` // expression of a stored generated column
	Collation string `json:"collation,omitempty"`
	Position  int    `json:"-"`
	TypeOID   uint32 `json:"-"`
}

type Constraint struct {
	Name string `json:"name"`
	Type string `json:"type"` // p u f c x
	Def  string `json:"def"`
}

type Table struct {
	Schema      string        `json:"schema"`
	Name        string        `json:"name"`
	Partitioned string        `json:"partitioned,omitempty"` // PARTITION BY clause
	Columns     []*Column     `json:"columns"`
	Constraints []*Constraint `json:"constraints"`
	PK          []string      `json:"pk"`
	// RefTables are qualified names of tables this one references by FK.
	RefTables []string `json:"-"`
}

func (t *Table) Key() string { return t.Schema + "." + t.Name }

func (t *Table) Column(name string) *Column {
	for _, c := range t.Columns {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (t *Table) Constraint(name string) *Constraint {
	for _, c := range t.Constraints {
		if c.Name == name {
			return c
		}
	}
	return nil
}

type Index struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Table  string `json:"table"`
	Def    string `json:"def"`
}

type Sequence struct {
	Schema    string `json:"schema"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Start     int64  `json:"start"`
	Increment int64  `json:"increment"`
	Min       int64  `json:"min"`
	Max       int64  `json:"max"`
	Cache     int64  `json:"cache"`
	Cycle     bool   `json:"cycle"`
	OwnedBy   string `json:"owned_by,omitempty"` // schema.table.column
	LastValue *int64 `json:"last_value,omitempty"`
}

type View struct {
	Schema       string `json:"schema"`
	Name         string `json:"name"`
	Def          string `json:"def"`
	Materialized bool   `json:"materialized"`
	Order        uint32 `json:"-"`
}

type Enum struct {
	Schema string   `json:"schema"`
	Name   string   `json:"name"`
	Labels []string `json:"labels"`
}

type Function struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Args   string `json:"args"`
	Kind   string `json:"kind"` // f or p
	Def    string `json:"def"`
}

func (f *Function) Key() string { return f.Schema + "." + f.Name + "(" + f.Args + ")" }

type Trigger struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Name   string `json:"name"`
	Def    string `json:"def"`
}

type Extension struct {
	Name   string `json:"name"`
	Schema string `json:"schema"`
}

// Catalog is everything we know about one database.
type Catalog struct {
	Schemas    map[string]bool       `json:"schemas"`
	Extensions map[string]*Extension `json:"extensions"`
	Enums      map[string]*Enum      `json:"enums"`
	Sequences  map[string]*Sequence  `json:"sequences"`
	Tables     map[string]*Table     `json:"tables"`
	Indexes    map[string]*Index     `json:"indexes"`
	Views      map[string]*View      `json:"views"`
	Functions  map[string]*Function  `json:"functions"`
	Triggers   map[string]*Trigger   `json:"triggers"`
}

// The pgtool schema holds the migration history, which belongs to each database.
const userNS = `n.nspname NOT IN ('pg_catalog','information_schema','pgtool') AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%'`

// notExt filters out objects that belong to an extension.
func notExt(oidExpr string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM pg_depend dep WHERE dep.objid = %s AND dep.deptype = 'e')`, oidExpr)
}

// Load reads the catalog. Every query runs inside one repeatable read
// transaction so the picture is consistent.
func Load(ctx context.Context, pool *pgxpool.Pool) (*Catalog, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return nil, err
	}
	c := &Catalog{
		Schemas: map[string]bool{}, Extensions: map[string]*Extension{}, Enums: map[string]*Enum{},
		Sequences: map[string]*Sequence{}, Tables: map[string]*Table{}, Indexes: map[string]*Index{},
		Views: map[string]*View{}, Functions: map[string]*Function{}, Triggers: map[string]*Trigger{},
	}
	q := func(sql string, scan func(row func(...any) error) error) error {
		rows, err := tx.Query(ctx, sql)
		if err != nil {
			return fmt.Errorf("catalog query failed: %w\n%s", err, sql)
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows.Scan); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	// Schemas
	if err := q(`SELECT n.nspname FROM pg_namespace n WHERE `+userNS+` AND `+notExt("n.oid"), func(s func(...any) error) error {
		var name string
		if err := s(&name); err != nil {
			return err
		}
		c.Schemas[name] = true
		return nil
	}); err != nil {
		return nil, err
	}

	// Extensions
	if err := q(`SELECT e.extname, n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname <> 'plpgsql'`, func(s func(...any) error) error {
		e := &Extension{}
		if err := s(&e.Name, &e.Schema); err != nil {
			return err
		}
		c.Extensions[e.Name] = e
		return nil
	}); err != nil {
		return nil, err
	}

	// Enums
	if err := q(`SELECT n.nspname, t.typname, array_agg(e.enumlabel ORDER BY e.enumsortorder)
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace JOIN pg_enum e ON e.enumtypid = t.oid
		WHERE `+userNS+` AND `+notExt("t.oid")+` GROUP BY 1, 2`, func(s func(...any) error) error {
		e := &Enum{}
		if err := s(&e.Schema, &e.Name, &e.Labels); err != nil {
			return err
		}
		c.Enums[e.Schema+"."+e.Name] = e
		return nil
	}); err != nil {
		return nil, err
	}

	// Tables and columns
	tablesByOID := map[uint32]*Table{}
	if err := q(`SELECT c.oid, n.nspname, c.relname, coalesce(pg_get_partkeydef(c.oid), ''),
			a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
			coalesce(pg_get_expr(d.adbin, d.adrelid), ''), a.attidentity::text, a.attgenerated::text,
			a.attnum, CASE WHEN a.attcollation <> t.typcollation AND a.attcollation <> 0 THEN coalesce(co.collname, '') ELSE '' END,
			a.atttypid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_collation co ON co.oid = a.attcollation
		LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE c.relkind IN ('r','p') AND NOT c.relispartition AND `+userNS+` AND `+notExt("c.oid")+`
		ORDER BY n.nspname, c.relname, a.attnum`, func(s func(...any) error) error {
		var oid uint32
		var schema, name, part string
		col := &Column{}
		var def string
		if err := s(&oid, &schema, &name, &part, &col.Name, &col.Type, &col.NotNull, &def, &col.Identity, &col.Generated, &col.Position, &col.Collation, &col.TypeOID); err != nil {
			return err
		}
		if col.Generated == "s" {
			col.Generated, col.Default = def, ""
		} else {
			col.Generated, col.Default = "", def
		}
		t := tablesByOID[oid]
		if t == nil {
			t = &Table{Schema: schema, Name: name, Partitioned: part}
			tablesByOID[oid] = t
			c.Tables[t.Key()] = t
		}
		t.Columns = append(t.Columns, col)
		return nil
	}); err != nil {
		return nil, err
	}

	// Constraints (NOT NULL is a column property, so only p u f c x)
	if err := q(`SELECT con.conrelid, con.conname, con.contype::text, pg_get_constraintdef(con.oid, true),
			coalesce((SELECT array_agg(a.attname ORDER BY k.o) FROM unnest(con.conkey) WITH ORDINALITY k(n, o)
				JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.n), '{}'),
			coalesce(rn.nspname || '.' || rc.relname, '')
		FROM pg_constraint con
		LEFT JOIN pg_class rc ON rc.oid = con.confrelid
		LEFT JOIN pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.contype IN ('p','u','f','c','x') AND con.conrelid <> 0 AND con.conislocal
		ORDER BY con.conrelid, con.conname`, func(s func(...any) error) error {
		var oid uint32
		con := &Constraint{}
		var cols []string
		var ref string
		if err := s(&oid, &con.Name, &con.Type, &con.Def, &cols, &ref); err != nil {
			return err
		}
		t := tablesByOID[oid]
		if t == nil {
			return nil
		}
		t.Constraints = append(t.Constraints, con)
		if con.Type == "p" {
			t.PK = cols
		}
		if con.Type == "f" && ref != "" && ref != t.Key() {
			t.RefTables = append(t.RefTables, ref)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Indexes that do not back a constraint
	if err := q(`SELECT n.nspname, ic.relname, tn.nspname || '.' || tc.relname, pg_get_indexdef(i.indexrelid)
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = ic.relnamespace
		JOIN pg_class tc ON tc.oid = i.indrelid
		JOIN pg_namespace tn ON tn.oid = tc.relnamespace
		WHERE `+userNS+` AND tc.relkind IN ('r','p','m') AND NOT tc.relispartition AND `+notExt("tc.oid")+`
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint con WHERE con.conindid = i.indexrelid AND con.contype IN ('p','u','x'))
		  AND NOT EXISTS (SELECT 1 FROM pg_inherits inh WHERE inh.inhrelid = i.indexrelid)`, func(s func(...any) error) error {
		ix := &Index{}
		if err := s(&ix.Schema, &ix.Name, &ix.Table, &ix.Def); err != nil {
			return err
		}
		c.Indexes[ix.Schema+"."+ix.Name] = ix
		return nil
	}); err != nil {
		return nil, err
	}

	// Sequences, except those that back identity columns
	if err := q(`SELECT n.nspname, c.relname, format_type(s.seqtypid, NULL), s.seqstart, s.seqincrement, s.seqmin, s.seqmax, s.seqcache, s.seqcycle,
			coalesce((SELECT tn.nspname || '.' || tc.relname || '.' || a.attname FROM pg_depend d
				JOIN pg_class tc ON tc.oid = d.refobjid JOIN pg_namespace tn ON tn.oid = tc.relnamespace
				JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
				WHERE d.objid = c.oid AND d.classid = 'pg_class'::regclass AND d.deptype = 'a' LIMIT 1), ''),
			pg_sequence_last_value(c.oid)
		FROM pg_sequence s JOIN pg_class c ON c.oid = s.seqrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNS+` AND `+notExt("c.oid")+`
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'i')`, func(s func(...any) error) error {
		sq := &Sequence{}
		if err := s(&sq.Schema, &sq.Name, &sq.Type, &sq.Start, &sq.Increment, &sq.Min, &sq.Max, &sq.Cache, &sq.Cycle, &sq.OwnedBy, &sq.LastValue); err != nil {
			return err
		}
		c.Sequences[sq.Schema+"."+sq.Name] = sq
		return nil
	}); err != nil {
		return nil, err
	}

	// Views and materialized views
	if err := q(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true), c.relkind = 'm', c.oid
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('v','m') AND `+userNS+` AND `+notExt("c.oid"), func(s func(...any) error) error {
		v := &View{}
		if err := s(&v.Schema, &v.Name, &v.Def, &v.Materialized, &v.Order); err != nil {
			return err
		}
		c.Views[v.Schema+"."+v.Name] = v
		return nil
	}); err != nil {
		return nil, err
	}

	// Functions and procedures
	if err := q(`SELECT n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), p.prokind::text, pg_get_functiondef(p.oid)
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prokind IN ('f','p') AND `+userNS+` AND `+notExt("p.oid"), func(s func(...any) error) error {
		f := &Function{}
		if err := s(&f.Schema, &f.Name, &f.Args, &f.Kind, &f.Def); err != nil {
			return err
		}
		c.Functions[f.Key()] = f
		return nil
	}); err != nil {
		return nil, err
	}

	// Triggers
	if err := q(`SELECT n.nspname, c.relname, t.tgname, pg_get_triggerdef(t.oid, true)
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal AND t.tgparentid = 0 AND `+userNS+` AND `+notExt("c.oid"), func(s func(...any) error) error {
		tr := &Trigger{}
		if err := s(&tr.Schema, &tr.Table, &tr.Name, &tr.Def); err != nil {
			return err
		}
		c.Triggers[tr.Schema+"."+tr.Table+"."+tr.Name] = tr
		return nil
	}); err != nil {
		return nil, err
	}

	return c, nil
}

// TableOrder returns table keys so that referenced tables come before the
// tables that reference them. Cycles are broken by name order.
func (c *Catalog) TableOrder() []string {
	keys := make([]string, 0, len(c.Tables))
	for k := range c.Tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seen := map[string]int{} // 1 visiting, 2 done
	var out []string
	var visit func(k string)
	visit = func(k string) {
		if seen[k] != 0 {
			return
		}
		seen[k] = 1
		if t := c.Tables[k]; t != nil {
			refs := append([]string(nil), t.RefTables...)
			sort.Strings(refs)
			for _, r := range refs {
				visit(r)
			}
		}
		seen[k] = 2
		if _, ok := c.Tables[k]; ok {
			out = append(out, k)
		}
	}
	for _, k := range keys {
		visit(k)
	}
	return out
}
