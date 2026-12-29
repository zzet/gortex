//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type allEdgesCountingReader struct {
	graph.Reader
	allEdges int
}

func (r *allEdgesCountingReader) AllEdges() []*graph.Edge {
	r.allEdges++
	return r.Reader.AllEdges()
}

// A bound session's edge count reads its own nodes' adjacency, across more
// than one batch, and agrees with the whole-store scan it replaces.
func TestCountEdgesWithinMatchesScopedScanWithoutAllEdges(t *testing.T) {
	g := graph.New()
	inScope := map[string]bool{}
	for i := range scopedEdgeCountBatch + 300 {
		id := fmt.Sprintf("a/f.go::N%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, RepoPrefix: "a"})
		inScope[id] = true
		if i > 0 {
			g.AddEdge(&graph.Edge{From: id, To: fmt.Sprintf("a/f.go::N%d", i-1), Kind: graph.EdgeCalls})
		}
	}
	for i := range 50 {
		id := fmt.Sprintf("b/f.go::M%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, RepoPrefix: "b"})
		g.AddEdge(&graph.Edge{From: id, To: "a/f.go::N0", Kind: graph.EdgeCalls})
		g.AddEdge(&graph.Edge{From: "a/f.go::N1", To: id, Kind: graph.EdgeReferences})
	}
	want := 0
	for _, e := range g.AllEdges() {
		if inScope[e.From] && inScope[e.To] {
			want++
		}
	}
	r := &allEdgesCountingReader{Reader: g}
	require.Equal(t, want, countEdgesWithin(r, inScope))
	require.Zero(t, r.allEdges, "a bound count must not scan every edge")
	require.Equal(t, g.EdgeCount(), countEdgesWithin(r, nil))
	require.Zero(t, r.allEdges)
}

// adjacencyCountingStore counts the reads that load edges.
type adjacencyCountingStore struct {
	*store_sqlite.Store
	reads int
}

func (r *adjacencyCountingStore) BindReadContext(context.Context) graph.Reader { return r }

func (r *adjacencyCountingStore) GetInEdges(id string) []*graph.Edge {
	r.reads++
	return r.Store.GetInEdges(id)
}

func (r *adjacencyCountingStore) GetOutEdges(id string) []*graph.Edge {
	r.reads++
	return r.Store.GetOutEdges(id)
}

func (r *adjacencyCountingStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	r.reads++
	return r.Store.GetInEdgesByNodeIDs(ids)
}

func (r *adjacencyCountingStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	r.reads++
	return r.Store.GetOutEdgesByNodeIDs(ids)
}

// The request reader hides contract edges. The entry points and the edge total
// it gives in batches are the ones a walk of its edges, node by node, gives.
func TestBatchedEdgeCountsMatchTheRequestReadersEdges(t *testing.T) {
	store := openContractCoreCapStore(t)
	fn := func(id string) *graph.Node {
		return &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "a.go"}
	}
	nodes := []*graph.Node{
		fn("main"), fn("helper"), fn("bean"), fn("handler"), fn("onlyHidden"), fn("recursive"),
		{ID: "contract", Kind: graph.KindContract},
		{ID: "config", Kind: graph.KindConfigKey},
		{ID: "table", Kind: graph.KindTable},
	}
	edges := []*graph.Edge{
		{From: "main", To: "helper", Kind: graph.EdgeCalls},
		{From: "main", To: "table", Kind: graph.EdgeProvides},
		{From: "main", To: "contract", Kind: graph.EdgeProvides},
		{From: "main", To: "config", Kind: graph.EdgeReadsConfig},
		{From: "helper", To: "bean", Kind: graph.EdgeCalls, Meta: map[string]any{"via": "spring.Bean"}},
		{From: "bean", To: "helper", Kind: graph.EdgeCalls},
		{From: "contract", To: "handler", Kind: graph.EdgeHandlesRoute},
		{From: "contract", To: "handler", Kind: graph.EdgeCalls},
		{From: "handler", To: "helper", Kind: graph.EdgeCalls},
		{From: "onlyHidden", To: "contract", Kind: graph.EdgeConsumes},
		{From: "recursive", To: "recursive", Kind: graph.EdgeCalls},
	}
	for i := range scopedEdgeCountBatch + 50 {
		id := fmt.Sprintf("filler%04d", i)
		nodes = append(nodes, fn(id))
		edges = append(edges, &graph.Edge{From: "main", To: id, Kind: graph.EdgeCalls})
	}
	store.AddBatch(nodes, edges)
	everything := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		everything[n.ID] = true
	}
	some := map[string]bool{"main": true, "helper": true, "handler": true, "contract": true, "bean": false}

	for name, contractIDs := range map[string]map[string]bool{
		"kinds":      nil,
		"identities": {"contract": true, "config": true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := withContractCoreReadErrors(t.Context())
			spy := &adjacencyCountingStore{Store: store}
			batched := newContractCoreEdges(spy, ctx, contractIDs)
			walked := newContractCoreEdges(legacyOutlineReader{store}, ctx, contractIDs)
			require.NotEqual(t, store.EdgeCount(), countEdgesWithin(walked, everything), "the reader must hide some edges")

			for _, inScope := range []map[string]bool{everything, some} {
				var pool []*graph.Node
				want := map[string]int{}
				total := 0
				for id, in := range inScope {
					if !in {
						continue
					}
					for _, e := range walked.GetOutEdges(id) {
						if inScope[e.To] {
							total++
						}
					}
					n := store.GetNode(id)
					if n.Kind != graph.KindFunction {
						continue
					}
					pool = append(pool, n)
					if out := len(walked.GetOutEdges(id)); out > 0 && len(walked.GetInEdges(id)) == 0 {
						want[id] = out
					}
				}
				for reader, r := range map[string]graph.Reader{"batched": batched, "walked": walked} {
					require.Equal(t, total, countEdgesWithin(r, inScope), reader)
					got := map[string]int{}
					for _, e := range rankEntryPoints(r, pool, len(pool)) {
						got[e.node.ID] = e.fanOut
					}
					require.Equal(t, want, got, reader)
				}
			}
			entries := architectureEntryPoints(nil, nil, batched, 10)
			require.Equal(t, architectureEntryPoints(nil, nil, walked, 10), entries)
			require.Equal(t, architectureEntryPoints(nodes, everything, walked, 10), architectureEntryPoints(nodes, everything, batched, 10))
			require.Equal(t, wakeupEntryPoints(walked, 10), wakeupEntryPoints(batched, 10))
			require.Len(t, entries, 3)
			require.Equal(t, "main", entries[0]["id"])
			require.Equal(t, scopedEdgeCountBatch+52, entries[0]["fan_out"])
			require.NoError(t, contractCoreReadError(ctx))
			require.Zero(t, spy.reads, "the counts must not load edges")
		})
	}
}

