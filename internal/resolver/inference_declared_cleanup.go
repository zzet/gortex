package resolver

import (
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
// cannot implement. The overrides links derived from them go too. It returns
// the number of edges removed. Rows of any other kind, rows without the
// method-set marker and rows the guess still makes are ignored, so the caller
// can pass a file's whole prior hierarchy.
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
	var pairs []guessedPair
	seen := make(map[string]struct{}, len(guesses))
	for _, e := range guesses {
		from, to := nodes[e.From], nodes[e.To]
		if from == nil || to == nil || methodSetGuessPairAllowed(from, to) {
			continue
		}
		key := inferencePairKey(e.From, e.To)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		pairs = append(pairs, guessedPair{typeID: e.From, ifaceID: e.To})
	}
	return r.dropGuessedPairs(pairs)
}

// dropGuessesInScope is the cleanup for the whole and scoped inference passes:
// every guess in repos that the guess no longer makes, limited to pairs with
// a side in scope when a scope is given.
func (r *Resolver) dropGuessesInScope(repos []string, scopeTypes, scopeIfaces map[string]bool) int {
	var pairs []guessedPair
	for row := range graph.EdgesInScopeSeq(r.graph, repos, nil, graph.EdgeImplements) {
		if !isRemovableMethodSetGuess(row.Edge) || row.Source == nil || row.Target == nil {
			continue
		}
		if methodSetGuessPairAllowed(row.Source, row.Target) {
			continue
		}
		if scopeTypes != nil && !scopeTypes[row.Edge.From] && !scopeIfaces[row.Edge.To] {
			continue
		}
		pairs = append(pairs, guessedPair{typeID: row.Edge.From, ifaceID: row.Edge.To})
	}
	return r.dropGuessedPairs(pairs)
}

// dropGuessesAtFrontier is the cleanup for the per-save pass: the guesses
// leaving or entering a frontier node.
func (r *Resolver) dropGuessesAtFrontier(ids []string) int {
	var rows []*graph.Edge
	for _, byNode := range []map[string][]*graph.Edge{r.graph.GetOutEdgesByNodeIDs(ids), r.graph.GetInEdgesByNodeIDs(ids)} {
		for _, id := range ids {
			for _, e := range byNode[id] {
				if isRemovableMethodSetGuess(e) {
					rows = append(rows, e)
				}
			}
		}
	}
	return r.DropDeclaredLanguageGuesses(rows)
}

type guessedPair struct {
	typeID, ifaceID string
}

func isRemovableMethodSetGuess(e *graph.Edge) bool {
	if e == nil || e.Kind != graph.EdgeImplements || e.Meta == nil {
		return false
	}
	if via, _ := e.Meta["via"].(string); via != MetaViaMethodSetInference {
		return false
	}
	return graph.OriginRank(e.Origin) < graph.OriginRank(graph.OriginLSPDispatch)
}

// dropGuessedPairs removes each pair's guessed implements edge, unless another
// implements edge links the pair, and then the overrides links between the
// pair's methods when no structural parent edge between the two is left.
func (r *Resolver) dropGuessedPairs(pairs []guessedPair) int {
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
			if e.Kind == graph.EdgeImplements && !isRemovableMethodSetGuess(e) {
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
