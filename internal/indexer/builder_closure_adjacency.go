package indexer

import "github.com/zzet/gortex/internal/graph"

var closureMemberKinds = []graph.EdgeKind{graph.EdgeMemberOf}

// closureKindReader is the base's kind-filtered adjacency read, when it has
// one. commitLayerBase embeds the graph.Reader interface, which does not
// promote the capability, so its composed reader is asked directly.
func closureKindReader(base LayerBase) (graph.EdgesByNodeIDsKindsReader, bool) {
	reader := graph.Reader(base)
	if layer, ok := base.(commitLayerBase); ok {
		reader = layer.Reader
	}
	kinds, ok := reader.(graph.EdgesByNodeIDsKindsReader)
	return kinds, ok
}

// baseMemberOutEdges reads the outgoing member_of rows of ids. A base without
// the filtered read answers with every kind, so callers still check Kind.
func (w *closureWalk) baseMemberOutEdges(ids []string) map[string][]*graph.Edge {
	if reader, ok := closureKindReader(w.req.Base); ok {
		return reader.GetOutEdgesByNodeIDsKinds(ids, closureMemberKinds)
	}
	return w.req.Base.GetOutEdgesByNodeIDs(ids)
}

// baseMemberInEdges returns the incoming member_of rows of each id, reading
// each id from the layer below at most once per walk: the method-set reads and
// the sibling-file lookups ask about the same types.
func (w *closureWalk) baseMemberInEdges(ids []string) map[string][]*graph.Edge {
	if w.memberIn == nil {
		w.memberIn = make(map[string][]*graph.Edge, len(ids))
	}
	var missing []string
	for _, id := range ids {
		if _, ok := w.memberIn[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		var read map[string][]*graph.Edge
		if reader, ok := closureKindReader(w.req.Base); ok {
			read = reader.GetInEdgesByNodeIDsKinds(missing, closureMemberKinds)
		} else {
			read = w.req.Base.GetInEdgesByNodeIDs(missing)
		}
		for _, id := range missing {
			var members []*graph.Edge
			for _, edge := range read[id] {
				if edge != nil && edge.Kind == graph.EdgeMemberOf {
					members = append(members, edge)
				}
			}
			w.memberIn[id] = members
		}
	}
	out := make(map[string][]*graph.Edge, len(ids))
	for _, id := range ids {
		out[id] = w.memberIn[id]
	}
	return out
}
