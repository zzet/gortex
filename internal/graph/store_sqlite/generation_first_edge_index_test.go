package store_sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

var privateEdgeIndexNames = []string{
	"edges_by_to",
	"edges_by_from",
	"edges_by_from_line_kind",
}

// The three indexes as a text store had them before and after schema version 28.
var privateBaselineEdgeIndexDDL = map[string]string{
	"edges_by_to":             `CREATE INDEX edges_by_to ON edges(to_id, view_gen, kind)`,
	"edges_by_from":           `CREATE INDEX edges_by_from ON edges(from_id, view_gen, kind)`,
	"edges_by_from_line_kind": `CREATE INDEX edges_by_from_line_kind ON edges(from_id, line, kind)`,
}

var privateGenerationFirstEdgeIndexDDL = map[string]string{
	"edges_by_to":             `CREATE INDEX edges_by_to ON edges(view_gen, to_id, kind)`,
	"edges_by_from":           `CREATE INDEX edges_by_from ON edges(view_gen, from_id, kind)`,
	"edges_by_from_line_kind": `CREATE INDEX edges_by_from_line_kind ON edges(view_gen, from_id, line, kind)`,
}

func TestPrivateGenerationFirstEdgeIndexReaderPlans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edge-index-plans.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open plan store: %v", err)
	}
	defer store.Close()
	privateSeedEdgeIndexSemantics(t, store)
	privateAssertEdgeIndexLayout(t, store.db)
	privateAssertEdgeReaderPlans(t, store.db)
}

// The v28 replacement shares its caller's transaction. A failed caller cannot
// leave either a half-rebuilt index set or changed graph rows.
func TestPrivateGenerationFirstEdgeIndexV28CandidateRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edge-index-v28-candidate.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	privateSeedEdgeIndexSemantics(t, store)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	privateStageV27EdgeCandidateIndexes(t, path)
	before := privateEdgeMigrationDiskSnapshot(t, path)
	withRawDB(t, path, func(db *sql.DB) {
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("begin rollback probe: %v", err)
		}
		if err := scopeEdgeCandidateIndexesByViewGeneration(tx); err != nil {
			t.Fatalf("stage rollback probe: %v", err)
		}
		if got, err := privateMismatchedGenerationFirstEdgeCandidateIndexesTx(tx); err != nil || len(got) != 0 {
			t.Fatalf("staged mismatches=%v err=%v", got, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback migration probe: %v", err)
		}
		// v26's registry already covers edges_by_from and edges_by_to but not the
		// site index. The staged v27 layout models that chain exactly.
		if got, err := privateMismatchedGenerationFirstEdgeCandidateIndexes(db); err != nil {
			t.Fatalf("inspect mixed v26/v28 shape: %v", err)
		} else if want := []string{"edges_by_from_line_kind"}; strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("mixed v26/v28 mismatches=%v want=%v", got, want)
		}
	})
	if after := privateEdgeMigrationDiskSnapshot(t, path); after.IndexDDL != before.IndexDDL || after.EdgeRows != before.EdgeRows {
		t.Fatalf("rolled back migration changed the store: after=%+v want=%+v", after, before)
	}
}

func TestPrivateGenerationFirstEdgeIndexNewerSchemaRefusalPreservesStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "newer-schema.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	privateSeedEdgeIndexSemantics(t, store)
	store.writeMu.Lock()
	tx, err := store.beginWrite()
	if err == nil {
		_, err = tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion+1))
	}
	if err == nil {
		err = tx.Commit()
	} else if tx != nil {
		_ = tx.Rollback()
	}
	store.writeMu.Unlock()
	if err != nil {
		_ = store.Close()
		t.Fatalf("stamp newer version: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close newer store: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read newer store before refusal: %v", err)
	}
	beforeDigest := sha256.Sum256(before)
	if reopened, err := Open(path); err == nil {
		_ = reopened.Close()
		t.Fatal("opening newer schema unexpectedly succeeded")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read newer store after refusal: %v", err)
	}
	if got := sha256.Sum256(after); got != beforeDigest {
		t.Fatalf("newer schema refusal changed database bytes: got=%x want=%x", got, beforeDigest)
	}
}

func TestPrivateGenerationFirstEdgeIndexV28OpenMigratesEveryPriorLayout(t *testing.T) {
	cases := []struct {
		name        string
		definitions map[string]string
	}{
		{name: "v27_all_legacy", definitions: privateBaselineEdgeIndexDDL},
		{name: "v27_v26_endpoint_only", definitions: map[string]string{
			"edges_by_from":           privateGenerationFirstEdgeIndexDDL["edges_by_from"],
			"edges_by_to":             privateGenerationFirstEdgeIndexDDL["edges_by_to"],
			"edges_by_from_line_kind": privateBaselineEdgeIndexDDL["edges_by_from_line_kind"],
		}},
		{name: "v27_all_generation_leading", definitions: privateGenerationFirstEdgeIndexDDL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "edge-index-v27.db")
			store, err := Open(path)
			if err != nil {
				t.Fatalf("open fresh v28 store: %v", err)
			}
			privateSeedEdgeIndexSemantics(t, store)
			beforeRows := privateEdgeRowsDigest(t, store)
			beforeLookup := privateProductionEdgeLookupDigest(t, store)
			if err := store.Close(); err != nil {
				t.Fatalf("close seeded store: %v", err)
			}
			privateStageV27EdgeCandidateIndexesWith(t, path, tc.definitions)
			store, err = Open(path)
			if err != nil {
				t.Fatalf("actual v28 Open: %v", err)
			}
			defer store.Close()
			var version int
			if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
				t.Fatalf("read migrated schema version: %v", err)
			}
			if version != currentSchemaVersion {
				t.Fatalf("migrated schema version=%d want=%d", version, currentSchemaVersion)
			}
			privateAssertEdgeIndexLayout(t, store.db)
			privateAssertEdgeRowsDigest(t, store, beforeRows)
			if got := privateProductionEdgeLookupDigest(t, store); got != beforeLookup {
				t.Fatalf("production lookup after %s migration=%s want=%s", tc.name, got, beforeLookup)
			}
		})
	}
}

