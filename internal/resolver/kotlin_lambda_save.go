package resolver

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// admitKotlinLambdaCalls adds the calls in lambdas to the pass that the save can give
// another receiver or another target. That of a call in `module { single { } }` is
// decided by what `module` takes, by the alias in its parameter, and by what else is
// called `single`, so neither the call nor its target needs to be in a saved file.
func (r *Resolver) admitKotlinLambdaCalls(frontier *incrementalFileFrontier, stats *ResolveStats) {
	changed := r.changedKotlinNames(frontier) // the name of each changed stub key
	if len(changed) == 0 {
		return
	}
	r.nodeByID = make(map[string]*graph.Node)
	defer r.clearLookupCache()
	functions, ok := r.kotlinFunctionsWithAlias(changed)
	if !ok {
		return
	}
	maps.Copy(changed, functions)
	names := slices.Compact(slices.Sorted(maps.Values(changed)))
	keys := slices.Sorted(maps.Keys(changed))
	for _, nodes := range r.graph.FindNodesByNames(names) {
		for _, n := range nodes {
			if n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) && n.Language == "kotlin" {
				keys = append(keys, n.ID)
			}
		}
	}
	in, ok := r.admitIncoming("calls in lambdas", keys, graph.EdgeCalls)
	if !ok {
		return
	}
	var admitted []*graph.Edge
	callers := make(map[string]bool)
	for _, key := range slices.Compact(slices.Sorted(maps.Keys(in))) {
		for _, e := range in[key] {
			if !isKotlinFile(e.FilePath) {
				continue
			}
			callers[e.From] = true
			if e.Meta[graph.MetaKotlinLambdas] != nil {
				admitted = append(admitted, e)
			}
		}
	}
	decides := func(lambda graph.KotlinLambda) bool {
		_, found := slices.BinarySearch(names, lambda.Callee)
		return found
	}
	out := graph.OutEdgesByNodeIDsOfKinds(r.graph, slices.Sorted(maps.Keys(callers)), []graph.EdgeKind{graph.EdgeCalls})
	for _, id := range slices.Sorted(maps.Keys(out)) {
		for _, e := range out[id] {
			if slices.ContainsFunc(graph.KotlinLambdasOf(e), decides) {
				admitted = append(admitted, e)
			}
		}
	}
	r.admitAgain(frontier, admitted, stats)
}

// changedKotlinNames returns the stub keys of the functions and type aliases that the
// save adds to a Kotlin file, changes or removes, each with its name.
func (r *Resolver) changedKotlinNames(frontier *incrementalFileFrontier) map[string]string {
	changed := make(map[string]string)
	files := slices.Concat(frontier.paths, slices.Collect(maps.Keys(r.priorDeclarations))) // a deleted one has only the latter
	for _, file := range slices.Compact(slices.Sorted(slices.Values(files))) {
		if !isKotlinFile(file) {
			continue
		}
		before, now := r.priorDeclarations[file], DeclarationSurfaceOf(frontier.nodesByFile[file])
		for key := range before {
			if _, still := now[key]; !still {
				changed[key] = strings.TrimPrefix(graph.UnresolvedName(key), "*.")
			}
		}
		for _, n := range frontier.nodesByFile[file] {
			if n == nil || n.Kind != graph.KindFunction && n.Kind != graph.KindMethod && n.Meta[graph.MetaKotlinLambdaParams] == nil {
				continue
			}
			for _, key := range graph.UnresolvedNameCandidateIDs(n) {
				if before[key] != now[key] {
					changed[key] = n.Name
				}
			}
		}
	}
	return changed
}

