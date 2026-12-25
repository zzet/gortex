package resolver

import (
	"fmt"
	"iter"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func buildShardOrderFixture(t *testing.T, shards int) (*graph.Graph, string, string, string, string) {
	t.Helper()
	t.Setenv("GORTEX_GRAPH_SHARDS", strconv.Itoa(shards))

	const (
		callerFile = "caller/mod_20.py"
		callerFn   = "caller/mod_20.py::run_13"
		pad1ID     = "caller/mod_20.py/pad_22"
		pad2ID     = "zpad/pad_3.py::pad"
		targetFile = "pkg/target.py"
		targetSave = "pkg/target.py::Target.save"
		targetLoad = "pkg/target.py::Target.load"
		decoyFile  = "other/decoy.py"
		decoySave  = "other/decoy.py::Decoy.save"
		decoyLoad  = "other/decoy.py::Decoy.load"
	)

	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: callerFile, Kind: graph.KindFile, Name: "mod_20.py", FilePath: callerFile, Language: "python"},
		{ID: callerFn, Kind: graph.KindFunction, Name: "run_13", FilePath: callerFile, Language: "python"},
		{ID: pad1ID, Kind: graph.KindFunction, Name: "pad_22", FilePath: "zpad/pad1.py", Language: "python"},
		{ID: pad2ID, Kind: graph.KindFunction, Name: "pad", FilePath: "zpad/pad3.py", Language: "python"},
		{ID: targetFile, Kind: graph.KindFile, Name: "target.py", FilePath: targetFile, Language: "python"},
		{ID: targetSave, Kind: graph.KindMethod, Name: "save", FilePath: targetFile, Language: "python", Meta: map[string]any{"receiver": "Target"}},
		{ID: targetLoad, Kind: graph.KindMethod, Name: "load", FilePath: targetFile, Language: "python", Meta: map[string]any{"receiver": "Target"}},
		{ID: decoyFile, Kind: graph.KindFile, Name: "decoy.py", FilePath: decoyFile, Language: "python"},
		{ID: decoySave, Kind: graph.KindMethod, Name: "save", FilePath: decoyFile, Language: "python", Meta: map[string]any{"receiver": "Decoy"}},
		{ID: decoyLoad, Kind: graph.KindMethod, Name: "load", FilePath: decoyFile, Language: "python", Meta: map[string]any{"receiver": "Decoy"}},
	}, []*graph.Edge{
		{From: callerFile, To: graph.UnresolvedMarker + "pyrel::pkg/target", Kind: graph.EdgeImports, FilePath: callerFile, Line: 1},
		{From: callerFn, To: graph.UnresolvedMarker + "*.save", Kind: graph.EdgeCalls, FilePath: callerFile, Line: 10},
		{From: callerFn, To: graph.UnresolvedMarker + "*.load", Kind: graph.EdgeReads, FilePath: callerFile, Line: 11},
	})

	padEdges := make([]*graph.Edge, 0, resolvePendingPageRows*2)
	for i := range resolvePendingPageRows {
		padEdges = append(padEdges,
			&graph.Edge{From: pad1ID, To: graph.UnresolvedMarker + "missing_pad_fn", Kind: graph.EdgeCalls, FilePath: "zpad/pad1.py", Line: i + 1},
			&graph.Edge{From: pad2ID, To: graph.UnresolvedMarker + "missing_pad_fn", Kind: graph.EdgeCalls, FilePath: "zpad/pad3.py", Line: i + 1},
		)
	}
	g.AddBatch(nil, padEdges)

	return g, callerFn, targetSave, targetLoad, callerFile
}

func findOutEdgeByLine(g graph.Store, from string, line int) *graph.Edge {
	for _, e := range g.GetOutEdges(from) {
		if e != nil && e.Line == line {
			return e
		}
	}
	return nil
}

