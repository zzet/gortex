package store_sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// Plan locks for the batch UPDATE statements that persist resolver and
// type-checker results. Each one used to join its VALUES (or json_each) rows
// to edges or nodes inside UPDATE ... FROM, or to filter nodes by an
// unpinned id list. SQLite has no CROSS JOIN form for the UPDATE target, so
// whenever sqlite_stat1 under-counted a generation (analysis_limit caps it at
// 1001 rows), was empty, or was tiny and stale, the planner drove the update
// from edges_by_to / edges_by_generation (view_gen=?) or nodes_by_generation /
// nodes_by_repo: every row of the generation or repository, per chunk. On a
// live 21.7M-edge store that turned the Go type checker's confirm_persist from
// 11 s into 24 minutes.
//
// Every statement must now drive from its own rows, probe the full identity
// key, and reach the updated table only through its primary key, under each
// statistics regime. The regimes run in order on one store: no_stats first,
// on a store that has never been analyzed, and full_analyze last.
func TestBatchUpdatePlansLockedAcrossStatisticsRegimes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "batch_update_plan_lock.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	fixture := seedBatchUpdatePlanLockStore(t, s)
	const viewGen = int64(2)

	regimes := []struct {
		name  string
		apply func(t *testing.T, ctx context.Context, conn *sql.Conn)
	}{
		{"no_stats", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			clearBatchUpdatePlanLockStats(t, ctx, conn)
			var tables int
			if err := conn.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('sqlite_stat1', 'sqlite_stat4')`).Scan(&tables); err != nil {
				t.Fatalf("count statistics tables: %v", err)
			}
			if tables != 0 {
				var rows int
				if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_stat1`).Scan(&rows); err != nil {
					t.Fatalf("count statistics rows: %v", err)
				}
				if rows != 0 {
					t.Fatalf("no_stats regime still has %d sqlite_stat1 rows", rows)
				}
			}
		}},
		{"tiny_stale_stats", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			writeBatchUpdatePlanLockStats(t, ctx, conn, batchUpdateTinyStaleStats)
		}},
		{"real_store_partial_stats", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			writeBatchUpdatePlanLockStats(t, ctx, conn, [][3]string{
				{"edges", "edges_by_from_line", "946296 1001 13 2"},
				{"edges", "edges_by_from_line_kind", "946296 1001 13 2 2"},
				{"edges", "edges_by_generation", "946296 1001 1"},
				{"edges", "edges_by_kind", "946296 501"},
			})
		}},
		{"live_multi_gen_analysis_limit_1000", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			writeBatchUpdatePlanLockStats(t, ctx, conn, batchUpdateLiveAnalysisLimitStats)
		}},
		{"full_analyze", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatalf("analyze: %v", err)
			}
			reloadPlannerStats(t, ctx, conn)
		}},
	}

	for _, regime := range regimes {
		t.Run(regime.name, func(t *testing.T) {
			withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
				regime.apply(t, ctx, conn)
				assertBatchUpdatePlansLocked(t, ctx, conn, fixture, viewGen)
			})
		})
	}
}

// batchUpdatePlanLockFixture holds identities that exist in every generation.
type batchUpdatePlanLockFixture struct {
	edges   []*graph.Edge
	nodeIDs []string
}

const (
	batchUpdatePlanLockFiles       = 30
	batchUpdatePlanLockSymsPerFile = 20
)

var batchUpdatePlanLockEdgeKinds = []graph.EdgeKind{
	graph.EdgeCalls, graph.EdgeCalls, graph.EdgeReads, graph.EdgeArgOf, graph.EdgeMemberOf, graph.EdgeImports,
}

// seedBatchUpdatePlanLockStore writes the same node and edge identities into
// generations 0, 1 and 2, so a full ANALYZE sees several rows per node id and
// per edge identity prefix, the way a store holding several worktree
// generations does.
func seedBatchUpdatePlanLockStore(t *testing.T, s *Store) batchUpdatePlanLockFixture {
	t.Helper()
	var fixture batchUpdatePlanLockFixture
	var nodes []*graph.Node
	for f := 0; f < batchUpdatePlanLockFiles; f++ {
		file := fmt.Sprintf("repo/pkg/file%02d.go", f)
		for n := 0; n < batchUpdatePlanLockSymsPerFile; n++ {
			id := fmt.Sprintf("%s::sym%02d", file, n)
			nodes = append(nodes, &graph.Node{ID: id, Name: fmt.Sprintf("sym%02d", n), Kind: graph.KindFunction,
				FilePath: file, Language: "go", RepoPrefix: "repo"})
			fixture.nodeIDs = append(fixture.nodeIDs, id)
			for k, kind := range batchUpdatePlanLockEdgeKinds {
				fixture.edges = append(fixture.edges, &graph.Edge{
					From: id, To: fmt.Sprintf("repo/pkg/file%02d.go::sym%02d", (f+k+1)%batchUpdatePlanLockFiles, n),
					Kind: kind, FilePath: file, Line: n*10 + k,
				})
			}
		}
	}
	for _, gen := range []int64{0, 1, 2} {
		if err := s.AtGeneration(gen).AddBatchChecked(nodes, fixture.edges); err != nil {
			t.Fatalf("seed generation %d: %v", gen, err)
		}
	}
	return fixture
}

// batchUpdateTinyStaleStats claims one row per table: the statistics a store
// carries when it was analyzed while nearly empty. Every index gets a row with
// its exact column count, so the planner trusts them all.
var batchUpdateTinyStaleStats = [][3]string{
	{"edges", "edges_by_generation", "1 1 1"},
	{"edges", "edges_by_to", "1 1 1 1"},
	{"edges", "edges_by_from_line", "1 1 1 1"},
	{"edges", "edges_by_from_line_kind", "1 1 1 1 1"},
	{"edges", "sqlite_autoindex_edges_1", "1 1 1 1 1 1 1"},
	{"nodes", "nodes_by_generation", "1 1 1"},
	{"nodes", "nodes_by_repo", "1 1 1"},
	{"nodes", "sqlite_autoindex_nodes_1", "1 1 1"},
}

// batchUpdateLiveAnalysisLimitStats are the rows of the live 46.3 GiB store on
// which confirm_persist took 1,466 s: analysis_limit=1000 records 1001 rows
// per generation although a generation held about 1.3M edges.
var batchUpdateLiveAnalysisLimitStats = [][3]string{
	{"edges", "edges_by_generation", "9235547 1001 1"},
	{"edges", "edges_by_from_line", "9235547 1001 20 3"},
	{"edges", "edges_by_from_line_kind", "9235547 1001 20 3 3"},
	{"edges", "edges_by_kind", "27480329 667"},
	{"nodes", "nodes_by_generation", "4458299 1001 1"},
	{"nodes", "nodes_by_repo", "1769650 1001 1001"},
}

