package resolver

import (
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func edgeMatchesScanKinds(edge *graph.Edge, kinds []graph.EdgeKind) bool {
	if edge == nil {
		return false
	}
	return len(kinds) == 0 || slices.Contains(kinds, edge.Kind)
}

func seedImportOrderFixture(
	t *testing.T,
	store graph.Store,
	padPairs int,
	includeUnresolvableImport bool,
) (callerFn, targetSave, targetLoad, callerFile string) {
	t.Helper()

	callerFile = "caller/mod_20.py"
	callerFn = "caller/mod_20.py::run_13"
	targetSave = "pkg/target.py::Target.save"
	targetLoad = "pkg/target.py::Target.load"
	// Pad node IDs are chosen so shard hashing under GORTEX_GRAPH_SHARDS=16 vs
	// 32 interleaves padding edges between callerFn's calls and callerFile's
	// import, pushing the import onto a later resolvePendingPageRows page.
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

	importEdges := []*graph.Edge{
		{From: callerFile, To: graph.UnresolvedMarker + "pyrel::pkg/target", Kind: graph.EdgeImports, FilePath: callerFile, Line: 1},
	}
	if includeUnresolvableImport {
		// Verify phase 2 does not re-process or double-count an import that
		// stays unresolved after phase 1.
		importEdges = append(importEdges, &graph.Edge{
			From: callerFile, To: godotResPlaceholderPrefix + "missing/nowhere.gd", Kind: graph.EdgeImports, FilePath: callerFile, Line: 2,
		})
	}
	store.AddBatch(nil, importEdges)
	return callerFn, targetSave, targetLoad, callerFile
}

func findOutEdgeByLine(g graph.Store, from string, line int) *graph.Edge {
	for _, e := range g.GetOutEdges(from) {
		if e != nil && e.Line == line {
			return e
		}
	}
	return nil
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

func assertImportOrderOutcome(
	t *testing.T,
	label string,
	store graph.Store,
	callerFn, callerFile, targetSave, targetLoad string,
	stats *ResolveStats,
	checkUnresolvable bool,
) {
	t.Helper()
	saveEdge := findOutEdgeByLine(store, callerFn, 10)
	if saveEdge == nil || saveEdge.To != targetSave {
		t.Fatalf("%s: call edge resolved to %+v, want %q", label, saveEdge, targetSave)
	}
	loadEdge := findOutEdgeByLine(store, callerFn, 11)
	if loadEdge == nil || loadEdge.To != targetLoad || loadEdge.Kind != graph.EdgeReferences {
		t.Fatalf("%s: read edge resolved to %+v, want %q (%s)", label, loadEdge, targetLoad, graph.EdgeReferences)
	}
	if checkUnresolvable {
		missingImp := findOutEdgeByLine(store, callerFile, 2)
		if missingImp == nil || !graph.IsUnresolvedTarget(missingImp.To) {
			t.Fatalf("%s: unresolvable import unexpectedly changed to %+v", label, missingImp)
		}
	}
	if stats == nil {
		t.Fatalf("%s: nil ResolveStats", label)
	}
}

// Reproduces zzet/gortex#3033 across store backends, page sizes, shard counts,
// and explicit call-before-import edge order. Imports must always resolve
// before non-import edges so import-derived reachability is deterministic.
func TestResolveAll_ImportsFirstDeterminism(t *testing.T) {
	t.Setenv("GORTEX_BACKEND_RESOLVER", "0")

	type summary struct {
		resolved, unresolved, external, pendingBefore int
	}
	type testCase struct {
		name              string
		storeKind         string // "memory" | "sqlite"
		edgeOrder         string // "default" | "calls_before_imports"
		shards            int
		padPairs          int
		pageSize          int
		checkUnresolvable bool
		baselineGroup     string
	}

	const smallPadPairs = 12
	cases := []testCase{
		// Explicit shard-count matrix (GORTEX_GRAPH_SHARDS stands in for CPU count).
		{name: "memory/shards_1/default", storeKind: "memory", edgeOrder: "default", shards: 1, padPairs: resolvePendingPageRows, pageSize: resolvePendingPageRows, checkUnresolvable: true, baselineGroup: "large"},
		{name: "memory/shards_16/default", storeKind: "memory", edgeOrder: "default", shards: 16, padPairs: resolvePendingPageRows, pageSize: resolvePendingPageRows, checkUnresolvable: true, baselineGroup: "large"},
		{name: "memory/shards_32/default", storeKind: "memory", edgeOrder: "default", shards: 32, padPairs: resolvePendingPageRows, pageSize: resolvePendingPageRows, checkUnresolvable: true, baselineGroup: "large"},
		// Explicit page boundary between calls and imports independent of shard hashing.
		{name: "memory/shards_1/calls_before_imports", storeKind: "memory", edgeOrder: "calls_before_imports", shards: 1, padPairs: resolvePendingPageRows, pageSize: resolvePendingPageRows, checkUnresolvable: true, baselineGroup: "large"},
		// Spilled (> resolvePendingPageRows) legacy spool across page sizes.
		{name: "memory_spilled/page_64/default", storeKind: "memory", edgeOrder: "default", shards: 16, padPairs: resolvePendingPageRows + 8, pageSize: 64, checkUnresolvable: true, baselineGroup: "spilled"},
		{name: "memory_spilled/page_default/default", storeKind: "memory", edgeOrder: "default", shards: 16, padPairs: resolvePendingPageRows + 8, pageSize: resolvePendingPageRows, checkUnresolvable: true, baselineGroup: "spilled"},
	}
	for _, pageSize := range []int{1, 2, 7, 64, resolvePendingPageRows} {
		cases = append(cases, testCase{
			name:              fmt.Sprintf("memory_inline/page_%d/default", pageSize),
			storeKind:         "memory",
			edgeOrder:         "default",
			shards:            16,
			padPairs:          smallPadPairs,
			pageSize:          pageSize,
			checkUnresolvable: true,
			baselineGroup:     "small",
		})
	}
	for _, pageSize := range []int{1, 2, 7, 64, resolvePendingPageRows, resolvePendingScanPageRows} {
		cases = append(cases, testCase{
			name:              fmt.Sprintf("sqlite/page_%d/calls_before_imports", pageSize),
			storeKind:         "sqlite",
			edgeOrder:         "calls_before_imports",
			shards:            16,
			padPairs:          smallPadPairs,
			pageSize:          pageSize,
			checkUnresolvable: true,
			baselineGroup:     "small",
		})
	}

	baselines := make(map[string]summary)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.shards > 0 {
				t.Setenv("GORTEX_GRAPH_SHARDS", strconv.Itoa(tc.shards))
			}
			var store graph.Store
			switch tc.storeKind {
			case "memory":
				g := graph.New()
				store = g
			case "sqlite":
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				if err != nil {
					t.Fatalf("open sqlite store: %v", err)
				}
				t.Cleanup(func() { _ = s.Close() })
				store = s
			default:
				t.Fatalf("unknown storeKind %q", tc.storeKind)
			}

			callerFn, targetSave, targetLoad, callerFile := seedImportOrderFixture(t, store, tc.padPairs, tc.checkUnresolvable)
			if tc.storeKind == "memory" && tc.edgeOrder == "calls_before_imports" {
				store = &callBeforeImportPagedStore{
					Store:      store,
					callerFn:   callerFn,
					callerFile: callerFile,
				}
			}

			r := New(store)
			r.pendingPageRows = tc.pageSize
			stats := r.ResolveAll()
			assertImportOrderOutcome(t, tc.name, store, callerFn, callerFile, targetSave, targetLoad, stats, tc.checkUnresolvable)

			got := summary{
				resolved:      stats.Resolved,
				unresolved:    stats.Unresolved,
				external:      stats.External,
				pendingBefore: stats.PendingBefore,
			}
			if want, ok := baselines[tc.baselineGroup]; !ok {
				baselines[tc.baselineGroup] = got
			} else if got != want {
				t.Fatalf("%s: stats = %+v, want %+v (group %q)", tc.name, got, want, tc.baselineGroup)
			}
		})
	}
}

