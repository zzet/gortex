package store_sqlite

import "database/sql"

// The edges table as schema versions before edgeTextsOnceSchemaVersion stored
// it, with every node id and path in the row. Nothing writes this form any more.
// The steps up to that version still run on it, and must find it as it was: the
// definitions below are frozen.

// isUnresolvedColumnDDL is the edges.is_unresolved generated column: a
// VIRTUAL, indexed boolean mirroring graph.IsUnresolvedTarget's two shapes
// (the bare `unresolved::Name` prefix and the multi-repo COPY-rewrite
// `<repoPrefix>::unresolved::Name` infix), computed by SQLite itself from
// to_id — no Go call site has to remember to keep it in sync. VIRTUAL, not
// STORED: SQLite refuses `ALTER TABLE ADD COLUMN ... STORED` on a non-empty
// table ("cannot add a STORED column"), which every real installed store is.
// VIRTUAL has no such restriction and is just as fast here — the read path
// always goes through the index below, and an index always stores its own
// materialised key values regardless of whether the underlying column is
// virtual or stored. Added via ensureEdgeColumns (ALTER TABLE) rather than
// baked into schemaSQL's CREATE TABLE so one code path handles both a fresh
// DB (column missing right after CREATE TABLE) and an existing one (column
// missing from before this was introduced) identically — see
// ensureNodeColumns for the same pattern on the nodes table.
//
// Measured on a real 26-repo store (2.57M edges, 847,684 unresolved, ~33%
// selectivity): replacing the OR'd `to_id` range/LIKE query with
// `is_unresolved = 1` cut EdgesWithUnresolvedTarget from 7.96s to 2.95s
// (2.7x). The prior approach of splitting the OR into two to_id-based
// queries (one indexed range, one LIKE) was WORSE (13.49s) despite a
// better-looking EXPLAIN QUERY PLAN: at ~33% selectivity the to_id index's
// matching rows are ordered by string value, so the mandatory per-row
// bookmark lookup back into the main table is effectively random I/O. The
// boolean column's matching rows are all rowid-tie-broken (identical index
// key), so its bookmark lookups land in ascending rowid order — sequential,
// not random. Same "SEARCH ... USING INDEX" in EXPLAIN QUERY PLAN either way;
// only real measurement told them apart.
const isUnresolvedColumnDDL = `is_unresolved INTEGER GENERATED ALWAYS AS (
    CASE WHEN (to_id >= 'unresolved::' AND to_id < 'unresolved:;') OR to_id LIKE '%::unresolved::%' THEN 1 ELSE 0 END
) VIRTUAL`

// memberReceiver* are virtual projections of the final `<file>::<type>`
// segment carried by a Go member_of edge target. rtrim(X, replace(X, ':',
// ”)) stops at X's final colon, which gives the final `::` delimiter without
// a reverse() user function. All graph IDs use colons only as `::`
// separators, so the two substrings exactly mirror strings.LastIndex(to,
// "::") in the resolver fallback while remaining indexable by SQLite.
const (
	memberReceiverPrefixExpr = `rtrim(to_id, replace(to_id, ':', ''))`
	memberReceiverFileExpr   = `substr(to_id, 1, length(` + memberReceiverPrefixExpr + `) - 2)`
	memberReceiverNameExpr   = `substr(to_id, length(` + memberReceiverPrefixExpr + `) + 1)`

	memberReceiverColumnDDL = `member_receiver TEXT GENERATED ALWAYS AS (
    CASE WHEN kind = 'member_of' AND instr(to_id, '::') > 1
              AND ` + memberReceiverNameExpr + ` <> ''
         THEN ` + memberReceiverNameExpr + ` ELSE NULL END
) VIRTUAL`

	// filepath.Dir for normalized graph paths, expressed with built-in SQLite
	// string functions so it can back an index on existing databases without
	// materializing or backfilling another copy of the value. The file
	// segment is separator-normalized like fileDirColumnDDL so the rebind
	// join's two sides agree on native-separator stores; changing the
	// expression needs a schemaMigrations entry, like file_dir.
	memberReceiverNormFileExpr = `replace(` + memberReceiverFileExpr + `, '\', '/')`

	memberReceiverDirColumnDDL = `member_receiver_dir TEXT GENERATED ALWAYS AS (
    CASE WHEN kind <> 'member_of' OR instr(to_id, '::') <= 1
              OR ` + memberReceiverNameExpr + ` = '' THEN NULL
         WHEN instr(` + memberReceiverNormFileExpr + `, '/') = 0 THEN '.'
         WHEN rtrim(rtrim(` + memberReceiverNormFileExpr + `,
                         replace(` + memberReceiverNormFileExpr + `, '/', '')), '/') = '' THEN '/'
         ELSE rtrim(rtrim(` + memberReceiverNormFileExpr + `,
                         replace(` + memberReceiverNormFileExpr + `, '/', '')), '/') END
) VIRTUAL`
)

