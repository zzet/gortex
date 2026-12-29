package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// conversionStore writes a store with a base generation and one generation per
// entry of states, then puts nodes and edges back into the layout schema 50
// had, with the generation behind the row identity. Each state is written as
// "state", "state:kind" or "state:kind:graph"; bases names, by position, the
// earlier entry a generation is based on. It returns the generation ids.
func conversionStore(t *testing.T, rows int, states []string, bases map[int]int) (string, []int64) {
	t.Helper()
	return conversionStoreIn(t, useSchema50GraphLayout, rows, states, bases)
}

// useSchema53GraphLayout keeps the nodes: schema 53 stored them as they are now.
func useSchema53GraphLayout(t *testing.T, db *sql.DB) {
	t.Helper()
	useTextEdges(t, db)
	require.NoError(t, setUserVersion(db, generationRowsTogetherSchemaVersion))
}

func conversionStoreIn(t *testing.T, layout func(*testing.T, *sql.DB), rows int, states []string, bases map[int]int) (string, []int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	fill := func(s *Store, prefix string, rows int) {
		nodes, edges := make([]*graph.Node, 0, rows), make([]*graph.Edge, 0, 2*rows)
		for i := range rows {
			file := fmt.Sprintf("pkg/file%d.go", i%7)
			id := fmt.Sprintf("repo/%s::%s%d", file, prefix, i)
			nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: fmt.Sprintf("%s%d", prefix, i), FilePath: file, RepoPrefix: "repo"})
			for step := range 2 {
				j := (i + step + 1) % rows
				edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("repo/pkg/file%d.go::%s%d", j%7, prefix, j), Kind: graph.EdgeCalls, FilePath: file, Line: i})
			}
		}
		require.NoError(t, s.AddBatchChecked(nodes, edges))
	}
	fill(s, "Base", rows)
	ids := make([]int64, len(states))
	for i := range states {
		ids[i] = int64(10 + i)
		fill(s.AtGeneration(ids[i]), fmt.Sprintf("Gen%d_", i), 5)
	}
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	require.NoError(t, s.Close())

	withRawDB(t, path, func(db *sql.DB) {
		insertWithDefaults(t, db, "dedicated_graphs", map[string]any{"graph_id": "live"})
		for i, spec := range states {
			parts := append(strings.Split(spec, ":"), "", "")
			kind, graphID := parts[1], parts[2]
			if kind == "" {
				kind = "commit"
			}
			if graphID == "" {
				graphID = "live"
			}
			var base any
			if at, ok := bases[i]; ok {
				base = ids[at]
			}
			insertWithDefaults(t, db, "view_generations", map[string]any{
				"generation_id": ids[i], "state": parts[0], "generation_kind": kind, "owner_kind": "dedicated_graph",
				"graph_id": graphID, "base_generation_id": base,
			})
		}
		layout(t, db)
	})
	return path, ids
}

