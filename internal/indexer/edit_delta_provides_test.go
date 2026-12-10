package indexer

import (
	"context"
	"fmt"
	"iter"
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// The provides rows a delta's resolver indexes are the stack's rows, kept per
// stack, with the delta's change set as its view holds it: every delta's
// answer equals a scan of its own view, a later delta over the same stack does
// not scan, and the earlier delta's changed file is served as the stack holds
// it once a later delta leaves it unchanged.
func TestEditDeltaProvidesRowsAreKeptPerStack(t *testing.T) {
	resetEditDeltaProvides()
	t.Cleanup(resetEditDeltaProvides)
	provides := func(file, from, forName, useClass string) ([]*graph.Node, *graph.Edge) {
		p := "repo/" + file
		nodes := []*graph.Node{
			{ID: p, Kind: graph.KindFile, Name: file, FilePath: p, RepoPrefix: "repo", Language: "typescript"},
			{ID: p + "::" + from, Kind: graph.KindType, Name: from, FilePath: p, RepoPrefix: "repo", Language: "typescript"},
		}
		edge := &graph.Edge{From: p + "::" + from, To: graph.UnresolvedMarker + useClass, Kind: graph.EdgeProvides, FilePath: p, Line: 3,
			Meta: map[string]any{graph.MetaDIProvidesFor: forName, graph.MetaDIBinding: graph.DIBindingUseClass}}
		return nodes, edge
	}
	build := func(files map[string][3]string) *graph.Graph {
		g := graph.New()
		keys := make([]string, 0, len(files))
		for k := range files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, file := range keys {
			v := files[file]
			nodes, edge := provides(file, v[0], v[1], v[2])
			g.AddBatch(nodes, []*graph.Edge{edge})
		}
		return g
	}
	render := func(byRepo map[string][]*graph.Edge) string {
		var rows []string
		for repo, edges := range byRepo {
			for _, e := range edges {
				rows = append(rows, fmt.Sprintf("%s %s %s %v", repo, e.From, e.To, e.Meta[graph.MetaDIProvidesFor]))
			}
		}
		sort.Strings(rows)
		return strings.Join(rows, "\n")
	}
	scan := func(g *graph.Graph) string {
		out := make(map[string][]*graph.Edge)
		for _, row := range scanProvidesRows(g) {
			out[row.repo] = append(out[row.repo], row.edge)
		}
		return render(out)
	}
	stackFiles := map[string][3]string{
		"x.ts": {"XModule", "Logger", "ConsoleLogger"},
		"y.ts": {"YModule", "Store", "MemoryStore"},
	}
	stack := build(stackFiles)
	deltaOver := func(changes map[string][3]string, changed ...string) (*editDeltaProvides, *graph.Graph) {
		files := make(map[string][3]string)
		for k, v := range stackFiles {
			files[k] = v
		}
		for k, v := range changes {
			files[k] = v
		}
		view := build(files)
		idx := &Indexer{repoPrefix: "repo", graph: view, resolver: resolver.New(view)}
		return installEditDeltaProvides(idx, stack, "stack", changed), view
	}

	// The first delta changes x.ts's binding: a miss, answered as its view.
	first, view1 := deltaOver(map[string][3]string{"x.ts": {"XModule", "Logger", "FileLogger"}}, "x.ts")
	if got, want := render(first.rows()), scan(view1); got != want || first.cached {
		t.Fatalf("first delta (cached=%t):\n%s\nwant:\n%s", first.cached, got, want)
	}
	// The second delta changes y.ts only: x.ts is back as the stack holds it.
	second, view2 := deltaOver(map[string][3]string{"y.ts": {"YModule", "Store", "DiskStore"}}, "y.ts")
	got, want := render(second.rows()), scan(view2)
	if got != want || !second.cached {
		t.Fatalf("second delta (cached=%t):\n%s\nwant:\n%s", second.cached, got, want)
	}
	if !strings.Contains(got, "ConsoleLogger") || strings.Contains(got, "FileLogger") {
		t.Fatalf("the first delta's change leaked into the stack's rows:\n%s", got)
	}
	// A delta that adds a file with a binding serves it.
	third, view3 := deltaOver(map[string][3]string{"z.ts": {"ZModule", "Clock", "SystemClock"}}, "z.ts")
	if got, want := render(third.rows()), scan(view3); got != want || !strings.Contains(got, "SystemClock") {
		t.Fatalf("third delta:\n%s\nwant:\n%s", got, want)
	}
}

// providesScanGraph counts whole-stack provides reads without changing the view.
type providesScanGraph struct {
	*graph.Graph
	scans int
}

func (g *providesScanGraph) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	if kind == graph.EdgeProvides {
		g.scans++
	}
	return g.Graph.EdgesByKind(kind)
}

// providesChainLayer can place a source outside the paths the layer covers.
type providesChainLayer struct {
	*graph.OverlayLayer
	generation int64
	detached   *graph.Node
}

