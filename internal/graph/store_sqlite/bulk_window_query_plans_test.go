package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// Keep the full production projections: SELECT id alone can hide a payload
// scan behind a covering index that the actual tool cannot use.
func TestBulkWindowQueryPlansNoFullScan(t *testing.T) {
	for _, exit := range []string{"end", "abort", "failed_end_abort"} {
		t.Run(exit, func(t *testing.T) {
			s, _ := openTempStore(t)
			if !s.BeginCoordinatedBulkLoad() {
				t.Fatal("empty disk store did not engage coordinated bulk loading")
			}
			defer func() { _ = s.AbortCoordinatedBulkLoad() }()
			for _, generation := range []int64{0, 7} {
				handle := s.AtGeneration(generation)
				var nodes []*graph.Node
				var edges []*graph.Edge
				var items []graph.SymbolFTSItem
				for i := 0; i < 256; i++ {
					repo := "repo"
					if i%2 != 0 {
						repo = "other"
					}
					id := fmt.Sprintf("%s/f%d.go::Symbol%d", repo, i, i)
					nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction,
						Name: fmt.Sprintf("Symbol%d", i), FilePath: fmt.Sprintf("%s/f%d.go", repo, i), RepoPrefix: repo})
					if i == 2 {
						items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: "bulkneedle unique"})
					} else {
						items = append(items, graph.SymbolFTSItem{NodeID: id, Tokens: "noise"})
					}
					if i > 0 {
						edges = append(edges, &graph.Edge{From: id, To: "repo/f0.go::Symbol0", Kind: graph.EdgeCalls})
					}
				}
				if err := handle.AddBatchChecked(nodes, edges); err != nil {
					t.Fatal(err)
				}
				if err := handle.BatchUpsertSymbolFTS(items); err != nil {
					t.Fatal(err)
				}
			}
			// A repository drain must not accidentally seal the outer window.
			s.BeginBulkLoad()
			if err := s.FlushBulk(); err != nil {
				t.Fatal(err)
			}
			present := indexNames(t, s.db)
			for _, index := range bulkDroppableIndexes {
				if present[index.name] {
					t.Fatalf("bulk fixture still has droppable index %s", index.name)
				}
			}
			for _, index := range bulkAlwaysLiveIndexes {
				if !present[index.name] {
					t.Fatalf("bulk fixture lost always-live index %s", index.name)
				}
			}
			checkBulkToolPlans(t, s, "open", s.bulkConn)
			checkBulkSearchResults(t, s, true)
			if exit == "end" {
				if err := s.EndCoordinatedBulkLoad(); err != nil {
					t.Fatal(err)
				}
			} else {
				if exit == "failed_end_abort" {
					// Existing bulk tests inject a failed DDL this way. No parallel
					// subtests: the list belongs to this package, not this store.
					original := bulkDroppableIndexes
					func() {
						defer func() { bulkDroppableIndexes = original }()
						bulkDroppableIndexes = append([]bulkDroppableIndex{{name: "bulk_query_failure", ddl: "CREATE INDEX bulk_query_failure ON missing_bulk_table(id)"}}, original...)
						if err := s.EndCoordinatedBulkLoad(); err == nil {
							t.Fatal("injected finalization failure did not fail")
						}
					}()
					if s.bulkConn == nil || !s.coordinatedBulkLoad {
						t.Fatal("failed end did not retain its retryable window")
					}
					checkBulkToolPlans(t, s, "failed_end", s.bulkConn)
				}
				if err := s.AbortCoordinatedBulkLoad(); err != nil {
					t.Fatal(err)
				}
			}
			if s.bulkConn != nil || s.coordinatedBulkLoad {
				t.Fatal("window did not close")
			}
			writer, err := s.writerDB.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			checkBulkToolPlans(t, s, "closed", writer)
			checkBulkSearchResults(t, s, false)
		})
	}
}

