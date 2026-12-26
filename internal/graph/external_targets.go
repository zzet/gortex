package graph

// ExternalTargetReader lists the `external::` targets that a store has a text for. That is
// one range of an index. The list can hold targets that no edge has any more, or that only
// another generation of the store has: the caller reads their edges and sees.
type ExternalTargetReader interface {
	ExternalTargetTexts() []string
}

// ExternalImportTargets returns at least every `external::` target of an import or a
// re-export in g.
func ExternalImportTargets(g Store) []string {
	var bottom Reader = g
	if dw, ok := g.(*DeltaWriter); ok {
		// The layers of a checkout share the texts of the store below them.
		bottom = dw.stack().base
	}
	if r, ok := bottom.(ExternalTargetReader); ok {
		return r.ExternalTargetTexts()
	}
	return g.DistinctExternalTargets([]EdgeKind{EdgeImports, EdgeReExports}, "")
}