// Reproduces zzet/gortex#3033: Graph.EdgesWithUnresolvedTarget emits edges in
// shard order, which depends on GORTEX_GRAPH_SHARDS (defaulting from CPU count).
// When a file's unresolved call falls on an earlier resolvePendingPageRows page
// than its unresolved import, buildReachabilityIndexForPendingCached misses the
// imported directory and leaves the call/reference unresolved.
func TestResolveAll_ShardCountDoesNotAffectResolution(t *testing.T) {
	for _, shards := range []int{1, 16, 32} {
		t.Run(fmt.Sprintf("shards_%d", shards), func(t *testing.T) {
			g, callerFn, targetSave, targetLoad, _ := buildShardOrderFixture(t, shards)
			New(g).ResolveAll()

			saveEdge := findOutEdgeByLine(g, callerFn, 10)
			if saveEdge == nil || saveEdge.To != targetSave {
				t.Fatalf("shards=%d: call edge resolved to %+v, want %q", shards, saveEdge, targetSave)
			}
			loadEdge := findOutEdgeByLine(g, callerFn, 11)
			if loadEdge == nil || loadEdge.To != targetLoad || loadEdge.Kind != graph.EdgeReferences {
				t.Fatalf("shards=%d: read edge resolved to %+v, want %q (%s)", shards, loadEdge, targetLoad, graph.EdgeReferences)
			}
		})
	}
}

type callBeforeImportPagedStore struct {
	graph.Store
	callerFn   string
	callerFile string
}

func (s *callBeforeImportPagedStore) EdgesWithUnresolvedTarget() iter.Seq[*graph.Edge] {
	var calls, pads, imports []*graph.Edge
	for e := range s.Store.EdgesWithUnresolvedTarget() {
		switch e.From {
		case s.callerFn:
			calls = append(calls, e)
		case s.callerFile:
			imports = append(imports, e)
		default:
			pads = append(pads, e)
		}
	}
	return func(yield func(*graph.Edge) bool) {
		for _, group := range [][]*graph.Edge{calls, pads, imports} {
			for _, e := range group {
				if !yield(e) {
					return
				}
			}
		}
	}
}

// Reproduces zzet/gortex#3033 independent of shard hashing: when a
// resolvePendingPageRows page boundary separates a file's unresolved calls
// (earlier page) from its unresolved imports (later page), ResolveAll must
// still resolve the call and reference using the file's imports.
func TestResolveAll_PageBoundaryBetweenCallAndImport(t *testing.T) {
	g, callerFn, targetSave, targetLoad, callerFile := buildShardOrderFixture(t, 1)
	store := &callBeforeImportPagedStore{
		Store:      g,
		callerFn:   callerFn,
		callerFile: callerFile,
	}

	New(store).ResolveAll()

	saveEdge := findOutEdgeByLine(store, callerFn, 10)
	if saveEdge == nil || saveEdge.To != targetSave {
		t.Fatalf("call edge resolved to %+v, want %q", saveEdge, targetSave)
	}
	loadEdge := findOutEdgeByLine(store, callerFn, 11)
	if loadEdge == nil || loadEdge.To != targetLoad || loadEdge.Kind != graph.EdgeReferences {
		t.Fatalf("read edge resolved to %+v, want %q (%s)", loadEdge, targetLoad, graph.EdgeReferences)
	}
}