func checkBulkToolPlans(t *testing.T, s *Store, phase string, writer *sql.Conn) {
	t.Helper()
	ctx := context.Background()
	reader, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, generation := range []int64{0, 7} {
		for _, miss := range []bool{false, true} {
			name, id, file, match := "Symbol2", "repo/f2.go::Symbol2", "repo/f2.go", s.buildFTSMatch("bulkneedle unique", true)
			if miss {
				name, id, file, match = "Absent", "absent", "absent", s.buildFTSMatch("notpresent", true)
			}
			predicate, pathArgs := symbolPathPredicate([]string{"f2.go"})
			pathBinds := append([]any{generation, match}, pathArgs...)
			pathBinds = append(pathBinds, "repo", 20)
			queries := []struct {
				name string
				sql  string
				args []any
				want int
			}{
				{"search_exact", `SELECT id, kind, repo_prefix, file_path FROM nodes WHERE name = ? AND view_gen = ? ORDER BY id`, []any{name, generation}, 1},
				{"search_name", `SELECT ` + lookupNodeCols + ` FROM nodes WHERE name = ? AND view_gen = ?`, []any{name, generation}, 1},
				{"search_repo_name", `SELECT ` + lookupNodeCols + ` FROM nodes WHERE name = ? AND repo_prefix = ? AND view_gen = ?`, []any{name, "repo", generation}, 1},
				{"source_id", `SELECT ` + lookupNodeCols + ` FROM nodes WHERE id = ? AND view_gen = ?`, []any{id, generation}, 1},
				{"source_file", `SELECT ` + lookupNodeCols + ` FROM nodes WHERE file_path = ? AND view_gen = ?`, []any{file, generation}, 1},
				{"usages_incoming", `SELECT ` + lookupEdgeCols + ` FROM edges WHERE to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND view_gen = ? ORDER BY kind, id`, []any{"repo/f0.go::Symbol0", generation}, 255},
				{"search_fts", `SELECT symbol_fts.node_id, bm25(symbol_fts)
FROM symbol_fts
JOIN symbol_fts_rowid ON symbol_fts_rowid.fts_rowid = symbol_fts.rowid AND symbol_fts_rowid.view_gen = ?
WHERE symbol_fts MATCH ? AND symbol_fts.rank MATCH 'bm25()' ORDER BY symbol_fts.rank LIMIT ?`, []any{generation, match, 20}, 1},
				{"search_fts_repo", `SELECT symbol_fts.node_id, bm25(symbol_fts)
FROM symbol_fts
JOIN symbol_fts_rowid ON symbol_fts_rowid.fts_rowid = symbol_fts.rowid AND symbol_fts_rowid.view_gen = ?
WHERE symbol_fts MATCH ? AND symbol_fts.repo_prefix IN ('', ?) AND symbol_fts.rank MATCH 'bm25()' ORDER BY symbol_fts.rank LIMIT ?`, []any{generation, match, "repo", 20}, 1},
				{"search_fts_path_fallback", `SELECT symbol_fts.node_id, bm25(symbol_fts)
FROM symbol_fts
JOIN symbol_fts_rowid ON symbol_fts_rowid.fts_rowid = symbol_fts.rowid AND symbol_fts_rowid.view_gen = ?
JOIN nodes AS path_node ON path_node.view_gen = symbol_fts_rowid.view_gen AND path_node.id = symbol_fts.node_id
WHERE symbol_fts MATCH ? AND (` + predicate + `) AND symbol_fts.repo_prefix IN ('', ?) AND symbol_fts.rank MATCH 'bm25()' ORDER BY symbol_fts.rank LIMIT ?`, pathBinds, 1},
				{"search_fts_span", symbolFTSSpanQuery(1, true), []any{match, int64(1), int64(1024), generation, "repo", 20}, 1},
				{"search_fts_range", symbolFTSBoundedQuery(`symbol_fts.node_id, bm25(symbol_fts), symbol_fts.rowid`, 1, true), []any{match, int64(1), int64(1024), generation, "repo", 20}, 1},
			}
			for _, query := range queries {
				if miss {
					query.want = 0
					if query.name == "usages_incoming" {
						query.args[0] = "absent"
					}
				}
				t.Run(fmt.Sprintf("%s/g%d/%s/miss=%t", phase, generation, query.name, miss), func(t *testing.T) {
					var first []string
					for i, conn := range []*sql.Conn{writer, reader} {
						label := []string{"writer", "reader"}[i]
						plan := explainOnConn(t, ctx, conn, query.sql, query.args...)
						t.Logf("%s SQL=%s binds=%v\n%s", label, query.sql, query.args, strings.Join(plan, "\n"))
						for _, row := range plan {
							if bulkUnindexedGraphScan(row) {
								t.Errorf("%s full graph table scan: %s", label, row)
							}
						}
						got := bulkQueryRows(t, conn, query.sql, query.args...)
						if len(got) != query.want {
							t.Errorf("%s returned %d rows, want %d", label, len(got), query.want)
						}
						if i == 0 {
							first = got
						} else if !reflect.DeepEqual(got, first) {
							t.Errorf("reader rows differ from pinned writer rows")
						}
					}
				})
			}
		}
	}
}