// insertWithDefaults inserts a row, giving every required column that values
// does not name an empty value unique to the row.
func insertWithDefaults(t *testing.T, db *sql.DB, table string, values map[string]any) {
	t.Helper()
	rows, err := db.Query(`SELECT name, type FROM pragma_table_info(?) WHERE "notnull" = 1 AND dflt_value IS NULL`, table)
	require.NoError(t, err)
	required := map[string]string{}
	for rows.Next() {
		var name, kind string
		require.NoError(t, rows.Scan(&name, &kind))
		required[name] = kind
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	for name, kind := range required {
		if _, ok := values[name]; ok {
			continue
		}
		if kind == "INTEGER" {
			values[name] = 0
		} else {
			values[name] = fmt.Sprint(name, values["generation_id"], values["graph_id"])
		}
	}
	var names, marks []string
	var args []any
	for name, value := range values {
		names, marks, args = append(names, name), append(marks, "?"), append(args, value)
	}
	_, err = db.Exec(`INSERT INTO `+table+`(`+strings.Join(names, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
	require.NoError(t, err)
}

// useSchema50GraphLayout rebuilds nodes and edges with their schema 50 keys and
// indexes, keeping every row, row id and row counter.
func useSchema50GraphLayout(t *testing.T, db *sql.DB) {
	t.Helper()
	exec := func(statement string) {
		_, err := db.Exec(statement)
		require.NoError(t, err, statement)
	}
	useTextEdges(t, db)
	for table, build := range map[string]struct {
		body             string
		current, earlier string
		ensure           func(schemaColumnDB, string) error
	}{
		"nodes": {nodesTableBody, "PRIMARY KEY (view_gen, id)", "PRIMARY KEY (id, view_gen)", func(db schemaColumnDB, name string) error {
			if err := ensureNodeColumns(db, name); err != nil {
				return err
			}
			return ensureNodeGeneratedColumns(db, name)
		}},
		"edges": {textEdgesTableBody, "UNIQUE(view_gen, from_id, to_id, kind, file_path, line)", "UNIQUE(from_id, to_id, kind, file_path, line, view_gen)", ensureEdgeColumns},
	} {
		require.Contains(t, build.body, build.current)
		exec(`CREATE TABLE old_` + table + strings.Replace(build.body, build.current, build.earlier, 1))
		require.NoError(t, build.ensure(db, "old_"+table))
		columns, err := nonGeneratedColumns(db, table)
		require.NoError(t, err)
		list := strings.Join(columns, ", ")
		exec(`INSERT INTO old_` + table + `(` + list + `) SELECT ` + list + ` FROM ` + table)
		exec(`DROP TABLE ` + table)
		exec(`ALTER TABLE old_` + table + ` RENAME TO ` + table)
	}
	require.NoError(t, createGraphCoreIndexes(db))
	exec(`CREATE INDEX edges_by_from_line ON edges(view_gen, from_id, line)`)
	exec(`DROP INDEX edges_by_file`)
	exec(`CREATE INDEX edges_by_file ON edges(file_path, kind)`)
	for _, name := range sortedTriggerNames() {
		exec(`DROP TRIGGER IF EXISTS ` + name)
		exec(rowCounterTriggers[name])
	}
	require.NoError(t, setUserVersion(db, 50))
}

func conversionRowDigest(t *testing.T, path string) string {
	t.Helper()
	db, err := openSQLiteStoreDB(sqliteDSN(path, "mode=ro"))
	require.NoError(t, err)
	defer db.Close()
	var out strings.Builder
	for _, query := range []string{`SELECT * FROM nodes ORDER BY view_gen, id`,
		`SELECT id, view_gen, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo,
       is_unresolved, resolve_terminal, resolve_terminal_reason, semantic_source, meta FROM ` + edgeTextSource(t, db) + ` ORDER BY id`,
		`SELECT seq FROM sqlite_sequence WHERE name = 'edges'`} {
		digestRows(t, db, query, &out)
	}
	return out.String()
}

func graphSchemaText(t *testing.T, path string) string {
	t.Helper()
	db, err := openSQLiteStoreDB(sqliteDSN(path, "mode=ro"))
	require.NoError(t, err)
	defer db.Close()
	var out strings.Builder
	digestRows(t, db, `SELECT type, name, tbl_name, sql FROM sqlite_schema WHERE name NOT LIKE 'generation_row_counts%' ORDER BY type, name`, &out)
	// A renamed table keeps its quotes, also in an index built before.
	return strings.NewReplacer(`CREATE TABLE "nodes"`, `CREATE TABLE nodes`, `CREATE TABLE "edges"`, `CREATE TABLE edges`, ` ON "edges"(`, ` ON edges(`).Replace(out.String())
}

func TestGraphConversionKeepsEveryRowAndMatchesAFreshSchema(t *testing.T) {
	fresh := filepath.Join(t.TempDir(), "fresh.sqlite")
	s, err := Open(fresh)
	require.NoError(t, err)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	require.NoError(t, s.Close())

	for _, chunk := range []int{1, 7, 1000} {
		path, _ := conversionStore(t, 60, []string{"ready", "ready:dirty", "building"}, map[int]int{1: 0})
		withRawDB(t, path, func(db *sql.DB) { // a hole at the end: the row id counter must survive it
			_, err := db.Exec(`DELETE FROM edges WHERE id = (SELECT max(id) FROM edges)`)
			require.NoError(t, err)
		})
		want := conversionRowDigest(t, path)
		var last MigrationProgress
		progressed := 0
		s, err := Open(path, withConversionChunkRows(chunk), WithMigrationObserver(func(p MigrationProgress) {
			if p.Phase == MigrationProgressed {
				require.GreaterOrEqual(t, p.Percent, last.Percent)
				require.LessOrEqual(t, p.Percent, 100)
				last, progressed = p, progressed+1
			}
		}))
		require.NoError(t, err)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		requireCountersExact(t, s, 0, 10, 11, 12)
		require.NoError(t, s.Close())
		require.Equal(t, want, conversionRowDigest(t, path), "chunk %d", chunk)
		require.Equal(t, graphSchemaText(t, fresh), graphSchemaText(t, path), "chunk %d", chunk)
		require.Equal(t, currentSchemaVersion, rawUserVersion(t, path))
		require.Greater(t, progressed, graphCoreIndexCount())
		require.Greater(t, last.Percent, 90)
	}
}

// A generation is left out only when the catalog would let its retirement
// delete it now. Everything else is copied.
func TestGraphConversionSkipsOnlyDeadGenerations(t *testing.T) {
	states := []string{
		0:  "ready",
		1:  "superseded",
		2:  "failed",
		3:  "retiring",
		4:  "building",
		5:  "superseded:dedicated",      // kept for a revert
		6:  "failed:dedicated",          // may be retried
		7:  "superseded:dedicated:gone", // its graph was deleted
		8:  "ready:commit:gone",
		9:  "superseded",       // routed
		10: "superseded:dirty", // base of 11, which is dead too
		11: "superseded:dirty",
		12: "superseded:dirty", // base of 13, which is ready
		13: "ready:dirty",
		// Superseded, and each kept by one kind of reference.
		14: "superseded:dirty", // a route's dirty generation
		15: "superseded",       // a ref view
		16: "superseded",       // a graph's active generation
		17: "superseded",       // a base publication in progress
		18: "superseded",       // a contract attachment in use
		19: "superseded",       // a finished base publication: not a reference
	}
	dead := map[int]bool{1: true, 2: true, 3: true, 7: true, 8: true, 10: true, 11: true, 19: true}
	path, ids := conversionStore(t, 20, states, map[int]int{11: 10, 13: 12})
	withRawDB(t, path, func(db *sql.DB) {
		insertWithDefaults(t, db, "checkout_routes", map[string]any{"commit_generation_id": ids[9], "checkout_id": "c"})
		insertWithDefaults(t, db, "checkout_routes", map[string]any{"dirty_generation_id": ids[14], "checkout_id": "d"})
		insertWithDefaults(t, db, "ref_views", map[string]any{"active_generation_id": ids[15], "ref_view_id": "r"})
		insertWithDefaults(t, db, "dedicated_graphs", map[string]any{"active_generation_id": ids[16], "graph_id": "active"})
		insertWithDefaults(t, db, "dedicated_base_publications", map[string]any{"generation_id": ids[17], "graph_id": "live", "attempt_state": "building"})
		insertWithDefaults(t, db, "dedicated_base_publications", map[string]any{"generation_id": ids[19], "graph_id": "active", "attempt_state": "idle"})
		input := map[string]any{"repo_prefix": "repo", "checkout_id": "c", "input_version": "v", "input_fingerprint": "f"}
		attachment, state := maps.Clone(input), maps.Clone(input)
		attachment["payload_generation"], state["view_gen"], state["accepted"] = ids[18], ids[0], 1
		insertWithDefaults(t, db, "contract_attachments", attachment)
		insertWithDefaults(t, db, "generation_contract_input_state", state)
	})
	probe, err := probeStoreSchema(path)
	require.NoError(t, err)
	stats, err := readStoreSpaceStats(probe, true)
	require.NoError(t, err)
	require.True(t, stats.converts)
	// 20 base nodes with 40 edges, and 5 with 10 in each of the 20 others.
	require.InDelta(t, float64(60+12*15)/float64(60+20*15), stats.copiedShare, 1e-9)

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	count := func(generation int64) (nodes, edges int) {
		require.NoError(t, s.db.QueryRow(`SELECT (SELECT count(*) FROM nodes WHERE view_gen = ?1), (SELECT count(*) FROM edges WHERE view_gen = ?1)`, generation).Scan(&nodes, &edges))
		return nodes, edges
	}
	nodes, edges := count(0)
	require.Equal(t, []int{20, 40}, []int{nodes, edges})
	for i, id := range ids {
		nodes, edges := count(id)
		var state string
		require.NoError(t, s.db.QueryRow(`SELECT state FROM view_generations WHERE generation_id = ?`, id).Scan(&state))
		if dead[i] {
			require.Equal(t, []int{0, 0}, []int{nodes, edges}, states[i])
			require.Equal(t, "retiring", state, states[i])
			continue
		}
		require.Equal(t, []int{5, 10}, []int{nodes, edges}, states[i])
		require.Equal(t, strings.Split(states[i], ":")[0], state, states[i])
	}
	// What was skipped still goes through its ordinary retirement.
	require.NoError(t, s.RetirePayloadGeneration(t.Context(), ids[1], func(int64) bool { return false }))
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	requireCountersExact(t, s, append([]int64{0}, ids...)...)
}

func TestGraphConversionStopsOnAFullDiskAndContinues(t *testing.T) {
	path, _ := conversionStore(t, 400, []string{"ready"}, nil)
	want := conversionRowDigest(t, path)

	for _, at := range []upgradePoint{convertOldIndexDropped, convertChunkPoint("nodes"), convertSwappedPoint("nodes"), convertChunkPoint("edges"), convertSwappedPoint("edges"), convertIndexBuilt} {
		db, err := openSQLiteWriterDB(sqliteWriterDSN(path))
		require.NoError(t, err)
		configureWriterPool(db)
		conversion, err := readGraphConversion(db)
		require.NoError(t, err)
		// The writer may not grow the file, and at the chosen point another
		// connection uses up the pages the conversion has freed so far.
		var pages int
		require.NoError(t, db.QueryRow(`PRAGMA page_count`).Scan(&pages))
		filled := false
		upgrade := schemaUpgrade{steps: pendingBetween(50, currentSchemaVersion, schemaMigrations), from: 50, version: currentSchemaVersion,
			chunkRows: 40, resume: conversion, hook: func(point upgradePoint, _ int) {
				if point != at {
					return
				}
				filled = true
				useUpFreePages(t, path)
			}}
		require.NoError(t, db.QueryRow(fmt.Sprintf(`PRAGMA max_page_count = %d`, pages)).Scan(&pages))
		err = upgrade.apply(db)
		require.True(t, filled, at)
		require.True(t, isSQLiteFullFailure(err), "%s: %v", at, err)
		full := upgradeSpaceError(err, path, 50, currentSchemaVersion)
		require.ErrorIs(t, full, ErrInsufficientUpgradeSpace)
		require.Contains(t, full.Error(), "continues from where it stopped")
		require.NoError(t, db.Close())
		withRawDB(t, path, func(db *sql.DB) {
			_, err := db.Exec(`DROP TABLE filler`)
			require.NoError(t, err)
		})
	}
	s, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.Equal(t, want, conversionRowDigest(t, path))
	require.Equal(t, "ok", readUpgradeOutcome(t, path).integrity)
}

func useUpFreePages(t *testing.T, path string) {
	t.Helper()
	withRawDB(t, path, func(db *sql.DB) {
		_, err := db.Exec(`CREATE TABLE IF NOT EXISTS filler (x BLOB)`)
		require.NoError(t, err)
		for {
			var free int
			require.NoError(t, db.QueryRow(`PRAGMA freelist_count`).Scan(&free))
			if free == 0 {
				return
			}
			_, err := db.Exec(`INSERT INTO filler VALUES (randomblob(?))`, max(free-2, 1)*4000)
			require.NoError(t, err)
		}
	})
}

// Stopping after every single transaction and starting again each time covers
// each boundary once, the last short chunk of a table among them.
func TestGraphConversionContinuesFromEveryTransaction(t *testing.T) {
	path, _ := conversionStore(t, 40, []string{"ready", "building"}, nil)
	want := conversionRowDigest(t, path)
	stops := map[upgradePoint]int{}
	for {
		ctx, cancel := context.WithCancel(t.Context())
		var stopped upgradePoint
		built := 0
		s, err := Open(path, withConversionChunkRows(30), WithUpgradeContext(ctx), withUpgradeHook(func(point upgradePoint, _ int) {
			inside := point == convertInChunkPoint("nodes") || point == convertInChunkPoint("edges")
			if point == convertIndexBuilt { // every start passes the indexes that are there already
				built++
				inside = built <= stops[point]
			}
			if point == convertCheckedPoint("nodes") || point == convertCheckedPoint("edges") { // checked again
				inside = stops[point] > 0
			}
			if stopped == "" && strings.HasPrefix(string(point), "convert_") && !inside {
				stopped = point
				cancel()
			}
		}))
		cancel()
		if stopped == "" {
			require.NoError(t, err)
			require.NoError(t, s.Close())
			break
		}
		if err == nil { // stopped behind the last transaction
			require.NoError(t, s.Close())
			break
		}
		require.ErrorIs(t, err, context.Canceled)
		stops[stopped]++
	}
	require.Equal(t, want, conversionRowDigest(t, path))
	require.Equal(t, 2, stops[convertChunkPoint("nodes")]) // 50 rows
	require.Equal(t, 4, stops[convertChunkPoint("edges")]) // 100 rows
	require.Equal(t, 1, stops[convertCheckedPoint("edges")])
	require.Equal(t, 1, stops[convertSwappedPoint("nodes")])
	require.Equal(t, 1, stops[convertSwappedPoint("edges")])
	require.Greater(t, stops[convertOldIndexDropped], 10)
	require.Greater(t, stops[convertIndexBuilt], 10)
}

// A store whose conversion was interrupted is refused by the binary it came
// from, and stays resumable.
func TestGraphConversionInterruptedStore(t *testing.T) {
	path, _ := conversionStore(t, 100, []string{"ready", "superseded"}, nil)
	reference := copyUpgradeStore(t, path, t.TempDir())
	s, err := Open(reference)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	want := conversionRowDigest(t, reference)

	interrupt := func(at upgradePoint) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := Open(path, withConversionChunkRows(30), WithUpgradeContext(ctx), withUpgradeHook(func(point upgradePoint, _ int) {
			if point == at {
				cancel()
			}
		}))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, currentSchemaVersion, rawUserVersion(t, path))
	}
	interrupt(convertInChunkPoint("edges"))
	_, err = openWith(path, 50, pendingBetween(0, 50, schemaMigrations), true)
	require.ErrorIs(t, err, ErrSchemaTooNew)
	require.False(t, errors.Is(err, ErrSchemaRebuildRequired))

	// A binary that stores another layout starts over from the tables that
	// are there: here nodes are converted and edges are half copied.
	withRawDB(t, path, func(db *sql.DB) {
		_, err := db.Exec(`UPDATE ` + graphConversionTable + ` SET layout = 'another'`)
		require.NoError(t, err)
	})
	interrupt(convertChunkPoint("edges"))
	probe, err := probeStoreSchema(path)
	require.NoError(t, err)
	require.Equal(t, 50, probe.from())

	s, err = Open(path, WithRebuild(), WithUpgradeBackup())
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.NoFileExists(t, UpgradeBackupPath(path, 50), "a half-converted store is not worth a backup")
	require.Equal(t, want, conversionRowDigest(t, path))
	require.Equal(t, graphSchemaText(t, reference), graphSchemaText(t, path))
}

// The old table made an edge unique by an index. When that was damaged, two rows
// may be one edge, and the upgrade must not have dropped the old table by the time
// it finds out.
func TestGraphConversionKeepsTheOldTableWhenAnEdgeIsThereTwice(t *testing.T) {
	path, _ := conversionStore(t, 40, []string{"ready"}, nil)
	withRawDB(t, path, func(db *sql.DB) {
		columns, err := nonGeneratedColumns(db, "edges")
		require.NoError(t, err)
		list := strings.Join(columns, ", ")
		_, err = db.Exec(`CREATE TABLE twice` + strings.Replace(textEdgesTableBody, `UNIQUE(view_gen, from_id, to_id, kind, file_path, line)`, `CHECK (1)`, 1))
		require.NoError(t, err)
		require.NoError(t, ensureEdgeColumns(db, "twice"))
		for _, statement := range []string{
			`INSERT INTO twice(` + list + `) SELECT ` + list + ` FROM edges`,
			`INSERT INTO twice(from_id, to_id, kind, file_path, line, view_gen) SELECT from_id, to_id, kind, file_path, line, view_gen FROM edges WHERE id = 3`,
			`DROP TABLE edges`,
			`ALTER TABLE twice RENAME TO edges`,
		} {
			_, err := db.Exec(statement)
			require.NoError(t, err, statement)
		}
	})
	want := conversionRowDigest(t, path)
	for range 2 { // the first start, and one that continues
		_, err := Open(path, withConversionChunkRows(30))
		require.ErrorContains(t, err, "check the copy of edges: ")
		require.ErrorContains(t, err, "UNIQUE constraint failed")
		require.Equal(t, want, conversionRowDigest(t, path))
	}
}

// losingLayout writes one row less than each range holds.
type losingLayout struct{ compactEdgeLayout }

func (l losingLayout) copyRows(ctx context.Context, tx *sql.Tx, table, rebuilt string, rows graphRowRange) (int64, error) {
	n, err := l.compactEdgeLayout.copyRows(ctx, tx, table, rebuilt, rows)
	if err != nil {
		return n, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM `+rebuilt+` WHERE view_gen = ? AND id = ?`, rows.generation, rows.through)
	return n - 1, err
}

func TestGraphConversionStopsWhenALayoutLosesARow(t *testing.T) {
	path, _ := conversionStore(t, 40, []string{"ready"}, nil)
	want := conversionRowDigest(t, path)
	currentGraphLayout = losingLayout{}
	_, err := Open(path, withConversionChunkRows(30))
	currentGraphLayout = compactEdgeLayout{}
	require.ErrorContains(t, err, "29 of 30 rows written")
	s, err := Open(path, withConversionChunkRows(30))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.Equal(t, want, conversionRowDigest(t, path))
}

// interruptConversion starts the upgrade of path and stops it at point.
func interruptConversion(t *testing.T, path string, at upgradePoint, opts ...Option) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := Open(path, append([]Option{withConversionChunkRows(30), WithUpgradeContext(ctx), withUpgradeHook(func(point upgradePoint, _ int) {
		if point == at {
			cancel()
		}
	})}, opts...)...)
	require.ErrorIs(t, err, context.Canceled)
}

// A conversion that has started is not refused for its estimate, which can come
// out higher than the first time: the row counters are gone, and the steps
// before the conversion are done but would be charged again. Nothing else opens
// the store any more.
func TestGraphConversionStartedIsNeverRefusedForSpace(t *testing.T) {
	for _, from := range []int{40, 50} {
		t.Run(fmt.Sprintf("v%d", from), func(t *testing.T) {
			path, _ := conversionStore(t, 20, []string{"superseded", "superseded", "superseded", "ready"}, nil)
			withRawDB(t, path, func(db *sql.DB) { require.NoError(t, setUserVersion(db, from)) })
			probe, err := probeStoreSchema(path)
			require.NoError(t, err)
			space, pending := measureUpgradeSpace(probe, currentSchemaVersion, planSchemaMigrationWith(from, currentSchemaVersion, schemaMigrations), fixedDiskAvail(1<<50))
			require.True(t, pending)
			require.Less(t, space.stats.copiedShare, 1.0)
			enough := withDiskAvail(fixedDiskAvail(space.estimate.Need + 1))

			// The first thing dropped is a row counter trigger.
			interruptConversion(t, path, convertOldIndexDropped, enough)
			s, err := Open(path, enough)
			require.NoError(t, err)
			require.NoError(t, s.Close())
			require.Equal(t, currentSchemaVersion, rawUserVersion(t, path))
		})
	}
}

func TestGraphConversionNeedsTheStoreLock(t *testing.T) {
	path, _ := conversionStore(t, 60, []string{"ready"}, nil)
	want := conversionRowDigest(t, path)
	other := flock.New(path + ".lock")
	locked, err := other.TryLock()
	require.NoError(t, err)
	require.True(t, locked)

	_, err = Open(path)
	require.ErrorIs(t, err, ErrStoreInUse)
	require.Equal(t, 50, rawUserVersion(t, path), "a refused upgrade changes nothing")

	interruptConversion(t, path, convertChunkPoint("nodes"), WithRebuild()) // the holder of the lock says so
	_, err = Open(path)
	require.ErrorIs(t, err, ErrStoreInUse, "an interrupted conversion needs the lock too")

	require.NoError(t, other.Unlock())
	s, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.Equal(t, want, conversionRowDigest(t, path))
	locked, err = other.TryLock()
	require.NoError(t, err)
	require.True(t, locked, "Open gives the lock back")
	require.NoError(t, other.Unlock())
}

// Two converters that somehow run at once cannot take each other's place.
func TestGraphConversionStopsWhenItsRecordMoved(t *testing.T) {
	for name, moved := range map[string]string{
		"phase":    `phase = 'edges', view_gen = NULL, last_id = NULL`,
		"position": `last_id = 'repo/pkg/file0.go::Base0'`,
		"rows":     `rows_done = rows_done + 1`,
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := conversionStore(t, 60, []string{"ready"}, nil)
			done := false
			_, err := Open(path, withConversionChunkRows(30), withUpgradeHook(func(point upgradePoint, _ int) {
				if point != convertChunkPoint("nodes") || done {
					return
				}
				done = true
				withRawDB(t, path, func(db *sql.DB) {
					_, err := db.Exec(`UPDATE ` + graphConversionTable + ` SET ` + moved)
					require.NoError(t, err)
				})
			}))
			require.True(t, done)
			require.ErrorIs(t, err, errGraphConversionMoved)
			withRawDB(t, path, func(db *sql.DB) {
				created, err := currentGraphLayout.created(db, "nodes")
				require.NoError(t, err)
				require.False(t, created, "the original table is still there")
			})
		})
	}
}

// A damaged generation index hides a row from the copy. The table itself is
// asked before the copy replaces it, and the error says what is left to do.
func TestGraphConversionStopsOnARowItsIndexDoesNotList(t *testing.T) {
	for _, backup := range []bool{false, true} {
		t.Run(fmt.Sprintf("backup=%t", backup), func(t *testing.T) {
			path, _ := conversionStore(t, 60, []string{"ready"}, nil)
			withRawDB(t, path, func(db *sql.DB) {
				conn, err := db.Conn(t.Context())
				require.NoError(t, err)
				defer func() { require.NoError(t, conn.Close()) }()
				var ddl string
				require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema WHERE name = ?`, edgesByGenerationIndexName).Scan(&ddl))
				for _, statement := range []string{
					`DROP INDEX ` + edgesByGenerationIndexName,
					ddl + ` WHERE id <> 7`,
					`PRAGMA writable_schema = ON`,
					`UPDATE sqlite_schema SET sql = '` + ddl + `' WHERE name = '` + edgesByGenerationIndexName + `'`,
					`PRAGMA writable_schema = OFF`,
				} {
					_, err := conn.ExecContext(t.Context(), statement)
					require.NoError(t, err, statement)
				}
			})
			opts := []Option{WithRebuild()}
			if backup {
				opts = append(opts, WithUpgradeBackup())
			}
			_, err := Open(path, opts...)
			require.ErrorContains(t, err, "rows copied, but the table holds")
			var failure *GraphConversionError
			require.ErrorAs(t, err, &failure)
			require.Contains(t, failure.Summary(), "deleted and the repositories indexed again")
			require.NotContains(t, failure.Summary(), "rows copied")
			if backup {
				require.Equal(t, UpgradeBackupPath(path, 50), failure.Backup)
				require.FileExists(t, failure.Backup)
				require.Contains(t, failure.Summary(), failure.Backup)
			} else {
				require.Contains(t, failure.Summary(), "there is no backup")
			}
		})
	}
}

