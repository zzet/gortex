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
// The next receiver carries graph.CoReceiverSplitMeta when the row bound
// through its receiver type (#3591).
// A call that is still open keeps the whole list on its one row.
func splitCoReceivers(pre, bound *graph.Edge) (coReceiverCall, bool) {
	entries := graph.CoReceivers(pre)
	if len(entries) == 0 || bound == nil || graph.IsUnresolvedTarget(bound.To) {
		return coReceiverCall{}, false
	}
	if meta, had := graph.WithoutCoReceiverMeta(bound.Meta); had {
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
	if graph.BoundByReceiverType(bound) {
		graph.MarkCoReceiverSplit(&next)
	}
	return coReceiverCall{parent: graph.EdgeIdentityFor(bound), call: &next}, true
}

// resolveMergedEdge is resolveEdge for a call that may carry the other
// receivers of its line (graph.CoReceiversMeta). When the call stays open,
// the listed receivers are tried in order: the first that binds takes the
// row, and the call it stood in for goes to the head of the list, so the
// split hands the open slot back to it with the others. A survivor that
// cannot bind (a library type, say) then hides no receiver that can. pre is
// the edge as it was before the call that bound, for splitCoReceivers.
func (r *Resolver) resolveMergedEdge(e *graph.Edge, stats *ResolveStats) (pre graph.Edge, oldTo string, changed bool) {
	pre = *e
	oldTo, changed = r.resolveEdge(e, stats)
	if graph.CoReceiverSplit(e) && !graph.IsUnresolvedTarget(e.To) {
		// Bound, the call matches one alone on its line.
		meta, _ := graph.WithoutCoReceiverMeta(e.Meta)
		e.Meta = meta
	}
	entries := graph.CoReceivers(&pre)
	if len(entries) == 0 || !graph.IsUnresolvedTarget(e.To) {
		return pre, oldTo, changed
	}
	own := maps.Clone(pre.Meta)
	delete(own, graph.CoReceiversMeta)
	for k, entry := range entries {
		rest := make([]map[string]any, 0, len(entries))
		rest = append(rest, own)
		rest = append(rest, entries[:k]...)
		rest = append(rest, entries[k+1:]...)
		try := pre
		try.Meta = maps.Clone(entry)
		if try.Meta == nil {
			try.Meta = make(map[string]any, 1)
		}
		try.Meta[graph.CoReceiversMeta] = rest
		tried := try
		var unresolved int
		if stats != nil {
			unresolved = stats.Unresolved
		}
		if _, bound := r.resolveEdge(&try, stats); bound && !graph.IsUnresolvedTarget(try.To) {
			*e = try
			return tried, oldTo, true
		}
		if stats != nil {
			stats.Unresolved = unresolved
		}
	}
	return pre, oldTo, changed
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
			oldKind := edge.Kind
			pre, oldTo, changed := r.resolveMergedEdge(edge, stats)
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

// dropCoReceiversOnceBound drops the merged list and the split mark from e
// if it bound.
func dropCoReceiversOnceBound(e *graph.Edge) {
	if graph.IsUnresolvedTarget(e.To) {
		return
	}
	if meta, had := graph.WithoutCoReceiverMeta(e.Meta); had {
		e.Meta = meta
	}
}

// receiverShapes returns e's incremental shape and one per merged receiver,
// so an open row carrying graph.CoReceiversMeta counts as one shape per
// receiver (#3018).
func (r *Resolver) receiverShapes(e *graph.Edge) []string {
	shapes := []string{r.edgeShape(e)}
	for _, entry := range graph.CoReceivers(e) {
		c := *e
		c.Meta = entry
		shapes = append(shapes, r.edgeShape(&c))
	}
	return shapes
}