func TestPrivateGenerationFirstEdgeIndexV28OpenFailureRollsBackLiveStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edge-index-v27-failure.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open fresh v28 store: %v", err)
	}
	privateSeedEdgeIndexSemantics(t, store)
	if err := store.Close(); err != nil {
		t.Fatalf("close seeded store: %v", err)
	}
	privateStageV27EdgeCandidateIndexes(t, path)
	// Open adds the tables a store does not have before it runs the steps.
	withRawDB(t, path, func(db *sql.DB) {
		if _, err := db.Exec(edgeDictionarySchemaSQL); err != nil {
			t.Fatalf("add the dictionaries: %v", err)
		}
	})
	before := privateEdgeMigrationDiskSnapshot(t, path)

	index := slices.IndexFunc(textEdgeIndexes, func(idx bulkDroppableIndex) bool { return idx.name == "edges_by_from_line_kind" })
	if index < 0 {
		t.Fatal("edges_by_from_line_kind missing from the text layout")
	}
	original := textEdgeIndexes[index].ddl
	textEdgeIndexes[index].ddl = `CREATE INDEX edges_by_from_line_kind ON missing_edges(view_gen, from_id, line, kind)`
	t.Cleanup(func() { textEdgeIndexes[index].ddl = original })

	if reopened, err := Open(path); err == nil {
		_ = reopened.Close()
		t.Fatal("Open with invalid v28 registry DDL unexpectedly succeeded")
	}
	after := privateEdgeMigrationDiskSnapshot(t, path)
	if after != before {
		t.Fatalf("failed v28 Open changed live v27 store: after=%+v want=%+v", after, before)
	}
}

type privateEdgeMigrationSnapshot struct {
	Version     int
	IndexDDL    string
	EdgeRows    int
	DatabaseSHA string
	WALSHA      string
}

func privateEdgeMigrationDiskSnapshot(tb testing.TB, path string) privateEdgeMigrationSnapshot {
	tb.Helper()
	// The snapshot must not checkpoint on its own last connection close:
	// Store.Close intentionally leaves durable WAL frames for recovery.
	db, err := openSQLiteStoreDB(sqliteReaderDSN(path))
	if err != nil {
		tb.Fatalf("open snapshot database: %v", err)
	}
	defer db.Close()
	var snapshot privateEdgeMigrationSnapshot
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&snapshot.Version); err != nil {
		tb.Fatalf("read snapshot schema version: %v", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM edges`).Scan(&snapshot.EdgeRows); err != nil {
		tb.Fatalf("read snapshot edge rows: %v", err)
	}
	rows, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'index' AND name IN ('edges_by_from', 'edges_by_to', 'edges_by_from_line_kind') ORDER BY name`)
	if err != nil {
		tb.Fatalf("read snapshot index definitions: %v", err)
	}
	defer rows.Close()
	var definitions strings.Builder
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			tb.Fatalf("scan snapshot index definition: %v", err)
		}
		definitions.WriteString(name)
		definitions.WriteByte('\x00')
		definitions.WriteString(ddl)
		definitions.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		tb.Fatalf("iterate snapshot index definitions: %v", err)
	}
	snapshot.IndexDDL = definitions.String()
	bytes, err := os.ReadFile(path)
	if err != nil {
		tb.Fatalf("read snapshot database bytes: %v", err)
	}
	snapshot.DatabaseSHA = fmt.Sprintf("%x", sha256.Sum256(bytes))
	wal, err := os.ReadFile(path + "-wal")
	if err != nil && !os.IsNotExist(err) {
		tb.Fatalf("read snapshot WAL bytes: %v", err)
	}
	if err == nil {
		snapshot.WALSHA = fmt.Sprintf("%x", sha256.Sum256(wal))
	}
	return snapshot
}

func privateStageV27EdgeCandidateIndexes(tb testing.TB, path string) {
	privateStageV27EdgeCandidateIndexesWith(tb, path, map[string]string{
		"edges_by_from":           privateGenerationFirstEdgeIndexDDL["edges_by_from"],
		"edges_by_to":             privateGenerationFirstEdgeIndexDDL["edges_by_to"],
		"edges_by_from_line_kind": privateBaselineEdgeIndexDDL["edges_by_from_line_kind"],
	})
}

// privateStageV27EdgeCandidateIndexesWith turns the closed store at path into
// one of schema version 27 with the given index definitions.
func privateStageV27EdgeCandidateIndexesWith(tb testing.TB, path string, definitions map[string]string) {
	tb.Helper()
	db, err := openSQLiteStoreDB(sqliteWriterDSN(path))
	if err != nil {
		tb.Fatalf("open store to stage v27: %v", err)
	}
	defer db.Close()
	useTextEdges(tb, db)
	for _, name := range privateEdgeIndexNames {
		for _, statement := range []string{`DROP INDEX ` + name, definitions[name]} {
			if _, err := db.Exec(statement); err != nil {
				tb.Fatalf("stage %s: %v", name, err)
			}
		}
	}
	if err := setUserVersion(db, 27); err != nil {
		tb.Fatalf("stamp staged v27 store: %v", err)
	}
}

func privateMismatchedGenerationFirstEdgeCandidateIndexes(db *sql.DB) ([]string, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	mismatched, err := privateMismatchedGenerationFirstEdgeCandidateIndexesTx(tx)
	if rollbackErr := tx.Rollback(); rollbackErr != nil && err == nil {
		err = rollbackErr
	}
	return mismatched, err
}

