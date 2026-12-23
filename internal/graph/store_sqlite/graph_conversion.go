package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

// Chunked conversion of nodes and edges to a new layout.
//
// A step that changes how the two graph tables are stored has to copy both of
// them and rebuild every index. Done in one transaction, that needs the size of
// the whole store again in the -wal file, and an interruption starts it over.
// The conversion below does the same work in many short transactions, each
// followed by a checkpoint, and records where it is in the transaction that
// moved it there. A crash, a kill or a full disk at any point leaves a
// consistent store, and the next Open continues from the last commit.
//
// The phases, in order:
//
//	drop    the triggers of both tables and the old indexes of the ones that
//	        will be copied go, one transaction each. The pages they free are
//	        where the copies are written, so the file does not grow by a second
//	        copy of the graph.
//	nodes   rows are copied by (view_gen, id) into a table of the new layout;
//	        the last transaction swaps it in under the old name.
//	edges   the same for edges; row ids are kept. The unique index is built before
//	        the swap.
//	index   the other indexes of the new layout, one transaction each.
//
// A table that is in the new layout already is left as it is, with its indexes
// unless their definition changed. It keeps the rows of its dead generations, and
// the space check does not count what building its indexes over them would take.
//
// Until a table is swapped its old copy is complete, so a binary whose layout
// differs from the one a conversion was started for discards the partial copy
// and starts again from the tables that are there.
//
// The store carries the target schema version from the first transaction on:
// an older binary must refuse a store whose indexes are gone and whose rows are
// half copied. The row in graph_conversion is what says the version is not
// reached yet; Open deletes it in the transaction that ends the upgrade.
//
// Only the holder of the store lock may convert (see lockStoreForUpgrade), and
// the record moves only from exactly where this run left it, so a second
// converter fails instead of repeating or skipping rows.
//
// Generations the catalog already considers dead are not copied. They are
// fenced as retiring first, exactly as their retirement would do, so nothing
// can start to use one between the decision and the retirement that deletes
// what is left of it.

const (
	graphConversionTable        = "graph_conversion"
	graphConversionSkippedTable = "graph_conversion_skipped"

	// graphConversionChunkRows bounds one copying transaction, and with it the
	// -wal file and the work a crash can repeat. The edge dedup index takes its
	// rows in no useful order, so much smaller chunks write its pages again and
	// again: 50,000 rows made the edge copy of a 5 GB store 1.6 times slower.
	graphConversionChunkRows = 200_000
	graphConversionCacheKiB  = 64 << 10
)

var graphConversionDDL = []string{
	`CREATE TABLE ` + graphConversionTable + ` (
    id           INTEGER PRIMARY KEY CHECK (id = 1),
    layout       TEXT NOT NULL,
    from_version INTEGER NOT NULL,
    phase        TEXT NOT NULL,
    view_gen     INTEGER,
    last_id,
    rows_done    INTEGER NOT NULL DEFAULT 0,
    table_done   INTEGER NOT NULL DEFAULT 0,
    rows_total   INTEGER NOT NULL DEFAULT 0
)`,
	`CREATE TABLE ` + graphConversionSkippedTable + ` (view_gen INTEGER PRIMARY KEY)`,
}

const (
	graphConversionDrop  = "drop"
	graphConversionNodes = "nodes"
	graphConversionEdges = "edges"
	graphConversionIndex = "index"
	graphConversionDone  = "done"
)

