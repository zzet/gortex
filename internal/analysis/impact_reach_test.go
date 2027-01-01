package analysis

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
)

// A missing stamp on an indexable symbol exercises lazy reach, not live
// traversal. Each path gets its own graph, and only the published one has
// persistent records.
func impactTestReader(t *testing.T, path string, g *graph.Graph, seeds []string) graph.Reader {
	t.Helper()
	switch path {
	case "live":
		return liveImpactReader{g}
	case "lazy":
		t.Cleanup(func() {
			for _, id := range seeds {
				if _, stamped := g.GetNode(id).Meta[reach.MetaReachBuild]; stamped {
					t.Errorf("lazy lookup persisted %q", id)
				}
			}
		})
	case "published":
		reach.BuildIndex(g)
		for _, id := range seeds {
			_, _, _, hit, status := reach.LookupCached(g, id)
			require.True(t, hit, "missing record for %s", id)
			require.False(t, status.Truncated)
		}
	case "filtered":
		return &hidingImpactReader{Reader: g, store: g}
	case "sqlite":
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "impact.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		store.AddBatch(g.AllNodes(), g.AllEdges())
		return store
	default:
		t.Fatalf("unknown path %q", path)
	}
	return g
}

func TestAnalyzeImpact_FastPathMatchesLiveWalk(t *testing.T) {
	for seed, direct := range map[string][]string{
		"auth.go::ValidateToken":  {"handler.go::HandleLogin", "handler.go::HandleLogout"},
		"auth.go::ParseClaims":    {"auth.go::ValidateToken"},
		"db.go::QueryUser":        {"handler.go::HandleLogin"},
		"handler.go::HandleLogin": {"main.go::main"},
	} {
		for _, path := range []string{"live", "lazy", "published"} {
			t.Run(seed+"/"+path, func(t *testing.T) {
				seeds := []string{seed}
				got := AnalyzeImpact(impactTestReader(t, path, buildTestGraph(), seeds), seeds, nil, nil)
				require.Equal(t, direct, idSet(got.ByDepth[1]))
				// The fixture's confidence-zero calls are direct evidence only.
				require.Equal(t, len(direct), got.TotalAffected)
				require.Equal(t, assessRisk(len(direct), 0), got.Risk)
				require.False(t, got.LowerBound)
				require.False(t, got.Truncated)
				for _, e := range got.ByDepth[1] {
					require.Zero(t, e.EdgeConfidence)
					require.Equal(t, "INFERRED", e.ConfidenceLabel)
				}
			})
		}
	}
}

func TestAnalyzeImpact_FastPathMultipleSeeds(t *testing.T) {
	const validate, query = "auth.go::ValidateToken", "db.go::QueryUser"
	for _, path := range []string{"live", "lazy", "published"} {
		t.Run(path, func(t *testing.T) {
			seeds := []string{validate, query}
			got := AnalyzeImpact(impactTestReader(t, path, buildTestGraph(), seeds), seeds, nil, nil)
			require.Equal(t, []string{"handler.go::HandleLogin", "handler.go::HandleLogout"}, idSet(got.ByDepth[1]))
			require.Equal(t, 2, got.TotalAffected)
			require.Equal(t, RiskMedium, got.Risk)
			require.False(t, got.LowerBound)
		})
	}
}

// A closure is not indexable, so this miss really does require live walking.
func TestAnalyzeImpact_FastPathFallback(t *testing.T) {
	g := buildTestGraph()
	reach.BuildIndex(g)

	g.AddNode(&graph.Node{
		ID: "new.go::Fresh", Kind: graph.KindClosure, Name: "Fresh",
		FilePath: "new.go",
	})
	g.AddEdge(&graph.Edge{
		From: "auth.go::ValidateToken", To: "new.go::Fresh",
		Kind: graph.EdgeCalls, Confidence: 1,
	})

	result := AnalyzeImpact(g, []string{"new.go::Fresh"}, nil, nil)
	require.Equal(t, []string{"auth.go::ValidateToken"}, idSet(result.ByDepth[1]))
	require.False(t, result.LowerBound)
}