func privateMismatchedGenerationFirstEdgeCandidateIndexesTx(tx *sql.Tx) ([]string, error) {
	want := map[string][]string{
		"edges_by_from":           {"view_gen", "from_id", "kind"},
		"edges_by_to":             {"view_gen", "to_id", "kind"},
		"edges_by_from_line_kind": {"view_gen", "from_id", "line", "kind"},
	}
	var mismatched []string
	for _, name := range privateEdgeIndexNames {
		rows, err := tx.Query(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, name)
		if err != nil {
			return nil, fmt.Errorf("read %s shape: %w", name, err)
		}
		var got []string
		for rows.Next() {
			var column string
			if err := rows.Scan(&column); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan %s shape: %w", name, err)
			}
			got = append(got, column)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("read %s shape: %w", name, err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close %s shape: %w", name, err)
		}
		if len(got) != len(want[name]) {
			mismatched = append(mismatched, name)
			continue
		}
		for i := range got {
			if got[i] != want[name][i] {
				mismatched = append(mismatched, name)
				break
			}
		}
	}
	return mismatched, nil
}

func TestPrivateGenerationFirstEdgeIndexSiteCrossJoinCandidates(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "candidates.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	privateSeedEdgeIndexSemantics(t, store)
	if err := store.AtGeneration(7).AddBatchChecked(nil, []*graph.Edge{
		privateIndexEdge("source-a", "target-site-second", graph.EdgeCalls, "site-second.go", 90, 7, "site-second"),
	}); err != nil {
		t.Fatalf("seed duplicate-site edge: %v", err)
	}

	endpoints := []graph.EdgeEndpoint{
		{},
		{From: "source-a", To: "target-hot"},
		{From: "source-a", To: "target-hot"},
	}
	sites := []graph.EdgeSite{
		{},
		{From: "source-a", Line: 90, Kind: graph.EdgeCalls},
		{From: "source-a", Line: 90, Kind: graph.EdgeCalls},
		{From: "source-a", Line: 10},
		{From: "source-a", Line: 10},
	}

	if got := store.AtGeneration(7).GetEdgeCandidates(nil, nil); got.Endpoint("source-a", "target-hot") != nil || len(got.Site("source-a", 90, graph.EdgeCalls)) != 0 {
		t.Fatalf("zero-key lookup returned rows: %+v", got)
	}
	set := store.AtGeneration(7).GetEdgeCandidates(endpoints, sites)
	endpoint := set.Endpoint("source-a", "target-hot")
	exact, anyKind := set.Site("source-a", 90, graph.EdgeCalls), set.Site("source-a", 10, "")
	if endpoint == nil || len(exact) != 2 || len(anyKind) != 1 {
		t.Fatalf("candidates miss expected rows: endpoint=%v exact=%d any_kind=%d", endpoint, len(exact), len(anyKind))
	}
	if endpoint != set.EndpointKind("source-a", "target-hot", graph.EdgeCalls) || endpoint != exact[0] {
		t.Fatal("candidates did not preserve first-match canonical identity")
	}
	if endpoint.Meta["marker"] != "first" || exact[1].To != "target-site-second" || anyKind[0].Meta["marker"] != "second" {
		t.Fatalf("candidates out of order: endpoint=%v exact=%v any_kind=%v", endpoint, exact[1], anyKind[0])
	}
}

