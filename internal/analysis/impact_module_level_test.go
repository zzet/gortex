package analysis

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// liveImpactReader exposes the bounded read but neither graph.Store nor
// a reach probe, forcing AnalyzeImpact to use the selected reader live.
type liveImpactReader struct{ graph.Reader }

func (r liveImpactReader) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	return graph.ReadImpactEdges(ctx, r.Reader, ids, q)
}

// moduleLevelFixture mirrors a Python layout where helpers are used from the
// top of other scripts:
//
//	common.py:   def rate_at(x)   def all_rates(): rate_at(0.0)
//	billing.py:  ALL_RATES = all_rates()   def nearest(x): rate_at(x)   print(nearest(1.0))
//	history.py:  ALL_RATES = all_rates()
//	mixed.py:    a module-level reference to all_rates, then a module-level call
//	refs.py:     only a module-level reference to all_rates
//
// A module-level call is a `calls` edge from the file node.
func moduleLevelFixture() ([]*graph.Node, []*graph.Edge) {
	nodes := []*graph.Node{
		{ID: "common.py", Kind: graph.KindFile, Name: "common.py", FilePath: "common.py", StartLine: 1, EndLine: 7},
		{ID: "billing.py", Kind: graph.KindFile, Name: "billing.py", FilePath: "billing.py", StartLine: 1, EndLine: 11},
		{ID: "history.py", Kind: graph.KindFile, Name: "history.py", FilePath: "history.py", StartLine: 1, EndLine: 4},
		{ID: "mixed.py", Kind: graph.KindFile, Name: "mixed.py", FilePath: "mixed.py", StartLine: 1, EndLine: 5},
		{ID: "refs.py", Kind: graph.KindFile, Name: "refs.py", FilePath: "refs.py", StartLine: 1, EndLine: 3},
		{ID: "common.py::rate_at", Kind: graph.KindFunction, Name: "rate_at", FilePath: "common.py", StartLine: 1, EndLine: 2},
		{ID: "common.py::all_rates", Kind: graph.KindFunction, Name: "all_rates", FilePath: "common.py", StartLine: 5, EndLine: 6},
		{ID: "billing.py::nearest", Kind: graph.KindFunction, Name: "nearest", FilePath: "billing.py", StartLine: 6, EndLine: 7},
		{ID: "billing.py::import::common", Kind: graph.KindImport, Name: "common", FilePath: "billing.py", StartLine: 1, EndLine: 1},
	}
	edges := []*graph.Edge{
		{From: "common.py", To: "common.py::rate_at", Kind: graph.EdgeDefines},
		{From: "common.py", To: "common.py::all_rates", Kind: graph.EdgeDefines},
		{From: "billing.py", To: "billing.py::nearest", Kind: graph.EdgeDefines},
		{From: "common.py::all_rates", To: "common.py::rate_at", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 6},
		{From: "billing.py::nearest", To: "common.py::rate_at", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 7},
		{From: "billing.py", To: "common.py::all_rates", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 3},
		{From: "billing.py", To: "billing.py::nearest", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 10},
		{From: "history.py", To: "common.py::all_rates", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 3},
		// The reference is read first; the later call still makes mixed.py a caller.
		{From: "mixed.py", To: "common.py::all_rates", Kind: graph.EdgeReferences, Confidence: 0.9, Line: 2},
		{From: "mixed.py", To: "common.py::all_rates", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 4},
		// Wiring, not use: neither may enter a tier.
		{From: "refs.py", To: "common.py::all_rates", Kind: graph.EdgeReferences, Confidence: 0.9, Line: 2},
		{From: "billing.py::import::common", To: "common.py::all_rates", Kind: graph.EdgeReferences, Confidence: 0.9, Line: 1},
	}
	return nodes, edges
}