// graphLayout is one stored form of nodes and edges, and the only part of a
// conversion that depends on it. To store the graph in another form, implement
// it, make it currentGraphLayout, and append a schemaMigrations step with
// convertsGraph set; createGraphCoreIndexes builds the new form's indexes.
//
// The converter guarantees a layout:
//   - calls in a fixed order: create once per table, then copyRows for ranges
//     that never overlap and rise by (view_gen, id), nodes before edges;
//   - that generations found dead are never in a range;
//   - that each copyRows commits together with the resume record. After a crash,
//     a kill or a full disk the next start repeats only ranges whose writes
//     were rolled back, so copyRows need not cope with rows already there;
//   - that table is complete and unchanged until its last range is copied, and
//     is then dropped, rebuilt renamed to it, and the edges row id counter
//     carried over.
//
// A layout guarantees the converter, and the rest of the store:
//   - every row of a range is written, once, with the same view_gen and values.
//     Edges keep their id: ids only ever grow and are never used again, so the
//     edges table needs id INTEGER PRIMARY KEY AUTOINCREMENT, and readers page
//     through it by (view_gen, id) with edges_by_generation;
//   - whatever copyRows writes outside rebuilt goes through the same
//     transaction. State it keeps in memory must be rebuilt from the store: a
//     rollback or a restart can drop what the last call wrote;
//   - a value it cannot represent is an error, never a guess.
//
// Every range is verified before it commits: copyRows must report as many rows
// as the range holds, or the conversion stops with the store as it was before
// the range. Before a table is swapped, the rows written are compared with a
// scan of the old table itself, which a damaged index cannot mislead. Neither
// compares values; a layout's own tests must read a converted store back and
// compare it with the original.
type graphLayout interface {
	// name identifies the layout in a store's resume record. A conversion that
	// was started for another name is started over.
	name() string
	// created reports whether table is already stored in this layout. It must
	// not mistake any earlier form for it: such a table is not converted.
	created(db schemaColumnDB, table string) (bool, error)
	// create makes rebuilt, an empty table that will take table's place, and
	// whatever else its rows need. Side tables an abandoned conversion left
	// behind must be replaced.
	create(db schemaColumnDB, table, rebuilt string) error
	// copyRows writes the rows of table in the range into rebuilt and returns
	// how many it wrote.
	copyRows(ctx context.Context, tx *sql.Tx, table, rebuilt string, rows graphRowRange) (int64, error)
	// check fails when the complete copy in rebuilt cannot take table's place. An
	// interrupted conversion may check a copy again.
	check(db schemaColumnDB, table, rebuilt string) error
}

// graphRowRange is a run of one generation's rows in id order: after < id <=
// through, or every id up to through when after is nil.
type graphRowRange struct {
	generation     int64
	after, through any
	count          int64 // rows in the range
}

func (r graphRowRange) where() (string, []any) {
	if r.after == nil {
		return `view_gen = ? AND id <= ?`, []any{r.generation, r.through}
	}
	return `view_gen = ? AND id > ? AND id <= ?`, []any{r.generation, r.after, r.through}
}

// graphRowIndex is the index a table's rows are walked by.
func graphRowIndex(table string) (name, ddl string) {
	if table == "nodes" {
		return nodesByGenerationIndexName, nodesByGenerationIndexDDL
	}
	return edgesByGenerationIndexName, edgesByGenerationIndexDDL
}

func graphRebuiltTable(table string) string { return table + "_conversion" }

// compactEdgeLayout stores node rows as they are, with the generation leading
// their primary key, and edge rows with keys in place of their texts
// (edge_dictionary.go).
type compactEdgeLayout struct{}

func (compactEdgeLayout) name() string { return "compact_edges" }