func clearBatchUpdatePlanLockStats(t *testing.T, ctx context.Context, conn *sql.Conn) {
	t.Helper()
	for _, table := range []string{"sqlite_stat1", "sqlite_stat4"} {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name = ?`, table).Scan(&exists); err != nil {
			t.Fatalf("probe %s: %v", table, err)
		}
		if exists == 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			t.Fatalf("clear %s: %v", table, err)
		}
	}
	reloadPlannerStats(t, ctx, conn)
}

// writeBatchUpdatePlanLockStats replaces the statistics with rows. ANALYZE of
// one small index first creates sqlite_stat1 and sqlite_stat4, so each regime
// also runs on its own (go test -run .../<regime>).
func writeBatchUpdatePlanLockStats(t *testing.T, ctx context.Context, conn *sql.Conn, rows [][3]string) {
	t.Helper()
	if _, err := conn.ExecContext(ctx, `ANALYZE edges_by_kind`); err != nil {
		t.Fatalf("create statistics tables: %v", err)
	}
	for _, stmt := range []string{`DELETE FROM sqlite_stat1`, `DELETE FROM sqlite_stat4`} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, row := range rows {
		if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)`, row[0], row[1], row[2]); err != nil {
			t.Fatalf("write stat row %s: %v", row[1], err)
		}
	}
	reloadPlannerStats(t, ctx, conn)
	var got int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_stat1`).Scan(&got); err != nil {
		t.Fatalf("count statistics rows: %v", err)
	}
	if got != len(rows) {
		t.Fatalf("sqlite_stat1 holds %d rows, want %d", got, len(rows))
	}
}

const (
	edgeIdentitySeek = "sqlite_autoindex_edges_1 (from_id=? AND to_id=? AND kind=? AND file_path=? AND line=? AND view_gen=?)"
	edgeRowidSeek    = "SEARCH edges USING INTEGER PRIMARY KEY (rowid=?)"
	nodeKeySeek      = "USING PRIMARY KEY (id=? AND view_gen=?)"
)

func assertBatchUpdatePlansLocked(t *testing.T, ctx context.Context, conn *sql.Conn, fixture batchUpdatePlanLockFixture, viewGen int64) {
	t.Helper()
	edgesAt := func(n int) []*graph.Edge {
		if n > len(fixture.edges) {
			t.Fatalf("fixture holds %d edges, want %d", len(fixture.edges), n)
		}
		return fixture.edges[:n]
	}

	if _, err := conn.ExecContext(ctx, edgeUpdateMatchTableSQL); err != nil {
		t.Fatalf("create edge match table: %v", err)
	}
	stage := func(label, driver, query string, args ...any) {
		t.Helper()
		assertEdgeStagePlan(t, label, explainOnConn(t, ctx, conn, query, args...), driver)
	}
	apply := func(label, query string) {
		t.Helper()
		assertEdgeApplyPlan(t, label, explainOnConn(t, ctx, conn, query))
	}

	query, args, err := edgeAttributeMatchStatement(viewGen, edgesAt(edgeAttributeUpdateChunkSize))
	if err != nil {
		t.Fatalf("edge attribute statement: %v", err)
	}
	stage("edge_attributes", "SCAN u", query, args...)
	apply("edge_attributes", edgeAttributeApplySQL)

	values, args := edgeIdentityValues(viewGen, edgesAt(provenanceUpdateChunkSize), true)
	stage("edge_provenance", "SCAN u", edgeProvenanceMatchSQL(values), args...)
	apply("edge_provenance", edgeProvenanceApplySQL)

	query, args = edgeTerminalStampMatchStatement(viewGen, edgesAt(edgeTerminalStampChunkSize))
	stage("edge_terminal_stamps", "SCAN u", query, args...)
	apply("edge_terminal_stamps", edgeTerminalStampApplySQL)

	unresolved := edgesAt(reindexRowMaxChunkSize)
	args = make([]any, 0, len(unresolved)*unresolvedTargetUpdateParamsPerRow+1)
	for _, e := range unresolved {
		args = append(args, e.From, e.To, string(e.Kind), e.FilePath, e.Line, e.To+"-resolved")
	}
	args = append(args, viewGen)
	stage("unresolved_targets", "SCAN p", unresolvedTargetMatchSQL(len(unresolved)), args...)
	apply("unresolved_targets", unresolvedTargetApplySQL)

	for _, updateKind := range []bool{false, true} {
		payload, rows, err := encodeResolvedConversionRows(resolvedConversionPlanLockMutations(edgesAt(reindexRowMaxChunkSize), updateKind), updateKind)
		if err != nil {
			t.Fatalf("encode resolved conversions: %v", err)
		}
		if rows != reindexRowMaxChunkSize {
			t.Fatalf("resolved conversion payload holds %d rows, want %d", rows, reindexRowMaxChunkSize)
		}
		label := fmt.Sprintf("resolved_conversion_kind_%v", updateKind)
		stage(label, "SCAN json_each", sqliteResolvedConversionMatchJSONStatement(updateKind), payload, viewGen)
		apply(label, sqliteResolvedConversionApplySQL(updateKind))
	}

	// The cross-repo flag update is one statement: its subquery drives from
	// the requested rows, and it sets a constant, so it needs no match table.
	query, args = crossRepoFlagStatement(viewGen, edgesAt(crossRepoFlagChunkSize))
	crossRepo := explainOnConn(t, ctx, conn, query, args...)
	assertBatchPlan(t, "cross_repo_flags", crossRepo, []string{"SCAN r", edgeRowidSeek}, edgeIndexScans, []string{"SCAN edges", "SCAN e"})
	assertEdgeIdentityProbe(t, "cross_repo_flags", crossRepo)

	values, args = edgeIdentityValues(viewGen, edgesAt(provenanceSelectChunkSize), false)
	origins := explainOnConn(t, ctx, conn, edgeOriginsByIdentitySQL(values), args...)
	assertBatchPlan(t, "edge_origins", origins,
		[]string{"SCAN w", "SEARCH e USING INDEX " + edgeIdentitySeek}, edgeIndexScans, []string{"SCAN e"})

	stamps := make([]graph.SemanticNodeStamp, 0, semanticNodeStampChunkSize)
	for _, id := range fixture.nodeIDs[:semanticNodeStampChunkSize] {
		stamps = append(stamps, graph.SemanticNodeStamp{NodeID: id, SemanticType: "func()", ReturnType: "error", SemanticSource: "go-types"})
	}
	if _, err := conn.ExecContext(ctx, semanticNodeStampMatchTableSQL); err != nil {
		t.Fatalf("create semantic stamp match table: %v", err)
	}
	matchQuery, args := semanticNodeStampMatchStatement(viewGen, stamps)
	nodeForbid := []string{"nodes_by_generation", "nodes_by_repo", "BLOOM FILTER", "(view_gen=?)", "(id=?)"}
	assertBatchPlan(t, "semantic_node_match", explainOnConn(t, ctx, conn, matchQuery, args...),
		[]string{"SCAN u", "SEARCH n " + nodeKeySeek}, nodeForbid, []string{"SCAN nodes", "SCAN n"})
	assertBatchPlan(t, "semantic_node_update", explainOnConn(t, ctx, conn, semanticNodeStampUpdateSQL, viewGen),
		[]string{"SEARCH nodes " + nodeKeySeek, "SEARCH m USING PRIMARY KEY (node_id=?)"}, nodeForbid, []string{"SCAN nodes", "SCAN m"})

	ids := fixture.nodeIDs[:shingleChunk]
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	cloneForbid := []string{"nodes_by_generation", "nodes_by_repo", "BLOOM FILTER", "(view_gen=?)", "(repo_prefix=?)", "(id=?)"}
	sigArgs := []any{viewGen}
	corpusArgs := []any{viewGen}
	for _, id := range ids {
		sigArgs = append(sigArgs, id)
		corpusArgs = append(corpusArgs, id)
	}
	sigArgs = append(sigArgs, "repo", viewGen, viewGen)
	corpusArgs = append(corpusArgs, viewGen, viewGen)
	assertBatchPlan(t, "clone_signature_mirror", explainOnConn(t, ctx, conn, cloneSignatureNodeMirrorSQL(placeholders), sigArgs...),
		[]string{"SEARCH nodes " + nodeKeySeek}, cloneForbid, []string{"SCAN nodes"})
	assertBatchPlan(t, "clone_corpus_mirror", explainOnConn(t, ctx, conn, cloneCorpusNodeMirrorSQL(placeholders), corpusArgs...),
		[]string{"SEARCH nodes " + nodeKeySeek}, cloneForbid, []string{"SCAN nodes"})
}

// edgeIdentityValues builds the provenance VALUES list: (origin, tier,
// identity...) rows for the update, bare identity rows for the preflight read.
func edgeIdentityValues(viewGen int64, edges []*graph.Edge, withProvenance bool) (string, []any) {
	var values strings.Builder
	var args []any
	for i, e := range edges {
		if i > 0 {
			values.WriteByte(',')
		}
		if withProvenance {
			values.WriteString("(?,?,?,?,?,?,?)")
			args = append(args, "go-types", "semantic")
		} else {
			values.WriteString("(?,?,?,?,?)")
		}
		args = append(args, e.From, e.To, string(e.Kind), e.FilePath, e.Line)
	}
	return values.String(), append(args, viewGen)
}

func resolvedConversionPlanLockMutations(edges []*graph.Edge, updateKind bool) []sqliteReindexMutation {
	out := make([]sqliteReindexMutation, 0, len(edges))
	for _, e := range edges {
		newKind := string(e.Kind)
		if updateKind {
			newKind = string(graph.EdgeReferences)
		}
		out = append(out, sqliteReindexMutation{
			oldKey: sqliteReindexKey{fromID: e.From, toID: e.To, kind: string(e.Kind), filePath: e.FilePath, line: e.Line},
			newRow: sqliteReindexRow{
				key:        sqliteReindexKey{fromID: e.From, toID: e.To + "-resolved", kind: newKind, filePath: e.FilePath, line: e.Line},
				confidence: 1, confidenceLabel: "high", origin: "resolver", tier: "resolved",
			},
			resolvedConversion: true,
		})
	}
	return out
}

// edgeIndexScans are the edge indexes a batch write must never read: each
// reaches edges by generation or by one endpoint, not by identity.
var edgeIndexScans = []string{"edges_by_to", "edges_by_from", "edges_by_generation", "BLOOM FILTER"}

// assertEdgeStagePlan locks a staging INSERT: its own rows drive, and edges are
// reached only by a probe of the full identity.
func assertEdgeStagePlan(t *testing.T, label string, plan []string, driver string) {
	t.Helper()
	assertBatchPlan(t, label+"_stage", plan, []string{driver}, edgeIndexScans, []string{"SCAN edges", "SCAN e"})
	assertEdgeIdentityProbe(t, label+"_stage", plan)
}

// assertEdgeApplyPlan locks an apply UPDATE: edges are reached by rowid from
// the match table, and each edge's values are read from it by primary key.
func assertEdgeApplyPlan(t *testing.T, label string, plan []string) {
	t.Helper()
	assertBatchPlan(t, label+"_apply", plan,
		[]string{edgeRowidSeek, "SEARCH m USING INTEGER PRIMARY KEY (rowid=?)"},
		edgeIndexScans, []string{"SCAN edges", "SCAN e", "SCAN m"})
}

func assertEdgeIdentityProbe(t *testing.T, label string, plan []string) {
	t.Helper()
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "SEARCH e USING INDEX "+edgeIdentitySeek) &&
		!strings.Contains(joined, "SEARCH e USING COVERING INDEX "+edgeIdentitySeek) {
		t.Errorf("%s: edges are not probed by full identity:\n%s", label, joined)
	}
}

// assertBatchPlan requires every want substring, forbids every forbid
// substring on any line, and forbids any line that is exactly, or starts
// with, a scanOf entry followed by a space (so "SCAN e" does not match
// "SCAN edges" or "SCAN each").
func assertBatchPlan(t *testing.T, label string, plan []string, want, forbid, scanOf []string) {
	t.Helper()
	joined := strings.Join(plan, "\n")
	if len(plan) == 0 {
		t.Errorf("%s: empty query plan", label)
		return
	}
	for _, wanted := range want {
		if !strings.Contains(joined, wanted) {
			t.Errorf("%s: plan missing %q:\n%s", label, wanted, joined)
		}
	}
	for _, forbidden := range forbid {
		if strings.Contains(joined, forbidden) {
			t.Errorf("%s: plan contains forbidden %q:\n%s", label, forbidden, joined)
		}
	}
	for _, line := range plan {
		trimmed := trimPlanLine(line)
		for _, scan := range scanOf {
			if trimmed == scan || strings.HasPrefix(trimmed, scan+" ") {
				t.Errorf("%s: plan scans the target (%q):\n%s", label, trimmed, joined)
			}
		}
	}
}

const (
	batchPoisonedNodes           = 5000
	batchPoisonedResolvedEdges   = 100000
	batchPoisonedUnresolvedEdges = 60
	batchPoisonedBatch           = 20
	batchPoisonedHub             = "repo/hub.go::Hub"
	batchPoisonedUnresolvedHub   = graph.UnresolvedMarker + "Hub"
	// Page budgets for one measured batch, set between what the locked plan
	// touches and what the edges_by_to inversion touches on this fixture
	// (measured: attributes 434 vs 4,089, provenance 1,183 vs 4,519,
	// terminal stamps 601 vs 4,088). The inversion walks the index entries of
	// every hub edge of the generation, so its cost grows with the hub's
	// fan-in while the locked cost does not; the locked counts include the
	// match table's pages.
	batchPoisonedEdgeAttributeBudget = 1300
	batchPoisonedProvenanceBudget    = 2400 // includes the origin preflight read
	batchPoisonedTerminalBudget      = 1800
	// batchPoisonedPageBudget loosely bounds the node and reindex writers.
	batchPoisonedPageBudget = 1500
)

func batchPoisonedNodeID(i int) string {
	return fmt.Sprintf("repo/pkg/file_%03d.go::Type.Method_%04d", i%100, i)
}

// TestBatchUpdatePlanLockSemanticsAndPageBudgetUnderPoisonedStats runs every
// rewritten batch writer against an on-disk store whose statistics are poisoned
// the way the live store's were, and checks three things per 20-row batch:
// the exact rows and values written, that the other generation is untouched,
// and that the batch read a bounded number of pages. Edge writers run one
// production-size chunk; the rest run 20 rows.
//
// Every edge targets one hub, so an edge writer that drives from edges_by_to
// (view_gen=?) walks all of the generation's hub edges and blows its page
// budget; the edge budgets were checked against the former statements. The
// node and reindex writers' budgets are loose bounds, not calibrated against
// their inversions (nodes_by_generation, nodes_by_repo, edges_by_generation):
// TestBatchUpdatePlansLockedAcrossStatisticsRegimes locks those plans, and
// here they must write the right rows.
func TestBatchUpdatePlanLockSemanticsAndPageBudgetUnderPoisonedStats(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 200k edges")
	}
	s, err := Open(filepath.Join(t.TempDir(), "batch_update_poisoned.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// Background checkpoints and the lazy index builder would add pages to a
	// measured lap.
	s.stopCheckpointLoop()

	gen1 := s.AtGeneration(1)
	gen2 := s.AtGeneration(2)
	nodes := make([]*graph.Node, 0, batchPoisonedNodes+1)
	nodes = append(nodes, &graph.Node{ID: batchPoisonedHub, Name: "Hub", Kind: graph.KindType, FilePath: "repo/hub.go", Language: "go", RepoPrefix: "repo"})
	for i := 0; i < batchPoisonedNodes; i++ {
		nodes = append(nodes, &graph.Node{ID: batchPoisonedNodeID(i), Name: fmt.Sprintf("Method_%04d", i), Kind: graph.KindMethod,
			FilePath: fmt.Sprintf("repo/pkg/file_%03d.go", i%100), Language: "go", RepoPrefix: "repo"})
	}
	newEdge := func(i int, to string) *graph.Edge {
		from := batchPoisonedNodeID(i % batchPoisonedNodes)
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls,
			FilePath: fmt.Sprintf("repo/pkg/file_%03d.go", (i%batchPoisonedNodes)%100), Line: 1000 + i,
			Confidence: 0.5, Origin: "ast", Tier: "syntactic"}
	}
	var seedEdges []*graph.Edge
	for i := 0; i < batchPoisonedResolvedEdges; i++ {
		seedEdges = append(seedEdges, newEdge(i, batchPoisonedHub))
	}
	for i := 0; i < batchPoisonedUnresolvedEdges; i++ {
		seedEdges = append(seedEdges, newEdge(batchPoisonedResolvedEdges+i, batchPoisonedUnresolvedHub))
	}
	for _, h := range []*Store{gen1, gen2} {
		if err := h.AddBatchChecked(nodes, seedEdges); err != nil {
			t.Fatalf("seed generation %d: %v", h.viewGen, err)
		}
	}
	gen1Before := batchPoisonedGenerationDigest(t, s, 1)

	// resolved returns fresh copies of the resolved hub edges [lo, lo+n).
	resolved := func(lo, n int) []*graph.Edge {
		out := make([]*graph.Edge, 0, n)
		for i := lo; i < lo+n; i++ {
			out = append(out, newEdge(i, batchPoisonedHub))
		}
		return out
	}
	unresolvedAt := func(i int) *graph.Edge {
		return newEdge(batchPoisonedResolvedEdges+i, batchPoisonedUnresolvedHub)
	}

	t.Run("live_multi_gen_analysis_limit_1000", func(t *testing.T) {
		poisonBatchUpdateStats(t, s, batchUpdateLiveAnalysisLimitStats)

		// The edge writers run at their production chunk sizes: under these
		// statistics the old UPDATE ... FROM kept the identity probe for a
		// 20-row chunk and drove from edges_by_to only from about 75 rows.
		//
		// 1. Edge attributes: set meta and promoted columns, clear them, then
		// an idempotent re-run that must neither write nor invalidate.
		set := resolved(0, edgeAttributeUpdateChunkSize)
		for _, e := range set {
			e.Confidence, e.ConfidenceLabel, e.Origin, e.Tier = 0.95, "high", "go-types", "semantic"
			e.Meta = map[string]any{"resolve_terminal": true, "resolve_terminal_reason": "external", "semantic_source": "go-types", "note": "x"}
		}
		lap := measureBatchUpdateLap(t, s, "edge_attributes_set", batchPoisonedEdgeAttributeBudget, func() {
			if _, err := gen2.persistEdgeAttributesBatch(set); err != nil {
				t.Fatalf("persist edge attributes: %v", err)
			}
		})
		requireRowsWritten(t, "edge_attributes_set", lap.VFS.Rows.Edges, len(set))
		for _, e := range set {
			row := readBatchPoisonedEdge(t, s, 2, e)
			if row.confidence != 0.95 || row.origin != "go-types" || row.tier != "semantic" || !row.meta.Valid ||
				row.terminal.String != "1" || row.reason.String != "external" || row.source.String != "go-types" {
				t.Fatalf("edge attributes not written: %+v", row)
			}
		}
		cleared := resolved(0, edgeAttributeUpdateChunkSize)
		for _, e := range cleared {
			e.Confidence, e.ConfidenceLabel, e.Origin, e.Tier = 0.95, "high", "go-types", "semantic"
		}
		lap = measureBatchUpdateLap(t, s, "edge_attributes_clear", batchPoisonedEdgeAttributeBudget, func() {
			if _, err := gen2.persistEdgeAttributesBatch(cleared); err != nil {
				t.Fatalf("persist edge attributes: %v", err)
			}
		})
		requireRowsWritten(t, "edge_attributes_clear", lap.VFS.Rows.Edges, len(cleared))
		for _, e := range cleared {
			row := readBatchPoisonedEdge(t, s, 2, e)
			if row.meta.Valid || row.terminal.Valid || row.reason.Valid || row.source.Valid || row.origin != "go-types" {
				t.Fatalf("edge meta not cleared: %+v", row)
			}
		}
		buildMinimalAnalysisGeneration(t, gen2, "batch-poisoned-noop", 0, true)
		revision := gen2.AnalysisMutationRevision()
		lap = measureBatchUpdateLap(t, s, "edge_attributes_noop", batchPoisonedEdgeAttributeBudget, func() {
			if _, err := gen2.persistEdgeAttributesBatch(resolvedWith(cleared)); err != nil {
				t.Fatalf("persist edge attributes: %v", err)
			}
		})
		requireRowsWritten(t, "edge_attributes_noop", lap.VFS.Rows.Edges, 0)
		if got := gen2.AnalysisMutationRevision(); got != revision {
			t.Fatalf("idempotent edge attributes moved the analysis revision %d -> %d", revision, got)
		}
		if _, found, err := gen2.LoadActiveAnalysisHeader(77); err != nil || !found {
			t.Fatalf("idempotent edge attributes dropped the active analysis: found=%v err=%v", found, err)
		}

		// 2. Provenance promotion.
		promote := resolved(edgeAttributeUpdateChunkSize, provenanceUpdateChunkSize)
		updates := make([]graph.EdgeProvenanceUpdate, 0, len(promote))
		for _, e := range promote {
			updates = append(updates, graph.EdgeProvenanceUpdate{Edge: e, NewOrigin: "lsp"})
		}
		var changed int
		lap = measureBatchUpdateLap(t, s, "edge_provenance", batchPoisonedProvenanceBudget, func() {
			changed = gen2.SetEdgeProvenanceBatch(updates)
		})
		if changed != len(promote) {
			t.Fatalf("provenance changed %d edges, want %d", changed, len(promote))
		}
		requireRowsWritten(t, "edge_provenance", lap.VFS.Rows.Edges, len(promote))
		for _, e := range promote {
			row := readBatchPoisonedEdge(t, s, 2, e)
			if row.origin != "lsp" || row.tier != graph.ResolvedBy("lsp") {
				t.Fatalf("provenance not promoted: %+v", row)
			}
		}

		// 3. Terminal stamps (their statement is not counted by
		// countEdgeWrite, so the change count comes from the stats).
		stamped := resolved(edgeAttributeUpdateChunkSize+provenanceUpdateChunkSize, edgeTerminalStampChunkSize)
		for _, e := range stamped {
			e.Meta = map[string]any{graph.EdgeMetaResolveTerminal: true, graph.EdgeMetaResolveTerminalReason: "stdlib"}
		}
		var terminal edgeTerminalStampStats
		measureBatchUpdateLap(t, s, "edge_terminal_stamps", batchPoisonedTerminalBudget, func() {
			var err error
			if terminal, err = gen2.persistEdgeTerminalStamps(stamped); err != nil {
				t.Fatalf("persist terminal stamps: %v", err)
			}
		})
		if terminal.changedRows != len(stamped) {
			t.Fatalf("terminal stamps changed %d edges, want %d", terminal.changedRows, len(stamped))
		}
		for _, e := range stamped {
			row := readBatchPoisonedEdge(t, s, 2, e)
			if row.terminal.String != "1" || row.reason.String != "stdlib" {
				t.Fatalf("terminal stamp not written: %+v", row)
			}
		}

		// 4. Semantic node stamps: full, return-type-only and
		// semantic-type-only stamps, then an idempotent re-run.
		stamps := make([]graph.SemanticNodeStamp, 0, batchPoisonedBatch)
		for i := 0; i < batchPoisonedBatch; i++ {
			stamp := graph.SemanticNodeStamp{NodeID: batchPoisonedNodeID(i), SemanticType: "func() error", ReturnType: "error", SemanticSource: "go-types"}
			switch {
			case i >= 15:
				stamp.SemanticType = ""
			case i >= 10:
				stamp.ReturnType = ""
			}
			stamps = append(stamps, stamp)
		}
		var nodeStats semanticNodeStampStats
		lap = measureBatchUpdateLap(t, s, "semantic_node_stamps", batchPoisonedPageBudget, func() {
			var err error
			if nodeStats, err = gen2.persistSemanticNodeStamps(stamps); err != nil {
				t.Fatalf("persist semantic stamps: %v", err)
			}
		})
		if nodeStats.enriched != 15 || nodeStats.changedRows != batchPoisonedBatch {
			t.Fatalf("semantic stamps enriched=%d changed=%d, want 15 and %d", nodeStats.enriched, nodeStats.changedRows, batchPoisonedBatch)
		}
		requireRowsWritten(t, "semantic_node_stamps", lap.VFS.Rows.Nodes, batchPoisonedBatch)
		for i, stamp := range stamps {
			semanticType, returnType, source := readBatchPoisonedNodeStamp(t, s, 2, stamp.NodeID)
			wantSemantic, wantReturn := sql.NullString{String: "func() error", Valid: true}, sql.NullString{String: "error", Valid: true}
			switch {
			case i >= 15:
				wantSemantic = sql.NullString{}
			case i >= 10:
				wantReturn = sql.NullString{}
			}
			if !sameNullString(semanticType, wantSemantic) || !sameNullString(returnType, wantReturn) || source.String != "go-types" {
				t.Fatalf("node %d stamp = (%v, %v, %v)", i, semanticType, returnType, source)
			}
			if s1, r1, src1 := readBatchPoisonedNodeStamp(t, s, 1, stamp.NodeID); s1.Valid || r1.Valid || src1.Valid {
				t.Fatalf("generation 1 node %s was stamped", stamp.NodeID)
			}
		}
		buildMinimalAnalysisGeneration(t, gen2, "batch-poisoned-nodes-noop", 0, true)
		revision = gen2.AnalysisMutationRevision()
		lap = measureBatchUpdateLap(t, s, "semantic_node_stamps_noop", batchPoisonedPageBudget, func() {
			var err error
			if nodeStats, err = gen2.persistSemanticNodeStamps(stamps); err != nil {
				t.Fatalf("persist semantic stamps: %v", err)
			}
		})
		if nodeStats.enriched != 15 || nodeStats.changedRows != 0 {
			t.Fatalf("idempotent semantic stamps enriched=%d changed=%d, want 15 and 0", nodeStats.enriched, nodeStats.changedRows)
		}
		requireRowsWritten(t, "semantic_node_stamps_noop", lap.VFS.Rows.Nodes, 0)
		if got := gen2.AnalysisMutationRevision(); got != revision {
			t.Fatalf("idempotent semantic stamps moved the analysis revision %d -> %d", revision, got)
		}
		if _, found, err := gen2.LoadActiveAnalysisHeader(77); err != nil || !found {
			t.Fatalf("idempotent semantic stamps dropped the active analysis: found=%v err=%v", found, err)
		}

		// 5. Clone corpus, then signatures: both mirror into nodes.clone_sig.
		corpus := make([]graph.CloneCorpusRow, 0, batchPoisonedBatch)
		signatures := make([]graph.CloneCorpusSignatureUpdate, 0, batchPoisonedBatch)
		for i := 0; i < batchPoisonedBatch; i++ {
			id := batchPoisonedNodeID(i)
			corpus = append(corpus, graph.CloneCorpusRow{NodeID: id, RepoPrefix: "repo", Shingles: []uint64{uint64(i), uint64(i + 1)},
				Signature: "sig-corpus", TokenCount: 10, Finalized: true})
			signatures = append(signatures, graph.CloneCorpusSignatureUpdate{NodeID: id, Signature: "sig-a"})
		}
		lap = measureBatchUpdateLap(t, s, "clone_corpus", batchPoisonedPageBudget, func() {
			if err := gen2.BulkSetCloneCorpus("repo", corpus); err != nil {
				t.Fatalf("set clone corpus: %v", err)
			}
		})
		requireRowsWritten(t, "clone_corpus", lap.VFS.Rows.Nodes, batchPoisonedBatch)
		requireCloneSignatures(t, s, signatures, "sig-corpus")
		lap = measureBatchUpdateLap(t, s, "clone_signatures_a", batchPoisonedPageBudget, func() {
			if err := gen2.BulkSetCloneSignatures("repo", signatures); err != nil {
				t.Fatalf("set clone signatures: %v", err)
			}
		})
		requireRowsWritten(t, "clone_signatures_a", lap.VFS.Rows.Nodes, batchPoisonedBatch)
		requireCloneSignatures(t, s, signatures, "sig-a")
	})

	t.Run("tiny_stale_stats", func(t *testing.T) {
		poisonBatchUpdateStats(t, s, batchUpdateTinyStaleStats)

		// 1. Clone signatures (the unpinned mirror drove from nodes_by_repo).
		signatures := make([]graph.CloneCorpusSignatureUpdate, 0, batchPoisonedBatch)
		for i := 0; i < batchPoisonedBatch; i++ {
			signatures = append(signatures, graph.CloneCorpusSignatureUpdate{NodeID: batchPoisonedNodeID(i), Signature: "sig-b"})
		}
		lap := measureBatchUpdateLap(t, s, "clone_signatures_b", batchPoisonedPageBudget, func() {
			if err := gen2.BulkSetCloneSignatures("repo", signatures); err != nil {
				t.Fatalf("set clone signatures: %v", err)
			}
		})
		requireRowsWritten(t, "clone_signatures_b", lap.VFS.Rows.Nodes, batchPoisonedBatch)
		requireCloneSignatures(t, s, signatures, "sig-b")

		// 2. Resolved conversions, without and with a kind change (the
		// unpinned update scanned edges_by_generation).
		for lapIndex, updateKind := range []bool{false, true} {
			batch := make([]graph.EdgeReindex, 0, batchPoisonedBatch)
			var want []*graph.Edge
			for i := lapIndex * batchPoisonedBatch; i < (lapIndex+1)*batchPoisonedBatch; i++ {
				old := unresolvedAt(i)
				next := *old
				next.To = fmt.Sprintf("repo/target_%02d.go::Target", i)
				next.Origin, next.Tier, next.Confidence = "resolver", "resolved", 0.9
				reindex := graph.EdgeReindex{Edge: &next, OldTo: old.To}
				if updateKind {
					next.Kind = graph.EdgeReferences
					reindex.OldKind = old.Kind
				}
				batch = append(batch, reindex)
				want = append(want, &next)
			}
			label := fmt.Sprintf("reindex_edges_kind_%v", updateKind)
			var stats sqliteReindexSetStats
			budget := int64(batchPoisonedPageBudget)
			if updateKind {
				budget = 2500 // a kind change also rewrites the kind-keyed indexes
			}
			measureBatchUpdateLap(t, s, label, budget, func() {
				var err error
				if stats, err = gen2.reindexEdgesSetOriented(batch); err != nil {
					t.Fatalf("reindex edges: %v", err)
				}
			})
			if stats.updatedRows != batchPoisonedBatch || stats.deleteStatements != 0 || stats.insertStatements != 0 {
				t.Fatalf("%s: stats %+v, want %d rows on the resolved-conversion update alone", label, stats, batchPoisonedBatch)
			}
			for _, e := range want {
				row := readBatchPoisonedEdge(t, s, 2, e)
				if row.origin != "resolver" || row.confidence != 0.9 {
					t.Fatalf("%s: edge not converted: %+v", label, row)
				}
				if readBatchPoisonedEdgeExists(t, s, 1, e) {
					t.Fatalf("%s: generation 1 gained %s -> %s", label, e.From, e.To)
				}
			}
		}

		// 3. Compact unresolved retargets (the unpinned update scanned the
		// identity index of every generation).
		batch := make([]graph.UnresolvedEdgeTargetReindex, 0, batchPoisonedBatch)
		var want []*graph.Edge
		for i := 2 * batchPoisonedBatch; i < 3*batchPoisonedBatch; i++ {
			old := unresolvedAt(i)
			next := *old
			next.To = fmt.Sprintf("repo/retarget_%02d.go::Target", i)
			batch = append(batch, graph.UnresolvedEdgeTargetReindex{Old: graph.EdgeIdentityFor(old), NewTo: next.To})
			want = append(want, &next)
		}
		var stats sqliteUnresolvedTargetReindexStats
		measureBatchUpdateLap(t, s, "reindex_unresolved_targets", 800, func() {
			var err error
			if stats, err = gen2.reindexUnresolvedEdgeTargetsOriented(batch); err != nil {
				t.Fatalf("reindex unresolved targets: %v", err)
			}
		})
		if stats.updatedRows != batchPoisonedBatch || stats.deletedRows != 0 {
			t.Fatalf("unresolved retargets: stats %+v, want %d updated rows", stats, batchPoisonedBatch)
		}
		for _, e := range want {
			if !readBatchPoisonedEdgeExists(t, s, 2, e) {
				t.Fatalf("edge %s was not retargeted to %s", e.From, e.To)
			}
		}
	})

	if got := batchPoisonedGenerationDigest(t, s, 1); got != gen1Before {
		t.Fatal("writes to generation 2 changed generation 1")
	}
}

// resolvedWith returns copies of edges, so a re-run cannot alias rows a
// previous call mutated.
func resolvedWith(edges []*graph.Edge) []*graph.Edge {
	out := make([]*graph.Edge, 0, len(edges))
	for _, e := range edges {
		c := *e
		out = append(out, &c)
	}
	return out
}

func poisonBatchUpdateStats(t *testing.T, s *Store, rows [][3]string) {
	t.Helper()
	withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
		writeBatchUpdatePlanLockStats(t, ctx, conn, rows)
	})
}

// flushBatchUpdateWriterCache moves the writer connection's page-cache counters
// into the store's totals. The skipped check runs before the gate is released:
// the release hook samples best-effort and could otherwise race it.
func flushBatchUpdateWriterCache(t *testing.T, s *Store) {
	t.Helper()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	skippedBefore := s.writerCache.skipped.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.collectWriterCacheCountersContext(ctx)
	if got := s.writerCache.skipped.Load(); got != skippedBefore {
		t.Fatalf("writer cache sample skipped (%d -> %d)", skippedBefore, got)
	}
}

// measureBatchUpdateLap runs op and bounds the pages it touched: writer-cache
// hits and misses plus memory-mapped pages, and the pages read through the VFS.
func measureBatchUpdateLap(t *testing.T, s *Store, label string, budget int64, op func()) ReaderWaitSplit {
	t.Helper()
	flushBatchUpdateWriterCache(t, s)
	before := s.ReaderWaitMark()
	op()
	flushBatchUpdateWriterCache(t, s)
	lap := s.ReaderWaitMark().Split(before)
	totalPages := lap.WriterCacheHits + lap.WriterCacheMisses + lap.MappedPages
	vfsReads := lap.VFS.WriterMainReads + lap.VFS.WriterWALReads
	t.Logf("%s: pages=%d (hits=%d misses=%d mapped=%d) vfs_reads=%d rows=%+v",
		label, totalPages, lap.WriterCacheHits, lap.WriterCacheMisses, lap.MappedPages, vfsReads, lap.VFS.Rows)
	if totalPages <= 0 {
		t.Fatalf("%s: no pages counted; the writer cache counters did not fire", label)
	}
	if totalPages > budget || vfsReads > budget {
		t.Fatalf("%s: touched %d pages (%d VFS reads), budget %d", label, totalPages, vfsReads, budget)
	}
	return lap
}

func requireRowsWritten(t *testing.T, label string, got int64, want int) {
	t.Helper()
	if got != int64(want) {
		t.Fatalf("%s: wrote %d rows, want %d", label, got, want)
	}
}

type batchPoisonedEdgeRow struct {
	confidence               float64
	origin, tier             string
	meta                     sql.NullString
	terminal, reason, source sql.NullString
}

func readBatchPoisonedEdge(t *testing.T, s *Store, gen int64, e *graph.Edge) batchPoisonedEdgeRow {
	t.Helper()
	var row batchPoisonedEdgeRow
	err := s.db.QueryRow(`SELECT confidence, origin, tier, meta, CAST(resolve_terminal AS TEXT), resolve_terminal_reason, semantic_source
FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?`,
		e.From, e.To, string(e.Kind), e.FilePath, e.Line, gen).Scan(
		&row.confidence, &row.origin, &row.tier, &row.meta, &row.terminal, &row.reason, &row.source)
	if err != nil {
		t.Fatalf("read edge %s -> %s (%s) in generation %d: %v", e.From, e.To, e.Kind, gen, err)
	}
	return row
}

func readBatchPoisonedEdgeExists(t *testing.T, s *Store, gen int64, e *graph.Edge) bool {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?`,
		e.From, e.To, string(e.Kind), e.FilePath, e.Line, gen).Scan(&n); err != nil {
		t.Fatalf("probe edge: %v", err)
	}
	return n == 1
}

func readBatchPoisonedNodeStamp(t *testing.T, s *Store, gen int64, id string) (semanticType, returnType, source sql.NullString) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT NULLIF(semantic_type, ''), NULLIF(return_type, ''), NULLIF(semantic_source, '') FROM nodes WHERE id = ? AND view_gen = ?`,
		id, gen).Scan(&semanticType, &returnType, &source); err != nil {
		t.Fatalf("read node %s in generation %d: %v", id, gen, err)
	}
	return semanticType, returnType, source
}

func sameNullString(a, b sql.NullString) bool { return a.Valid == b.Valid && a.String == b.String }

func requireCloneSignatures(t *testing.T, s *Store, updates []graph.CloneCorpusSignatureUpdate, want string) {
	t.Helper()
	for _, u := range updates {
		var gen2, gen1 sql.NullString
		if err := s.db.QueryRow(`SELECT clone_sig FROM nodes WHERE id = ? AND view_gen = 2`, u.NodeID).Scan(&gen2); err != nil {
			t.Fatalf("read clone_sig: %v", err)
		}
		if err := s.db.QueryRow(`SELECT clone_sig FROM nodes WHERE id = ? AND view_gen = 1`, u.NodeID).Scan(&gen1); err != nil {
			t.Fatalf("read clone_sig: %v", err)
		}
		if gen2.String != want || gen1.Valid {
			t.Fatalf("node %s clone_sig gen2=%v gen1=%v, want %q and NULL", u.NodeID, gen2, gen1, want)
		}
	}
}

// batchPoisonedGenerationDigest hashes every node and edge row of one
// generation.
func batchPoisonedGenerationDigest(t *testing.T, s *Store, gen int64) string {
	t.Helper()
	h := sha256.New()
	for _, query := range []string{
		`SELECT * FROM nodes WHERE view_gen = ? ORDER BY id`,
		`SELECT * FROM edges WHERE view_gen = ? ORDER BY id`,
	} {
		rows, err := s.db.Query(query, gen)
		if err != nil {
			t.Fatalf("digest generation %d: %v", gen, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatalf("digest columns: %v", err)
		}
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				t.Fatalf("digest scan: %v", err)
			}
			fmt.Fprintf(h, "%v\x00", values)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatalf("digest rows: %v", err)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("digest close: %v", err)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// BenchmarkPersistSemanticNodeStamps compares the match-table statements with
// the former count + UPDATE ... FROM pair, both at 240 rows, under healthy
// statistics where the former plan was not inverted. Iterations alternate two stamp sets so every row changes.
func BenchmarkPersistSemanticNodeStamps(b *testing.B) {
	const nodeCount = 5000
	s, err := Open(filepath.Join(b.TempDir(), "semantic_stamps_bench.sqlite"))
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	s.stopCheckpointLoop()
	nodes := make([]*graph.Node, 0, nodeCount)
	stampsEven := make([]graph.SemanticNodeStamp, 0, nodeCount)
	stampsOdd := make([]graph.SemanticNodeStamp, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		id := fmt.Sprintf("github.com/org/repo/internal/pkg/file_%03d.go::TypeName.Method_%04d", i%100, i)
		nodes = append(nodes, &graph.Node{ID: id, Name: fmt.Sprintf("Method_%04d", i), Kind: graph.KindMethod,
			FilePath: fmt.Sprintf("github.com/org/repo/internal/pkg/file_%03d.go", i%100), Language: "go", RepoPrefix: "repo"})
		stampsEven = append(stampsEven, graph.SemanticNodeStamp{NodeID: id, SemanticType: "func() error", ReturnType: "error", SemanticSource: "go-types"})
		stampsOdd = append(stampsOdd, graph.SemanticNodeStamp{NodeID: id, SemanticType: "func() (int, error)", ReturnType: "error", SemanticSource: "go-types"})
	}
	if err := s.AddBatchChecked(nodes, nil); err != nil {
		b.Fatalf("seed: %v", err)
	}
	func() {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		for _, stmt := range []string{`ANALYZE`, `ANALYZE sqlite_schema`} {
			if _, err := s.writerDB.Exec(stmt); err != nil {
				b.Fatalf("%s: %v", stmt, err)
			}
		}
	}()

	// The store keeps the last stamp set written, across runs and arms, so
	// the alternation must not restart with each b.N.
	applied := 0
	for _, arm := range []struct {
		name    string
		persist func([]graph.SemanticNodeStamp) (semanticNodeStampStats, error)
	}{
		{"current", s.persistSemanticNodeStamps},
		{"legacy_update_from", s.persistSemanticNodeStampsLegacyForBenchmark},
	} {
		b.Run(arm.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				stamps := stampsEven
				if applied%2 == 1 {
					stamps = stampsOdd
				}
				applied++
				stats, err := arm.persist(stamps)
				if err != nil {
					b.Fatalf("persist: %v", err)
				}
				if stats.changedRows != nodeCount || stats.enriched != nodeCount {
					b.Fatalf("changed=%d enriched=%d, want %d", stats.changedRows, stats.enriched, nodeCount)
				}
			}
		})
	}
}

// persistSemanticNodeStampsLegacyForBenchmark is persistSemanticNodeStamps with
// the statements and chunk size it had before the CROSS JOIN rewrite.
func (s *Store) persistSemanticNodeStampsLegacyForBenchmark(stamps []graph.SemanticNodeStamp) (semanticNodeStampStats, error) {
	const legacyChunkSize = 240
	var stats semanticNodeStampStats
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for txStart := 0; txStart < len(stamps); txStart += reindexChunkSize {
		txEnd := minInt(txStart+reindexChunkSize, len(stamps))
		tx, err := s.beginWrite()
		if err != nil {
			return stats, err
		}
		txChanged := 0
		for start := txStart; start < txEnd; start += legacyChunkSize {
			end := minInt(start+legacyChunkSize, txEnd)
			var values strings.Builder
			args := make([]any, 0, (end-start)*semanticNodeStampParamsPerRow+1)
			for i, stamp := range stamps[start:end] {
				if i > 0 {
					values.WriteByte(',')
				}
				values.WriteString("(?,?,?,?)")
				args = append(args, stamp.NodeID, stamp.SemanticType, stamp.ReturnType, stamp.SemanticSource)
			}
			args = append(args, s.viewGen)
			withUpdates := `WITH updates(node_id, semantic_type, return_type, semantic_source) AS (VALUES ` + values.String() + `)`
			var enriched int
			if err := tx.QueryRow(withUpdates+`
	SELECT COUNT(*)
	FROM nodes AS n
	JOIN updates AS u ON u.node_id = n.id
	WHERE u.semantic_type <> ''
		AND n.view_gen = ?`, args...).Scan(&enriched); err != nil {
				_ = tx.Rollback()
				return stats, err
			}
			stats.enriched += enriched
			result, err := countNodeWrite(tx.Exec(withUpdates+`
	UPDATE nodes AS n
	SET semantic_type = CASE WHEN u.semantic_type <> '' THEN u.semantic_type ELSE n.semantic_type END,
		return_type = CASE WHEN u.return_type <> '' THEN u.return_type ELSE n.return_type END,
		semantic_source = u.semantic_source
	FROM updates AS u
	WHERE n.id = u.node_id
		AND n.view_gen = ?
		AND (u.semantic_type <> '' OR u.return_type <> '')
		AND ((u.semantic_type <> '' AND n.semantic_type IS NOT u.semantic_type)
			OR (u.return_type <> '' AND n.return_type IS NOT u.return_type)
			OR n.semantic_source IS NOT u.semantic_source)`, args...))
			if err != nil {
				_ = tx.Rollback()
				return stats, err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				_ = tx.Rollback()
				return stats, err
			}
			txChanged += int(changed)
		}
		invalidatedAnalysis := false
		if txChanged > 0 && s.analysisGenerationPresent {
			if err := s.invalidateAnalysisViewTx(tx); err != nil {
				_ = tx.Rollback()
				return stats, err
			}
			invalidatedAnalysis = true
		}
		if err := tx.Commit(); err != nil {
			return stats, err
		}
		stats.changedRows += txChanged
		if invalidatedAnalysis {
			s.analysisGenerationPresent = s.analysisLatchRemaining
		}
		s.finishAnalysisMutationLocked(txChanged > 0)
	}
	return stats, nil
}