func moduleLevelReaders(t *testing.T) map[string]graph.Reader {
	t.Helper()
	nodes, edges := moduleLevelFixture()

	mem := graph.New()
	for _, n := range nodes {
		mem.AddNode(n)
	}
	for _, e := range edges {
		mem.AddEdge(e)
	}

	liveNodes, liveEdges := moduleLevelFixture()
	liveGraph := graph.New()
	for _, n := range liveNodes {
		liveGraph.AddNode(n)
	}
	for _, e := range liveEdges {
		liveGraph.AddEdge(e)
	}

	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "impact.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	sqlNodes, sqlEdges := moduleLevelFixture()
	s.AddBatch(sqlNodes, sqlEdges)

	return map[string]graph.Reader{
		"reach":  mem,
		"live":   liveImpactReader{liveGraph},
		"sqlite": s,
	}
}

func sortedIDs(entries []ImpactEntry) []string {
	ids := idSet(entries)
	slices.Sort(ids)
	return ids
}

func TestAnalyzeImpact_ModuleLevelCallerIsDirectDependent(t *testing.T) {
	for name, r := range moduleLevelReaders(t) {
		t.Run(name, func(t *testing.T) {
			got := AnalyzeImpact(r, []string{"common.py::all_rates"}, nil, nil)
			want := []string{"billing.py", "history.py", "mixed.py"}
			if ids := sortedIDs(got.ByDepth[1]); !slices.Equal(ids, want) {
				t.Fatalf("depth 1 = %v, want %v", ids, want)
			}
			for _, e := range got.ByDepth[1] {
				if e.Kind != string(graph.KindFile) {
					t.Errorf("entry %s kind = %q, want file", e.ID, e.Kind)
				}
			}
			if got.TotalAffected != len(want) {
				t.Errorf("TotalAffected = %d, want %d", got.TotalAffected, len(want))
			}
		})
	}
}

func TestAnalyzeImpact_ModuleLevelCallerPastFirstHop(t *testing.T) {
	for name, r := range moduleLevelReaders(t) {
		t.Run(name, func(t *testing.T) {
			got := AnalyzeImpact(r, []string{"common.py::rate_at"}, nil, nil)
			if ids, want := sortedIDs(got.ByDepth[1]), []string{"billing.py::nearest", "common.py::all_rates"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 1 = %v, want %v", ids, want)
			}
			if ids, want := sortedIDs(got.ByDepth[2]), []string{"billing.py", "history.py", "mixed.py"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 2 = %v, want %v", ids, want)
			}
		})
	}
}

func TestAnalyzeImpact_ModuleLevelCallersAcrossSeeds(t *testing.T) {
	for name, r := range moduleLevelReaders(t) {
		t.Run(name, func(t *testing.T) {
			got := AnalyzeImpact(r, []string{"common.py::all_rates", "billing.py::nearest"}, nil, nil)
			if ids, want := sortedIDs(got.ByDepth[1]), []string{"billing.py", "history.py", "mixed.py"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 1 = %v, want %v", ids, want)
			}
		})
	}
}

// A module-level caller goes through the same depth 2/3 confidence filter as
// a function caller: a name-matched (confidence 0) edge is kept at depth 1 and
// dropped past it, for both.
func TestAnalyzeImpact_ModuleLevelCallerSharesHeuristicFilter(t *testing.T) {
	build := func() graph.Store {
		g := graph.New()
		for _, n := range []*graph.Node{
			{ID: "lib.py", Kind: graph.KindFile, FilePath: "lib.py"},
			{ID: "script.py", Kind: graph.KindFile, FilePath: "script.py"},
			{ID: "lib.py::leaf", Kind: graph.KindFunction, Name: "leaf", FilePath: "lib.py"},
			{ID: "lib.py::mid", Kind: graph.KindFunction, Name: "mid", FilePath: "lib.py"},
			{ID: "app.py::guessed", Kind: graph.KindFunction, Name: "guessed", FilePath: "app.py"},
		} {
			g.AddNode(n)
		}
		g.AddEdge(&graph.Edge{From: "lib.py::mid", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9})
		g.AddEdge(&graph.Edge{From: "script.py", To: "lib.py::mid", Kind: graph.EdgeCalls, Confidence: 0})
		g.AddEdge(&graph.Edge{From: "app.py::guessed", To: "lib.py::mid", Kind: graph.EdgeCalls, Confidence: 0})
		return g
	}
	for name, r := range map[string]graph.Reader{"reach": build(), "live": liveImpactReader{build()}} {
		t.Run(name, func(t *testing.T) {
			direct := AnalyzeImpact(r, []string{"lib.py::mid"}, nil, nil)
			if ids, want := sortedIDs(direct.ByDepth[1]), []string{"app.py::guessed", "script.py"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 1 of mid = %v, want %v", ids, want)
			}
			deep := AnalyzeImpact(r, []string{"lib.py::leaf"}, nil, nil)
			if ids := sortedIDs(deep.ByDepth[2]); len(ids) != 0 {
				t.Fatalf("depth 2 of leaf = %v, want none (both edges are name matches)", ids)
			}
		})
	}
}