// TestPrivateGenerationFirstEndpointCrossJoinBatchPlanAndSemantics models the
// semantic provider's real 337-key endpoint batch. Generation zero is much
// larger than the active generation so ANALYZE has a reason to prefer a broad
// generation path if the VALUES relation is not the outer loop.
func TestPrivateGenerationFirstEndpointCrossJoinBatchPlanAndSemantics(t *testing.T) {
	const (
		endpointCount = 337
		baseNoise     = 4096
	)
	store, err := Open(filepath.Join(t.TempDir(), "endpoint-cross-join.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	endpoints := make([]graph.EdgeEndpoint, 0, endpointCount+1)
	for _, generation := range []int64{baseViewGeneration, 7, 19, 64} {
		edges := make([]*graph.Edge, 0, endpointCount+1)
		for index := 0; index < endpointCount; index++ {
			from := fmt.Sprintf("endpoint-%03d", index)
			to := fmt.Sprintf("target-%03d", index)
			edges = append(edges, privateIndexEdge(
				from, to, graph.EdgeCalls, fmt.Sprintf("g%d-%03d.go", generation, index), index+1, generation, "endpoint-call",
			))
			if generation == 7 {
				endpoints = append(endpoints, graph.EdgeEndpoint{From: from, To: to})
			}
		}
		// The first endpoint has two kinds. ORDER BY kind,id must retain Calls
		// as Endpoint's first match, while EndpointKind and Site reuse its pointer.
		edges = append(edges, privateIndexEdge("endpoint-000", "target-000", graph.EdgeReferences,
			fmt.Sprintf("g%d-reference.go", generation), 1, generation, "endpoint-reference"))
		if err := store.AtGeneration(generation).AddBatchChecked(nil, edges); err != nil {
			t.Fatalf("seed generation %d endpoints: %v", generation, err)
		}
	}
	lookupEndpoints := append([]graph.EdgeEndpoint(nil), endpoints...)
	lookupEndpoints = append(lookupEndpoints,
		endpoints[0], // caller duplicates must not change the SQL batch shape.
		graph.EdgeEndpoint{From: "missing", To: "target"},
	)
	noise := make([]*graph.Edge, 0, baseNoise)
	for index := 0; index < baseNoise; index++ {
		noise = append(noise, privateIndexEdge("base-noise", fmt.Sprintf("noise-%04d", index), graph.EdgeCalls,
			"base-noise.go", index+1, baseViewGeneration, "base-noise"))
	}
	if err := store.AddBatchChecked(nil, noise); err != nil {
		t.Fatalf("seed generation-zero skew: %v", err)
	}
	if _, err := store.writerDB.Exec(`ANALYZE`); err != nil {
		t.Fatalf("analyze skewed endpoint fixture: %v", err)
	}

	endpointArgs := func(count int) []any {
		args := make([]any, 0, count*2+1)
		for index := 0; index < count; index++ {
			endpoint := endpoints[index%len(endpoints)]
			args = append(args, endpoint.From, endpoint.To)
		}
		return append(args, int64(7))
	}
	args := endpointArgs(endpointCount)
	actualQuery := edgeCandidatesEndpointQuery(endpointCount)
	freeQuery := strings.Replace(actualQuery, "CROSS JOIN edges AS e INDEXED BY edges_by_from_to ON", "JOIN edges AS e ON", 1)
	if freeQuery == actualQuery {
		t.Fatalf("endpoint query does not name its index:\n%s", actualQuery)
	}
	actualPlan := privateEdgeIndexPlan(t, store.db, actualQuery, args...)
	assertEndpointPlan := func(label string, count int, plan string) {
		t.Helper()
		if !strings.Contains(plan, "SCAN w") || !strings.Contains(plan, "SEARCH e USING INDEX edges_by_from_to") ||
			!strings.Contains(plan, "(view_gen=? AND from_key=? AND to_key=?") || privatePlanScansEdges(plan) ||
			strings.Contains(plan, "AUTOMATIC") {
			t.Fatalf("%s endpoint batch did not probe its full endpoint key:\n%s", label, plan)
		}
	}
	assertEndpointPlan("stack-shape", endpointCount, actualPlan)
	// GetEdgeCandidates chunks at lookupChunkSize, so a 5,001-key caller
	// executes these exact two SQL arities. They use repeated plan-only values
	// here; result semantics below exercise the real deduplicated 337-key call.
	for _, count := range []int{lookupChunkSize, 1} {
		plan := privateEdgeIndexPlan(t, store.db, edgeCandidatesEndpointQuery(count), endpointArgs(count)...)
		assertEndpointPlan(fmt.Sprintf("chunk-%d", count), count, plan)
	}

	queries := map[string]string{
		"free_join": freeQuery,
		"actual":    actualQuery,
	}
	var wantDigest string
	for name, query := range queries {
		edges, err := store.queryEdgeCandidatesSQL(query, args...)
		if err != nil {
			t.Fatalf("%s endpoint query: %v", name, err)
		}
		digest := privateEdgeSliceDigest(t, edges)
		if wantDigest == "" {
			wantDigest = digest
		} else if digest != wantDigest {
			t.Fatalf("%s endpoint rows changed: %s want %s", name, digest, wantDigest)
		}
	}

	sites := []graph.EdgeSite{{From: "endpoint-000", Line: 1, Kind: graph.EdgeCalls}}
	for _, generation := range []int64{baseViewGeneration, 7, 19, 64} {
		set := store.AtGeneration(generation).GetEdgeCandidates(lookupEndpoints, sites)
		endpoint := set.Endpoint("endpoint-000", "target-000")
		if endpoint == nil || endpoint.Kind != graph.EdgeCalls || endpoint.FilePath != fmt.Sprintf("g%d-000.go", generation) {
			t.Fatalf("generation %d endpoint first match = %#v", generation, endpoint)
		}
		byKind := set.EndpointKind("endpoint-000", "target-000", graph.EdgeCalls)
		atSite := set.Site("endpoint-000", 1, graph.EdgeCalls)
		if byKind != endpoint || len(atSite) != 1 || atSite[0] != endpoint {
			t.Fatalf("generation %d lost canonical endpoint/site pointer: endpoint=%p kind=%p site=%#v", generation, endpoint, byKind, atSite)
		}
		if missing := set.Endpoint("missing", "target"); missing != nil {
			t.Fatalf("generation %d returned missing endpoint %#v", generation, missing)
		}
	}

	// 5,001 unique endpoint keys cross GetEdgeCandidates' 5,000-key boundary.
	// The first and final stored keys must survive the two physical queries;
	// blank and duplicate input still must not become query keys.
	last := graph.EdgeEndpoint{From: "endpoint-chunk-last", To: "target-chunk-last"}
	lastEdge := privateIndexEdge(last.From, last.To, graph.EdgeCalls, "chunk-last.go", 1, 7, "chunk-last")
	if err := store.AtGeneration(7).AddBatchChecked(nil, []*graph.Edge{lastEdge}); err != nil {
		t.Fatalf("seed chunk-boundary edge: %v", err)
	}
	chunked := []graph.EdgeEndpoint{{}, endpoints[0], endpoints[0]}
	for index := 0; index < 4_999; index++ {
		chunked = append(chunked, graph.EdgeEndpoint{From: fmt.Sprintf("missing-%04d", index), To: "target"})
	}
	chunked = append(chunked, last)
	chunkedSet := store.AtGeneration(7).GetEdgeCandidates(chunked, nil)
	firstOnly := store.AtGeneration(7).GetEdgeCandidates([]graph.EdgeEndpoint{endpoints[0]}, nil)
	lastOnly := store.AtGeneration(7).GetEdgeCandidates([]graph.EdgeEndpoint{last}, nil)
	gotFirst, gotLast := chunkedSet.Endpoint(endpoints[0].From, endpoints[0].To), chunkedSet.Endpoint(last.From, last.To)
	if gotFirst == nil || gotLast == nil || chunkedSet.Endpoint("missing-0000", "target") != nil {
		t.Fatalf("chunked endpoint result lost a boundary row or admitted missing input: first=%#v last=%#v", gotFirst, gotLast)
	}
	gotDigest := privateEdgeSliceDigest(t, []*graph.Edge{gotFirst, gotLast})
	expectedChunkDigest := privateEdgeSliceDigest(t, []*graph.Edge{
		firstOnly.Endpoint(endpoints[0].From, endpoints[0].To), lastOnly.Endpoint(last.From, last.To),
	})
	if gotDigest != expectedChunkDigest {
		t.Fatalf("chunked endpoint digest=%s want=%s", gotDigest, expectedChunkDigest)
	}
}

func TestPrivateGenerationFirstEdgeIndexBulkFixtureUsesProductionWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edge-index-bulk-window.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	timing := privateInsertGeneratedEdgesBulk(t, store, 101, 0, 8, 4)
	if timing.Settings.ActiveAutoCheckpoint != 0 {
		t.Fatalf("active wal_autocheckpoint=%d, want 0", timing.Settings.ActiveAutoCheckpoint)
	}
	if timing.Settings.ActiveCacheBytes != 256<<20 {
		t.Fatalf("active cache bytes=%d, want %d", timing.Settings.ActiveCacheBytes, 256<<20)
	}
	var rows int
	if err := store.db.QueryRow(`SELECT count(*) FROM edges WHERE view_gen = ?`, 101).Scan(&rows); err != nil {
		t.Fatalf("count bulk rows: %v", err)
	}
	if rows != 8 {
		t.Fatalf("bulk row count=%d, want 8", rows)
	}
}

func TestPrivateGenerationFirstEdgeIndexQuiescesScheduledDrain(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "1")
	path := filepath.Join(t.TempDir(), "edge-index-quiescence.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	store.passiveCheckpointTimeout = time.Nanosecond
	// Keep the window end on its inline PASSIVE (which the nanosecond budget
	// times out) instead of the large-backlog deferral, which measures the
	// residue from the wal-index and schedules the drain.
	previousMaxFrames := generationInlineCheckpointMaxFrames
	generationInlineCheckpointMaxFrames = math.MaxInt64
	t.Cleanup(func() { generationInlineCheckpointMaxFrames = previousMaxFrames })

	beforeRequests := store.walDrainRequests.Load()
	privateInsertGeneratedEdgesBulk(t, store, 201, 0, 25_000, 8_192)
	if requests := store.walDrainRequests.Load(); requests != beforeRequests {
		_ = store.Close()
		t.Fatalf("a timed-out End unexpectedly scheduled a result-based drain: before=%d after=%d", beforeRequests, requests)
	}
	walInfo, err := os.Stat(path + "-wal")
	if err != nil {
		_ = store.Close()
		t.Fatalf("stat timed-out End residue: %v", err)
	}
	if walInfo.Size() <= 32 {
		_ = store.Close()
		t.Fatalf("timed-out End left no meaningful WAL residue: bytes=%d", walInfo.Size())
	}
	var pageSize int64
	if err := store.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		_ = store.Close()
		t.Fatalf("read residue page size: %v", err)
	}
	residueFrames := (walInfo.Size() - 32) / (pageSize + 24)
	t.Logf("forced residue before Close: wal_bytes=%d wal_frames=%d pressure_pages=%d drain_requests=%d",
		walInfo.Size(), residueFrames, sqliteWALAutoCheckpointPages(), store.walDrainRequests.Load())
	observed := privateCloseAndVerifyWAL(t, "forced-residue", path, store)
	t.Logf("forced residue after Close: wal_bytes=%d mx_frame=%d n_backfill=%d drain_requests=%d drains=%d",
		observed.WALBytes, observed.MXFrame, observed.NBackfill, observed.DrainRequests, observed.Drains)
	if observed.MXFrame != observed.NBackfill || observed.Busy != 0 || observed.BackgroundActive ||
		observed.BackgroundLeasePresent || !observed.WriterIdle || !observed.CheckpointLoopStopped {
		t.Fatalf("store did not quiesce: %+v", observed)
	}
}