func seedPageSizeDeterminismGraph(t *testing.T, store graph.Store, padPairs int) (callerFn, targetSave, targetLoad, callerFile string) {
	t.Helper()

	callerFile = "caller/mod_20.py"
	callerFn = "caller/mod_20.py::run_13"
	targetSave = "pkg/target.py::Target.save"
	targetLoad = "pkg/target.py::Target.load"
	const (
		pad1ID     = "caller/mod_20.py/pad_22"
		pad2ID     = "zpad/pad_3.py::pad"
		targetFile = "pkg/target.py"
		decoyFile  = "other/decoy.py"
		decoySave  = "other/decoy.py::Decoy.save"
		decoyLoad  = "other/decoy.py::Decoy.load"
	)

	nodes := []*graph.Node{
		{ID: callerFile, Kind: graph.KindFile, Name: "mod_20.py", FilePath: callerFile, Language: "python"},
		{ID: callerFn, Kind: graph.KindFunction, Name: "run_13", FilePath: callerFile, Language: "python"},
		{ID: pad1ID, Kind: graph.KindFunction, Name: "pad_22", FilePath: "zpad/pad1.py", Language: "python"},
		{ID: pad2ID, Kind: graph.KindFunction, Name: "pad", FilePath: "zpad/pad3.py", Language: "python"},
		{ID: targetFile, Kind: graph.KindFile, Name: "target.py", FilePath: targetFile, Language: "python"},
		{ID: targetSave, Kind: graph.KindMethod, Name: "save", FilePath: targetFile, Language: "python", Meta: map[string]any{"receiver": "Target"}},
		{ID: targetLoad, Kind: graph.KindMethod, Name: "load", FilePath: targetFile, Language: "python", Meta: map[string]any{"receiver": "Target"}},
		{ID: decoyFile, Kind: graph.KindFile, Name: "decoy.py", FilePath: decoyFile, Language: "python"},
		{ID: decoySave, Kind: graph.KindMethod, Name: "save", FilePath: decoyFile, Language: "python", Meta: map[string]any{"receiver": "Decoy"}},
		{ID: decoyLoad, Kind: graph.KindMethod, Name: "load", FilePath: decoyFile, Language: "python", Meta: map[string]any{"receiver": "Decoy"}},
	}
	store.AddBatch(nodes, nil)

	// Insert calls/reads and padding BEFORE imports so SQLite rowids place
	// calls on earlier pages than imports.
	earlyEdges := []*graph.Edge{
		{From: callerFn, To: graph.UnresolvedMarker + "*.save", Kind: graph.EdgeCalls, FilePath: callerFile, Line: 10},
		{From: callerFn, To: graph.UnresolvedMarker + "*.load", Kind: graph.EdgeReads, FilePath: callerFile, Line: 11},
	}
	for i := range padPairs {
		earlyEdges = append(earlyEdges,
			&graph.Edge{From: pad1ID, To: graph.UnresolvedMarker + "missing_pad_fn", Kind: graph.EdgeCalls, FilePath: "zpad/pad1.py", Line: i + 1},
			&graph.Edge{From: pad2ID, To: graph.UnresolvedMarker + "missing_pad_fn", Kind: graph.EdgeCalls, FilePath: "zpad/pad3.py", Line: i + 1},
		)
	}
	store.AddBatch(nil, earlyEdges)

	// Include both a resolvable import and an import that stays unresolved
	// after phase 1 (godotResPlaceholderPrefix) so phase 2 must not
	// re-process or double-count still-unresolved EdgeImports.
	store.AddBatch(nil, []*graph.Edge{
		{From: callerFile, To: graph.UnresolvedMarker + "pyrel::pkg/target", Kind: graph.EdgeImports, FilePath: callerFile, Line: 1},
		{From: callerFile, To: godotResPlaceholderPrefix + "missing/nowhere.gd", Kind: graph.EdgeImports, FilePath: callerFile, Line: 2},
	})
	return callerFn, targetSave, targetLoad, callerFile
}

func assertDeterminismOutcome(t *testing.T, label string, store graph.Store, callerFn, callerFile, targetSave, targetLoad string, stats *ResolveStats) {
	t.Helper()
	saveEdge := findOutEdgeByLine(store, callerFn, 10)
	if saveEdge == nil || saveEdge.To != targetSave {
		t.Fatalf("%s: call edge resolved to %+v, want %q", label, saveEdge, targetSave)
	}
	loadEdge := findOutEdgeByLine(store, callerFn, 11)
	if loadEdge == nil || loadEdge.To != targetLoad || loadEdge.Kind != graph.EdgeReferences {
		t.Fatalf("%s: read edge resolved to %+v, want %q (%s)", label, loadEdge, targetLoad, graph.EdgeReferences)
	}
	missingImp := findOutEdgeByLine(store, callerFile, 2)
	if missingImp == nil || !graph.IsUnresolvedTarget(missingImp.To) {
		t.Fatalf("%s: unresolvable import unexpectedly changed to %+v", label, missingImp)
	}
	if stats == nil {
		t.Fatalf("%s: nil ResolveStats", label)
	}
}