func TestPruneUpgradeBackupsWaitsForAnUnfinishedUpgrade(t *testing.T) {
	path, _ := conversionStore(t, 60, []string{"ready"}, nil)
	interruptConversion(t, path, convertChunkPoint("nodes"), WithRebuild(), WithUpgradeBackup())
	backup := UpgradeBackupPath(path, 50)
	require.FileExists(t, backup)
	later := time.Now().Add(2 * UpgradeBackupRetention)

	removed, err := PruneUpgradeBackups(path, UpgradeBackupRetention, later)
	require.NoError(t, err)
	require.Empty(t, removed)
	require.FileExists(t, backup)

	s, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	good, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("this is not a database file"), 0o600))
	removed, err = PruneUpgradeBackups(path, UpgradeBackupRetention, later)
	require.Error(t, err, "a store that cannot be read keeps its backups")
	require.Empty(t, removed)
	require.FileExists(t, backup)
	require.NoError(t, os.WriteFile(path, good, 0o600))

	removed, err = PruneUpgradeBackups(path, UpgradeBackupRetention, later)
	require.NoError(t, err)
	require.Equal(t, []string{backup}, removed)
}

// The nodes of a schema 53 store are in the new layout already. They keep their
// indexes, which could need more space than the check asks for when all other rows
// belong to dead generations, and neither the check nor the progress counts them.
func TestGraphConversionLeavesConvertedNodesAlone(t *testing.T) {
	indexes := func(path, table string) (names []string) {
		withRawDB(t, path, func(db *sql.DB) {
			rows, err := db.Query(`SELECT name FROM sqlite_schema WHERE type = 'index' AND sql IS NOT NULL AND tbl_name = ? ORDER BY name`, table)
			require.NoError(t, err)
			defer rows.Close()
			for rows.Next() {
				var name string
				require.NoError(t, rows.Scan(&name))
				names = append(names, name)
			}
			require.NoError(t, rows.Err())
		})
		return names
	}
	path, _ := conversionStoreIn(t, useSchema53GraphLayout, 20, []string{"superseded", "ready"}, nil)
	want := indexes(path, "nodes")
	require.Greater(t, len(want), 3)
	withRawDB(t, path, func(db *sql.DB) { // one that is not as it should be is built again
		_, err := db.Exec(`DROP INDEX nodes_by_name`)
		require.NoError(t, err)
		_, err = db.Exec(`CREATE INDEX nodes_by_name ON nodes(name)`)
		require.NoError(t, err)
	})
	want = slices.DeleteFunc(want, func(name string) bool { return name == "nodes_by_name" })

	interruptConversion(t, path, convertSwappedPoint("edges"))
	require.Equal(t, want, indexes(path, "nodes"))
	require.Equal(t, []string{"edges_by_from_line_kind"}, indexes(path, "edges"), "the others are built after the swap")
	withRawDB(t, path, func(db *sql.DB) {
		var total, done int64
		require.NoError(t, db.QueryRow(`SELECT rows_total, rows_done FROM `+graphConversionTable).Scan(&total, &done))
		require.EqualValues(t, 2*20+2*5, done)
		require.Equal(t, done, total)
	})

	s, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	require.NoError(t, s.Close())
	fresh, err := Open(filepath.Join(t.TempDir(), "fresh.sqlite"))
	require.NoError(t, err)
	require.NoError(t, fresh.EnsureRowCounters(t.Context()))
	freshPath := fresh.dbPath
	require.NoError(t, fresh.Close())
	require.Equal(t, graphSchemaText(t, freshPath), graphSchemaText(t, path))
}

