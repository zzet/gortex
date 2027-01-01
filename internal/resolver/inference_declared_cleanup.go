package resolver

import (
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// A store indexed before the method-set guess was limited to the languages
// that match interfaces by shape, and to a type and interface that share a
// runtime, still holds the guesses it made for C#, PHP, Rust and VB.NET types
// and across languages. No later pass removes them: inference only adds, and a
// save that leaves a file's hierarchy unchanged puts the file's prior
// implements and overrides rows back as they were. The functions here remove
// those guesses where the hierarchy passes run, together with the overrides
// links that existed only because of them.
//
// A guess is an implements edge carrying the method-set marker whose origin
// no compiler has confirmed. A guessed pair is kept when the same two types
// are also linked by another implements edge (declared, or confirmed): the
// relationship is real, and RemoveEdge cannot single out one of two edges of
// a kind between two nodes on every backend.

// DropDeclaredLanguageGuesses removes, from the given implements rows, the
// guesses the method-set guess no longer makes (methodSetGuessPairAllowed):
// those for languages in which a type implements an interface only by
// declaring it, and those linking a type to an interface of a language it
// cannot implement. So are those of a Go type that can get no method from
// another one to an interface with an unexported method of another package. The overrides links
// derived from them go too. It returns the number of edges removed. Rows of any
// other kind, rows without the method-set marker and rows the guess still makes
// are ignored, so the caller can pass a file's whole prior hierarchy.
func (r *Resolver) DropDeclaredLanguageGuesses(rows []*graph.Edge) int {
	var guesses []*graph.Edge
	for _, e := range rows {
		if isRemovableMethodSetGuess(e) {
			guesses = append(guesses, e)
		}
	}
	if len(guesses) == 0 {
		return 0
	}
	idSet := make(map[string]struct{}, 2*len(guesses))
	for _, e := range guesses {
		idSet[e.From] = struct{}{}
		idSet[e.To] = struct{}{}
	}
	nodes := r.graph.GetNodesByIDs(sortedIDSet(idSet))
	var pairs, elsewhere []guessedPair
	seen := make(map[string]struct{}, len(guesses))
	for _, e := range guesses {
		from, to := nodes[e.From], nodes[e.To]
		if from == nil || to == nil {
			continue
		}
		allowed := methodSetGuessPairAllowed(from, to)
		if allowed && !goUnexportedMethodElsewhere(from, to) {
			continue
		}
		key := inferencePairKey(e.From, e.To)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		pair := guessedPair{typeID: e.From, ifaceID: e.To}
		if allowed {
			elsewhere = append(elsewhere, pair)
		} else {
			pairs = append(pairs, pair)
		}
	}
	return r.dropGuessedPairs(append(pairs, r.pairsWithoutPromotion(elsewhere)...), false)
}

// dropGuessesInScope is the cleanup for the whole and scoped inference passes:
// every guess in repos that the guess no longer makes, limited to pairs with
// a side in scope when a scope is given. Only a scope given checks the methods.
func (r *Resolver) dropGuessesInScope(repos []string, scopeTypes, scopeIfaces map[string]bool) int {
	var pairs, elsewhere []guessedPair
	var scoped []*graph.Edge
	for row := range graph.EdgesInScopeSeq(r.graph, repos, nil, graph.EdgeImplements) {
		if row.Edge != nil && (scopeTypes[row.Edge.From] || scopeIfaces[row.Edge.To]) && isMethodSetGuess(row.Edge) {
			scoped = append(scoped, row.Edge)
		}
		if !isRemovableMethodSetGuess(row.Edge) || row.Source == nil || row.Target == nil {
			continue
		}
		allowed := methodSetGuessPairAllowed(row.Source, row.Target)
		if allowed && !goUnexportedMethodElsewhere(row.Source, row.Target) {
			continue
		}
		if scopeTypes != nil && !scopeTypes[row.Edge.From] && !scopeIfaces[row.Edge.To] {
			continue
		}
		pair := guessedPair{typeID: row.Edge.From, ifaceID: row.Edge.To}
		if allowed {
			elsewhere = append(elsewhere, pair)
		} else {
			pairs = append(pairs, pair)
		}
	}
	pairs = append(pairs, r.pairsWithoutPromotion(elsewhere)...)
	return r.dropGuessedPairs(pairs, false) + r.dropOutdatedGuesses(scoped)
}

// dropGuessesAtFrontier is the cleanup for the per-save pass: the guesses
// leaving or entering a frontier node.
func (r *Resolver) dropGuessesAtFrontier(ids []string) int {
	var rows, inferred []*graph.Edge
	for _, byNode := range []map[string][]*graph.Edge{r.graph.GetOutEdgesByNodeIDs(ids), r.graph.GetInEdgesByNodeIDs(ids)} {
		for _, id := range ids {
			for _, e := range byNode[id] {
				if isRemovableMethodSetGuess(e) {
					rows = append(rows, e)
				}
				if isMethodSetGuess(e) {
					inferred = append(inferred, e)
				}
			}
		}
	}
	return r.DropDeclaredLanguageGuesses(rows) + r.dropOutdatedGuesses(inferred)
}

// dropOutdatedGuesses removes the guesses among rows the guess no longer
// makes because the interface asks for a method the type does not have. The
// row is recorded at the type, so a save that changed only the interface's
// file or the file of the type's method did not evict it.
//
// A compiler may have confirmed a guess before that save, and nothing takes
// the confirmation back. It is removed only from a Go type that embeds
// nothing, which has no other way to come by the method.
func (r *Resolver) dropOutdatedGuesses(rows []*graph.Edge) int {
	if len(rows) == 0 {
		return 0
	}
	typeSet, ifaceSet := make(map[string]struct{}), make(map[string]struct{})
	for _, e := range rows {
		typeSet[e.From], ifaceSet[e.To] = struct{}{}, struct{}{}
	}
	typeIDs := sortedIDSet(typeSet)
	typeNodes := r.graph.GetNodesByIDs(typeIDs)
	repos := make(map[string]struct{})
	for _, n := range typeNodes {
		if n != nil {
			repos[n.RepoPrefix] = struct{}{}
		}
	}
	methods := r.frontierMemberMethodSets(typeIDs, repos, ImplementsByMethodSet)
	ifaces := r.graph.GetNodesByIDs(sortedIDSet(ifaceSet))
	missesOne := func(typeID string, required []string) bool {
		owned := methods[typeID]
		return slices.ContainsFunc(required, func(name string) bool {
			if owned == nil {
				return true
			}
			_, has := owned.methods[name]
			return !has
		})
	}
	var guesses, confirmed []guessedPair
	seen := make(map[guessedPair]struct{}, len(rows))
	for _, e := range rows {
		pair := guessedPair{typeID: e.From, ifaceID: e.To}
		typ, iface := typeNodes[e.From], ifaces[e.To]
		if _, dup := seen[pair]; dup || typ == nil || iface == nil {
			continue
		}
		// The guess links only within one repository.
		if typ.RepoPrefix != iface.RepoPrefix || !missesOne(e.From, InterfaceMethodNames(iface.Meta)) {
			continue
		}
		if isRemovableMethodSetGuess(e) {
			guesses = append(guesses, pair)
		} else if typ.Language == "go" {
			confirmed = append(confirmed, pair)
		} else {
			continue
		}
		seen[pair] = struct{}{}
	}
	return r.dropGuessedPairs(guesses, false) + r.dropGuessedPairs(r.pairsWithoutParents(confirmed), true)
}

// pairsWithoutParents is the pairs whose type embeds or extends nothing.
func (r *Resolver) pairsWithoutParents(pairs []guessedPair) []guessedPair {
	if len(pairs) == 0 {
		return nil
	}
	typeSet := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		typeSet[p.typeID] = struct{}{}
	}
	out := r.graph.GetOutEdgesByNodeIDs(sortedIDSet(typeSet))
	return slices.DeleteFunc(pairs, func(p guessedPair) bool {
		return slices.ContainsFunc(out[p.typeID], func(e *graph.Edge) bool {
			return e != nil && (e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeComposes)
		})
	})
}

