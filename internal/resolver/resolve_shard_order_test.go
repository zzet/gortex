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
	"github.com/zzet/gortex/internal/parser/languages"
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
		switch {
		case e.From == s.callerFn:
			calls = append(calls, e)
		case e.From == s.callerFile || isImportPhaseEdgeKind(e.Kind):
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
			// Both app/ (caller's own dir) and pkg/ (from the non-file PHP
			// class import target) are reachable, so *.handle has two
			// reachable candidates and must stay unresolved. Under the old
			// KindFile filter, pkg/ was dropped and reachability narrowed
			// solely to app/Decoy.php::Decoy.handle.
			wantCallTo: "",
			seed: func(store graph.Store, callsFirst bool) {
				const (
					callerFile  = "app/caller.php"
					callerFn    = "app/caller.php::run"
					handlerFile = "pkg/Handler.php"
					handlerType = "pkg/Handler.php::Handler"
					handlerCall = "pkg/Handler.php::Handler.handle"
					decoyFile   = "app/Decoy.php"
					decoyCall   = "app/Decoy.php::Decoy.handle"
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
		{
			name:         "non_file_symbol_narrows_out_other_dir",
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
								t.Fatalf("ambiguous call resolved to %+v, want unresolved", callEdge)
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

func TestResolveAll_BarrelReExportOrderDeterminism(t *testing.T) {
	t.Setenv("GORTEX_BACKEND_RESOLVER", "0")

	const (
		callerFile = "app/app.ts"
		callerFn   = "app/app.ts::run"
		barrelFile = "lib/index.ts"
		targetFn   = "lib/foo.ts::foo"
	)

	files := map[string]string{
		"lib/foo.ts":     "export function foo() { return 1 }\n",
		"lib/index.ts":   "export { foo } from './foo'\n",
		"decoy/decoy.ts": "export function foo() { return 2 }\n",
		"app/app.ts":     "import { foo } from '../lib/index'\nexport function run() { return foo() }\n",
	}

	ts := languages.NewTypeScriptExtractor()
	var nodes []*graph.Node
	var callEdges, importEdges, reExportEdges, otherEdges []*graph.Edge
	for _, path := range []string{"lib/foo.ts", "lib/index.ts", "decoy/decoy.ts", "app/app.ts"} {
		res, err := ts.Extract(path, []byte(files[path]))
		if err != nil {
			t.Fatalf("ts extract %s: %v", path, err)
		}
		nodes = append(nodes, res.Nodes...)
		for _, e := range res.Edges {
			switch {
			case e.Kind == graph.EdgeReExports:
				reExportEdges = append(reExportEdges, e)
			case e.Kind == graph.EdgeImports:
				importEdges = append(importEdges, e)
			case e.From == callerFn && e.Kind == graph.EdgeCalls:
				callEdges = append(callEdges, e)
			default:
				otherEdges = append(otherEdges, e)
			}
		}
	}
	if len(reExportEdges) == 0 || len(importEdges) == 0 || len(callEdges) == 0 {
		t.Fatalf("unexpected extraction counts: calls=%d imports=%d reexports=%d", len(callEdges), len(importEdges), len(reExportEdges))
	}

	cloneEdges := func(in []*graph.Edge) []*graph.Edge {
		out := make([]*graph.Edge, 0, len(in))
		for _, e := range in {
			c := *e
			if e.Meta != nil {
				m := make(map[string]any, len(e.Meta))
				for k, v := range e.Meta {
					m[k] = v
				}
				c.Meta = m
			}
			out = append(out, &c)
		}
		return out
	}

	stores := []string{"memory", "sqlite"}
	pageSizes := []int{1, resolvePendingPageRows}
	edgeOrders := []string{"calls_before_reexports", "reexports_before_calls"}

	for _, storeKind := range stores {
		for _, pageSize := range pageSizes {
			for _, edgeOrder := range edgeOrders {
				name := fmt.Sprintf("%s/page_%d/%s", storeKind, pageSize, edgeOrder)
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

					store.AddBatch(nodes, nil)
					if edgeOrder == "calls_before_reexports" {
						// Put caller's EdgeCalls on earlier SQLite rowids than
						// EdgeImports and the barrel's EdgeReExports.
						store.AddBatch(nil, cloneEdges(callEdges))
						store.AddBatch(nil, cloneEdges(otherEdges))
						store.AddBatch(nil, cloneEdges(importEdges))
						store.AddBatch(nil, cloneEdges(reExportEdges))
					} else {
						store.AddBatch(nil, cloneEdges(importEdges))
						store.AddBatch(nil, cloneEdges(reExportEdges))
						store.AddBatch(nil, cloneEdges(otherEdges))
						store.AddBatch(nil, cloneEdges(callEdges))
					}
					if storeKind == "memory" && edgeOrder == "calls_before_reexports" {
						store = &callBeforeImportPagedStore{
							Store:      store,
							callerFn:   callerFn,
							callerFile: callerFile,
						}
					}

					if edgeOrder == "calls_before_reexports" && pageSize == 1 {
						// Verify the stream itself (native SQLite pager and
						// memory legacy spool) emits every EdgeImports and
						// EdgeReExports edge in phase 1 before any EdgeCalls.
						stream := newUnresolvedEdgeStream(store)
						stream.pageRows = pageSize
						sawNonImport := false
						seenImports, seenReExports, seenCalls := 0, 0, 0
						for {
							page, done, err := stream.nextPage()
							if err != nil {
								stream.close()
								t.Fatalf("stream.nextPage: %v", err)
							}
							for _, e := range page {
								if isImportPhaseEdgeKind(e.Kind) {
									if !stream.lastPageImports {
										stream.close()
										t.Fatalf("import-phase edge %s arrived with lastPageImports=false", e.Kind)
									}
									if sawNonImport {
										stream.close()
										t.Fatalf("import-phase edge %s arrived after non-import edge", e.Kind)
									}
									if e.Kind == graph.EdgeReExports {
										seenReExports++
									} else {
										seenImports++
									}
								} else {
									if stream.lastPageImports {
										stream.close()
										t.Fatalf("non-import edge %s arrived with lastPageImports=true", e.Kind)
									}
									sawNonImport = true
									if e.Kind == graph.EdgeCalls {
										seenCalls++
									}
								}
							}
							if done {
								break
							}
						}
						stream.close()
						if seenImports == 0 || seenReExports == 0 || seenCalls == 0 {
							t.Fatalf("stream missing edge classes: imports=%d reexports=%d calls=%d", seenImports, seenReExports, seenCalls)
						}
					}

					r := New(store)
					r.pendingPageRows = pageSize
					r.ResolveAll()

					var callEdge *graph.Edge
					for _, e := range store.GetOutEdges(callerFn) {
						if e != nil && e.Kind == graph.EdgeCalls {
							callEdge = e
							break
						}
					}
					if callEdge == nil || callEdge.To != targetFn {
						t.Fatalf("call edge resolved to %+v, want %q", callEdge, targetFn)
					}
					// Ensure barrel EdgeReExports edges actually resolved too.
					var foundResolvedReExport bool
					for _, from := range []string{barrelFile, barrelFile + "::foo"} {
						for _, e := range store.GetOutEdges(from) {
							if e != nil && e.Kind == graph.EdgeReExports && !graph.IsUnresolvedTarget(e.To) {
								foundResolvedReExport = true
							}
						}
					}
					if !foundResolvedReExport {
						t.Fatalf("expected barrel EdgeReExports edge from %s to resolve", barrelFile)
					}
				})
			}
		}
	}
}

func TestUnresolvedLegacySpool_StrictImportsPhaseBoundary(t *testing.T) {
	check := func(t *testing.T, nImports, nReExports, nCalls, pageRows int, expectSpill bool) {
		t.Helper()
		store := graph.New()
		edges := make([]*graph.Edge, 0, nImports+nReExports+nCalls)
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
		for i := range nReExports {
			edges = append(edges, &graph.Edge{
				From: fmt.Sprintf("barrel-%05d.ts", i), To: graph.UnresolvedMarker + "import::./mod",
				Kind: graph.EdgeReExports, FilePath: fmt.Sprintf("barrel-%05d.ts", i), Line: 1,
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
		totalImports, totalReExports, totalCalls := 0, 0, 0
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
				if isImportPhaseEdgeKind(e.Kind) {
					pageImports++
					if e.Kind == graph.EdgeReExports {
						totalReExports++
					} else {
						totalImports++
					}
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
				t.Fatal("saw EdgeImports/EdgeReExports page after non-import page")
			}
			totalCalls += pageCalls
			if done {
				break
			}
		}
		if totalImports != nImports || totalReExports != nReExports || totalCalls != nCalls {
			t.Fatalf("replayed imports=%d reexports=%d calls=%d, want %d/%d/%d", totalImports, totalReExports, totalCalls, nImports, nReExports, nCalls)
		}
	}

	t.Run("inline", func(t *testing.T) {
		check(t, 5, 4, 11, 3, false)
	})
	t.Run("spilled", func(t *testing.T) {
		check(t, resolvePendingPageRows+13, 17, resolvePendingPageRows+19, 257, true)
	})
}