// A file first reached at depth 1 through wiring (a module-level reference to
// the seed, or an import of it) is walked there without being listed. Its
// module-level call into a depth-1 caller still lists it at depth 2.
func TestAnalyzeImpact_ModuleLevelCallerFirstReachedAsWiring(t *testing.T) {
	for _, via := range []graph.EdgeKind{graph.EdgeReferences, graph.EdgeImports} {
		build := func() ([]*graph.Node, []*graph.Edge) {
			return []*graph.Node{
				{ID: "lib.py", Kind: graph.KindFile, FilePath: "lib.py"},
				{ID: "tools.py", Kind: graph.KindFile, FilePath: "tools.py"},
				{ID: "lib.py::leaf", Kind: graph.KindFunction, Name: "leaf", FilePath: "lib.py"},
				{ID: "lib.py::mid", Kind: graph.KindFunction, Name: "mid", FilePath: "lib.py"},
			}, []*graph.Edge{
				{From: "tools.py", To: "lib.py::leaf", Kind: via, Confidence: 0.9, Line: 1},
				{From: "lib.py::mid", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9},
				{From: "tools.py", To: "lib.py::mid", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 3},
			}
		}
		mem := graph.New()
		live := graph.New()
		for _, g := range []*graph.Graph{mem, live} {
			nodes, edges := build()
			for _, n := range nodes {
				g.AddNode(n)
			}
			for _, e := range edges {
				g.AddEdge(e)
			}
		}
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "impact.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		nodes, edges := build()
		s.AddBatch(nodes, edges)

		for name, r := range map[string]graph.Reader{"reach": mem, "live": liveImpactReader{live}, "sqlite": s} {
			t.Run(string(via)+"/"+name, func(t *testing.T) {
				got := AnalyzeImpact(r, []string{"lib.py::leaf"}, nil, nil)
				if ids, want := sortedIDs(got.ByDepth[1]), []string{"lib.py::mid"}; !slices.Equal(ids, want) {
					t.Fatalf("depth 1 = %v, want %v", ids, want)
				}
				if ids, want := sortedIDs(got.ByDepth[2]), []string{"tools.py"}; !slices.Equal(ids, want) {
					t.Fatalf("depth 2 = %v, want %v", ids, want)
				}
			})
		}
	}
}