func (compactEdgeLayout) created(db schemaColumnDB, table string) (bool, error) {
	if table == "nodes" {
		return schemaProbe(db, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('nodes') WHERE name = ? AND pk = 1)`, viewGenColumnName)
	}
	text, err := textEdges(db)
	return !text, err
}

func (compactEdgeLayout) create(db schemaColumnDB, table, rebuilt string) error {
	if table == "nodes" {
		return createRebuiltNodes(db, rebuilt)
	}
	for _, dictionary := range edgeDictionaryTables {
		if _, err := db.Exec(`DROP TABLE IF EXISTS ` + dictionary.name); err != nil {
			return err
		}
	}
	_, err := db.Exec(edgeDictionarySchemaSQL + `CREATE TABLE ` + rebuilt + edgesTableBody)
	return err
}

func (compactEdgeLayout) copyRows(ctx context.Context, tx *sql.Tx, table, rebuilt string, rows graphRowRange) (int64, error) {
	index, _ := graphRowIndex(table)
	source := table + ` INDEXED BY ` + index
	where, args := rows.where()
	var copyRows string
	if table == "nodes" {
		columns, err := sharedCopyColumns(tx, table, rebuilt)
		if err != nil {
			return 0, err
		}
		copyRows = copyGraphRowsSQL(source, rebuilt, columns, viewGenColumnName, "id", where)
	} else {
		// New texts are numbered in order of first use, as a writer does.
		for _, ddl := range []string{
			`INSERT INTO symbol_ids(text) SELECT text FROM (
    SELECT from_id AS text, 2 * min(id) AS first FROM ` + source + ` WHERE ` + where + ` GROUP BY 1
    UNION ALL
    SELECT to_id, 2 * min(id) + 1 FROM ` + source + ` WHERE ` + where + ` GROUP BY 1) AS used
WHERE NOT EXISTS (SELECT 1 FROM symbol_ids AS known WHERE known.text = used.text)
GROUP BY text ORDER BY min(first)`,
			`INSERT INTO edge_paths(text) SELECT text FROM (
    SELECT file_path AS text, min(id) AS first FROM ` + source + ` WHERE ` + where + ` GROUP BY 1) AS used
WHERE NOT EXISTS (SELECT 1 FROM edge_paths AS known WHERE known.text = used.text)
ORDER BY first`,
		} {
			bound := args
			if strings.Count(ddl, `view_gen = ?`) == 2 {
				bound = slices.Concat(args, args)
			}
			if _, err := tx.ExecContext(ctx, ddl, bound...); err != nil {
				return 0, err
			}
		}
		copyRows = compactEdgeCopySQL(source, rebuilt, where)
	}
	result, err := tx.ExecContext(ctx, copyRows, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// check builds the unique index of the new edges: two rows of one edge, which only
// a damaged old index lets through, have to fail while the old rows are still there.
func (compactEdgeLayout) check(db schemaColumnDB, table, rebuilt string) error {
	if table == "nodes" {
		return nil // copied under their primary key
	}
	_, err := db.Exec(strings.Replace(edgesByFromLineKindIndexDDL, " ON edges(", " ON "+rebuilt+"(", 1))
	return err
}

// unresolvedTargetSQL is graph.IsUnresolvedTarget. The text layout computed
// is_unresolved with LIKE, which ignores case: a Ruby target like
// app.rb::Unresolved::Orders.check was marked too.
const unresolvedTargetSQL = `(substr(to_id, 1, 12) = 'unresolved::' OR instr(to_id, '::unresolved::') > 0)`

// compactEdgeCopySQL copies rows of a text edges table whose texts the
// dictionaries already hold. A text without a key is NULL, which the table
// refuses.
func compactEdgeCopySQL(source, rebuilt, where string) string {
	return `INSERT INTO ` + rebuilt + `(id, view_gen, from_key, to_key, kind, file_key, line, confidence, confidence_label,
    origin, tier, cross_repo, is_unresolved, resolve_terminal, resolve_terminal_reason, semantic_source, meta)
SELECT id, view_gen,
       (SELECT key FROM symbol_ids WHERE text = from_id), (SELECT key FROM symbol_ids WHERE text = to_id), kind,
       (SELECT key FROM edge_paths WHERE text = file_path), line, confidence, confidence_label,
       origin, tier, cross_repo, ` + unresolvedTargetSQL + `, resolve_terminal, resolve_terminal_reason, semantic_source, meta
FROM ` + source + ` WHERE ` + where + ` ORDER BY id`
}

func schemaProbe(db schemaColumnDB, query string, args ...any) (bool, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var ok bool
	if rows.Next() {
		if err := rows.Scan(&ok); err != nil {
			return false, err
		}
	}
	return ok, rows.Err()
}

// currentGraphLayout is the layout schema version currentSchemaVersion stores.
var currentGraphLayout graphLayout = compactEdgeLayout{}

// tablesToConvert returns the graph tables that still have to be copied into
// layout.
func tablesToConvert(db schemaColumnDB, layout graphLayout) ([]string, error) {
	var tables []string
	for _, table := range []string{"nodes", "edges"} {
		created, err := layout.created(db, table)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", table, err)
		}
		if !created {
			tables = append(tables, table)
		}
	}
	return tables, nil
}

func graphConversionPending(db schemaColumnDB, layout graphLayout) (bool, error) {
	tables, err := tablesToConvert(db, layout)
	return len(tables) > 0, err
}

// graphConversionState is the resume record.
type graphConversionState struct {
	layout      string
	fromVersion int
	phase       string
	generation  sql.NullInt64
	lastID      any
	rowsDone    int64
	tableDone   int64 // rows of the table being copied
	rowsTotal   int64
}

// readGraphConversion returns the resume record, or nil when no conversion is
// under way.
func readGraphConversion(db schemaColumnDB) (*graphConversionState, error) {
	exists, err := schemaProbe(db, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?)`, graphConversionTable)
	if err != nil || !exists {
		return nil, err
	}
	rows, err := db.Query(`SELECT layout, from_version, phase, view_gen, last_id, rows_done, table_done, rows_total FROM ` + graphConversionTable)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	state := &graphConversionState{}
	if err := rows.Scan(&state.layout, &state.fromVersion, &state.phase, &state.generation, &state.lastID, &state.rowsDone, &state.tableDone, &state.rowsTotal); err != nil {
		return nil, err
	}
	return state, rows.Err()
}