func (l *providesChainLayer) GenerationID() int64 { return l.generation }

func (l *providesChainLayer) OwnsNodeIdentity(id string) bool {
	return (l.detached != nil && id == l.detached.ID) || l.OverlayLayer.OwnsNodeIdentity(id)
}

func (l *providesChainLayer) NodeByID(id string) *graph.Node {
	if l.detached != nil && id == l.detached.ID {
		return l.detached
	}
	return l.OverlayLayer.NodeByID(id)
}

// unlistedChainLayer is a chain layer that cannot list the identities it owns,
// so a delta over it revisits every kept row.
type unlistedChainLayer struct {
	graph.OverlayLayerReader
	generation int64
}

func (l unlistedChainLayer) GenerationID() int64 { return l.generation }

// A chained delta over a pre-warmed stack serves its provides rows from the
// warm edges, never a second scan, and equals a scan of its view: a source only
// a chain layer places keeps its row, and the delta's own layer is composed
// from its edges, not from the change set's paths (none are given here).
func TestEditDeltaProvidesPrewarmedChain(t *testing.T) {
	b := builderNewBuilder(builderOpenStore(t, "provides"))
	for _, depth := range []int{1, 3} {
		for _, scenario := range []string{"unchanged", "source_only_in_chain", "own_add", "own_evict", "own_evict_target", "unlisted_layer"} {
			t.Run(fmt.Sprintf("depth_%d/%s", depth, scenario), func(t *testing.T) {
				resetChainOverlayCaches()
				t.Cleanup(resetChainOverlayCaches)
				source := &graph.Node{ID: "repo/provider.ts::Module", Kind: graph.KindType,
					Name: "Module", FilePath: "repo/provider.ts", RepoPrefix: "repo"}
				edge := &graph.Edge{From: source.ID, To: graph.UnresolvedMarker + "Service",
					Kind: graph.EdgeProvides, FilePath: source.FilePath, Line: 3}
				g := &providesScanGraph{Graph: graph.New()}
				if scenario != "source_only_in_chain" {
					g.AddNode(source)
				}
				target := &graph.Node{ID: "repo/service.ts::Service", Kind: graph.KindType,
					Name: "Service", FilePath: "repo/service.ts", RepoPrefix: "repo"}
				if scenario == "own_evict_target" {
					// A resolved target in another file: evicting it removes the row.
					g.AddNode(target)
					edge.To = target.ID
				}
				g.AddEdge(edge)
				base := commitLayerBase{Reader: g, stack: []int64{1000001}}
				key, ok := editDeltaBaseCacheKey(base, b.Store)
				if !ok {
					t.Fatal("no stack key")
				}

				// Given a commit stack whose provides pre-warm has finished.
				if !b.PrewarmEditDeltaStack(context.Background(), openFixed(base), "repo", "", "", nil) {
					t.Fatal("pre-warm did not run")
				}
				rows, ok := providesKeptRows(key)
				if !ok || g.scans == 0 {
					t.Fatal("fixture precondition: provides step did not scan and cache the stack")
				}
				if scenario == "source_only_in_chain" && len(placedProvidesRows(rows)) != 0 {
					t.Fatal("fixture precondition: source was already placed below the chain")
				}
				var view graph.Reader = base
				var generations []int64
				for i := 0; i < depth; i++ {
					layer := &providesChainLayer{OverlayLayer: graph.NewOverlayLayer(), generation: int64(1000002 + i)}
					if scenario == "source_only_in_chain" && i == 0 {
						layer.detached = source
					}
					var reader graph.OverlayLayerReader = layer
					if scenario == "unlisted_layer" {
						layer.detached = source
						reader = unlistedChainLayer{OverlayLayerReader: layer, generation: layer.generation}
					}
					view = graph.NewOverlaidViewWithLayer(view, reader)
					generations = append(generations, layer.generation)
				}
				dw := graph.NewDeltaWriter(view, nil)
				dw.SetBaseProjectionCache(editDeltaBaseCache(key))
				dw.SetChainGenerations(generations, nil)
				if _, ok := dw.ChainSplitBase(); !ok {
					t.Fatal("fixture precondition: chain cannot split")
				}
				if _, listed := dw.PathKeysAboveChain(); listed == (scenario == "unlisted_layer") {
					t.Fatalf("fixture precondition: layers listed=%t", listed)
				}
				switch scenario {
				case "own_add":
					added := &graph.Node{ID: "repo/added.ts::Added", Kind: graph.KindType,
						Name: "Added", FilePath: "repo/added.ts", RepoPrefix: "repo"}
					dw.AddBatch([]*graph.Node{added}, []*graph.Edge{{From: added.ID,
						To: graph.UnresolvedMarker + "AddedService", Kind: graph.EdgeProvides, FilePath: added.FilePath, Line: 4}})
				case "own_evict":
					dw.EvictFile(source.FilePath)
				case "own_evict_target":
					dw.EvictFile(target.FilePath)
				}
				idx := &Indexer{repoPrefix: "repo", graph: dw, resolver: resolver.New(dw)}
				o := installEditDeltaProvides(idx, base, key, nil)

				// When the first chained delta builds its provides rows.
				g.scans = 0
				got := o.rows()

				// Then it reuses the warm edges, not a below-chain scan.
				if g.scans != 0 {
					t.Errorf("pre-warmed chain ran %d below-chain provides scans, want 0", g.scans)
				}
				if !o.cached {
					t.Error("first chained delta missed the pre-warmed entry")
				}
				want := make(map[string][]*graph.Edge)
				for _, row := range scanProvidesRows(dw) {
					want[row.repo] = append(want[row.repo], row.edge)
				}
				wantCount := 1
				switch scenario {
				case "own_add":
					wantCount = 2
				case "own_evict", "own_evict_target":
					wantCount = 0
				}
				if len(want["repo"]) != wantCount {
					t.Fatalf("fixture precondition: scan has %d provides rows, want %d", len(want["repo"]), wantCount)
				}
				chainOverlaySame(t, "provides", renderChainEdgeMap(got), renderChainEdgeMap(want))
				if keys := providesKeptKeys(); len(keys) != 1 || keys[0] != key {
					t.Errorf("pre-warmed stack holds provides under %q, want one under the plain key", keys)
				}
			})
		}
	}
}