// edgeGeneratedColumns is the set of edges.* generated columns ensureEdgeColumns
// adds to a table created before they existed — which, since none of them are
// in schemaSQL's CREATE TABLE, includes a freshly created table too.
// fromRepoColumnDDL mirrors graph.RepoPrefixOfID exactly: the substring
// before the first '/' when that slash is past position 1, else ” (bare
// unresolved sentinels and single-repo-mode ids). Same rationale as
// isUnresolvedColumnDDL: computed by SQLite from from_id, no Go call site
// can forget to keep it in sync, and the scoped resolver pushdown can test
// repo membership as a plain column. Parity is asserted against the Go
// helper by TestEdgeScopeColumnsMirrorGoHelpers.
const fromRepoColumnDDL = `from_repo TEXT GENERATED ALWAYS AS (
    CASE WHEN instr(from_id, '/') > 1 THEN substr(from_id, 1, instr(from_id, '/') - 1) ELSE '' END
) VIRTUAL`

// toRepoUnresolvedColumnDDL mirrors graph.UnresolvedRepoPrefix exactly for
// the shapes the pending scan can see (is_unresolved = 1 guarantees one of
// the two unresolved encodings): ” for the bare `unresolved::` prefix form,
// the leading `<repo>` for the `<repo>::unresolved::` infix form, NULL for
// anything else. NULL is deliberately fail-open — a consumer predicate must
// treat it as "load the row and let the Go filter decide".
const toRepoUnresolvedColumnDDL = `to_repo_unresolved TEXT GENERATED ALWAYS AS (
    CASE WHEN to_id >= 'unresolved::' AND to_id < 'unresolved:;' THEN ''
         WHEN instr(to_id, '::unresolved::') > 1 THEN substr(to_id, 1, instr(to_id, '::unresolved::') - 1)
         ELSE NULL END
) VIRTUAL`

var edgeGeneratedColumns = []struct {
	name string
	ddl  string
}{
	{"is_unresolved", isUnresolvedColumnDDL},
	{"member_receiver", memberReceiverColumnDDL},
	{"member_receiver_dir", memberReceiverDirColumnDDL},
	{"from_repo", fromRepoColumnDDL},
	{"to_repo_unresolved", toRepoUnresolvedColumnDDL},
}

// edgePromotedColumns lifts the resolver's resolve_terminal /
// resolve_terminal_reason keys and semantic_source provenance out of Meta
// into nullable columns — the edge-side sibling of promotedMetaColumns on
// nodes (see meta_json.go's "promoted edge columns" section for
// extractPromotedEdgeMeta/restorePromotedEdgeMeta and why a
// json_extract-derived generated column was tried first and abandoned:
// encodeMeta's common case is a custom flat binary codec, not JSON, so
// json_extract/json_valid against a real store's meta blobs evaluates to
// NULL for effectively every row). Plain (non-generated) columns, so they
// share ensureEdgeColumns' table_xinfo scan but are ordinary ALTER TABLE ADD
// COLUMN statements, not GENERATED ALWAYS AS expressions.
//
// Exists to let a future bulk classification query (replacing per-edge
// Go-side classifyTerminal calls in reconcileTerminalStamps) read the
// CURRENT terminal state as a plain indexed column instead of decoding
// Meta, and compare it against a freshly computed value to find only the
// edges whose state actually changed — reconcileTerminalStamps measured
// only ~1% of examined edges (9,599 of 833,828) ever change state.
var edgePromotedColumns = []struct {
	name string
	ddl  string
}{
	{"resolve_terminal", "resolve_terminal INTEGER"},
	{"resolve_terminal_reason", "resolve_terminal_reason TEXT"},
	{"semantic_source", "semantic_source TEXT"},
}