// beginGraphConversion records that a conversion to layout is under way, inside
// the transaction that ran the steps before it, and fences the store against
// older binaries by stamping version.
func beginGraphConversion(tx *sql.Tx, layout graphLayout, from, version int) error {
	for _, table := range []string{graphConversionTable, graphConversionSkippedTable, graphRebuiltTable("nodes"), graphRebuiltTable("edges")} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			return err
		}
	}
	// A table cannot take another's name while a view refers to it. Open creates
	// the view again.
	if _, err := tx.Exec(`DROP VIEW IF EXISTS edges_text`); err != nil {
		return err
	}
	for _, ddl := range graphConversionDDL {
		if _, err := tx.Exec(ddl); err != nil {
			return err
		}
	}
	if err := skipDeadGenerations(tx); err != nil {
		return fmt.Errorf("skip dead generations: %w", err)
	}
	total, err := graphConversionRows(tx, layout)
	if err != nil {
		return fmt.Errorf("count rows: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO `+graphConversionTable+`(id, layout, from_version, phase, rows_total) VALUES (1, ?, ?, ?, ?)`,
		layout.name(), from, graphConversionDrop, total); err != nil {
		return err
	}
	_, err = tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version))
	return err
}

// deadGenerationsSQL selects the generations the catalog would let a retirement
// delete right now: superseded, failed or retiring, or ready under a graph that
// was deleted, and referenced by nothing but generations already chosen.
//
// A dedicated base of a graph that still exists is left alone unless it is
// already retiring: a few replaced bases are kept on purpose, for a revert, and
// a failed one may be retried. So is a building generation, whose builder may
// resume it, and a ready one no route names, which its checkout may adopt.
var deadGenerationsSQL = `
SELECT g.generation_id FROM view_generations g
WHERE g.generation_id > 0
  AND g.generation_id NOT IN (SELECT view_gen FROM ` + graphConversionSkippedTable + `)
  AND (g.state = 'retiring'
    OR (g.graph_id <> '' AND NOT EXISTS (SELECT 1 FROM dedicated_graphs d WHERE d.graph_id = g.graph_id)
        AND g.state IN ('superseded', 'failed', 'ready'))
    OR (g.state IN ('superseded', 'failed') AND g.generation_kind <> 'dedicated'))
  AND NOT (` + viewGenerationReferencedExceptSQL("g.generation_id",
	` AND generation_id NOT IN (SELECT view_gen FROM `+graphConversionSkippedTable+`)`) + `)`