// TestAnalyzeImpact_ReachKeysPersistAcrossLookups asserts that the
// reach Meta keys survive between AnalyzeImpact calls — the fast
// path must not mutate Node.Meta in a way that invalidates itself.
func TestAnalyzeImpact_ReachKeysPersistAcrossLookups(t *testing.T) {
	g := buildTestGraph()
	reach.BuildIndex(g)
	before := reach.BuildCounter()

	for i := 0; i < 10; i++ {
		_ = AnalyzeImpact(g, []string{"auth.go::ValidateToken"}, nil, nil)
	}
	if reach.BuildCounter() != before {
		t.Errorf("AnalyzeImpact must not bump the reach generation counter")
	}
	// Stamps must still be present.
	if _, _, _, hit, _ := reach.LookupCached(g, "auth.go::ValidateToken"); !hit {
		t.Error("reach stamps must persist across repeated AnalyzeImpact calls")
	}
}

// TestAnalyzeImpact_IncompleteReachRecordNeverLooksSafe reproduces the
// false-safe regression where a concurrent reach build exposed its generation
// stamp before its tier slices. The first query establishes the real blast
// radius; the test then replaces that cache with the exact partially-published
// shape and repeats the query. Lookup must reject the incomplete record and
// recompute, never turn a known impact into LOW / zero affected.
func TestAnalyzeImpact_IncompleteReachRecordNeverLooksSafe(t *testing.T) {
	g := newFanInChain(18)
	const seed = "sink"

	reach.BuildIndex(g)
	first := AnalyzeImpact(g, []string{seed}, nil, nil)
	if first.TotalAffected != 18 || first.Risk == RiskLow {
		t.Fatalf("fixture must establish a non-trivial impact; got risk=%s affected=%d", first.Risk, first.TotalAffected)
	}

	n := g.GetNode(seed)
	if n == nil {
		t.Fatal("seed disappeared from graph")
	}
	partial := *n
	partial.Meta = make(map[string]any, len(n.Meta))
	for key, value := range n.Meta {
		if len(key) >= len("reach_") && key[:len("reach_")] == "reach_" {
			continue
		}
		partial.Meta[key] = value
	}
	// This was the unsafe publication order: the current generation was
	// visible while reach_d1/d2/d3 had not been written yet.
	partial.Meta[reach.MetaReachBuild] = n.Meta[reach.MetaReachBuild]
	partial.Meta[reach.MetaReachEpoch] = n.Meta[reach.MetaReachEpoch]
	g.AddNode(&partial)
	_, _, _, hit, _ := reach.LookupCached(g, seed)
	require.False(t, hit, "a missing completion marker must invalidate the record")

	second := AnalyzeImpact(g, []string{seed}, nil, nil)
	if second.TotalAffected != first.TotalAffected || second.Risk != first.Risk {
		t.Fatalf("repeated impact under-reported after partial cache publication: first risk=%s affected=%d, second risk=%s affected=%d",
			first.Risk, first.TotalAffected, second.Risk, second.TotalAffected)
	}
}

// idSet returns a sorted ID slice for set comparison.
func idSet(entries []ImpactEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	sort.Strings(out)
	return out
}

func setsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAnalyzeImpact_FastPathSubMillisecond commits to the claim
// that a precomputed AnalyzeImpact call on a 1000-caller fan-in
// completes well inside a single-digit-ms p99 budget and does not become
// pathologically slower than the batched live BFS walk.
//
// The absolute ceiling is deliberately loose enough for noisy CI runners
// (where wall-time can be 10x slower than a developer laptop) but catches a
// regression that makes either path non-interactive. The relative ratio is
// logged as a diagnostic, not gated: the live candidate window is smaller
// than the number of callers in a published record.
func TestAnalyzeImpact_FastPathSubMillisecond(t *testing.T) {
	if testing.Short() {
		t.Skip("perf gate skipped under -short")
	}
	if raceEnabled {
		// Race instrumentation makes this wall-clock latency ceiling a
		// measurement of instrumentation overhead rather than user-visible
		// query latency. Concurrency correctness has dedicated -race tests.
		t.Skip("perf gate skipped under -race (instrumentation distorts latency)")
	}
	g := newFanInChain(1000)
	reach.BuildIndex(g)
	seed := "sink"

	const iters = 1000
	// Warm-up to settle the heap and avoid attributing first-run
	// allocator work to the timed loops.
	for i := 0; i < 50; i++ {
		_ = AnalyzeImpact(g, []string{seed}, nil, nil)
	}

	// Fast path (uses the reach index).
	startFast := time.Now()
	for i := range iters {
		r := AnalyzeImpact(g, []string{seed}, nil, nil)
		if r.TotalAffected == 0 {
			t.Fatalf("expected fan-in fixture to surface callers; iter=%d", i)
		}
	}
	avgFast := time.Since(startFast) / iters

	live := liveImpactReader{newFanInChain(1000)}
	startLive := time.Now()
	for i := range iters {
		r := AnalyzeImpact(live, []string{seed}, nil, nil)
		if r.TotalAffected == 0 {
			t.Fatalf("live walk failed to surface callers; iter=%d", i)
		}
	}
	avgLive := time.Since(startLive) / iters

	const absoluteCeiling = 15 * time.Millisecond
	speedup := float64(avgLive) / float64(avgFast)
	t.Logf("AnalyzeImpact on 1000-caller fan-in: fast=%v live=%v speedup=%.2fx (over %d iters)",
		avgFast, avgLive, speedup, iters)

	if avgFast > absoluteCeiling {
		t.Errorf("fast-path AnalyzeImpact too slow: avg=%v (absolute ceiling=%v)", avgFast, absoluteCeiling)
	}
	if avgLive > absoluteCeiling {
		t.Errorf("live-walk AnalyzeImpact too slow: avg=%v (absolute ceiling=%v)", avgLive, absoluteCeiling)
	}
}

