// Package health finds index and vacuum problems from the system catalogs and
// tells about them. It never reads table data and never changes a database.
package health

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yomralioglumert/pgtool/internal/backup"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// Finding is one problem and the SQL that solves it.
type Finding struct {
	Kind     string `json:"kind"` // see the constants
	Critical bool   `json:"critical,omitempty"`
	Object   string `json:"object"`
	Detail   string `json:"detail"`
	Size     int64  `json:"size,omitempty"` // of the index, or of the table without one
	Fix      string `json:"fix,omitempty"`
}

const (
	Unused     = "unused index"
	Duplicate  = "duplicate index"
	Invalid    = "invalid index"
	MissingFK  = "foreign key without index"
	Vacuum     = "needs vacuum"
	Wraparound = "transaction id wraparound"
)

func (f Finding) key() string { return f.Kind + " " + f.Object }

type Report struct {
	Findings []Finding `json:"findings"`
	Notes    []string  `json:"notes,omitempty"` // checks that could not run yet
}

// Limits keep small things out of the report.
type Limits struct {
	MinSize int64         // of an unused index, or of a table with a foreign key without index
	MinAge  time.Duration // of the statistics, before an index counts as unused
	MinDead int64         // dead rows, before a table needs vacuum
}

var DefaultLimits = Limits{MinSize: 1 << 20, MinAge: 7 * 24 * time.Hour, MinDead: 10000}

const userSchemas = `n.nspname NOT IN ('pg_catalog', 'information_schema', 'pgtool') AND n.nspname NOT LIKE 'pg\_%'`

// helpsFK tells whether index i (method am) can look up foreign key k. The key
// columns have to come first, in any order. A partial index helps only when it
// leaves out nothing but NULLs.
const helpsFK = `i.indisvalid
	AND (am.amname = 'btree' OR am.amname = 'hash' AND cardinality(k.conkey) = 1)
	AND (i.indpred IS NULL OR cardinality(k.conkey) = 1 AND pg_get_expr(i.indpred, i.indrelid) =
		(SELECT format('(%I IS NOT NULL)', a.attname) FROM pg_attribute a WHERE a.attrelid = k.conrelid AND a.attnum = k.conkey[1]))
	AND i.indnkeyatts >= cardinality(k.conkey)
	AND (string_to_array(i.indkey::text, ' ')::int2[])[1:cardinality(k.conkey)] @> k.conkey`