func skipDeadGenerations(tx *sql.Tx) error {
	if err := collectDeadGenerations(tx); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE view_generations SET state = 'retiring'
WHERE state <> 'retiring' AND generation_id IN (SELECT view_gen FROM ` + graphConversionSkippedTable + `)`)
	return err
}

func collectDeadGenerations(tx *sql.Tx) error {
	// A chain is dead from its newest generation down: each round can free the
	// bases of the generations the round before it chose.
	for {
		result, err := tx.Exec(`INSERT INTO ` + graphConversionSkippedTable + `(view_gen) ` + deadGenerationsSQL)
		if err != nil {
			return err
		}
		if added, err := result.RowsAffected(); err != nil {
			return err
		} else if added == 0 {
			return nil
		}
	}
}

// graphConversionRows is how many rows the conversion will copy, from the
// per-generation counters, or 0 when the store has none it can trust.
func graphConversionRows(tx *sql.Tx, layout graphLayout) (int64, error) {
	seeded, err := schemaProbe(tx, `SELECT (SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN (?, ?)) = 2
 AND (SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND tbl_name IN ('nodes', 'edges') AND name LIKE '`+rowCountsTable+`_%') = 6`,
		rowCountsTable, rowCountsState)
	if err != nil || !seeded {
		return 0, err
	}
	tables, err := tablesToConvert(tx, layout)
	if err != nil || len(tables) == 0 {
		return 0, err
	}
	var total int64
	err = tx.QueryRow(`SELECT COALESCE(SUM(` + strings.Join(tables, " + ") + `), 0) FROM ` + rowCountsTable + `
WHERE (SELECT seeded FROM ` + rowCountsState + ` WHERE id = 1) = 1
  AND view_gen NOT IN (SELECT view_gen FROM ` + graphConversionSkippedTable + `)`).Scan(&total)
	return max(total, 0), err
}

// graphConversionCopiedShare is the share of the rows of the tables to convert
// that a conversion of the store db reads would copy. db may be read only: the
// generations to skip are collected in a temporary table. Whatever cannot be
// told counts as copied.
func graphConversionCopiedShare(db *sql.DB, layout graphLayout) float64 {
	tx, err := db.Begin()
	if err != nil {
		return 1
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`CREATE TEMP TABLE ` + graphConversionSkippedTable + ` (view_gen INTEGER PRIMARY KEY)`); err != nil {
		return 1
	}
	all, err := graphConversionRows(tx, layout)
	if err != nil || all == 0 || collectDeadGenerations(tx) != nil {
		return 1
	}
	copied, err := graphConversionRows(tx, layout)
	if err != nil {
		return 1
	}
	return float64(copied) / float64(all)
}

// finishGraphConversion stamps version and forgets the resume record, if there
// is one, in one transaction: until it commits, the next Open runs what is left
// of the upgrade.
func finishGraphConversion(db *sql.DB, version int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{graphConversionTable, graphConversionSkippedTable} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return err
	}
	return tx.Commit()
}

// graphConverter runs the phases on one writer connection.
type graphConverter struct {
	ctx       context.Context
	conn      *sql.Conn
	layout    graphLayout
	version   int
	chunkRows int
	report    func(detail string, percent int)
	hook      upgradeHook

	state *graphConversionState
	skip  map[int64]bool
}

// convertGraph runs the conversion the store's resume record describes from
// wherever it stopped.
func convertGraph(ctx context.Context, db *sql.DB, layout graphLayout, version, chunkRows int, report func(string, int), hook upgradeHook) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if chunkRows <= 0 {
		chunkRows = graphConversionChunkRows
	}
	if report == nil {
		report = func(string, int) {}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	c := &graphConverter{ctx: ctx, conn: conn, layout: layout, version: version, chunkRows: chunkRows, report: report, hook: hook}
	restore, err := c.configure()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, restore()) }()
	if c.state, err = readGraphConversion(c); err != nil {
		return err
	}
	if c.state == nil {
		return errors.New("no conversion is under way")
	}
	if err := c.loadSkipped(); err != nil {
		return err
	}
	// The upgrade starts by folding whatever -wal the last run left behind.
	if err := c.checkpoint(); err != nil {
		return err
	}
	return c.run()
}

// configure gives the connection what a bulk copy needs: a larger page cache,
// and sorts that spill to files beside the store instead of growing in memory.
func (c *graphConverter) configure() (restore func() error, err error) {
	var path string
	if err := c.conn.QueryRowContext(c.ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		return nil, err
	}
	if path == "" {
		return func() error { return nil }, nil
	}
	if err := vacuumTempDirectoryGate.LockContext(c.ctx); err != nil {
		return nil, err
	}
	previous, err := vacuumTempDirectory(c.ctx, c.conn)
	if err != nil {
		vacuumTempDirectoryGate.Unlock()
		return nil, err
	}
	restore = func() error {
		defer vacuumTempDirectoryGate.Unlock()
		ctx := context.Background()
		_, cacheErr := c.conn.ExecContext(ctx, `PRAGMA cache_size = -32768`)
		_, storeErr := c.conn.ExecContext(ctx, `PRAGMA temp_store = MEMORY`)
		return errors.Join(cacheErr, storeErr, setVacuumTempDirectory(ctx, c.conn, previous))
	}
	for _, pragma := range []string{
		fmt.Sprintf(`PRAGMA cache_size = -%d`, graphConversionCacheKiB),
		`PRAGMA temp_store = FILE`,
	} {
		if _, err := c.conn.ExecContext(c.ctx, pragma); err != nil {
			return nil, errors.Join(err, restore())
		}
	}
	if err := setVacuumTempDirectory(c.ctx, c.conn, filepath.Dir(path)); err != nil {
		return nil, errors.Join(err, restore())
	}
	return restore, nil
}

// Query and Exec make the converter a schemaColumnDB: every statement a schema
// helper runs through it is its own transaction, checkpointed at once.
func (c *graphConverter) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(c.ctx, query, args...)
}

func (c *graphConverter) Exec(query string, args ...any) (sql.Result, error) {
	result, err := c.conn.ExecContext(c.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return result, c.checkpoint()
}

// checkpoint folds the -wal file into the store and truncates it. Another
// process reading the store can hold it back; the next one catches up.
func (c *graphConverter) checkpoint() error {
	var busy, frames, copied int
	return c.conn.QueryRowContext(c.ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &copied)
}

// tx runs one transaction and folds what it wrote into the store.
func (c *graphConverter) tx(run func(*sql.Tx) error) (err error) {
	defer func() {
		// A stop rolls the transaction back on its own, and the next use of it can
		// find that out before it looks at the context.
		if errors.Is(err, sql.ErrTxDone) && c.ctx.Err() != nil {
			err = c.ctx.Err()
		}
	}()
	tx, err := c.conn.BeginTx(c.ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return c.checkpoint()
}

func (c *graphConverter) loadSkipped() error {
	rows, err := c.Query(`SELECT view_gen FROM ` + graphConversionSkippedTable)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	c.skip = map[int64]bool{}
	for rows.Next() {
		var generation int64
		if err := rows.Scan(&generation); err != nil {
			return err
		}
		c.skip[generation] = true
	}
	return rows.Err()
}

func (c *graphConverter) run() error {
	for {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		var err error
		switch c.state.phase {
		case graphConversionDrop:
			err = c.dropOldIndexes()
		case graphConversionNodes:
			err = c.copyTable("nodes", graphConversionEdges)
		case graphConversionEdges:
			err = c.copyTable("edges", graphConversionIndex)
		case graphConversionIndex:
			err = c.buildIndexes()
		case graphConversionDone:
			return nil
		default:
			return fmt.Errorf("unknown conversion phase %q", c.state.phase)
		}
		if err != nil {
			return contextInterrupt(c.ctx, err)
		}
	}
}

// errGraphConversionMoved means the resume record is not where this converter
// left it: something else converts the same store.
var errGraphConversionMoved = errors.New("another process moved the conversion of this store")

// record moves the resume record to next, provided it still says what this
// converter last wrote or read.
func (c *graphConverter) record(tx *sql.Tx, next graphConversionState) error {
	result, err := tx.ExecContext(c.ctx, `UPDATE `+graphConversionTable+`
SET phase = ?, view_gen = ?, last_id = ?, rows_done = ?, table_done = ?
WHERE phase = ? AND view_gen IS ? AND last_id IS ? AND rows_done = ?`,
		next.phase, next.generation, next.lastID, next.rowsDone, next.tableDone,
		c.state.phase, c.state.generation, c.state.lastID, c.state.rowsDone)
	if err != nil {
		return err
	}
	if moved, err := result.RowsAffected(); err != nil {
		return err
	} else if moved != 1 {
		return errGraphConversionMoved
	}
	return nil
}

// enter runs one transaction that ends with the resume record in phase, with
// the copy position cleared.
func (c *graphConverter) enter(phase string, run func(*sql.Tx) error) error {
	next := *c.state
	next.phase, next.generation, next.lastID, next.tableDone = phase, sql.NullInt64{}, nil, 0
	if err := c.tx(func(tx *sql.Tx) error {
		if run != nil {
			if err := run(tx); err != nil {
				return err
			}
		}
		return c.record(tx, next)
	}); err != nil {
		return err
	}
	*c.state = next
	return nil
}

// dropOldIndexes drops the triggers of the two tables and their indexes, except
// the ones their rows are walked by. A table that needs no conversion also keeps
// every index that is as the new layout defines it.
func (c *graphConverter) dropOldIndexes() error {
	c.report("dropping the old indexes", 0)
	keepNodes, nodesDDL := graphRowIndex("nodes")
	keepEdges, edgesDDL := graphRowIndex("edges")
	converted, err := tablesToConvert(c, c.layout)
	if err != nil {
		return err
	}
	current := graphCoreIndexDDL()
	for i, ddl := range current {
		current[i] = strings.Replace(ddl, "IF NOT EXISTS ", "", 1) // as sqlite_schema has it
	}
	args := slices.Concat([]any{keepNodes, keepEdges}, toAnyArgs(converted), toAnyArgs(current))
	for {
		var kind, name string
		err := c.conn.QueryRowContext(c.ctx, `SELECT type, name FROM sqlite_schema
WHERE tbl_name IN ('nodes', 'edges') AND sql IS NOT NULL AND name NOT IN (?, ?)
  AND (type = 'trigger' OR type = 'index' AND (tbl_name IN (`+inPlaceholders(len(converted))+`) OR sql NOT IN (`+inPlaceholders(len(current))+`)))
ORDER BY type DESC, rowid LIMIT 1`, args...).Scan(&kind, &name)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if _, err := c.Exec(`DROP ` + kind + ` "` + name + `"`); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
		c.hook.at(convertOldIndexDropped, c.version)
	}
	for _, ddl := range []string{nodesDDL, edgesDDL} {
		if _, err := c.Exec(ddl); err != nil {
			return err
		}
	}
	return c.enter(graphConversionNodes, nil)
}

// copyTable copies what is left of table, swaps the copy in and enters next.
func (c *graphConverter) copyTable(table, next string) error {
	rebuilt := graphRebuiltTable(table)
	started, err := schemaProbe(c, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?)`, rebuilt)
	if err != nil {
		return err
	}
	if !started {
		created, err := c.layout.created(c, table)
		if err != nil {
			return err
		}
		if created {
			return c.enter(next, nil)
		}
		if err := c.tx(func(tx *sql.Tx) error { return c.layout.create(tx, table, rebuilt) }); err != nil {
			return fmt.Errorf("create %s: %w", rebuilt, err)
		}
	}
	for {
		c.reportCopied("copying", table)
		more, err := c.copyChunk(table, rebuilt)
		if err != nil {
			return fmt.Errorf("copy %s: %w", table, err)
		}
		if !more {
			break
		}
		c.hook.at(convertChunkPoint(table), c.version)
	}
	c.reportCopied("checking", table)
	if err := c.layout.check(c, table, rebuilt); err != nil {
		return fmt.Errorf("check the copy of %s: %w", table, err)
	}
	c.hook.at(convertCheckedPoint(table), c.version)
	if err := c.enter(next, func(tx *sql.Tx) error {
		if err := c.verifyCopied(tx, table); err != nil {
			return err
		}
		return replaceGraphTable(tx, table, rebuilt)
	}); err != nil {
		return fmt.Errorf("replace %s: %w", table, err)
	}
	c.hook.at(convertSwappedPoint(table), c.version)
	return nil
}