// Only a file takes a later call edge as its representative. A function
// reached first by a resolved reference and then by a name-matched call keeps
// the reference, so the depth 2/3 confidence filter keeps it, as on main.
// Both edges go into the same function here, and the in-memory graph returns
// them in insertion order. The SQLite store reads one node's in-edges ordered
// by kind (calls before references), so on it the call is the first edge on
// main as well; TestAnalyzeImpact_FunctionKeepsFirstEdgeAcrossTargets pins
// the same rule on all three stores.
func TestAnalyzeImpact_FunctionKeepsFirstEdgeOverLaterCall(t *testing.T) {
	build := func() ([]*graph.Node, []*graph.Edge) {
		return []*graph.Node{
			{ID: "lib.py", Kind: graph.KindFile, FilePath: "lib.py"},
			{ID: "app.py", Kind: graph.KindFile, FilePath: "app.py"},
			{ID: "lib.py::leaf", Kind: graph.KindFunction, Name: "leaf", FilePath: "lib.py"},
			{ID: "lib.py::mid", Kind: graph.KindFunction, Name: "mid", FilePath: "lib.py"},
			{ID: "app.py::user", Kind: graph.KindFunction, Name: "user", FilePath: "app.py"},
		}, []*graph.Edge{
			{From: "lib.py::mid", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9},
			// The reference is read first; the name-matched call comes second.
			{From: "app.py::user", To: "lib.py::mid", Kind: graph.EdgeReferences, Confidence: 0.9, Line: 2},
			{From: "app.py::user", To: "lib.py::mid", Kind: graph.EdgeCalls, Confidence: 0, Line: 3},
		}
	}
	mem := graph.New()
	live := graph.New()
	for _, g := range []*graph.Graph{mem, live} {
		nodes, edges := build()
		for _, n := range nodes {
			g.AddNode(n)
		}
		for _, e := range edges {
			g.AddEdge(e)
		}
	}
	wantLabel := graph.ConfidenceLabelFor(graph.EdgeReferences, 0.9)
	for name, r := range map[string]graph.Reader{"reach": mem, "live": liveImpactReader{live}} {
		t.Run(name, func(t *testing.T) {
			got := AnalyzeImpact(r, []string{"lib.py::leaf"}, nil, nil)
			if ids, want := sortedIDs(got.ByDepth[1]), []string{"lib.py::mid"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 1 = %v, want %v", ids, want)
			}
			if ids, want := sortedIDs(got.ByDepth[2]), []string{"app.py::user"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 2 = %v, want %v", ids, want)
			}
			e := got.ByDepth[2][0]
			if e.EdgeConfidence != 0.9 || e.ConfidenceLabel != wantLabel {
				t.Errorf("depth 2 edge = %v %q, want 0.9 %q (the first edge)", e.EdgeConfidence, e.ConfidenceLabel, wantLabel)
			}
		})
	}
}

// The same rule with the two edges going into different depth-1 callers: the
// reference into mid_a is read before the name-matched call into mid_b on
// every store, because the walk reads the level in depth-1 order.
func TestAnalyzeImpact_FunctionKeepsFirstEdgeAcrossTargets(t *testing.T) {
	build := func() ([]*graph.Node, []*graph.Edge) {
		return []*graph.Node{
			{ID: "lib.py", Kind: graph.KindFile, FilePath: "lib.py"},
			{ID: "app.py", Kind: graph.KindFile, FilePath: "app.py"},
			{ID: "lib.py::leaf", Kind: graph.KindFunction, Name: "leaf", FilePath: "lib.py"},
			{ID: "lib.py::mid_a", Kind: graph.KindFunction, Name: "mid_a", FilePath: "lib.py"},
			{ID: "lib.py::mid_b", Kind: graph.KindFunction, Name: "mid_b", FilePath: "lib.py"},
			{ID: "app.py::user", Kind: graph.KindFunction, Name: "user", FilePath: "app.py"},
		}, []*graph.Edge{
			{From: "lib.py::mid_a", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9},
			{From: "lib.py::mid_b", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9},
			{From: "app.py::user", To: "lib.py::mid_a", Kind: graph.EdgeReferences, Confidence: 0.9, Line: 2},
			{From: "app.py::user", To: "lib.py::mid_b", Kind: graph.EdgeCalls, Confidence: 0, Line: 3},
		}
	}
	mem := graph.New()
	live := graph.New()
	for _, g := range []*graph.Graph{mem, live} {
		nodes, edges := build()
		for _, n := range nodes {
			g.AddNode(n)
		}
		for _, e := range edges {
			g.AddEdge(e)
		}
	}
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "impact.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	nodes, edges := build()
	s.AddBatch(nodes, edges)

	wantLabel := graph.ConfidenceLabelFor(graph.EdgeReferences, 0.9)
	for name, r := range map[string]graph.Reader{"reach": mem, "live": liveImpactReader{live}, "sqlite": s} {
		t.Run(name, func(t *testing.T) {
			got := AnalyzeImpact(r, []string{"lib.py::leaf"}, nil, nil)
			if ids, want := sortedIDs(got.ByDepth[1]), []string{"lib.py::mid_a", "lib.py::mid_b"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 1 = %v, want %v", ids, want)
			}
			if ids, want := sortedIDs(got.ByDepth[2]), []string{"app.py::user"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 2 = %v, want %v", ids, want)
			}
			e := got.ByDepth[2][0]
			if e.EdgeConfidence != 0.9 || e.ConfidenceLabel != wantLabel {
				t.Errorf("depth 2 edge = %v %q, want 0.9 %q (the first edge)", e.EdgeConfidence, e.ConfidenceLabel, wantLabel)
			}
		})
	}
}