// ensureEdgeColumns adds edgeGeneratedColumns + edgePromotedColumns to an
// edges-shaped table created before they existed. Mirrors ensureNodeColumns'
// PRAGMA + conditional ALTER pattern, but queries table_xinfo rather than
// table_info: table_info silently OMITS generated columns from its result
// set (verified against the pinned modernc.org/sqlite driver — a reopened
// store's is_unresolved column is invisible to table_info, so the existence
// check always came back false and every reopen re-ran the ALTER, failing
// with "duplicate column name"). table_xinfo lists every column, generated
// ones included, with an extra hidden column table_info doesn't have — and
// works identically for the plain promoted columns too, so one scan serves
// both lists.
//
// table is a parameter because the v16 rebuild reconciles the replacement
// table before the rows are copied into it, under its temporary name.
func ensureEdgeColumns(db schemaColumnDB, table string) error {
	rows, err := db.Query(`PRAGMA table_xinfo(` + table + `)`)
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var (
			cid, notnull, pk, hidden int
			name, ctype              string
			dflt                     sql.NullString
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk, &hidden); err != nil {
			_ = rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, c := range edgeGeneratedColumns {
		if existing[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + c.ddl); err != nil {
			return err
		}
	}
	for _, c := range edgePromotedColumns {
		if existing[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + c.ddl); err != nil {
			return err
		}
	}
	return nil
}

// textEdgesTableBody is the same arrangement for edges. The synthetic AUTOINCREMENT
// primary key is unchanged — it names a physical row, not a logical edge — and
// the logical dedup key gains view_gen, again as its first column, so the same
// edge may exist once per generation and one generation's keys are adjacent. The
// promoted and generated columns are added by ensureEdgeColumns.
const textEdgesTableBody = ` (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    from_id          TEXT NOT NULL,
    to_id            TEXT NOT NULL,
    kind             TEXT NOT NULL,
    file_path        TEXT NOT NULL DEFAULT '',
    line             INTEGER NOT NULL DEFAULT 0,
    confidence       REAL NOT NULL DEFAULT 1.0,
    confidence_label TEXT NOT NULL DEFAULT '',
    origin           TEXT NOT NULL DEFAULT '',
    tier             TEXT NOT NULL DEFAULT '',
    cross_repo       INTEGER NOT NULL DEFAULT 0,
    ` + edgeViewGenColumnDDL + `,
    meta             BLOB,
    UNIQUE(view_gen, from_id, to_id, kind, file_path, line)
)`

// textEdgeIndexes are the indexes of a text edges table.
var textEdgeIndexes = []bulkDroppableIndex{
	{"edges_by_from", `CREATE INDEX IF NOT EXISTS edges_by_from ON edges(view_gen, from_id, kind)`},
	{"edges_by_from_line_kind", `CREATE INDEX IF NOT EXISTS edges_by_from_line_kind ON edges(view_gen, from_id, line, kind)`},
	{"edges_by_to", `CREATE INDEX IF NOT EXISTS edges_by_to ON edges(view_gen, to_id, kind)`},
	{"edges_by_js_module", `CREATE INDEX IF NOT EXISTS edges_by_js_module ON edges(view_gen, ` + jsModuleExpr + `) WHERE ` + jsModuleExpr + ` IS NOT NULL`},
	{"edges_by_kind", `CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(kind)`},
	{"edges_by_file", `CREATE INDEX IF NOT EXISTS edges_by_file ON edges(file_path, view_gen, id, kind)`},
	{"edges_by_generation", `CREATE INDEX IF NOT EXISTS edges_by_generation ON edges(view_gen, id)`},
	{contractOwnerGenerationIndexName, contractOwnerGenerationIndexDDL},
	{"edges_by_unresolved", `CREATE INDEX IF NOT EXISTS edges_by_unresolved ON edges(is_unresolved) WHERE is_unresolved = 1`},
	{"edges_fnvalue_prefixed", `CREATE INDEX IF NOT EXISTS edges_fnvalue_prefixed ON edges(view_gen, to_id) WHERE to_id LIKE '%::unresolved::fnvalue::%'`},
	{"edges_external", `CREATE INDEX IF NOT EXISTS edges_external ON edges(kind) WHERE (to_id GLOB 'dep::*' OR to_id GLOB 'external::*' OR to_id GLOB 'stdlib::*' OR to_id GLOB '*::stdlib::*' OR to_id GLOB 'external-call::*')`},
}

// textEdges reports whether edges still holds its node ids and paths as text.
func textEdges(db schemaColumnDB) (bool, error) {
	return schemaProbe(db, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('edges') WHERE name = 'from_id')`)
}

// upgradeStepIndex is the definition an index has while the steps up to version
// 51 run: that of the text layout for edges, the current one for nodes.
func upgradeStepIndex(name string) (bulkDroppableIndex, bool) {
	for _, registry := range [][]bulkDroppableIndex{textEdgeIndexes, bulkDroppableIndexes, bulkAlwaysLiveIndexes} {
		for _, idx := range registry {
			if idx.name == name {
				return idx, true
			}
		}
	}
	return bulkDroppableIndex{}, false
}
