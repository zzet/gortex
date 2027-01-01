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
	r.nodeByID = make(map[string]*graph.Node)
	defer r.clearLookupCache()
	changed, types := r.changedKotlinNames(frontier)
	r.admitAgain(frontier, r.callsInKotlinLambdas(changed, types), stats)
}

// ParkKotlinLambdaCalls parks the calls of other files that lose what gives them their
// receiver when the files of nodes are deleted, and returns the files they are in. It
// has to run before that: nothing leads to these calls afterwards.
func (r *Resolver) ParkKotlinLambdaCalls(nodesByFile map[string][]*graph.Node) ([]string, error) {
	changed, types := make(map[string]string), make(map[string]string)
	for file, nodes := range nodesByFile {
		if isKotlinFile(file) {
			addKotlinNames(changed, types, nodes, nil, DeclarationSurfaceOf(nodes))
		}
	}
	if len(changed)+len(types) == 0 {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodeByID = make(map[string]*graph.Node)
	defer r.clearLookupCache()
	var parked []graph.EdgeReindex
	files := make(map[string]bool)
	for _, e := range r.callsInKotlinLambdas(changed, types) {
		if _, deleted := nodesByFile[e.FilePath]; deleted {
			continue
		}
		files[e.FilePath] = true
		if target := r.cachedGetNode(e.To); target == nil || nodesByFile[target.FilePath] != nil {
			continue // the deletion parks the calls of what it removes
		}
		if was := e.To; r.parkKotlinCall(e) {
			parked = append(parked, graph.EdgeReindex{Edge: e, OldTo: was, OldKind: e.Kind})
		}
	}
	stats := &ResolveStats{}
	r.applyIncrementalReindexesLocked(parked, nil, stats)
	return slices.Sorted(maps.Keys(files)), stats.bindingWriteError()
}

// callsInKotlinLambdas returns the calls in lambdas that can change with these functions
// and aliases, and with these types that come or go. Both are the names of their stub
// keys.
func (r *Resolver) callsInKotlinLambdas(changed, types map[string]string) []*graph.Edge {
	onTypes, ok := r.kotlinLambdasOnTypes(changed, types)
	if !ok || len(changed) == 0 && len(onTypes) == 0 {
		return nil
	}
	functions, ok := r.kotlinFunctionsWithAlias(changed)
	if !ok {
		return nil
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
		return nil
	}
	admitted := onTypes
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
	return admitted
}

// kotlinLambdasOnTypes adds the functions and aliases to changed that run a lambda on
// one of types or on a type below it, whose members can be inherited from a file that
// stays. It returns the calls in lambdas that name such a type themselves, as those in
// `Module().apply { }` do.
func (r *Resolver) kotlinLambdasOnTypes(changed, types map[string]string) ([]*graph.Edge, bool) {
	if len(types) == 0 {
		return nil, true
	}
	names := make(map[string]bool)
	ids := make(map[string]bool)
	for next := slices.Sorted(maps.Keys(types)); len(next) > 0; {
		for _, key := range next {
			if name := types[key]; name != "" {
				names[name] = true
			}
		}
		for _, nodes := range r.graph.FindNodesByNames(slices.Sorted(maps.Keys(names))) {
			for _, n := range nodes {
				if n != nil && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) && n.Language == "kotlin" && !ids[n.ID] {
					next = append(next, n.ID)
				}
			}
		}
		in, ok := r.admitIncoming("types below a type", next, graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes, graph.EdgeReferences)
		if !ok {
			return nil, false
		}
		for _, id := range next {
			ids[id] = true
		}
		next = nil
		var below []string
		for _, edges := range in {
			for _, e := range edges {
				if isKotlinFile(e.FilePath) && e.Meta["ref_context"] == graph.RefContextInherit && !ids[e.From] {
					below = append(below, e.From)
				}
			}
		}
		for _, n := range r.graph.GetNodesByIDs(below) {
			if n != nil && !names[n.Name] {
				names[n.Name] = true
				next = append(next, graph.UnresolvedNameCandidateIDs(n)...)
			}
		}
	}
	in, ok := r.admitIncoming("uses of a type", slices.Sorted(maps.Keys(ids)), graph.EdgeReferences, graph.EdgeTypedAs, graph.EdgeInstantiates)
	if !ok {
		return nil, false
	}
	users := make(map[string]bool)
	var params []string
	for _, edges := range in {
		for _, e := range edges {
			if isKotlinFile(e.FilePath) {
				users[e.From] = true
				if e.Kind == graph.EdgeTypedAs {
					params = append(params, e.From)
				}
			}
		}
	}
	for _, edges := range graph.OutEdgesByNodeIDsOfKinds(r.graph, params, []graph.EdgeKind{graph.EdgeParamOf}) {
		for _, e := range edges {
			users[e.To] = true
		}
	}
	for _, n := range r.graph.GetNodesByIDs(slices.Sorted(maps.Keys(users))) {
		if n != nil && n.Meta[graph.MetaKotlinLambdaParams] != nil {
			for _, key := range graph.UnresolvedNameCandidateIDs(n) {
				changed[key] = n.Name
			}
		}
	}
	named := func(typ string) bool { return names[typ[strings.LastIndexByte(typ, '.')+1:]] }
	var calls []*graph.Edge
	for _, edges := range graph.OutEdgesByNodeIDsOfKinds(r.graph, slices.Sorted(maps.Keys(users)), []graph.EdgeKind{graph.EdgeCalls}) {
		for _, e := range edges {
			if slices.ContainsFunc(graph.KotlinLambdasOf(e), func(l graph.KotlinLambda) bool { return named(l.On) || named(l.Receiver) }) {
				calls = append(calls, e)
			}
		}
	}
	return calls, true
}