func privateSeedEdgeIndexSemantics(t *testing.T, store *Store) {
	t.Helper()
	for _, generation := range []int64{0, 7, 64} {
		edges := []*graph.Edge{
			privateIndexEdge("source-a", "target-hot", graph.EdgeCalls, "zzz.go", 90, generation, "first"),
			privateIndexEdge("source-a", "target-hot", graph.EdgeCalls, "aaa.go", 10, generation, "second"),
			privateIndexEdge("source-a", "target-hot", graph.EdgeReferences, "ref.go", 50, generation, "other-kind"),
			privateIndexEdge("source-b", "target-hot", graph.EdgeImports, "b.go", 7, generation, "fan-in"),
			privateIndexEdge("rare-source", "rare-target", graph.EdgeProvides, "rare.go", 1, generation, "rare"),
		}
		if err := store.AtGeneration(generation).AddBatchChecked(nil, edges); err != nil {
			t.Fatalf("seed generation %d: %v", generation, err)
		}
	}
}

func privateIndexEdge(from, to string, kind graph.EdgeKind, file string, line int, generation int64, marker string) *graph.Edge {
	return &graph.Edge{
		From:            from,
		To:              to,
		Kind:            kind,
		FilePath:        file,
		Line:            line,
		Confidence:      0.625,
		ConfidenceLabel: "medium",
		Origin:          "generation-first-private",
		Tier:            "exact",
		CrossRepo:       marker == "fan-in",
		Meta: map[string]any{
			"marker":     marker,
			"generation": fmt.Sprintf("%d", generation),
		},
	}
}

// privateAssertEdgeIndexLayout checks the three indexes against the definitions
// a new store has.
func privateAssertEdgeIndexLayout(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, name := range privateEdgeIndexNames {
		registry := slices.Concat(bulkDroppableIndexes, bulkAlwaysLiveIndexes)
		at := slices.IndexFunc(registry, func(idx bulkDroppableIndex) bool { return idx.name == name })
		if at < 0 {
			t.Fatalf("no definition of %s", name)
		}
		var sqlText string
		if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&sqlText); err != nil {
			t.Fatalf("read %s definition: %v", name, err)
		}
		if got, want := privateNormalizeSQL(sqlText), privateNormalizeSQL(strings.Replace(registry[at].ddl, "IF NOT EXISTS ", "", 1)); got != want {
			t.Fatalf("%s definition=%q want=%q", name, got, want)
		}
	}
}