// The request reader has no cross-repository aggregate either. The rollup then
// reads the few edges of these kinds, not every edge in the store.
func TestArchitectureCrossRepoReadsOnlyItsKinds(t *testing.T) {
	store := openContractCoreCapStore(t)
	nodes := []*graph.Node{
		{ID: "a/x", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b/y", Kind: graph.KindFunction, RepoPrefix: "b"},
		{ID: "b/T", Kind: graph.KindType, RepoPrefix: "b"},
		{ID: "a/contract", Kind: graph.KindContract, RepoPrefix: "a"},
	}
	store.AddBatch(nodes, []*graph.Edge{
		{From: "a/x", To: "b/y", Kind: graph.EdgeCalls},
		{From: "a/x", To: "b/y", Kind: graph.EdgeCrossRepoCalls, Line: 1},
		{From: "a/x", To: "b/y", Kind: graph.EdgeCrossRepoCalls, Line: 2},
		{From: "a/x", To: "b/T", Kind: graph.EdgeCrossRepoImplements},
		{From: "a/x", To: "b/T", Kind: graph.EdgeCrossRepoExtends},
		{From: "b/y", To: "a/x", Kind: graph.EdgeCrossRepoMotivates},
		{From: "a/contract", To: "b/y", Kind: graph.EdgeCrossRepoCalls},
		{From: "a/x", To: "b/missing", Kind: graph.EdgeCrossRepoCalls},
	})
	r := &allEdgesCountingReader{Reader: newContractCoreEdges(store, withContractCoreReadErrors(t.Context()), nil)}
	require.Equal(t, []crossRepoRow{
		{Kind: string(graph.EdgeCrossRepoCalls), FromRepo: "a", ToRepo: "b", Count: 2},
		{Kind: string(graph.EdgeCrossRepoExtends), FromRepo: "a", ToRepo: "b", Count: 1},
		{Kind: string(graph.EdgeCrossRepoImplements), FromRepo: "a", ToRepo: "b", Count: 1},
		{Kind: string(graph.EdgeCrossRepoMotivates), FromRepo: "b", ToRepo: "a", Count: 1},
	}, architectureCrossRepo(r))
	require.Zero(t, r.allEdges)
}

// failingCounterStore is a store whose batched counts fail.
type failingCounterStore struct{ *store_sqlite.Store }

func (r failingCounterStore) BindReadContext(context.Context) graph.Reader { return r }

func (failingCounterStore) CountEdgesAmong([]string, graph.OutlineEdgeFilter) (int, error) {
	return 0, errors.New("count failed")
}

func (failingCounterStore) EntryPointFanOuts([]string, graph.OutlineEdgeFilter) (map[string]int, error) {
	return nil, errors.New("count failed")
}

// Prompts and resources have nowhere to record a read error. A count that fails
// must not reach them as a graph without edges, so the edges are read instead.
func TestFailedEdgeCountsReadTheEdges(t *testing.T) {
	store := openContractCoreCapStore(t)
	nodes := []*graph.Node{{ID: "main", Kind: graph.KindFunction}, {ID: "helper", Kind: graph.KindFunction}}
	store.AddBatch(nodes, []*graph.Edge{{From: "main", To: "helper", Kind: graph.EdgeCalls}})
	failing := failingCounterStore{store}
	for name, g := range map[string]graph.Reader{
		"bare store":     failing,
		"request reader": newContractCoreEdges(failing, t.Context(), nil),
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, 1, countEdgesWithin(g, map[string]bool{"main": true, "helper": true}))
			require.Equal(t, []entryPoint{{node: nodes[0], fanOut: 1}}, rankEntryPoints(g, nodes, 10))
		})
	}
}

