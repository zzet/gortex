package graph

import "strings"

// ExternalTargetReader lists the `external::` targets that a store has a text for. That is
// one range of an index. The list can hold targets that no edge has any more, or that only
// another generation of the store has: the caller reads their edges and sees.
type ExternalTargetReader interface {
	ExternalTargetTexts() []string
}

// ExternalImportTargets returns at least every `external::` target of an import or a
// re-export in g.
func ExternalImportTargets(g Reader) []string {
	bottom := g
	if dw, ok := g.(*DeltaWriter); ok {
		// The layers of a checkout share the texts of the store below them.
		bottom = dw.stack().base
	}
	if r, ok := bottom.(ExternalTargetReader); ok {
		return r.ExternalTargetTexts()
	}
	if store, ok := g.(Store); ok {
		return store.DistinctExternalTargets([]EdgeKind{EdgeImports, EdgeReExports}, "")
	}
	// A composed reader may not expose the shared symbol dictionary.
	var targets []string
	seen := map[string]struct{}{}
	for _, kind := range []EdgeKind{EdgeImports, EdgeReExports} {
		for e := range g.EdgesByKind(kind) {
			if e == nil || !strings.HasPrefix(e.To, "external::") {
				continue
			}
			if _, ok := seen[e.To]; !ok {
				seen[e.To] = struct{}{}
				targets = append(targets, e.To)
			}
		}
	}
	return targets
}