func TestAnalyzeImpactBusySeedLeavesRoomForQuietCaller(t *testing.T) {
	g := &measuredImpactGraph{Graph: newFanInChain(10_000)}
	g.AddNode(&graph.Node{ID: "z-quiet", Name: "Quiet", Kind: graph.KindType})
	g.AddNode(&graph.Node{ID: "z-caller", Name: "Check", Kind: graph.KindFunction, FilePath: "quiet_test.go"})
	g.AddEdge(&graph.Edge{From: "types.rs", To: "z-quiet", Kind: graph.EdgeDefines})
	for i := range 24 {
		g.AddEdge(&graph.Edge{From: fmt.Sprintf("field-%d", i), To: "z-quiet", Kind: graph.EdgeMemberOf})
	}
	g.AddEdge(&graph.Edge{From: "z-caller", To: "z-quiet", Kind: graph.EdgeReferences, Confidence: 1})
	got := AnalyzeImpactContext(t.Context(), g, []string{"sink", "z-quiet"}, nil, nil)
	require.True(t, got.Truncated)
	require.True(t, got.LowerBound)
	require.LessOrEqual(t, g.scanned, 10_000)
	require.Contains(t, idSet(got.ByDepth[1]), "caller-0")
	require.Contains(t, idSet(got.ByDepth[1]), "caller-1", "a late representative must not displace a lower ID")
	require.Contains(t, idSet(got.ByDepth[1]), "z-caller")
	require.Contains(t, got.TestFiles, "quiet_test.go")
}

// The quiet seed sorts first and its only caller reaches it by name only,
// while a proven call to the busy seed stands for the same caller in the
// tier. Sampling must still keep that caller as the quiet seed's
// representative instead of crediting it only to the busy seed.
func TestAnalyzeImpactBusySeedKeepsQuietSeedNameOnlyCaller(t *testing.T) {
	g := &measuredImpactGraph{Graph: newFanInChain(10_000)}
	g.AddNode(&graph.Node{ID: "a-quiet", Name: "Quiet", Kind: graph.KindType})
	g.AddNode(&graph.Node{ID: "z-caller", Name: "Check", Kind: graph.KindFunction, FilePath: "quiet_test.go"})
	g.AddEdge(&graph.Edge{From: "types.rs", To: "a-quiet", Kind: graph.EdgeDefines})
	for i := range 24 {
		g.AddEdge(&graph.Edge{From: fmt.Sprintf("field-%d", i), To: "a-quiet", Kind: graph.EdgeMemberOf})
	}
	g.AddEdge(&graph.Edge{From: "z-caller", To: "a-quiet", Kind: graph.EdgeReferences})
	g.AddEdge(&graph.Edge{From: "z-caller", To: "sink", Kind: graph.EdgeCalls, Confidence: 1})
	got := AnalyzeImpactContext(t.Context(), g, []string{"sink", "a-quiet"}, nil, nil)
	require.True(t, got.Truncated)
	require.LessOrEqual(t, g.scanned, 10_000)
	require.Contains(t, idSet(got.ByDepth[1]), "caller-0")
	require.Contains(t, idSet(got.ByDepth[1]), "caller-1", "a late representative must not displace a lower ID")
	require.Contains(t, idSet(got.ByDepth[1]), "z-caller")
}