// pairsWithoutPromotion is the pairs whose Go type can get no method from
// another type.
func (r *Resolver) pairsWithoutPromotion(pairs []guessedPair) []guessedPair {
	if len(pairs) == 0 {
		return nil
	}
	typeSet := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		typeSet[p.typeID] = struct{}{}
	}
	promoting := r.goTypesWithPromotion(typeSet)
	return slices.DeleteFunc(pairs, func(p guessedPair) bool {
		return promoting[p.typeID]
	})
}

type guessedPair struct {
	typeID, ifaceID string
}

func isMethodSetGuess(e *graph.Edge) bool {
	if e == nil || e.Kind != graph.EdgeImplements || e.Meta == nil {
		return false
	}
	via, _ := e.Meta["via"].(string)
	return via == MetaViaMethodSetInference
}

// isRemovableMethodSetGuess reports a guess no compiler confirmed.
func isRemovableMethodSetGuess(e *graph.Edge) bool {
	return isMethodSetGuess(e) && graph.OriginRank(e.Origin) < graph.OriginRank(graph.OriginLSPDispatch)
}

// dropGuessedPairs removes each pair's guessed implements edge, unless another
// implements edge links the pair, and then the overrides links between the
// pair's methods when no structural parent edge between the two is left. With
// disproved set, a compiler's confirmation does not keep the implements edge.
func (r *Resolver) dropGuessedPairs(pairs []guessedPair, disproved bool) int {
	if len(pairs) == 0 {
		return 0
	}
	typeSet := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		typeSet[p.typeID] = struct{}{}
	}
	typeIDs := sortedIDSet(typeSet)
	outByType := r.graph.GetOutEdgesByNodeIDs(typeIDs)

	removed := 0
	var unparented []guessedPair
	for _, p := range pairs {
		linked, parented := false, false
		for _, e := range outByType[p.typeID] {
			if e == nil || e.To != p.ifaceID {
				continue
			}
			if e.Kind == graph.EdgeImplements && !isRemovableMethodSetGuess(e) && !disproved {
				linked = true
			}
			if e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeComposes {
				parented = true
			}
		}
		if linked {
			continue
		}
		if r.graph.RemoveEdge(p.typeID, p.ifaceID, graph.EdgeImplements) {
			removed++
		}
		if !parented {
			unparented = append(unparented, p)
		}
	}
	return removed + r.dropOverridesBetween(unparented)
}