// verifyCopied compares the rows copied out of table with a scan of the table
// itself. The copy finds its rows through the generation index, and a damaged
// one would leave rows out without an error.
func (c *graphConverter) verifyCopied(tx *sql.Tx, table string) error {
	var rows int64
	if err := tx.QueryRowContext(c.ctx, `SELECT count(*) FROM `+table+` NOT INDEXED
WHERE view_gen NOT IN (SELECT view_gen FROM `+graphConversionSkippedTable+`)`).Scan(&rows); err != nil {
		return err
	}
	if rows != c.state.tableDone {
		return fmt.Errorf("%d rows copied, but the table holds %d", c.state.tableDone, rows)
	}
	return nil
}

func (c *graphConverter) reportCopied(doing, table string) {
	detail, percent := fmt.Sprintf("%s %s, %d rows done", doing, table, c.state.rowsDone), 0
	if total := c.state.rowsTotal; total > 0 {
		done := min(c.state.rowsDone, total)
		detail = fmt.Sprintf("%s %s, %d of %d rows", doing, table, done, total)
		percent = int(done * graphConversionCopyPercent / total)
	}
	c.report(detail, percent)
}

// copyChunk copies up to chunkRows rows and moves the resume record past them
// in the same transaction. It reports false once no row is left.
func (c *graphConverter) copyChunk(table, rebuilt string) (bool, error) {
	state := *c.state
	copied := int64(0)
	err := c.tx(func(tx *sql.Tx) error {
		for copied < int64(c.chunkRows) {
			if !state.generation.Valid || state.lastID == nil {
				found, err := c.nextGeneration(tx, table, &state)
				if err != nil {
					return err
				}
				if !found {
					break
				}
			}
			rows := graphRowRange{generation: state.generation.Int64, after: state.lastID}
			whole, err := c.chunkEnd(tx, table, &rows, int64(c.chunkRows)-copied)
			if err != nil {
				return err
			}
			if rows.through != nil {
				n, err := c.layout.copyRows(c.ctx, tx, table, rebuilt, rows)
				if err != nil {
					return err
				}
				if n != rows.count {
					return fmt.Errorf("%d of %d rows written for generation %d", n, rows.count, rows.generation)
				}
				copied += n
				state.lastID = rows.through
			}
			if whole {
				state.lastID = nil
			}
		}
		if copied == 0 {
			return nil
		}
		state.rowsDone += copied
		state.tableDone += copied
		if err := c.record(tx, state); err != nil {
			return err
		}
		c.hook.at(convertInChunkPoint(table), c.version)
		return nil
	})
	if err != nil {
		return false, err
	}
	if copied == 0 {
		// Nothing was recorded, so the position must stay the recorded one.
		return false, nil
	}
	*c.state = state
	return true, nil
}