// newFanInChain builds a graph with N nodes that all call a single
// sink. Reach for "sink" at depth 1 contains every other node.
func newFanInChain(n int) *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "sink", Kind: graph.KindFunction, Name: "sink", FilePath: "sink.go"})
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("caller-%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: id + ".go"})
		g.AddEdge(&graph.Edge{From: id, To: "sink", Kind: graph.EdgeCalls, Confidence: 1})
	}
	return g
}

type measuredImpactGraph struct {
	*graph.Graph
	scanned, returned, batches               int
	dispatchRows, dispatchBatches, cancelled int
}

func (g *measuredImpactGraph) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	batch, err := graph.ReadImpactEdges(ctx, g.Graph, ids, q)
	if ctx.Err() != nil {
		g.cancelled++
	}
	if q.Outgoing && q.Accept != nil && q.Accept(graph.EdgeImplements) {
		g.dispatchRows += batch.Scanned
		g.dispatchBatches++
	} else {
		g.scanned += batch.Scanned
		g.batches++
		for _, rows := range batch.Rows {
			g.returned += len(rows)
		}
	}
	return batch, err
}

func BenchmarkAnalyzeImpact_FastPath(b *testing.B) { benchmarkImpactPath(b, "published") }
func BenchmarkAnalyzeImpact_Lazy(b *testing.B)     { benchmarkImpactPath(b, "lazy") }
func BenchmarkAnalyzeImpact_LiveWalk(b *testing.B) { benchmarkImpactPath(b, "live") }

func benchmarkImpactPath(b *testing.B, path string) {
	for _, fixture := range []string{"hub", "noisy_leaf"} {
		b.Run(fixture, func(b *testing.B) {
			var g *graph.Graph
			if fixture == "hub" {
				g = newFanInChain(1000)
			} else {
				g = newFanInChain(0)
				addImpactNoise(g, "sink")
			}
			measured := &measuredImpactGraph{Graph: g}
			var r graph.Reader = measured
			switch path {
			case "published":
				reach.BuildIndex(g)
				_, _, _, hit, status := reach.LookupCached(g, "sink")
				if !hit || status.Truncated {
					b.Fatal("published record unavailable")
				}
			case "live":
				r = liveImpactReader{measured}
			}
			b.ReportAllocs()
			for b.Loop() {
				AnalyzeImpact(r, []string{"sink"}, nil, nil)
			}
			if path == "published" && measured.batches > 0 {
				b.Fatal("hot lookup repeated traversal")
			}
			b.ReportMetric(float64(measured.scanned)/float64(b.N), "raw_rows/op")
			b.ReportMetric(float64(measured.returned)/float64(b.N), "candidates/op")
			b.ReportMetric(float64(measured.batches)/float64(b.N), "batches/op")
			b.ReportMetric(float64(measured.dispatchRows)/float64(b.N), "dispatch_rows/op")
			b.ReportMetric(float64(measured.dispatchBatches)/float64(b.N), "dispatch_batches/op")
			b.ReportMetric(float64(measured.cancelled)/float64(b.N), "canceled/op")
		})
	}
}

func TestAnalyzeImpactCountsInlineRustTest(t *testing.T) {
	const seed = "repro/src/lib.rs::Store.load"
	const test = "repro/src/checks.rs::inline_load"
	for _, path := range []string{"live", "lazy", "published"} {
		t.Run(path, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: seed, Kind: graph.KindMethod, Name: "load", FilePath: "repro/src/lib.rs", Language: "rust"})
			g.AddNode(&graph.Node{ID: test, Kind: graph.KindFunction, Name: "inline_load", FilePath: "repro/src/checks.rs", Language: "rust", Meta: map[string]any{"is_test": true}})
			g.AddEdge(&graph.Edge{From: test, To: seed, Kind: graph.EdgeCalls, Confidence: 1})
			seeds := []string{seed}
			got := AnalyzeImpact(impactTestReader(t, path, g, seeds), seeds, nil, nil)
			require.Equal(t, []string{"repro/src/checks.rs"}, got.TestFiles)
		})
	}
}
