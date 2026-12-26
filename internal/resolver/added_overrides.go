package resolver

import (
	"context"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// parkOverriddenCalls parks the calls that the save gives a nearer method, so that the
// pass decides them again. They went to a parent of their receiver's type, and now the
// type itself or a parent on the way declares the method too. Such a call isn't open, so
// nothing else in the pass looks at it.
func (r *Resolver) parkOverriddenCalls(frontier *incrementalFileFrontier, stats *ResolveStats) {
	defer r.clearLookupCache()
	added, overridden := r.addedOverrides(frontier)
	if len(overridden) == 0 {
		return
	}
	ids := slices.Sorted(maps.Keys(overridden))
	calls, fact, err := graph.AdmitIncomingRowsBounded(context.Background(), func(ids []string) map[string][]*graph.Edge {
		return graph.InEdgesByNodeIDsOfKinds(r.graph, ids, []graph.EdgeKind{graph.EdgeCalls})
	}, ids, nil)
	if err != nil {
		logIncomingAdmissionRefusal(r.logger, "overridden methods", len(ids), fact, err)
		return
	}
	var callers []string
	for _, id := range ids {
		for _, e := range calls[id] {
			callers = append(callers, e.From)
		}
	}
	r.nodeByID = r.graph.GetNodesByIDs(callers)
	var parked []graph.EdgeReindex
	nearest := make(map[[2]string]*graph.Node) // by the receiver's type and the method's name
	for _, id := range ids {
		name, owner := overridden[id].Name, nodeReceiverType(overridden[id])
		for _, e := range calls[id] {
			receiver := edgeReceiverType(e)
			if caller := r.nodeByID[e.From]; receiver == "" && caller != nil && e.Meta["resolution"] == "scope" {
				receiver = callerEnclosingClass(caller)
			}
			if receiver == "" || receiver == owner {
				continue
			}
			class := r.typeNear(e, receiver, e.FilePath)
			if class == nil {
				continue
			}
			key := [2]string{class.ID, name}
			method, known := nearest[key]
			if !known {
				candidates := r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e)
				if method = r.methodDeclaredBy(r.partsOf(e, class), candidates); method == nil {
					method = r.inheritedMethod(e, receiver, candidates)
				}
				nearest[key] = method
			}
			if method == nil || !added[[2]string{nodeReceiverType(method), name}] {
				continue
			}
			// Of a call in a saved file, the pass has read its own copy already.
			if i := slices.IndexFunc(frontier.outByNode[e.From], func(own *graph.Edge) bool {
				return own.Kind == e.Kind && own.To == id && own.FilePath == e.FilePath && own.Line == e.Line
			}); i >= 0 {
				e = frontier.outByNode[e.From][i]
			}
			graph.StashRestubProvenance(e)
			if !slices.ContainsFunc(graph.FormerTargets(e), func(link graph.FormerTarget) bool { return link.ID == method.ID }) {
				delete(e.Meta, graph.FormerTargetMeta) // it would go back to that older target
			}
			e.To = graph.UnresolvedMarker + "*." + name
			parked = append(parked, graph.EdgeReindex{Edge: e, OldTo: id, OldKind: e.Kind})
		}
	}
	if len(parked) == 0 {
		return
	}
	r.applyIncrementalReindexesLocked(parked, nil, stats)
	for _, move := range parked {
		frontier.pending = append(frontier.pending, move.Edge)
		if frontier.parkedKeys != nil && !slices.Contains(frontier.parkedKeys, move.Edge.To) {
			frontier.parkedKeys = append(frontier.parkedKeys, move.Edge.To)
		}
	}
}

// addedOverrides returns what the save has added to types that inherited a method of
// the name until now, by type and name, and the methods that they inherited, each with
// its overloads. Of a file whose earlier declarations aren't known, all count as added.
func (r *Resolver) addedOverrides(frontier *incrementalFileFrontier) (added map[[2]string]bool, overridden map[string]*graph.Node) {
	added, overridden = make(map[[2]string]bool), make(map[string]*graph.Node)
	for _, file := range frontier.paths {
		before := r.priorDeclarations[file]
		for _, n := range frontier.nodesByFile[file] {
			if n == nil || n.Kind != graph.KindMethod || nodeReceiverType(n) == "" ||
				before.declares(graph.UnresolvedMarker+n.Name, n.ID) {
				continue
			}
			at := &graph.Edge{From: n.ID, FilePath: n.FilePath, Kind: graph.EdgeCalls}
			class := r.typeNear(at, nodeReceiverType(n), n.FilePath)
			if class == nil || !slices.ContainsFunc(r.partsOf(at, class), func(part *graph.Node) bool { return len(r.parentTypes(at, part)) > 0 }) {
				continue
			}
			candidates := r.cachedFindNodesByNameInRepoForEdge(n.Name, r.callerRepoPrefix(at), at)
			inherited := r.inheritedMethod(at, class.Name, candidates)
			if inherited == nil {
				continue
			}
			added[[2]string{class.Name, n.Name}] = true
			for _, c := range candidates {
				if c.Kind == graph.KindMethod && nodeReceiverType(c) == nodeReceiverType(inherited) && r.dirFor(c.FilePath) == r.dirFor(inherited.FilePath) {
					overridden[c.ID] = c
				}
			}
		}
	}
	return added, overridden
}