func privateNormalizeSQL(value string) string {
	// A renamed table keeps its quotes in the indexes it has.
	return strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(value, `"`, ""))), " ")
}

func privateAssertEdgeReaderPlans(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, tc := range []struct {
		name, index, query string
		args               []any
	}{
		{"incoming", "edges_by_to (view_gen=? AND to_key=?)", `SELECT id FROM edges WHERE view_gen=? AND to_key=(SELECT key FROM symbol_ids WHERE text=?)`, []any{int64(7), "target-hot"}},
		{"outgoing", "(view_gen=? AND from_key=?)", `SELECT id FROM edges WHERE view_gen=? AND from_key=(SELECT key FROM symbol_ids WHERE text=?)`, []any{int64(7), "source-a"}},
		{"endpoint", "edges_by_from_to (view_gen=? AND from_key=? AND to_key=?)", edgeCandidatesEndpointQuery(1), []any{"source-a", "target-hot", int64(7)}},
		{"exact-site", "edges_by_from_line_kind (view_gen=? AND from_key=? AND line=? AND kind=?)", edgeCandidatesExactSiteQuery(1), []any{"source-a", 90, string(graph.EdgeCalls), int64(7)}},
		{"any-site", "edges_by_from_line_kind (view_gen=? AND from_key=? AND line=?)", edgeCandidatesAnySiteQuery(1), []any{"source-a", 90, int64(7)}},
	} {
		if plan := privateEdgeIndexPlan(t, db, tc.query, tc.args...); !strings.Contains(plan, tc.index) || privatePlanScansEdges(plan) {
			t.Errorf("%s plan does not use %s:\n%s", tc.name, tc.index, plan)
		}
	}
}

func privatePlanScansEdges(plan string) bool {
	return strings.Contains(plan, "SCAN edges") || strings.Contains(plan, "SCAN e ") || strings.HasSuffix(plan, "SCAN e")
}

