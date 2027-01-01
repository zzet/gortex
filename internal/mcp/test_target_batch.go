package mcp

import (
	"context"
	"maps"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// Share only the reads. GetCallers still runs separately for each seed, with
// its own visited set, depth, scope and node limit.
type testTargetWalk struct {
	engine   *query.Engine
	original *query.Engine
	lookup   func(string) *graph.Node
}

const (
	// Below 16 seeds the batched SQLite statements cost more than point reads.
	minTestTargetBatch = 16
	maxTestTargetBatch = 256
)

// Bound speculative work in proportion to the point reads it can save. This
// is a shared physical row budget across all hops, not a per-seed result cap.
func testTargetScanLimit(seeds int) int {
	return min(8*seeds, 512)
}

func newTestTargetWalk(ctx context.Context, engine *query.Engine, ids []string, depth int) testTargetWalk {
	walk := testTargetWalk{engine: engine, lookup: engine.GetSymbol}
	if len(ids) < minTestTargetBatch || len(ids) > maxTestTargetBatch || depth > changeTestDepth || ctx.Err() != nil {
		return walk
	}
	// Optimize the checked store's filtered admission path, not a bare
	// store's canonical BFS. Overlays and legacy readers keep their own walk.
	wrapped, ok := engine.Reader().(contractCoreWrapped)
	if !ok {
		return walk
	}
	r := wrapped.contractCore()
	if _, ok := r.Reader.(graph.FilteredBFSAdmissionReader); !ok {
		return walk
	}
	if _, ok := r.Reader.(graph.ImpactEdgeReader); !ok {
		return walk
	}
	nodes, err := r.GetNodesByIDsContext(ctx, ids)
	if err != nil {
		return walk
	}
	// Even when adjacency batching declines (e.g. all Rust or a hub),
	// don't point-read the same seeds again.
	walk.lookup = func(id string) *graph.Node { return nodes[id] }
	if depth <= 0 {
		depth = changeTestDepth
	}
	if snapshot := r.testTargetSnapshot(ctx, nodes, depth); snapshot != nil {
		walk.original, walk.engine = engine, engine.WithReader(snapshot)
	}
	return walk
}

func (w testTargetWalk) callers(id string, opts query.QueryOptions) *query.SubGraph {
	callers := w.engine.GetCallers(id, opts)
	// Batch order need not match point reads. Only at the cap can that
	// change membership; let the selected reader decide that seed's page.
	if callers.Truncated && w.original != nil {
		return w.original.GetCallers(id, opts)
	}
	return callers
}

// A partial batch at any hop invalidates the entire speculative snapshot.
// ReadImpactEdges charges even rows the SQLite decoder suppresses, and applies
// the core metadata and endpoint masks under the caller's phase deadline.
func (r *contractCoreEdges) testTargetSnapshot(ctx context.Context, nodes map[string]*graph.Node, depth int) graph.Reader {
	adj := make(map[string]graph.KindAdjacency)
	var frontier, load []string
	for id, node := range nodes {
		if node != nil && node.Language != "rust" {
			frontier = append(frontier, id)
			adj[id] = graph.KindAdjacency{}
		}
	}
	if len(frontier) < minTestTargetBatch {
		return nil
	}
	remaining := testTargetScanLimit(len(frontier))
	for hop := 0; hop < depth && len(frontier) != 0; hop++ {
		batch, err := graph.ReadImpactEdges(ctx, r, frontier, graph.ImpactEdgeQuery{
			Limit: remaining, ScanLimit: remaining, Unordered: true,
			Accept: func(k graph.EdgeKind) bool {
				return k == graph.EdgeCalls || k == graph.EdgeReferences || k == graph.EdgeMatches || (hop == 0 && k == graph.EdgeTests)
			},
		})
		if err != nil || batch.Truncated || ctx.Err() != nil {
			return nil
		}
		remaining -= batch.Scanned
		frontier = nil
		for id, edges := range batch.Rows {
			adj[id] = graph.KindAdjacency{Edges: edges, Total: len(edges)}
			for _, e := range edges {
				if _, known := nodes[e.From]; !known {
					nodes[e.From] = nil // hydrate once after the last hop
					load = append(load, e.From)
				}
				// GetTesters is direct only. Only caller edges extend the walk.
				if _, queued := adj[e.From]; !queued && e.Kind != graph.EdgeTests && hop+1 < depth {
					adj[e.From] = graph.KindAdjacency{}
					frontier = append(frontier, e.From)
				}
			}
		}
	}
	if len(load) != 0 {
		found, err := r.GetNodesByIDsContext(ctx, load)
		if err != nil {
			return nil
		}
		maps.Copy(nodes, found)
	}
	return graph.NewBFSAdmissionReader(graph.BFSAdmissionSnapshot{Nodes: nodes, Adjacency: adj}, nil, graph.DirectionBackward)
}
