package graph

import "slices"

// NamesExcludingKindsFinder is the optional backend form of a batched exact-name
// lookup that leaves out nodes of the given kinds. A backend whose name index
// carries the kind filters the rows before reading them, so a caller that can
// never choose those kinds does not pay for them. The result has the shape of
// FindNodesByNames minus the excluded rows, in the same per-name order.
type NamesExcludingKindsFinder interface {
	FindNodesByNamesExcludingKinds(names []string, exclude []NodeKind) map[string][]*Node
}

// FindNodesByNamesExcludingKinds uses the backend capability when the store
// has one and otherwise filters one FindNodesByNames read in Go. A name whose
// every node is excluded is absent from the result, as a name with no node is.
func FindNodesByNamesExcludingKinds(store Store, names []string, exclude []NodeKind) map[string][]*Node {
	if finder, ok := store.(NamesExcludingKindsFinder); ok {
		return finder.FindNodesByNamesExcludingKinds(names, exclude)
	}
	hits := store.FindNodesByNames(names)
	if len(exclude) == 0 {
		return hits
	}
	// A new map: the store's result may be shared with its own cache.
	out := make(map[string][]*Node, len(hits))
	for name, nodes := range hits {
		var kept []*Node
		for _, n := range nodes {
			if n != nil && !slices.Contains(exclude, n.Kind) {
				kept = append(kept, n)
			}
		}
		if len(kept) > 0 {
			out[name] = kept
		}
	}
	return out
}
