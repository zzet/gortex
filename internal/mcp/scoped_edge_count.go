package mcp

import (
	"context"
	"errors"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// scopedEdgeCountBatch bounds one adjacency read while counting a bound
// session's edges.
const scopedEdgeCountBatch = 1024

// edgeCounterFor returns the batched edge counter of the reader's backend and
// the filter that gives it the edges the reader shows. The contract-core
// wrapper never offers the counter itself, since a caller could then count
// without its exclusions. An overlay has none.
//
// When a count fails, the callers read the edges instead: not every caller can
// report an error, and that read raises the store's own. A call that was given
// up is the exception (abandoned).
func edgeCounterFor(reader graph.Reader) (graph.FilteredEdgeCounter, graph.OutlineEdgeFilter, context.Context, bool) {
	if wrapped, ok := reader.(contractCoreWrapped); ok {
		core := wrapped.contractCore()
		counter, ok := graph.BindReadContext(core.Reader, core.ctx).(graph.FilteredEdgeCounter)
		return counter, core.deadCodeFilter(), core.ctx, ok
	}
	counter, ok := reader.(graph.FilteredEdgeCounter)
	return counter, graph.OutlineEdgeFilter{}, nil, ok
}

// abandoned reports, and records, that a count failed because its call ended.
// ctx is nil for a reader that isn't wrapped, which may still be bound to the
// call; then only the error tells.
func abandoned(ctx context.Context, err error) bool {
	ended := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if err == nil || !ended && (ctx == nil || ctx.Err() == nil) {
		return false
	}
	recordContractCoreReadError(ctx, err)
	return true
}

// countEdgesWithin counts the edges whose endpoints both lie in inScope, or
// every edge when inScope is nil. The backend counts them when it can; else a
// bound session reads only its own nodes' outgoing adjacency, a batch at a
// time, instead of every edge in the store.
func countEdgesWithin(g graph.Reader, inScope map[string]bool) int {
	if inScope == nil {
		return g.EdgeCount()
	}
	ids := make([]string, 0, len(inScope))
	for id, in := range inScope {
		if in {
			ids = append(ids, id)
		}
	}
	if counter, filter, ctx, ok := edgeCounterFor(g); ok {
		if total, err := counter.CountEdgesAmong(ids, filter); err == nil || abandoned(ctx, err) {
			return total
		}
	}
	total := 0
	for batch := range slices.Chunk(ids, scopedEdgeCountBatch) {
		for _, edges := range g.GetOutEdgesByNodeIDs(batch) {
			for _, edge := range edges {
				if edge != nil && inScope[edge.To] {
					total++
				}
			}
		}
	}
	return total
}

type entryPoint struct {
	node   *graph.Node
	fanOut int
}

// rankEntryPoints returns the top nodes of pool that have outgoing edges and no
// incoming one, those with the most outgoing edges first. The backend counts
// the edges when it can; an overlay has them read a batch at a time.
func rankEntryPoints(g graph.Reader, pool []*graph.Node, top int) []entryPoint {
	ids := make([]string, 0, len(pool))
	for _, n := range pool {
		ids = append(ids, n.ID)
	}
	var fanOuts map[string]int
	err := errors.ErrUnsupported
	if counter, filter, ctx, ok := edgeCounterFor(g); ok {
		if fanOuts, err = counter.EntryPointFanOuts(ids, filter); abandoned(ctx, err) {
			return nil
		}
	}
	if err != nil {
		fanOuts = make(map[string]int)
		for batch := range slices.Chunk(ids, scopedEdgeCountBatch) {
			in := g.GetInEdgesByNodeIDs(batch)
			roots := slices.DeleteFunc(batch, func(id string) bool { return len(in[id]) > 0 })
			for id, edges := range g.GetOutEdgesByNodeIDs(roots) {
				fanOuts[id] = len(edges)
			}
		}
	}
	entries := make([]entryPoint, 0, len(fanOuts))
	for _, n := range pool {
		if fanOut := fanOuts[n.ID]; fanOut > 0 {
			entries = append(entries, entryPoint{node: n, fanOut: fanOut})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].fanOut != entries[j].fanOut {
			return entries[i].fanOut > entries[j].fanOut
		}
		return entries[i].node.ID < entries[j].node.ID
	})
	return entries[:min(top, len(entries))]
}
