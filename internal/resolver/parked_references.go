package resolver

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A save parks the references into a file it reads again: they wait under the bare
// name of their target, which they remember (graph.StashRestubProvenance), until
// the pass over the waiting references has linked them again.

// outlivesRefusal reports whether e is looked at even if too many references wait for
// the names of a save: if a target that it had is back, and for Rust also if this save
// or an earlier one has parked it. It can have moved, and no name alone tells.
func outlivesRefusal(e *graph.Edge, back map[string]*graph.Node) bool {
	return graph.LastLink(e).ID != "" && strings.HasSuffix(e.FilePath, ".rs") ||
		slices.ContainsFunc(graph.FormerTargets(e), func(link graph.FormerTarget) bool { return back[link.ID] != nil })
}

// parkedReferences returns the references of rows that outlive a refusal, name by
// name and the rarest first, so that a common name does not take the others with
// it. The limit of a pass holds for them too: over is how many stay parked for it.
func parkedReferences(g graph.Store, rows map[string][]*graph.Edge) (parked map[string][]*graph.Edge, over int) {
	former := make(map[string]struct{})
	for _, edges := range rows {
		for _, e := range edges {
			for _, link := range graph.FormerTargets(e) {
				former[link.ID] = struct{}{}
			}
		}
	}
	var back map[string]*graph.Node
	if len(former) > 0 {
		back = g.GetNodesByIDs(slices.Sorted(maps.Keys(former)))
	}
	parked = make(map[string][]*graph.Edge)
	for key, edges := range rows {
		for _, e := range edges {
			if outlivesRefusal(e, back) {
				parked[key] = append(parked[key], e)
			}
		}
	}
	left := graph.MaxIncomingSourceCandidateRows
	for _, key := range slices.SortedFunc(maps.Keys(parked), func(a, b string) int {
		return cmp.Or(len(parked[a])-len(parked[b]), strings.Compare(a, b))
	}) {
		if left -= len(parked[key]); left < 0 {
			over += len(parked[key])
			delete(parked, key)
		}
	}
	return parked, over
}

// admitWaitingLocked reads the references that wait under keys. If they are more
// than a pass may look at, it says so and returns only the parked ones and those that
// name something in declared, which the save has newly declared. In a pass that resolves
// a refused leg in pages, these come first, and the pages come to the others.
func (r *Resolver) admitWaitingLocked(leg string, keys []string, declared []newDeclaration, stats *ResolveStats) (rows map[string][]*graph.Edge, refused bool) {
	var all map[string][]*graph.Edge
	rows, fact, err := graph.AdmitIncomingRowsBounded(context.Background(), func(keys []string) map[string][]*graph.Edge {
		all = r.graph.GetInEdgesByNodeIDs(keys)
		return all
	}, keys, nil)
	recordIncomingAdmission(stats, keys, fact, err)
	if err == nil {
		return rows, false
	}
	paged := stats.pageIncoming && fact.Refused // finishIncomingLeg comes to the others
	if !paged {
		logIncomingAdmissionRefusal(r.logger, leg, len(keys), fact, err)
	} else if stats.incomingOverflow == nil {
		stats.incomingOverflow = &incomingOverflow{parked: parkedRows(keys, all), carry: r.incomingCarried}
	}
	rows, over := parkedReferences(r.graph, all)
	if over > 0 && !paged {
		r.logger.Warn("resolver: parked references are over the limit too",
			zap.String("leg", leg), zap.Int("stay_parked", over))
	}
	if names := addUsesOfNew(r.graph, rows, all, declared); len(names) > 0 && !paged {
		r.logger.Warn("resolver: uses of new declarations are over the limit too",
			zap.String("leg", leg), zap.Int("names", len(names)), zap.Strings("rarest", names[:min(len(names), 10)]))
	}
	return rows, true
}

// admitParked gives a frontier that was refused the references that a save has
// parked, and those that name what it has newly declared; before is what the
// files declared until then. It reads only names whose declarations the save has
// changed: it parks nothing under another one, and a save that changes no declaration
// reads nothing.
func (f *incrementalFileFrontier) admitParked(g graph.Store, before map[string]DeclarationSurface) {
	if f.incomingRefusal == nil {
		return
	}
	keys := slices.DeleteFunc(slices.Clone(f.stubKeys), f.carry.carried)
	if len(keys) == 0 {
		return
	}
	rows := g.GetInEdgesByNodeIDs(keys)
	parked, _ := parkedReferences(g, rows)
	f.declared = newDeclarationsOf(f.paths, f.nodesByFile, before)
	addUsesOfNew(g, parked, rows, f.declared)
	for _, key := range keys {
		f.pending = append(f.pending, parked[key]...)
	}
	if len(parked) > 0 {
		f.parkedKeys = nil // the pass reads all names again, and is refused again
	}
}