func TestResolveAll_PageSizeDeterminism(t *testing.T) {
	t.Setenv("GORTEX_BACKEND_RESOLVER", "0")

	type summary struct {
		resolved, unresolved, external, pendingBefore int
	}
	var baseline *summary
	checkSummary := func(t *testing.T, label string, stats *ResolveStats) {
		t.Helper()
		got := summary{
			resolved:      stats.Resolved,
			unresolved:    stats.Unresolved,
			external:      stats.External,
			pendingBefore: stats.PendingBefore,
		}
		if baseline == nil {
			baseline = &got
			return
		}
		if got != *baseline {
			t.Fatalf("%s: stats = %+v, want %+v", label, got, *baseline)
		}
	}

	const smallPadPairs = 12
	for _, pageSize := range []int{1, 2, 7, 64, resolvePendingPageRows} {
		t.Run(fmt.Sprintf("memory_inline_page_%d", pageSize), func(t *testing.T) {
			g := graph.New()
			callerFn, targetSave, targetLoad, callerFile := seedPageSizeDeterminismGraph(t, g, smallPadPairs)
			r := New(g)
			r.pendingPageRows = pageSize
			stats := r.ResolveAll()
			assertDeterminismOutcome(t, "memory_inline", g, callerFn, callerFile, targetSave, targetLoad, stats)
			checkSummary(t, fmt.Sprintf("memory_inline/%d", pageSize), stats)
		})
	}

	for _, pageSize := range []int{1, 2, 7, 64, resolvePendingPageRows, resolvePendingScanPageRows} {
		t.Run(fmt.Sprintf("sqlite_page_%d", pageSize), func(t *testing.T) {
			s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			if err != nil {
				t.Fatalf("open sqlite store: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			callerFn, targetSave, targetLoad, callerFile := seedPageSizeDeterminismGraph(t, s, smallPadPairs)
			r := New(s)
			r.pendingPageRows = pageSize
			stats := r.ResolveAll()
			assertDeterminismOutcome(t, "sqlite", s, callerFn, callerFile, targetSave, targetLoad, stats)
			checkSummary(t, fmt.Sprintf("sqlite/%d", pageSize), stats)
		})
	}

	// Also exercise the spilled (> resolvePendingPageRows) legacy spool path.
	var spilledBaseline *summary
	for _, pageSize := range []int{64, resolvePendingPageRows} {
		t.Run(fmt.Sprintf("memory_spilled_page_%d", pageSize), func(t *testing.T) {
			g := graph.New()
			callerFn, targetSave, targetLoad, callerFile := seedPageSizeDeterminismGraph(t, g, resolvePendingPageRows+8)
			r := New(g)
			r.pendingPageRows = pageSize
			stats := r.ResolveAll()
			assertDeterminismOutcome(t, "memory_spilled", g, callerFn, callerFile, targetSave, targetLoad, stats)
			got := summary{
				resolved:      stats.Resolved,
				unresolved:    stats.Unresolved,
				external:      stats.External,
				pendingBefore: stats.PendingBefore,
			}
			if spilledBaseline == nil {
				spilledBaseline = &got
			} else if got != *spilledBaseline {
				t.Fatalf("memory_spilled/%d: stats = %+v, want %+v", pageSize, got, *spilledBaseline)
			}
		})
	}
}

func TestResolveAll_DepContractImportDoesNotNarrowToRootDir(t *testing.T) {
	t.Setenv("GORTEX_BACKEND_RESOLVER", "0")

	run := func(t *testing.T, store graph.Store) {
		t.Helper()
		const (
			callerFile = "app/main.go"
			callerFn   = "app/main.go::Main"
			depID      = "dep::example.com/extmod"
			rootRun    = "root.go::Root.Run"
			otherRun   = "other/other.go::Other.Run"
		)
		store.AddBatch([]*graph.Node{
			{ID: callerFile, Kind: graph.KindFile, Name: "main.go", FilePath: callerFile, Language: "go"},
			{ID: callerFn, Kind: graph.KindFunction, Name: "Main", FilePath: callerFile, Language: "go"},
			{ID: depID, Kind: graph.KindContract, Name: "example.com/extmod", FilePath: "go.mod", Language: "go"},
			{ID: "root.go", Kind: graph.KindFile, Name: "root.go", FilePath: "root.go", Language: "go"},
			{ID: rootRun, Kind: graph.KindMethod, Name: "Run", FilePath: "root.go", Language: "go", Meta: map[string]any{"receiver": "Root"}},
			{ID: "other/other.go", Kind: graph.KindFile, Name: "other.go", FilePath: "other/other.go", Language: "go"},
			{ID: otherRun, Kind: graph.KindMethod, Name: "Run", FilePath: "other/other.go", Language: "go", Meta: map[string]any{"receiver": "Other"}},
		}, []*graph.Edge{
			{From: callerFn, To: graph.UnresolvedMarker + "*.Run", Kind: graph.EdgeCalls, FilePath: callerFile, Line: 10},
			{From: callerFile, To: graph.UnresolvedMarker + "import::example.com/extmod", Kind: graph.EdgeImports, FilePath: callerFile, Line: 2},
		})

		r := New(store)
		r.pendingPageRows = 1
		r.ResolveAll()

		impEdge := findOutEdgeByLine(store, callerFile, 2)
		if impEdge == nil || impEdge.To != depID {
			t.Fatalf("import edge resolved to %+v, want %q", impEdge, depID)
		}
		callEdge := findOutEdgeByLine(store, callerFn, 10)
		if callEdge == nil || !graph.IsUnresolvedTarget(callEdge.To) {
			t.Fatalf("ambiguous call resolved to %+v (spurious dep:: go.mod root-dir narrowing?)", callEdge)
		}
	}

	t.Run("memory", func(t *testing.T) {
		run(t, graph.New())
	})
	t.Run("sqlite", func(t *testing.T) {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		if err != nil {
			t.Fatalf("open sqlite store: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		run(t, s)
	})
}

func TestUnresolvedLegacySpool_StrictImportsPhaseBoundary(t *testing.T) {
	check := func(t *testing.T, nImports, nCalls, pageRows int, expectSpill bool) {
		t.Helper()
		store := graph.New()
		edges := make([]*graph.Edge, 0, nImports+nCalls)
		for i := range nCalls {
			edges = append(edges, &graph.Edge{
				From: fmt.Sprintf("fn-%05d", i), To: graph.UnresolvedMarker + "missing",
				Kind: graph.EdgeCalls, FilePath: "a.py", Line: i + 1,
			})
		}
		for i := range nImports {
			edges = append(edges, &graph.Edge{
				From: fmt.Sprintf("file-%05d.py", i), To: graph.UnresolvedMarker + "pyrel::mod",
				Kind: graph.EdgeImports, FilePath: fmt.Sprintf("file-%05d.py", i), Line: 1,
			})
		}
		store.AddBatch(nil, edges)

		stream := newUnresolvedEdgeStream(store)
		defer stream.close()
		stream.pageRows = pageRows

		if stream.legacy == nil {
			t.Fatal("expected legacy spool for *graph.Graph")
		}
		if expectSpill && stream.legacy.file == nil && stream.legacy.imports.file == nil {
			t.Fatal("expected large legacy frontier to spill to disk")
		}

		sawNonImports := false
		totalImports, totalCalls := 0, 0
		for {
			page, done, err := stream.nextPage()
			if err != nil {
				t.Fatalf("nextPage: %v", err)
			}
			if len(page) > pageRows {
				t.Fatalf("page len %d exceeds pageRows %d", len(page), pageRows)
			}
			pageImports, pageCalls := 0, 0
			for _, e := range page {
				if e.Kind == graph.EdgeImports {
					pageImports++
				} else {
					pageCalls++
				}
			}
			if pageImports > 0 && pageCalls > 0 {
				t.Fatalf("mixed phase page: imports=%d calls=%d", pageImports, pageCalls)
			}
			if pageImports > 0 && !stream.lastPageImports {
				t.Fatalf("imports page reported lastPageImports=false")
			}
			if pageCalls > 0 && stream.lastPageImports {
				t.Fatalf("non-import page reported lastPageImports=true")
			}
			if pageCalls > 0 {
				sawNonImports = true
			}
			if sawNonImports && pageImports > 0 {
				t.Fatal("saw EdgeImports page after non-import page")
			}
			totalImports += pageImports
			totalCalls += pageCalls
			if done {
				break
			}
		}
		if totalImports != nImports || totalCalls != nCalls {
			t.Fatalf("replayed imports=%d calls=%d, want %d/%d", totalImports, totalCalls, nImports, nCalls)
		}
	}

	t.Run("inline", func(t *testing.T) {
		check(t, 5, 11, 3, false)
	})
	t.Run("spilled", func(t *testing.T) {
		check(t, resolvePendingPageRows+13, resolvePendingPageRows+19, 257, true)
	})
}