func privateProductionEdgeLookupDigest(t *testing.T, store *Store) string {
	t.Helper()
	type lookup struct {
		name  string
		query string
		args  []any
	}
	lookups := []lookup{
		{name: "endpoint", query: edgeCandidatesEndpointQuery(1), args: []any{"source-a", "target-hot", int64(7)}},
		{name: "exact-site", query: edgeCandidatesExactSiteQuery(1), args: []any{"source-a", 90, string(graph.EdgeCalls), int64(7)}},
		{name: "any-site", query: edgeCandidatesAnySiteQuery(1), args: []any{"source-a", 90, int64(7)}},
	}
	h := sha256.New()
	for _, lookup := range lookups {
		edges, err := store.queryEdgeCandidatesSQL(lookup.query, lookup.args...)
		if err != nil {
			t.Fatalf("query production %s lookup: %v", lookup.name, err)
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\n", lookup.name, privateEdgeSliceDigest(t, edges))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func privateEdgeSliceDigest(tb testing.TB, edges []*graph.Edge) string {
	tb.Helper()
	h := sha256.New()
	for _, edge := range edges {
		if edge == nil {
			_, _ = fmt.Fprintln(h, "<nil>")
			continue
		}
		meta, err := json.Marshal(edge.Meta)
		if err != nil {
			tb.Fatalf("encode edge metadata: %v", err)
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%d\x00%g\x00%s\x00%s\x00%s\x00%t\x00%s\n",
			edge.From, edge.To, edge.Kind, edge.FilePath, edge.Line, edge.Confidence,
			edge.ConfidenceLabel, edge.Origin, edge.Tier, edge.CrossRepo, meta)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func privateEdgeIndexPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	return strings.Join(details, " | ")
}

func privateEdgeRowsDigest(t *testing.T, store *Store) string {
	t.Helper()
	return privateEdgeRowsDigestTB(t, store)
}

func privateAssertEdgeRowsDigest(t *testing.T, store *Store, want string) {
	t.Helper()
	if got := privateEdgeRowsDigest(t, store); got != want {
		t.Fatalf("ordered edge digest=%s want=%s", got, want)
	}
}

func privateEdgeRowsDigestTB(tb testing.TB, store *Store) string {
	tb.Helper()
	rows, err := store.db.Query(`SELECT id,from_id,to_id,kind,file_path,line,confidence,confidence_label,origin,tier,cross_repo,view_gen,hex(meta),coalesce(resolve_terminal,-1),coalesce(resolve_terminal_reason,''),coalesce(semantic_source,'') FROM edges_text ORDER BY id`)
	if err != nil {
		tb.Fatalf("query ordered edge rows: %v", err)
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var values [16]any
		var id, line, crossRepo, generation, resolveTerminal int64
		var confidence float64
		var from, to, kind, file, confidenceLabel, origin, tier, metaHex, reason, semantic string
		values = [16]any{&id, &from, &to, &kind, &file, &line, &confidence, &confidenceLabel, &origin, &tier, &crossRepo, &generation, &metaHex, &resolveTerminal, &reason, &semantic}
		if err := rows.Scan(values[:]...); err != nil {
			tb.Fatalf("scan ordered edge row: %v", err)
		}
		_, _ = fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s\x00%s\x00%d\x00%g\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s\x00%d\x00%s\x00%s\n",
			id, from, to, kind, file, line, confidence, confidenceLabel, origin, tier, crossRepo, generation, metaHex, resolveTerminal, reason, semantic)
	}
	if err := rows.Err(); err != nil {
		tb.Fatalf("read ordered edge rows: %v", err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func privateInsertGeneratedEdges(tb testing.TB, store *Store, generation int64, start, count, chunk int) {
	tb.Helper()
	for offset := 0; offset < count; offset += chunk {
		n := chunk
		if remaining := count - offset; remaining < n {
			n = remaining
		}
		edges := privateGeneratedEdges(start+offset, n, generation)
		if err := store.AtGeneration(generation).AddBatchChecked(nil, edges); err != nil {
			tb.Fatalf("insert generation %d rows [%d,%d): %v", generation, start+offset, start+offset+n, err)
		}
	}
}

type privateWALCloseObservation struct {
	Label                  string `json:"label"`
	CloseElapsedNanos      int64  `json:"close_elapsed_ns"`
	Busy                   int64  `json:"busy"`
	MXFrame                int64  `json:"mx_frame"`
	NBackfill              int64  `json:"n_backfill"`
	WALBytes               int64  `json:"wal_bytes"`
	DrainRequests          int64  `json:"drain_requests"`
	Drains                 int64  `json:"drains"`
	BackgroundActive       bool   `json:"background_active"`
	BackgroundLeasePresent bool   `json:"background_lease_present"`
	WriterIdle             bool   `json:"writer_idle"`
	CheckpointLoopStopped  bool   `json:"checkpoint_loop_stopped"`
}

func privateCloseAndVerifyWAL(tb testing.TB, label, path string, store *Store) privateWALCloseObservation {
	tb.Helper()
	observed := privateWALCloseObservation{Label: label}
	started := time.Now()
	if err := store.Close(); err != nil {
		tb.Fatalf("%s close store: %v", label, err)
	}
	observed.CloseElapsedNanos = time.Since(started).Nanoseconds()
	observed.DrainRequests = store.walDrainRequests.Load()
	observed.Drains = store.walDrains.Load()
	coordination := &store.backgroundCheckpoint
	coordination.mu.Lock()
	observed.BackgroundActive = coordination.active != nil
	observed.BackgroundLeasePresent = coordination.generationLease != 0
	coordination.mu.Unlock()
	store.writeMu.Lock()
	observed.WriterIdle = store.generationBulkLoad == 0 && store.bulkConn == nil
	store.writeMu.Unlock()
	select {
	case <-store.checkpointDone:
		observed.CheckpointLoopStopped = true
	default:
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	checkpointDB, err := sql.Open("sqlite", sqliteCheckpointDSN(path))
	if err != nil {
		tb.Fatalf("%s open post-close checkpoint connection: %v", label, err)
	}
	configureWriterPool(checkpointDB)
	if err := checkpointDB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).Scan(&observed.Busy, &observed.MXFrame, &observed.NBackfill); err != nil {
		_ = checkpointDB.Close()
		tb.Fatalf("%s inspect post-close WAL: %v", label, err)
	}
	if err := checkpointDB.Close(); err != nil {
		tb.Fatalf("%s close post-close checkpoint connection: %v", label, err)
	}
	if info, err := os.Stat(path + "-wal"); err == nil {
		observed.WALBytes = info.Size()
	} else if !os.IsNotExist(err) {
		tb.Fatalf("%s stat post-close WAL: %v", label, err)
	}
	if observed.Busy != 0 || observed.MXFrame != observed.NBackfill || observed.BackgroundActive ||
		observed.BackgroundLeasePresent || !observed.WriterIdle || !observed.CheckpointLoopStopped {
		tb.Fatalf("%s did not reach quiescence: %+v", label, observed)
	}
	return observed
}

type privateBulkSettings struct {
	ActiveCacheSetting     int64 `json:"active_cache_setting"`
	ActiveCacheBytes       int64 `json:"active_cache_bytes"`
	ActiveAutoCheckpoint   int64 `json:"active_wal_autocheckpoint"`
	PreviousCacheSetting   int64 `json:"previous_cache_setting"`
	PreviousAutoCheckpoint int64 `json:"previous_wal_autocheckpoint"`
	RestoredCacheSetting   int64 `json:"restored_cache_setting"`
	RestoredAutoCheckpoint int64 `json:"restored_wal_autocheckpoint"`
}

type privateBulkTiming struct {
	BeginNanos  int64               `json:"begin_ns"`
	InsertNanos int64               `json:"insert_ns"`
	EndNanos    int64               `json:"end_ns"`
	TotalNanos  int64               `json:"total_ns"`
	Settings    privateBulkSettings `json:"settings"`
}

func privateInsertGeneratedEdgesBulk(tb testing.TB, store *Store, generation int64, start, count, chunk int) privateBulkTiming {
	tb.Helper()
	totalStarted := time.Now()
	beginStarted := time.Now()
	opened, err := store.BeginGenerationBulkLoad(generation)
	beginElapsed := time.Since(beginStarted)
	if err != nil {
		tb.Fatalf("begin generation %d bulk load: %v", generation, err)
	}
	if !opened {
		tb.Fatalf("generation %d did not acquire a physical bulk window", generation)
	}
	ended := false
	defer func() {
		if !ended {
			_ = store.EndGenerationBulkLoadFor(generation)
		}
	}()

	settings := privateActiveBulkSettings(tb, store, generation)
	if settings.ActiveCacheSetting != int64(bulkCacheSizeKiB) {
		tb.Fatalf("generation %d active cache_size=%d, want bulk setting %d", generation, settings.ActiveCacheSetting, bulkCacheSizeKiB)
	}
	if settings.ActiveAutoCheckpoint != 0 {
		tb.Fatalf("generation %d active wal_autocheckpoint=%d, want 0", generation, settings.ActiveAutoCheckpoint)
	}

	insertStarted := time.Now()
	privateInsertGeneratedEdges(tb, store, generation, start, count, chunk)
	insertElapsed := time.Since(insertStarted)
	endStarted := time.Now()
	if err := store.EndGenerationBulkLoadFor(generation); err != nil {
		tb.Fatalf("end generation %d bulk load: %v", generation, err)
	}
	endElapsed := time.Since(endStarted)
	ended = true

	settings.RestoredCacheSetting, settings.RestoredAutoCheckpoint = privateWriterPragmas(tb, store)
	if settings.RestoredCacheSetting != settings.PreviousCacheSetting {
		tb.Fatalf("generation %d restored cache_size=%d, want %d", generation, settings.RestoredCacheSetting, settings.PreviousCacheSetting)
	}
	if settings.RestoredAutoCheckpoint != settings.PreviousAutoCheckpoint {
		tb.Fatalf("generation %d restored wal_autocheckpoint=%d, want %d", generation, settings.RestoredAutoCheckpoint, settings.PreviousAutoCheckpoint)
	}
	return privateBulkTiming{
		BeginNanos: beginElapsed.Nanoseconds(), InsertNanos: insertElapsed.Nanoseconds(), EndNanos: endElapsed.Nanoseconds(),
		TotalNanos: time.Since(totalStarted).Nanoseconds(), Settings: settings,
	}
}

func privateActiveBulkSettings(tb testing.TB, store *Store, generation int64) privateBulkSettings {
	tb.Helper()
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	if store.generationBulkLoad != generation || store.bulkConn == nil {
		tb.Fatalf("generation %d bulk window is not active", generation)
	}
	ctx := context.Background()
	cache, err := pragmaInt(ctx, store.bulkConn, "cache_size")
	if err != nil {
		tb.Fatalf("read active bulk cache_size: %v", err)
	}
	auto, err := pragmaInt(ctx, store.bulkConn, "wal_autocheckpoint")
	if err != nil {
		tb.Fatalf("read active bulk wal_autocheckpoint: %v", err)
	}
	pageSize, err := pragmaInt(ctx, store.bulkConn, "page_size")
	if err != nil {
		tb.Fatalf("read active bulk page_size: %v", err)
	}
	return privateBulkSettings{
		ActiveCacheSetting:     cache,
		ActiveCacheBytes:       privateSQLiteCacheBytes(cache, pageSize),
		ActiveAutoCheckpoint:   auto,
		PreviousCacheSetting:   store.bulkPrevCacheSize,
		PreviousAutoCheckpoint: store.bulkPrevAutoCheckpoint,
	}
}

func privateWriterPragmas(tb testing.TB, store *Store) (int64, int64) {
	tb.Helper()
	ctx := context.Background()
	conn, err := store.writerDB.Conn(ctx)
	if err != nil {
		tb.Fatalf("borrow writer connection: %v", err)
	}
	defer conn.Close()
	cache, err := pragmaInt(ctx, conn, "cache_size")
	if err != nil {
		tb.Fatalf("read restored cache_size: %v", err)
	}
	auto, err := pragmaInt(ctx, conn, "wal_autocheckpoint")
	if err != nil {
		tb.Fatalf("read restored wal_autocheckpoint: %v", err)
	}
	return cache, auto
}

func privateSQLiteCacheBytes(setting, pageSize int64) int64 {
	if setting < 0 {
		return -setting * 1024
	}
	return setting * pageSize
}

func privateGeneratedEdges(start, count int, generation int64) []*graph.Edge {
	edges := make([]*graph.Edge, count)
	payload := strings.Repeat("x", 192)
	for i := range edges {
		edges[i] = privateGeneratedEdge(start+i, generation, payload)
	}
	return edges
}

func privateGeneratedEdge(n int, generation int64, payload string) *graph.Edge {
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeImports, graph.EdgeImplements, graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeReads, graph.EdgeWrites}
	return &graph.Edge{
		From:            fmt.Sprintf("repo/github.com/fixture/very-long-x/source-%07d", n%180_000),
		To:              fmt.Sprintf("repo/github.com/fixture/target-symbol%06d", (n*7919+17)%90_000),
		Kind:            kinds[n%len(kinds)],
		FilePath:        fmt.Sprintf("repo/pkg-%04d/fixture-%07d.go", n%4096, n),
		Line:            n%20_000 + 1,
		Confidence:      0.5,
		ConfidenceLabel: "medium",
		Origin:          "generation-first-locality",
		Tier:            "exact",
		CrossRepo:       n%17 == 0,
		Meta: map[string]any{
			"generation": fmt.Sprintf("%d", generation),
			"payload":    payload,
		},
	}
}

// A site lists its edges in row order, whichever generation named a target first.
func TestEdgeCandidateSitesKeepRowOrder(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "sites.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	edge := func(to string) *graph.Edge {
		return privateIndexEdge("source", to, graph.EdgeCalls, "source.go", 5, 0, to)
	}
	for _, write := range []struct {
		generation int64
		target     string
	}{{77, "unresolved::c"}, {77, "unresolved::b"}, {0, "unresolved::a"}, {0, "unresolved::b"}, {0, "unresolved::c"}} {
		if err := store.AtGeneration(write.generation).AddBatchChecked(nil, []*graph.Edge{edge(write.target)}); err != nil {
			t.Fatal(err)
		}
	}
	set := store.GetEdgeCandidates(nil, []graph.EdgeSite{{From: "source", Line: 5, Kind: graph.EdgeCalls}, {From: "source", Line: 5}})
	for _, kind := range []graph.EdgeKind{graph.EdgeCalls, ""} {
		var got []string
		for _, edge := range set.Site("source", 5, kind) {
			got = append(got, edge.To)
		}
		if want := []string{"unresolved::a", "unresolved::b", "unresolved::c"}; !slices.Equal(got, want) {
			t.Errorf("kind %q: %v, want %v", kind, got, want)
		}
	}
}
