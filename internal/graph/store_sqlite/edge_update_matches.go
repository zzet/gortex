package store_sqlite

import (
	"database/sql"
	"strings"
)

// Batch edge updates run in two steps over a connection-local match table.
//
// A staging INSERT drives from the chunk's own rows (VALUES or json_each) with
// CROSS JOIN and probes edges once per row on the full logical identity
// (edges_by_from_line_kind), recording the matched edge ids and the values to
// write. A single-table UPDATE then reaches each matched edge through its rowid
// and reads its values from the match table by primary key.
//
// The former UPDATE edges ... FROM <rows> let SQLite reorder the join, and
// whenever sqlite_stat1 under-counted a generation (analysis_limit caps it at
// 1001 rows), was empty, or was tiny and stale, the update drove from
// edges_by_to / edges_by_generation (view_gen=?) and visited every edge of the
// generation per chunk. Neither step here has a join the planner can turn
// around. A MATERIALIZED CTE would give the same plans in one statement, but
// its correlated lookup scans the whole chunk once per updated edge, which made
// these writers up to twice as slow as the statements they replace; the
// table's primary key makes that lookup a seek.
//
// Columns carry no declared type, so staged values keep their storage class
// and the edges columns apply their own affinity, as the former statements did.
// Every staging statement inserts each edge at most once: its callers dedupe
// logical identities, and one identity names one edge.
//
// Staged rows never outlive their chunk: the apply is followed, in the same
// transaction, by a clear that also returns the table's pages
// (writer_temp_scratch.go), so a chunk of large metadata does not stay
// resident on the writer connection after commit.
const edgeUpdateMatchTableSQL = `CREATE TEMP TABLE IF NOT EXISTS edge_update_matches (
	edge_id INTEGER PRIMARY KEY,
	to_key,
	is_unresolved,
	kind,
	confidence,
	confidence_label,
	origin,
	tier,
	cross_repo,
	meta,
	resolve_terminal,
	resolve_terminal_reason,
	semantic_source
)`

const edgeUpdateMatchClearSQL = `DELETE FROM temp.edge_update_matches`

// edgeUpdateMatchApplySQL builds the UPDATE that copies columns from the match
// table into the matched edges. verb is "UPDATE" or "UPDATE OR IGNORE".
func edgeUpdateMatchApplySQL(verb string, columns ...string) string {
	sourced := make([]string, len(columns))
	for i, column := range columns {
		sourced[i] = "m." + column
	}
	target, source := columns[0], sourced[0]
	if len(columns) > 1 {
		target = "(" + strings.Join(columns, ", ") + ")"
		source = strings.Join(sourced, ", ")
	}
	return verb + ` edges
SET ` + target + ` = (
	SELECT ` + source + `
	FROM temp.edge_update_matches AS m
	WHERE m.edge_id = edges.id
)
WHERE id IN (SELECT edge_id FROM temp.edge_update_matches)`
}

// applyEdgeUpdateMatches stages one chunk with stage and its arguments, runs
// apply, then clears the table. The result is apply's: its RowsAffected is the
// number of edges the chunk changed. On error the caller rolls tx back, which
// also discards anything staged.
func applyEdgeUpdateMatches(tx *sql.Tx, stage string, stageArgs []any, apply string) (sql.Result, error) {
	if _, err := tx.Exec(edgeUpdateMatchTableSQL); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(stage, stageArgs...); err != nil {
		return nil, err
	}
	result, err := tx.Exec(apply)
	if err != nil {
		return nil, err
	}
	if err := clearTempScratch(tx, edgeUpdateMatchClearSQL); err != nil {
		return nil, err
	}
	return result, nil
}