// kotlinFunctionsWithAlias returns the functions that take a lambda through one of the
// changed type aliases, as changedKotlinNames does.
func (r *Resolver) kotlinFunctionsWithAlias(changed map[string]string) (map[string]string, bool) {
	keys := slices.Sorted(maps.Keys(changed))
	for _, nodes := range r.graph.FindNodesByNames(slices.Compact(slices.Sorted(maps.Values(changed)))) {
		for _, n := range nodes {
			if n != nil && n.Kind == graph.KindType && n.Meta[graph.MetaKotlinLambdaParams] != nil {
				keys = append(keys, n.ID)
			}
		}
	}
	in, ok := r.admitIncoming("aliases of lambdas", keys, graph.EdgeTypedAs)
	if !ok {
		return nil, false
	}
	var params []string
	for _, edges := range in {
		for _, e := range edges {
			if isKotlinFile(e.FilePath) {
				params = append(params, e.From)
			}
		}
	}
	var owners []string
	for _, edges := range graph.OutEdgesByNodeIDsOfKinds(r.graph, params, []graph.EdgeKind{graph.EdgeParamOf}) {
		for _, e := range edges {
			owners = append(owners, e.To)
		}
	}
	functions := make(map[string]string)
	for _, n := range r.graph.GetNodesByIDs(owners) {
		if n != nil && n.Meta[graph.MetaKotlinLambdaParams] != nil {
			for _, key := range graph.UnresolvedNameCandidateIDs(n) {
				functions[key] = n.Name
			}
		}
	}
	return functions, true
}

// admitIncoming reads the edges of a kind that go to ids. It is false if they are more
// than a save may read.
func (r *Resolver) admitIncoming(what string, ids []string, kind graph.EdgeKind) (map[string][]*graph.Edge, bool) {
	in, fact, err := graph.AdmitIncomingRowsBounded(context.Background(), func(ids []string) map[string][]*graph.Edge {
		return graph.InEdgesByNodeIDsOfKinds(r.graph, ids, []graph.EdgeKind{kind})
	}, ids, nil)
	if err != nil {
		logIncomingAdmissionRefusal(r.logger, what, len(ids), fact, err)
	}
	return in, err == nil
}

// admitAgain has the save decide calls again, and parks those that are linked. The
// names of these calls needn't have changed, so they don't go with the incoming ones.
func (r *Resolver) admitAgain(frontier *incrementalFileFrontier, calls []*graph.Edge, stats *ResolveStats) {
	seen := make(map[graph.EdgeIdentity]bool, len(frontier.pending))
	for _, e := range frontier.pending {
		seen[graph.EdgeIdentityFor(e)] = true
	}
	var parked []graph.EdgeReindex
	for _, e := range calls {
		if id := graph.EdgeIdentityFor(e); seen[id] {
			continue
		} else {
			seen[id] = true
		}
		if slices.Contains(frontier.paths, e.FilePath) {
			// The pass resolves the calls of a saved file anyway, but for those that
			// were open before.
			delete(r.incrementalSkip, r.edgeShape(e))
			if graph.IsUnresolvedTarget(e.To) {
				frontier.pending = append(frontier.pending, e)
			}
			continue
		}
		if !graph.IsUnresolvedTarget(e.To) {
			target := r.cachedGetNode(e.To)
			if target == nil {
				continue
			}
			was := e.To
			graph.StashRestubProvenance(e)
			delete(e.Meta, graph.FormerTargetMeta) // it would go back to that target
			e.To = graph.UnresolvedMarker + "*." + target.Name
			parked = append(parked, graph.EdgeReindex{Edge: e, OldTo: was, OldKind: e.Kind})
		}
		frontier.pending = append(frontier.pending, e)
		frontier.inLambdas = append(frontier.inLambdas, e)
	}
	r.applyIncrementalReindexesLocked(parked, nil, stats)
}

// resolveKotlinLambdaCallsLocked decides the calls of admitAgain. Caller holds r.mu.
func (r *Resolver) resolveKotlinLambdaCallsLocked(calls []*graph.Edge, stats *ResolveStats) {
	if len(calls) == 0 || stats.WriteRefused {
		return
	}
	byKey := make(map[string][]*graph.Edge)
	for _, e := range calls {
		byKey[e.To] = append(byKey[e.To], e)
	}
	carried := r.incomingCarried
	r.incomingCarried = nil // the same candidates, but another receiver
	defer func() { r.incomingCarried = carried }()
	r.resolveIncomingStubEdgesLocked(slices.Sorted(maps.Keys(byKey)), byKey, stats)
}

func isKotlinFile(file string) bool {
	ext := path.Ext(file)
	return ext == ".kt" || ext == ".kts"
}