// nextGeneration moves state to the first row of the next generation to copy.
func (c *graphConverter) nextGeneration(tx *sql.Tx, table string, state *graphConversionState) (bool, error) {
	index, _ := graphRowIndex(table)
	after := int64(math.MinInt64)
	if state.generation.Valid {
		after = state.generation.Int64
	}
	for {
		var next sql.NullInt64
		if err := tx.QueryRowContext(c.ctx, `SELECT min(view_gen) FROM `+table+` INDEXED BY `+index+` WHERE view_gen > ?`, after).Scan(&next); err != nil {
			return false, err
		}
		if !next.Valid {
			return false, nil
		}
		if !c.skip[next.Int64] {
			state.generation, state.lastID = next, nil
			return true, nil
		}
		after = next.Int64
	}
}

// chunkEnd sets where a run of at most limit rows ends, and how many it holds. It reports true when
// the run reaches the generation's last row.
func (c *graphConverter) chunkEnd(tx *sql.Tx, table string, rows *graphRowRange, limit int64) (bool, error) {
	index, _ := graphRowIndex(table)
	from, args := ``, []any{rows.generation}
	if rows.after != nil {
		from, args = ` AND id > ?`, append(args, rows.after)
	}
	err := tx.QueryRowContext(c.ctx, `SELECT id FROM `+table+` INDEXED BY `+index+` WHERE view_gen = ?`+from+
		` ORDER BY id LIMIT 1 OFFSET ?`, append(args, limit-1)...).Scan(&rows.through)
	if !errors.Is(err, sql.ErrNoRows) {
		rows.count = limit
		return false, err
	}
	err = tx.QueryRowContext(c.ctx, `SELECT max(id), count(*) FROM `+table+` INDEXED BY `+index+` WHERE view_gen = ?`+from, args...).Scan(&rows.through, &rows.count)
	return true, err
}

func (c *graphConverter) buildIndexes() error {
	builds := &graphIndexBuilds{graphConverter: c, total: graphCoreIndexCount()}
	if err := createGraphCoreIndexes(builds); err != nil {
		return err
	}
	return c.enter(graphConversionDone, nil)
}

// graphIndexBuilds reports each index createGraphCoreIndexes builds through it.
type graphIndexBuilds struct {
	*graphConverter
	built, total int
}

func (b *graphIndexBuilds) Exec(query string, args ...any) (sql.Result, error) {
	b.report(fmt.Sprintf("building index %d of %d", b.built+1, b.total),
		graphConversionCopyPercent+b.built*(100-graphConversionCopyPercent)/b.total)
	result, err := b.graphConverter.Exec(query, args...)
	if err == nil {
		b.built++
		b.hook.at(convertIndexBuilt, b.version)
	}
	return result, err
}

// graphConversionCopyPercent is the share of the work the copies are, for
// progress; the index builds are the rest.
const graphConversionCopyPercent = 60