// everyImpactReader returns the three ways to read one graph: the published
// reach records, the live walk, and the records of a SQLite store.
func everyImpactReader(t *testing.T, build func() ([]*graph.Node, []*graph.Edge)) map[string]graph.Reader {
	t.Helper()
	mem, live := graph.New(), graph.New()
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "impact.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, g := range []interface {
		AddBatch([]*graph.Node, []*graph.Edge)
	}{mem, live, s} {
		g.AddBatch(build())
	}
	return map[string]graph.Reader{"reach": mem, "live": liveImpactReader{live}, "sqlite": s}
}

// A source can reach a level through several edges. One that was only matched by
// name must not hide a better one, whichever is read first: at depth 2 and 3 a
// row that stands on a name match is dropped.
func TestAnalyzeImpact_NameMatchGivesWayToBetterEdge(t *testing.T) {
	build := func() ([]*graph.Node, []*graph.Edge) {
		nodes := []*graph.Node{
			{ID: "lib.py::leaf", Kind: graph.KindFunction, Name: "leaf", FilePath: "lib.py"},
			{ID: "lib.py::mid_a", Kind: graph.KindFunction, Name: "mid_a", FilePath: "lib.py"},
			{ID: "lib.py::mid_b", Kind: graph.KindFunction, Name: "mid_b", FilePath: "lib.py"},
			{ID: "call_first.py", Kind: graph.KindFile, FilePath: "call_first.py"},
			{ID: "name_first.py", Kind: graph.KindFile, FilePath: "name_first.py"},
		}
		for _, name := range []string{"call_first", "name_first", "names_only", "own_label", "same_target"} {
			nodes = append(nodes, &graph.Node{ID: "app.py::" + name, Kind: graph.KindFunction, Name: name, FilePath: "app.py"})
		}
		return nodes, []*graph.Edge{
			{From: "lib.py::mid_a", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9},
			{From: "lib.py::mid_b", To: "lib.py::leaf", Kind: graph.EdgeCalls, Confidence: 0.9},
			// The walk reads mid_a before mid_b.
			{From: "app.py::name_first", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Line: 2},
			{From: "app.py::name_first", To: "lib.py::mid_b", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 3},
			{From: "app.py::call_first", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 5},
			{From: "app.py::call_first", To: "lib.py::mid_b", Kind: graph.EdgeCalls, Line: 6},
			{From: "app.py::same_target", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Line: 8},
			{From: "app.py::same_target", To: "lib.py::mid_a", Kind: graph.EdgeReferences, Confidence: 0.9, Line: 9},
			// A type edge without a confidence is no name match if its own label says so.
			{From: "app.py::own_label", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Line: 11},
			{From: "app.py::own_label", To: "lib.py::mid_b", Kind: graph.EdgeTypedAs, ConfidenceLabel: "EXTRACTED", Line: 12},
			{From: "app.py::names_only", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Line: 14},
			{From: "app.py::names_only", To: "lib.py::mid_b", Kind: graph.EdgeCalls, Line: 15},
			{From: "name_first.py", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Line: 1},
			{From: "name_first.py", To: "lib.py::mid_b", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 2},
			{From: "call_first.py", To: "lib.py::mid_a", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 1},
			{From: "call_first.py", To: "lib.py::mid_b", Kind: graph.EdgeCalls, Line: 2},
		}
	}
	for name, r := range everyImpactReader(t, build) {
		t.Run(name, func(t *testing.T) {
			got := AnalyzeImpact(r, []string{"lib.py::leaf"}, nil, nil)
			if ids, want := sortedIDs(got.ByDepth[1]), []string{"lib.py::mid_a", "lib.py::mid_b"}; !slices.Equal(ids, want) {
				t.Fatalf("depth 1 = %v, want %v", ids, want)
			}
			want := []string{
				"app.py::call_first", "app.py::name_first", "app.py::own_label", "app.py::same_target",
				"call_first.py", "name_first.py",
			}
			if ids := sortedIDs(got.ByDepth[2]); !slices.Equal(ids, want) {
				t.Fatalf("depth 2 = %v, want %v", ids, want)
			}
			for _, e := range got.ByDepth[2] {
				if e.ConfidenceLabel != "EXTRACTED" {
					t.Errorf("%s stands on an edge labelled %q, want EXTRACTED", e.ID, e.ConfidenceLabel)
				}
			}
		})
	}
}

