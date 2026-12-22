package lsp

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// propertyGetters returns the IDs of the property getters among nodes (the
// pass's candidate symbols) for a server whose outgoingCalls omits property
// reads (ServerSpec.OutgoingCallsOmitPropertyReads), and nil otherwise. A
// getter is a method carrying an annotated edge to a `property` or
// `cached_property` decorator (`@property`, `@functools.cached_property`).
// The pass's own edge projection holds only confirmable and member_of
// edges, so the annotated edges are read in one batch over the candidate
// methods.
func (p *Provider) propertyGetters(g graph.Store, nodes []*graph.Node) map[string]bool {
	if p.spec == nil || !p.spec.OutgoingCallsOmitPropertyReads {
		return nil
	}
	var ids []string
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindMethod {
			ids = append(ids, n.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	getters := map[string]bool{}
	for id, edges := range g.GetOutEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e.Kind == graph.EdgeAnnotated && isPropertyDecorator(e.To) {
				getters[id] = true
				break
			}
		}
	}
	return getters
}

// isPropertyDecorator reports whether an annotated edge's target names a
// property decorator: the last dotted segment of the decorator, after the
// `annotation::<lang>::` prefix, is `property` or `cached_property`.
func isPropertyDecorator(to string) bool {
	name := to
	if i := strings.LastIndex(name, "::"); i >= 0 {
		name = name[i+2:]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name == "property" || name == "cached_property"
}