func TestResolveAll_ImportTargetReachability(t *testing.T) {
	t.Setenv("GORTEX_BACKEND_RESOLVER", "0")

	type scenario struct {
		name         string
		callerFile   string
		callerFn     string
		wantImportTo string
		wantCallTo   string // empty means call edge must remain unresolved
		seed         func(store graph.Store, callsFirst bool)
	}

	addEdgesInOrder := func(store graph.Store, callEdge, importEdge *graph.Edge, callsFirst bool) {
		if callsFirst {
			store.AddBatch(nil, []*graph.Edge{callEdge})
			store.AddBatch(nil, []*graph.Edge{importEdge})
			return
		}
		store.AddBatch(nil, []*graph.Edge{importEdge})
		store.AddBatch(nil, []*graph.Edge{callEdge})
	}

	scenarios := []scenario{
		{
			name:         "dep_contract_no_root_narrowing",
			callerFile:   "app/main.go",
			callerFn:     "app/main.go::Main",
			wantImportTo: "dep::example.com/extmod",
			wantCallTo:   "",
			seed: func(store graph.Store, callsFirst bool) {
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
				}, nil)
				addEdgesInOrder(
					store,
					&graph.Edge{From: callerFn, To: graph.UnresolvedMarker + "*.Run", Kind: graph.EdgeCalls, FilePath: callerFile, Line: 10},
					&graph.Edge{From: callerFile, To: graph.UnresolvedMarker + "import::example.com/extmod", Kind: graph.EdgeImports, FilePath: callerFile, Line: 2},
					callsFirst,
				)
			},
		},
		{
			name:         "non_file_symbol_populates_reachability",
			callerFile:   "app/caller.php",
			callerFn:     "app/caller.php::run",
			wantImportTo: "pkg/Handler.php::Handler",
			wantCallTo:   "pkg/Handler.php::Handler.handle",
			seed: func(store graph.Store, callsFirst bool) {
				const (
					callerFile  = "app/caller.php"
					callerFn    = "app/caller.php::run"
					handlerFile = "pkg/Handler.php"
					handlerType = "pkg/Handler.php::Handler"
					handlerCall = "pkg/Handler.php::Handler.handle"
					decoyFile   = "other/Decoy.php"
					decoyCall   = "other/Decoy.php::Decoy.handle"
				)
				store.AddBatch([]*graph.Node{
					{ID: callerFile, Kind: graph.KindFile, Name: "caller.php", FilePath: callerFile, Language: "php"},
					{ID: callerFn, Kind: graph.KindFunction, Name: "run", FilePath: callerFile, Language: "php"},
					{ID: handlerFile, Kind: graph.KindFile, Name: "Handler.php", FilePath: handlerFile, Language: "php"},
					{ID: handlerType, Kind: graph.KindType, Name: "Handler", FilePath: handlerFile, Language: "php", Meta: map[string]any{MetaScopeNamespace: `App\Log`}},
					{ID: handlerCall, Kind: graph.KindMethod, Name: "handle", FilePath: handlerFile, Language: "php", Meta: map[string]any{"receiver": "Handler"}},
					{ID: decoyFile, Kind: graph.KindFile, Name: "Decoy.php", FilePath: decoyFile, Language: "php"},
					{ID: decoyCall, Kind: graph.KindMethod, Name: "handle", FilePath: decoyFile, Language: "php", Meta: map[string]any{"receiver": "Decoy"}},
				}, nil)
				addEdgesInOrder(
					store,
					&graph.Edge{From: callerFn, To: graph.UnresolvedMarker + "*.handle", Kind: graph.EdgeCalls, FilePath: callerFile, Line: 10},
					&graph.Edge{From: callerFile, To: graph.UnresolvedMarker + "import::App/Log/Handler", Kind: graph.EdgeImports, FilePath: callerFile, Line: 2, Meta: map[string]any{"fqn": `App\Log\Handler`}},
					callsFirst,
				)
			},
		},
	}

	stores := []string{"memory", "sqlite"}
	pageSizes := []int{1, resolvePendingPageRows}
	edgeOrders := []string{"calls_before_imports", "imports_before_calls"}

	for _, sc := range scenarios {
		for _, storeKind := range stores {
			for _, pageSize := range pageSizes {
				for _, edgeOrder := range edgeOrders {
					name := fmt.Sprintf("%s/%s/page_%d/%s", sc.name, storeKind, pageSize, edgeOrder)
					t.Run(name, func(t *testing.T) {
						var store graph.Store
						switch storeKind {
						case "memory":
							store = graph.New()
						case "sqlite":
							s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
							if err != nil {
								t.Fatalf("open sqlite store: %v", err)
							}
							t.Cleanup(func() { _ = s.Close() })
							store = s
						default:
							t.Fatalf("unknown storeKind %q", storeKind)
						}

						callsFirst := edgeOrder == "calls_before_imports"
						sc.seed(store, callsFirst)
						if storeKind == "memory" && callsFirst {
							store = &callBeforeImportPagedStore{
								Store:      store,
								callerFn:   sc.callerFn,
								callerFile: sc.callerFile,
							}
						}

						r := New(store)
						r.pendingPageRows = pageSize
						r.ResolveAll()

						impEdge := findOutEdgeByLine(store, sc.callerFile, 2)
						if impEdge == nil || impEdge.To != sc.wantImportTo {
							t.Fatalf("import edge resolved to %+v, want %q", impEdge, sc.wantImportTo)
						}
						callEdge := findOutEdgeByLine(store, sc.callerFn, 10)
						if sc.wantCallTo == "" {
							if callEdge == nil || !graph.IsUnresolvedTarget(callEdge.To) {
								t.Fatalf("ambiguous call resolved to %+v (spurious dep:: go.mod root-dir narrowing?)", callEdge)
							}
						} else {
							if callEdge == nil || callEdge.To != sc.wantCallTo {
								t.Fatalf("call edge resolved to %+v, want %q", callEdge, sc.wantCallTo)
							}
						}
					})
				}
			}
		}
	}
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
		if expectSpill && stream.legacy.rest.file == nil && stream.legacy.imports.file == nil {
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
