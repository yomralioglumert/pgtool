package monitor

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Table is a table with its space use. Bloat is an estimate from planner
// statistics; nil when there are none yet.
type Table struct {
	Schema     string     `json:"schema"`
	Name       string     `json:"name"`
	Total      int64      `json:"total"`
	Heap       int64      `json:"heap"`
	Indexes    int64      `json:"indexes"`
	Rows       int64      `json:"rows"`
	Dead       int64      `json:"dead"`
	SeqScans   int64      `json:"seq_scans"`
	LastVacuum *time.Time `json:"last_vacuum"`
	Bloat      *int64     `json:"bloat"`
}

type Index struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Scans  int64  `json:"scans"`
	Unique bool   `json:"unique"`
	Bloat  *int64 `json:"bloat"` // B-tree only
}

const userRel = `n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'`

// Tables lists the largest tables. The bloat estimate compares the real size
// with what the rows would need: per row a 4 byte line pointer and a 24 byte
// header plus the average column widths, rounded up to 8 bytes.
func Tables(ctx context.Context, db *pgxpool.Pool, limit int) ([]Table, error) {
	rows, err := db.Query(ctx, `
		WITH rel AS (
			SELECT c.oid, n.nspname, c.relname, c.reltuples, c.relpages,
				coalesce((SELECT option_value::float8 FROM pg_options_to_table(c.reloptions) WHERE option_name = 'fillfactor'), 100) / 100 AS fill
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'm') AND `+userRel+`
			ORDER BY pg_total_relation_size(c.oid) DESC LIMIT $1
		), width AS (
			SELECT rel.oid, sum((1 - s.null_frac) * s.avg_width) AS data, count(s.attname) AS known,
				(SELECT count(*) FROM pg_attribute a WHERE a.attrelid = rel.oid AND a.attnum > 0 AND NOT a.attisdropped) AS cols
			FROM rel LEFT JOIN pg_stats s ON s.schemaname = rel.nspname AND s.tablename = rel.relname AND NOT s.inherited
			GROUP BY rel.oid
		)
		SELECT rel.nspname, rel.relname, pg_total_relation_size(rel.oid), pg_relation_size(rel.oid), pg_indexes_size(rel.oid),
			greatest(rel.reltuples, 0)::bigint, coalesce(st.n_dead_tup, 0), coalesce(st.seq_scan, 0), greatest(st.last_vacuum, st.last_autovacuum),
			CASE WHEN rel.reltuples > 0 AND w.known >= w.cols THEN greatest(0, pg_relation_size(rel.oid) -
				b.size * ceil(rel.reltuples * (28 + 8 * ceil(w.data / 8)) / ((b.size - 24) * rel.fill)))::bigint END
		FROM rel JOIN width w USING (oid) LEFT JOIN pg_stat_all_tables st ON st.relid = rel.oid,
			(SELECT current_setting('block_size')::float8 AS size) b
		ORDER BY 3 DESC`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.AppendRows([]Table{}, rows, func(r pgx.CollectableRow) (x Table, err error) {
		err = r.Scan(&x.Schema, &x.Name, &x.Total, &x.Heap, &x.Indexes, &x.Rows, &x.Dead, &x.SeqScans, &x.LastVacuum, &x.Bloat)
		return
	})
}

// Indexes lists the largest indexes. An index entry is a 4 byte line pointer
// and an 8 byte header plus the key; pages fill to 90% by default. B-trees
// that store duplicates once (PostgreSQL 13+) can hide some bloat.
func Indexes(ctx context.Context, db *pgxpool.Pool, limit int) ([]Index, error) {
	rows, err := db.Query(ctx, `
		WITH rel AS (
			SELECT c.oid, n.nspname, c.relname, t.relname AS tab, c.reltuples, i.indisunique, i.indkey, am.amname,
				coalesce((SELECT option_value::float8 FROM pg_options_to_table(c.reloptions) WHERE option_name = 'fillfactor'), 90) / 100 AS fill
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class t ON t.oid = i.indrelid
				JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_am am ON am.oid = c.relam
			WHERE c.relkind = 'i' AND `+userRel+`
			ORDER BY pg_relation_size(c.oid) DESC LIMIT $1
		), width AS (
			-- Plain key columns have statistics under the table, expressions under the index.
			SELECT rel.oid, sum((1 - s.null_frac) * s.avg_width) AS data, count(*) = count(s.attname) AS known
			FROM rel JOIN pg_attribute ia ON ia.attrelid = rel.oid
				LEFT JOIN pg_index i ON i.indexrelid = rel.oid
				LEFT JOIN pg_attribute ta ON ta.attrelid = i.indrelid AND ta.attnum = rel.indkey[ia.attnum - 1] AND ta.attnum > 0
				LEFT JOIN pg_stats s ON s.schemaname = rel.nspname AND NOT s.inherited
					AND s.tablename = CASE WHEN ta.attname IS NULL THEN rel.relname ELSE rel.tab END
					AND s.attname = coalesce(ta.attname, ia.attname)
			GROUP BY rel.oid
		)
		SELECT rel.nspname, rel.tab, rel.relname, pg_relation_size(rel.oid), coalesce(st.idx_scan, 0), rel.indisunique,
			CASE WHEN rel.amname = 'btree' AND rel.reltuples > 0 AND w.known THEN greatest(0, pg_relation_size(rel.oid) -
				b.size * (1 + ceil(rel.reltuples * (12 + 8 * ceil(w.data / 8)) / ((b.size - 40) * rel.fill))))::bigint END
		FROM rel JOIN width w USING (oid) LEFT JOIN pg_stat_all_indexes st ON st.indexrelid = rel.oid,
			(SELECT current_setting('block_size')::float8 AS size) b
		ORDER BY 4 DESC`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.AppendRows([]Index{}, rows, func(r pgx.CollectableRow) (x Index, err error) {
		err = r.Scan(&x.Schema, &x.Table, &x.Name, &x.Size, &x.Scans, &x.Unique, &x.Bloat)
		return
	})
}