func bulkQueryRows(t *testing.T, conn *sql.Conn, query string, args ...any) []string {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var result []string
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		result = append(result, fmt.Sprint(values))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(result)
	return result
}

func bulkUnindexedGraphScan(detail string) bool {
	fields := strings.Fields(strings.ToUpper(detail))
	if len(fields) < 2 || fields[0] != "SCAN" {
		return false
	}
	switch fields[1] {
	case "NODES", "EDGES", "N", "E", "PATH_NODE":
		return !strings.Contains(strings.ToUpper(detail), "USING ")
	}
	return false
}

// The path-point optimization explicitly declines missing indexes. Exercise
// its production fallback instead of forcing INDEXED BY against absent indexes.
func checkBulkSearchResults(t *testing.T, s *Store, open bool) {
	t.Helper()
	for _, generation := range []int64{0, 7} {
		handle := s.AtGeneration(generation)
		if open {
			_, handled, err := handle.searchSymbolPathPointPlan(t.Context(), s.buildFTSMatch("bulkneedle unique", true), []string{"repo"}, []string{"f2.go"}, 20)
			if err != nil || handled {
				t.Fatalf("path point plan must decline dropped indexes: handled=%v err=%v", handled, err)
			}
		}
		for _, scope := range []struct{ repos, paths []string }{{}, {repos: []string{"repo"}}, {repos: []string{"repo"}, paths: []string{"f2.go"}}} {
			for _, query := range []string{"Symbol2", "bulkneedle unique", "absent"} {
				hits, err := handle.searchSymbolsPathScopedContext(t.Context(), query, scope.repos, scope.paths, 20)
				if err != nil {
					t.Fatal(err)
				}
				if query == "absent" {
					if len(hits) != 0 {
						t.Fatalf("miss returned %v", hits)
					}
				} else if len(hits) != 1 || hits[0].NodeID != "repo/f2.go::Symbol2" {
					t.Fatalf("generation %d query %q scope %+v: got %v", generation, query, scope, hits)
				}
			}
		}
	}
}

func TestBulkUnindexedGraphScan(t *testing.T) {
	for _, tc := range []struct {
		detail string
		want   bool
	}{
		{"SCAN nodes", true}, {"SCAN edges", true}, {"SCAN path_node", true},
		{"SCAN n", true}, {"SCAN e", true},
		{"SCAN nodes USING COVERING INDEX nodes_by_name", false},
		{"SEARCH edges USING INDEX edges_by_generation (view_gen=?)", false},
		{"SEARCH nodes USING PRIMARY KEY (view_gen=? AND id=?)", false},
		{"SCAN symbol_fts VIRTUAL TABLE INDEX 32:rM3", false},
	} {
		if got := bulkUnindexedGraphScan(tc.detail); got != tc.want {
			t.Errorf("%q = %v, want %v", tc.detail, got, tc.want)
		}
	}
}