// changedKotlinNames returns the stub keys of the functions and type aliases that the
// save adds to a Kotlin file, changes or removes, each with its name, and those of the
// types that it adds or removes.
func (r *Resolver) changedKotlinNames(frontier *incrementalFileFrontier) (changed, types map[string]string) {
	changed, types = make(map[string]string), make(map[string]string)
	files := slices.Concat(frontier.paths, slices.Collect(maps.Keys(r.priorDeclarations))) // a deleted one has only the latter
	for _, file := range slices.Compact(slices.Sorted(slices.Values(files))) {
		if !isKotlinFile(file) {
			continue
		}
		before, now := r.priorDeclarations[file], DeclarationSurfaceOf(frontier.nodesByFile[file])
		for key := range before {
			if _, still := now[key]; !still {
				name := strings.TrimPrefix(graph.UnresolvedName(key), "*.")
				changed[key], types[key] = name, name
			}
		}
		addKotlinNames(changed, types, frontier.nodesByFile[file], before, now)
	}
	return changed, types
}

// addKotlinNames adds the stub keys of the nodes that differ between before and now.
func addKotlinNames(changed, types map[string]string, nodes []*graph.Node, before, now DeclarationSurface) {
	for _, n := range nodes {
		if n == nil {
			continue
		}
		typ := n.Kind == graph.KindType || n.Kind == graph.KindInterface
		named := n.Kind == graph.KindFunction || n.Kind == graph.KindMethod || n.Meta[graph.MetaKotlinLambdaParams] != nil
		if !typ && !named {
			continue
		}
		for _, key := range graph.UnresolvedNameCandidateIDs(n) {
			if named && before[key] != now[key] {
				changed[key] = n.Name
			}
			if typ && before[key] == "" {
				types[key] = n.Name
			}
		}
	}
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

// admitIncoming reads the edges of these kinds that go to ids. It is false if they are more
// than a save may read.
func (r *Resolver) admitIncoming(what string, ids []string, kinds ...graph.EdgeKind) (map[string][]*graph.Edge, bool) {
	in, fact, err := graph.AdmitIncomingRowsBounded(context.Background(), func(ids []string) map[string][]*graph.Edge {
		return graph.InEdgesByNodeIDsOfKinds(r.graph, ids, kinds)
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
			was := e.To
			if !r.parkKotlinCall(e) {
				continue
			}
			parked = append(parked, graph.EdgeReindex{Edge: e, OldTo: was, OldKind: e.Kind})
		}
		frontier.pending = append(frontier.pending, e)
		frontier.inLambdas = append(frontier.inLambdas, e)
	}
	r.applyIncrementalReindexesLocked(parked, nil, stats)
}

// parkKotlinCall opens a linked call, so that it is decided again.
func (r *Resolver) parkKotlinCall(e *graph.Edge) bool {
	if graph.IsUnresolvedTarget(e.To) {
		return false
	}
	target := r.cachedGetNode(e.To)
	if target == nil {
		return false
	}
	graph.StashRestubProvenance(e)
	delete(e.Meta, graph.FormerTargetMeta) // it would go back to that target
	e.To = graph.UnresolvedMarker + "*." + target.Name
	return true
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