// A stack keeping its placed rows alone is reloaded once by a chained delta,
// then served complete, even when it has no provides edge.
func TestEditDeltaProvidesChainEntryUpgrade(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty_%t", empty), func(t *testing.T) {
			resetEditDeltaProvides()
			t.Cleanup(resetEditDeltaProvides)
			g := &providesScanGraph{Graph: graph.New()}
			if !empty {
				source := &graph.Node{ID: "repo/provider.ts::Module", Kind: graph.KindType,
					Name: "Module", FilePath: "repo/provider.ts", RepoPrefix: "repo"}
				g.AddBatch([]*graph.Node{source}, []*graph.Edge{{From: source.ID,
					To: graph.UnresolvedMarker + "Service", Kind: graph.EdgeProvides, FilePath: source.FilePath}})
			}
			layer := &providesChainLayer{OverlayLayer: graph.NewOverlayLayer(), generation: 1}
			dw := graph.NewDeltaWriter(graph.NewOverlaidViewWithLayer(g, layer), nil)
			dw.SetBaseProjectionCache(graph.NewBaseProjectionCache())
			dw.SetChainGenerations([]int64{1}, nil)
			if _, ok := dw.ChainSplitBase(); !ok {
				t.Fatal("fixture precondition: chain cannot split")
			}
			key := t.Name()
			// Given the rows-only entry a no-split fallback stores.
			storeEditDeltaProvides(key, scanProvidesRows(g))
			idx := &Indexer{repoPrefix: "repo", graph: dw, resolver: resolver.New(dw)}
			o := installEditDeltaProvides(idx, g, key, nil)

			// When a later chained delta can split, it loads the missing edges.
			g.scans = 0
			got := o.rows()
			if g.scans != 1 || o.cached {
				t.Errorf("rows-only entry: scans=%d cached=%t, want one scan and a miss", g.scans, o.cached)
			}
			want := make(map[string][]*graph.Edge)
			for _, row := range scanProvidesRows(dw) {
				want[row.repo] = append(want[row.repo], row.edge)
			}
			if !empty && len(want["repo"]) != 1 {
				t.Fatal("fixture precondition: scan has no provides row")
			}
			chainOverlaySame(t, "upgraded provides", renderChainEdgeMap(got), renderChainEdgeMap(want))

			// Then even an empty edge set is complete and needs no reload.
			g.scans = 0
			got = o.rows()
			if g.scans != 0 || !o.cached {
				t.Errorf("complete entry: scans=%d cached=%t, want no scan and a hit", g.scans, o.cached)
			}
			chainOverlaySame(t, "reused provides", renderChainEdgeMap(got), renderChainEdgeMap(want))
			if stack, _ := cachedEditDeltaProvides(key); !stack.complete() {
				t.Error("the upgraded stack's provides rows are not complete")
			}
			if keys := providesKeptKeys(); len(keys) != 1 || keys[0] != key {
				t.Errorf("upgraded stack holds provides under %q, want one under the plain key", keys)
			}
		})
	}
}

// providesKeptRows is the stack's kept provides rows.
func providesKeptRows(key string) ([]providesRow, bool) {
	stack, ok := cachedEditDeltaProvides(key)
	return stack.rows, ok
}

func placedProvidesRows(rows []providesRow) []providesRow {
	var out []providesRow
	for _, row := range rows {
		if row.repo != "" {
			out = append(out, row)
		}
	}
	return out
}

// providesKeptKeys lists the stacks that keep provides rows.
func providesKeptKeys() []string {
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	var keys []string
	for key, entry := range editDeltaStackReg.byKey {
		if entry.hasProvides {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}