// A call that ended reads nothing more.
func TestAbandonedEdgeCountsDoNotReadTheEdges(t *testing.T) {
	store := openContractCoreCapStore(t)
	nodes := []*graph.Node{{ID: "main", Kind: graph.KindFunction}, {ID: "helper", Kind: graph.KindFunction}}
	store.AddBatch(nodes, []*graph.Edge{{From: "main", To: "helper", Kind: graph.EdgeCalls}})
	for name, call := range map[string]func(graph.Reader){
		"total":        func(g graph.Reader) { countEdgesWithin(g, map[string]bool{"main": true, "helper": true}) },
		"entry points": func(g graph.Reader) { rankEntryPoints(g, nodes, 10) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(withContractCoreReadErrors(t.Context()))
			cancel()
			spy := &failingAdjacencyStore{adjacencyCountingStore{Store: store}}
			call(newContractCoreEdges(spy, ctx, nil))
			require.Zero(t, spy.reads)
			require.Error(t, contractCoreReadError(ctx))

			// A store bound to the call has no context to ask here.
			call(spy)
			require.Zero(t, spy.reads)
		})
	}
}

// failingAdjacencyStore counts the edge reads after its counts have failed.
type failingAdjacencyStore struct{ adjacencyCountingStore }

func (r *failingAdjacencyStore) BindReadContext(context.Context) graph.Reader { return r }

func (*failingAdjacencyStore) CountEdgesAmong([]string, graph.OutlineEdgeFilter) (int, error) {
	return 0, context.Canceled
}

func (*failingAdjacencyStore) EntryPointFanOuts([]string, graph.OutlineEdgeFilter) (map[string]int, error) {
	return nil, context.Canceled
}