// The text layout marked targets as unresolved without regard to case. The marks
// decide which edges have a reference fact.
func TestGraphConversionMarksUnresolvedTargetsAsWritersDo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	const callback = "app/orders.rb::Unresolved::OrdersController.check"
	node := func(id, file string) *graph.Node {
		return &graph.Node{ID: id, Kind: graph.KindFunction, Name: "check", FilePath: file, RepoPrefix: "app"}
	}
	var edges []*graph.Edge
	for line, target := range []string{callback, "unresolved::check", "app::unresolved::check", "UNRESOLVED::check", "app::UNRESOLVED::check", "app/orders.rb::unresolved"} {
		edges = append(edges, &graph.Edge{From: "app/routes.rb::draw", To: target, Kind: graph.EdgeCalls, FilePath: "app/routes.rb", Line: line})
	}
	require.NoError(t, s.AddBatchChecked([]*graph.Node{node("app/routes.rb::draw", "app/routes.rb"), node(callback, "app/orders.rb")}, edges))
	require.NoError(t, s.Close())
	withRawDB(t, path, func(db *sql.DB) { useSchema53GraphLayout(t, db) })

	s, err = Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	rows, err := s.db.Query(`SELECT to_id, is_unresolved FROM edges_text`)
	require.NoError(t, err)
	defer rows.Close()
	read := 0
	for rows.Next() {
		var target string
		var unresolved bool
		require.NoError(t, rows.Scan(&target, &unresolved))
		require.Equal(t, graph.IsUnresolvedTarget(target), unresolved, target)
		read++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, len(edges), read)
	require.NoError(t, s.RebuildRefFactsForRepos(nil))
	var facts int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM ref_facts WHERE to_id = ?`, callback).Scan(&facts))
	require.Equal(t, 1, facts)
}