// Asked about several symbols, the published records are merged symbol by
// symbol, while the live walk starts at all of them. Both have to list the same
// users, whatever the order of the symbols.
func TestAnalyzeImpact_NameMatchGivesWayAcrossSymbols(t *testing.T) {
	build := func() ([]*graph.Node, []*graph.Edge) {
		var nodes []*graph.Node
		for _, id := range [][2]string{
			{"lib.py", "left"}, {"lib.py", "right"}, {"lib.py", "mid_left"}, {"lib.py", "mid_right"},
			{"app.py", "name_left"}, {"app.py", "name_right"}, {"app.py", "names_only"}, {"app.py", "nearer"}, {"app.py", "farther"}, {"app.py", "between"},
		} {
			nodes = append(nodes, &graph.Node{ID: id[0] + "::" + id[1], Kind: graph.KindFunction, Name: id[1], FilePath: id[0]})
		}
		return nodes, []*graph.Edge{
			{From: "lib.py::mid_left", To: "lib.py::left", Kind: graph.EdgeCalls, Confidence: 0.9},
			{From: "lib.py::mid_right", To: "lib.py::right", Kind: graph.EdgeCalls, Confidence: 0.9},
			{From: "app.py::name_left", To: "lib.py::mid_left", Kind: graph.EdgeCalls, Line: 2},
			{From: "app.py::name_left", To: "lib.py::mid_right", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 3},
			{From: "app.py::name_right", To: "lib.py::mid_left", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 5},
			{From: "app.py::name_right", To: "lib.py::mid_right", Kind: graph.EdgeCalls, Line: 6},
			{From: "app.py::names_only", To: "lib.py::mid_left", Kind: graph.EdgeCalls, Line: 8},
			{From: "app.py::names_only", To: "lib.py::mid_right", Kind: graph.EdgeCalls, Line: 9},
			// Depth 1 of right and depth 2 of left: the nearest depth counts.
			{From: "app.py::nearer", To: "lib.py::mid_left", Kind: graph.EdgeCalls, Line: 11},
			{From: "app.py::nearer", To: "lib.py::right", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 12},
			// A name match at depth 2 of left is not replaced by a call at depth 3 of right.
			{From: "app.py::farther", To: "lib.py::mid_left", Kind: graph.EdgeCalls, Line: 14},
			{From: "app.py::farther", To: "app.py::between", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 15},
			{From: "app.py::between", To: "lib.py::mid_right", Kind: graph.EdgeCalls, Confidence: 0.9, Line: 17},
		}
	}
	want := map[int][]string{
		1: {"app.py::nearer", "lib.py::mid_left", "lib.py::mid_right"},
		2: {"app.py::between", "app.py::name_left", "app.py::name_right"},
	}
	for name, r := range everyImpactReader(t, build) {
		for order, symbols := range map[string][]string{
			"left first":  {"lib.py::left", "lib.py::right"},
			"right first": {"lib.py::right", "lib.py::left"},
		} {
			t.Run(name+", "+order, func(t *testing.T) {
				got := AnalyzeImpact(r, symbols, nil, nil)
				for depth := 1; depth <= 3; depth++ {
					if ids := sortedIDs(got.ByDepth[depth]); !slices.Equal(ids, want[depth]) {
						t.Errorf("depth %d = %v, want %v", depth, ids, want[depth])
					}
					for _, e := range got.ByDepth[depth] {
						if e.ConfidenceLabel != "EXTRACTED" {
							t.Errorf("%s stands on an edge labelled %q, want EXTRACTED", e.ID, e.ConfidenceLabel)
						}
					}
				}
			})
		}
	}
}
