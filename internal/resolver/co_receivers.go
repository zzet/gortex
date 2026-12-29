package resolver

import (
	"maps"

	"github.com/zzet/gortex/internal/graph"
)

// coReceiverCall is the next receiver of a merged call (graph.CoReceiversMeta)
// whose row just bound, with the bound row it splits from.
type coReceiverCall struct {
	parent graph.EdgeIdentity
	call   *graph.Edge
}

// splitCoReceivers runs once a merged open call bound: bound is the edge after
// resolution, pre the same edge before it. It drops the list from the bound
// row, which then matches an index without the merge, and returns the next
// receiver as an open call for the slot the row left: same caller, file, line
// and placeholder, that receiver's own metadata, and the rest of the list.
// A call that is still open keeps the whole list on its one row.
func splitCoReceivers(pre, bound *graph.Edge) (coReceiverCall, bool) {
	entries := graph.CoReceivers(pre)
	if len(entries) == 0 || bound == nil || graph.IsUnresolvedTarget(bound.To) {
		return coReceiverCall{}, false
	}
	if _, ok := bound.Meta[graph.CoReceiversMeta]; ok {
		meta := maps.Clone(bound.Meta)
		delete(meta, graph.CoReceiversMeta)
		bound.Meta = meta
	}
	next := *pre
	meta := maps.Clone(entries[0])
	if meta == nil {
		meta = make(map[string]any, 1)
	}
	if len(entries) > 1 {
		meta[graph.CoReceiversMeta] = entries[1:]
	}
	next.Meta = meta
	return coReceiverCall{parent: graph.EdgeIdentityFor(bound), call: &next}, true
}

// resolveCoReceiverCallsLocked adds each next receiver's open call and
// resolves it like any other reference, so the reindex and the cross-package
// guard treat it as they would in an index without the merge. A call is added
// only while the row it splits from is still bound: a guard revert, or an
// edit while a full pass yielded, puts the open slot back in use. One that
// binds hands the slot to the receiver after it; one that stays open keeps
// the rest of the list. Dataflow from the placeholder stays with the first
// row that bound (#3018).
func (r *Resolver) resolveCoReceiverCallsLocked(calls []coReceiverCall, stats *ResolveStats) {
	for len(calls) > 0 && !stats.WriteRefused {
		calls = r.liveCoReceiverCalls(calls)
		if len(calls) == 0 {
			return
		}
		added := make([]*graph.Edge, 0, len(calls))
		for _, c := range calls {
			added = append(added, c.call)
		}
		r.graph.AddBatch(nil, added)
		var batch []graph.EdgeReindex
		var jobs []reindexJob
		var next []coReceiverCall
		for _, edge := range added {
			pre := *edge
			oldKind := edge.Kind
			oldTo, changed := r.resolveEdge(edge, stats)
			if !changed {
				continue
			}
			if c, ok := splitCoReceivers(&pre, edge); ok {
				next = append(next, c)
			}
			batch = append(batch, graph.EdgeReindex{Edge: edge, OldTo: oldTo, OldKind: oldKind})
			jobs = append(jobs, reindexJob{
				edge:       edge,
				oldTo:      oldTo,
				oldKind:    oldKind,
				newTo:      edge.To,
				kind:       edge.Kind,
				confidence: edge.Confidence,
				origin:     edge.Origin,
			})
		}
		// The placeholder's dataflow edges belong to the row that bound
		// first; the full pass moves them after its pages, so a receiver
		// split off here must not take them first.
		r.applyReindexesLocked(batch, jobs, stats, false)
		calls = next
	}
}

// liveCoReceiverCalls keeps the calls whose parent row is still bound.
func (r *Resolver) liveCoReceiverCalls(calls []coReceiverCall) []coReceiverCall {
	finder, ok := r.graph.(graph.EdgeIdentityBatchFinder)
	if !ok {
		return calls
	}
	ids := make([]graph.EdgeIdentity, 0, len(calls))
	for _, c := range calls {
		ids = append(ids, c.parent)
	}
	found := finder.FindEdgesByIdentities(ids)
	live := calls[:0:0]
	for _, c := range calls {
		if _, ok := found[c.parent]; ok {
			live = append(live, c)
		}
	}
	return live
}

// dropCoReceiversOnceBound drops the merged list from e if it bound.
func dropCoReceiversOnceBound(e *graph.Edge) {
	if graph.IsUnresolvedTarget(e.To) {
		return
	}
	if _, ok := e.Meta[graph.CoReceiversMeta]; ok {
		meta := maps.Clone(e.Meta)
		delete(meta, graph.CoReceiversMeta)
		e.Meta = meta
	}
}