// dropOverridesBetween removes the overrides links from each pair's type
// methods to the same-named methods of its interface: the links the override
// pass derived from the pair's implements edge. A link a compiler confirmed
// is kept.
func (r *Resolver) dropOverridesBetween(pairs []guessedPair) int {
	if len(pairs) == 0 {
		return 0
	}
	ownerSet := make(map[string]struct{}, 2*len(pairs))
	for _, p := range pairs {
		ownerSet[p.typeID] = struct{}{}
		ownerSet[p.ifaceID] = struct{}{}
	}
	ownerIDs := sortedIDSet(ownerSet)
	incoming := r.graph.GetInEdgesByNodeIDs(ownerIDs)
	methodSet := make(map[string]struct{})
	for _, id := range ownerIDs {
		for _, e := range incoming[id] {
			if e != nil && e.Kind == graph.EdgeMemberOf {
				methodSet[e.From] = struct{}{}
			}
		}
	}
	methods := r.graph.GetNodesByIDs(sortedIDSet(methodSet))
	membersByName := func(owner string) map[string][]string {
		byName := make(map[string][]string)
		for _, e := range incoming[owner] {
			if e == nil || e.Kind != graph.EdgeMemberOf {
				continue
			}
			if m := methods[e.From]; m != nil && m.Kind == graph.KindMethod {
				byName[m.Name] = append(byName[m.Name], m.ID)
			}
		}
		return byName
	}

	type link struct{ from, to string }
	var links []link
	childSet := make(map[string]struct{})
	for _, p := range pairs {
		parents := membersByName(p.ifaceID)
		for name, children := range membersByName(p.typeID) {
			for _, child := range children {
				for _, parent := range parents[name] {
					if child != parent {
						links = append(links, link{from: child, to: parent})
						childSet[child] = struct{}{}
					}
				}
			}
		}
	}
	if len(links) == 0 {
		return 0
	}
	outByChild := r.graph.GetOutEdgesByNodeIDs(sortedIDSet(childSet))
	removed := 0
	for _, l := range links {
		found, confirmed := false, false
		for _, e := range outByChild[l.from] {
			if e == nil || e.Kind != graph.EdgeOverrides || e.To != l.to {
				continue
			}
			found = true
			if graph.OriginRank(e.Origin) >= graph.OriginRank(graph.OriginLSPDispatch) {
				confirmed = true
			}
		}
		if found && !confirmed && r.graph.RemoveEdge(l.from, l.to, graph.EdgeOverrides) {
			removed++
		}
	}
	return removed
}

func sortedIDSet(set map[string]struct{}) []string {
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