// Check looks at the connected database.
func Check(ctx context.Context, db *pgxpool.Pool, l Limits) (*Report, error) {
	r := &Report{Findings: []Finding{}}
	for _, fn := range []func(context.Context, *pgxpool.Pool, Limits, *Report) error{indexes, foreignKeys, vacuum, wraparound} {
		if err := fn(ctx, db, l, r); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(r.Findings, func(a, b Finding) int {
		if a.Critical != b.Critical {
			if a.Critical {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(kindOrder(a.Kind), kindOrder(b.Kind)), cmp.Compare(b.Size, a.Size), cmp.Compare(a.Object, b.Object))
	})
	return r, nil
}

func kindOrder(k string) int {
	return slices.Index([]string{Wraparound, Invalid, Vacuum, MissingFK, Duplicate, Unused}, k)
}

type index struct {
	OID                                 uint32
	Schema, Table, Name, Method         string
	Keys, Classes, Collations, Options  []string // one per key column
	Included                            bool     // has INCLUDE columns
	Rest                                string   // expressions, predicate, NULLS NOT DISTINCT
	Unique, Constraint, Valid, Building bool
	Pinned                              bool // replica identity, or part of a partitioned index
	Size, Scans                         int64
	ForFK                               bool // a foreign key needs it, even if it was not used yet
}

func (x *index) name() string { return x.Schema + "." + x.Name }
func (x *index) drop() string {
	return "DROP INDEX CONCURRENTLY " + pg.Ident(x.Schema, x.Name) + ";"
}

// coveredBy reports whether every use of x can be served by y.
func (x *index) coveredBy(y *index) bool {
	n := len(x.Keys)
	if x.OID == y.OID || x.Schema != y.Schema || x.Table != y.Table || x.Method != y.Method || !y.Valid ||
		x.Rest != y.Rest || x.Included || n > len(y.Keys) || n < len(y.Keys) && x.Method != "btree" {
		return false
	}
	if !slices.Equal(x.Keys, y.Keys[:n]) || !slices.Equal(x.Classes, y.Classes[:n]) ||
		!slices.Equal(x.Collations, y.Collations[:n]) || !slices.Equal(x.Options, y.Options[:n]) {
		return false
	}
	// A unique index also enforces a rule.
	return !x.Unique || y.Unique && n == len(y.Keys)
}

func indexes(ctx context.Context, db *pgxpool.Pool, l Limits, r *Report) error {
	rows, err := db.Query(ctx, `
		SELECT i.indexrelid, n.nspname, t.relname, c.relname, am.amname,
			(string_to_array(i.indkey::text, ' '))[1:i.indnkeyatts], (string_to_array(i.indclass::text, ' '))[1:i.indnkeyatts],
			(string_to_array(i.indcollation::text, ' '))[1:i.indnkeyatts], (string_to_array(i.indoption::text, ' '))[1:i.indnkeyatts],
			i.indnatts > i.indnkeyatts,
			concat_ws('|', pg_get_expr(i.indexprs, i.indrelid), pg_get_expr(i.indpred, i.indrelid), to_jsonb(i)->>'indnullsnotdistinct'),
			i.indisunique, i.indisexclusion OR EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.indexrelid),
			i.indisvalid, EXISTS (SELECT 1 FROM pg_locks k WHERE k.relation = i.indrelid AND k.mode = 'ShareUpdateExclusiveLock' AND k.granted
				AND k.database = (SELECT oid FROM pg_database WHERE datname = current_database())),
			i.indisreplident OR c.relispartition, pg_relation_size(c.oid), coalesce(s.idx_scan, 0),
			EXISTS (SELECT 1 FROM pg_constraint k WHERE k.contype = 'f' AND k.conrelid = i.indrelid AND `+helpsFK+`)
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class t ON t.oid = i.indrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_am am ON am.oid = c.relam
			LEFT JOIN pg_stat_all_indexes s ON s.indexrelid = c.oid
		WHERE c.relkind = 'i' AND t.relpersistence <> 't' AND `+userSchemas+` ORDER BY i.indexrelid`)
	if err != nil {
		return err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[index])
	if err != nil {
		return err
	}
	// NULL means the counters were never reset. They are at least as old as the
	// server's uptime then.
	var secs float64
	if err := db.QueryRow(ctx, `SELECT extract(epoch FROM now() - coalesce(stats_reset, pg_postmaster_start_time()))::float8
		FROM pg_stat_database WHERE datname = current_database()`).Scan(&secs); err != nil {
		return err
	}
	age := time.Duration(secs * float64(time.Second))
	days := int(age.Hours() / 24)

	gone := map[uint32]bool{} // reported once, and never as the one to keep
	for _, x := range all {
		if !x.Valid && !x.Building {
			gone[x.OID] = true
			f := Finding{Kind: Invalid, Object: x.name(), Size: x.Size,
				Detail: "on " + x.Table + ": left over from a failed build. It is not used, but every write still updates it.", Fix: x.drop()}
			if x.Constraint || x.Pinned {
				f.Fix = "REINDEX INDEX CONCURRENTLY " + pg.Ident(x.Schema, x.Name) + ";"
			}
			r.Findings = append(r.Findings, f)
		}
	}
	// Of equal indexes the plain, newest one goes: look at those first.
	order := slices.Clone(all)
	slices.SortStableFunc(order, func(a, b *index) int {
		if a.Unique != b.Unique {
			if b.Unique {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.OID, a.OID)
	})
	for _, x := range order {
		if gone[x.OID] || !x.Valid || x.Constraint || x.Pinned {
			continue
		}
		for _, y := range all {
			if gone[y.OID] || !x.coveredBy(y) {
				continue
			}
			gone[x.OID] = true
			what := "same columns as " + y.Name
			if len(x.Keys) < len(y.Keys) {
				what = y.Name + " starts with the same columns"
			}
			r.Findings = append(r.Findings, Finding{Kind: Duplicate, Object: x.name(), Size: x.Size,
				Detail: fmt.Sprintf("on %s: %s (%s)", x.Table, what, backup.Size(x.Size)), Fix: x.drop()})
			break
		}
	}
	if age < l.MinAge {
		r.Notes = append(r.Notes, fmt.Sprintf("Unused indexes are not reported yet: that needs %d days of statistics, this server has %d.", int(l.MinAge.Hours()/24), days))
		return nil
	}
	for _, x := range all {
		if !gone[x.OID] && x.Valid && x.Scans == 0 && !x.Unique && !x.Constraint && !x.Pinned && !x.ForFK && x.Size >= l.MinSize {
			r.Findings = append(r.Findings, Finding{Kind: Unused, Object: x.name(), Size: x.Size, Fix: x.drop(),
				Detail: fmt.Sprintf("on %s: %s, never used in the last %d days or since it was created. Read replicas count separately, check them first.", x.Table, backup.Size(x.Size), days)})
		}
	}
	return nil
}

func foreignKeys(ctx context.Context, db *pgxpool.Pool, l Limits, r *Report) error {
	rows, err := db.Query(ctx, `
		SELECT n.nspname, t.relname, k.conname, k.confrelid::regclass::text, t.relkind = 'p', s.size,
			(SELECT array_agg(a.attname ORDER BY u.i) FROM unnest(k.conkey) WITH ORDINALITY u(num, i)
				JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = u.num)
		FROM pg_constraint k JOIN pg_class t ON t.oid = k.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace
			CROSS JOIN LATERAL (SELECT CASE WHEN t.relkind = 'p' THEN (SELECT coalesce(sum(pg_table_size(p.relid)), 0)::bigint FROM pg_partition_tree(t.oid) p)
				ELSE pg_table_size(t.oid) END AS size) s
		WHERE k.contype = 'f' AND k.conparentid = 0 AND s.size >= $1 AND `+userSchemas+`
			AND NOT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am am ON am.oid = c.relam
				WHERE i.indrelid = k.conrelid AND `+helpsFK+`)`, l.MinSize)
	if err != nil {
		return err
	}
	type fk struct {
		Schema, Table, Name, Ref string
		Partitioned              bool
		Size                     int64
		Cols                     []string
	}
	fks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[fk])
	if err != nil {
		return err
	}
	seen := map[string]bool{} // two keys on the same columns need one index
	for _, k := range fks {
		cols := make([]string, len(k.Cols))
		for i, c := range k.Cols {
			cols[i] = pg.Ident(c)
		}
		f := Finding{Kind: MissingFK, Object: fmt.Sprintf("%s.%s (%s)", k.Schema, k.Table, strings.Join(k.Cols, ", ")), Size: k.Size,
			Detail: fmt.Sprintf("%s refers to %s. Each delete there reads all of %s (%s).", k.Name, k.Ref, k.Table, backup.Size(k.Size)),
			Fix:    fmt.Sprintf("CREATE INDEX CONCURRENTLY ON %s (%s);", pg.Ident(k.Schema, k.Table), strings.Join(cols, ", "))}
		if k.Partitioned {
			f.Fix = strings.Replace(f.Fix, " CONCURRENTLY", "", 1) // not supported there
			f.Detail += " Creating the index blocks writes, because the table is partitioned."
		}
		if !seen[f.Object] {
			r.Findings = append(r.Findings, f)
		}
		seen[f.Object] = true
	}
	return nil
}

func vacuum(ctx context.Context, db *pgxpool.Pool, l Limits, r *Report) error {
	rows, err := db.Query(ctx, `
		SELECT s.schemaname, s.relname, s.n_live_tup, s.n_dead_tup, greatest(s.last_vacuum, s.last_autovacuum), pg_table_size(s.relid),
			coalesce((SELECT NOT option_value::bool FROM pg_options_to_table(c.reloptions) WHERE option_name = 'autovacuum_enabled'), false)
				OR NOT current_setting('autovacuum')::bool
		FROM pg_stat_user_tables s JOIN pg_class c ON c.oid = s.relid
		WHERE s.schemaname <> 'pgtool' AND s.n_dead_tup >= $1 AND s.n_dead_tup > 0.3 * (s.n_live_tup + s.n_dead_tup)`, l.MinDead)
	if err != nil {
		return err
	}
	var schema, table string
	var live, dead, size int64
	var last *time.Time
	var off bool
	_, err = pgx.ForEachRow(rows, []any{&schema, &table, &live, &dead, &last, &size, &off}, func() error {
		when := "never vacuumed"
		if last != nil {
			when = "last vacuum " + last.Local().Format("2006-01-02 15:04")
		}
		if off {
			when += ", autovacuum is off"
		}
		r.Findings = append(r.Findings, Finding{Kind: Vacuum, Object: schema + "." + table, Size: size,
			Detail: fmt.Sprintf("%d%% of the rows are dead (%d), %s", 100*dead/(live+dead), dead, when),
			Fix:    "VACUUM (ANALYZE) " + pg.Ident(schema, table) + ";"})
		return nil
	})
	return err
}

// wraparound warns long before the server stops accepting writes, which
// happens at about 2.1 billion. Autovacuum normally keeps the age under
// autovacuum_freeze_max_age, 200 million by default.
func wraparound(ctx context.Context, db *pgxpool.Pool, _ Limits, r *Report) error {
	rows, err := db.Query(ctx, `
		SELECT datname, greatest(age(datfrozenxid), mxid_age(datminmxid))::bigint AS a FROM pg_database
		WHERE greatest(age(datfrozenxid), mxid_age(datminmxid)) > 1000000000 ORDER BY 2 DESC`)
	if err != nil {
		return err
	}
	var name string
	var age int64
	_, err = pgx.ForEachRow(rows, []any{&name, &age}, func() error {
		r.Findings = append(r.Findings, Finding{Kind: Wraparound, Object: name, Critical: age > 1500000000,
			Detail: fmt.Sprintf("%d%% of the way to a forced stop. Look for old open transactions, prepared transactions and replication slots, then vacuum.", age*100/2147483647),
			Fix:    "VACUUM (FREEZE); -- connected to " + strings.ReplaceAll(name, "\n", " ")})
		return nil
	})
	return err
}
