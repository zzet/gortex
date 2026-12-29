package graph

// FilteredEdgeCounter counts edges in the backend, after an adjacency filter,
// so a caller that only needs numbers doesn't load the edges. Overlays omit
// it: their callers walk the overlaid edges instead.
type FilteredEdgeCounter interface {
	// EntryPointFanOuts returns the number of outgoing edges of each id that
	// has at least one and no incoming edge. Other ids have no entry.
	EntryPointFanOuts(ids []string, filter OutlineEdgeFilter) (map[string]int, error)
	// CountEdgesAmong counts the edges whose endpoints are both in ids.
	CountEdgesAmong(ids []string, filter OutlineEdgeFilter) (int, error)
}

var _ FilteredEdgeCounter = (*Graph)(nil)

// EntryPointFanOuts is the in-memory reference implementation.
func (g *Graph) EntryPointFanOuts(ids []string, filter OutlineEdgeFilter) (map[string]int, error) {
	out := make(map[string]int)
	for _, id := range ids {
		if g.countAllowed(g.GetInEdges(id), filter, nil) > 0 {
			continue
		}
		if n := g.countAllowed(g.GetOutEdges(id), filter, nil); n > 0 {
			out[id] = n
		}
	}
	return out, nil
}

// CountEdgesAmong is the in-memory reference implementation.
func (g *Graph) CountEdgesAmong(ids []string, filter OutlineEdgeFilter) (int, error) {
	among := make(map[string]bool, len(ids))
	for _, id := range ids {
		among[id] = true
	}
	total := 0
	for id := range among {
		total += g.countAllowed(g.GetOutEdges(id), filter, among)
	}
	return total, nil
}

// countAllowed counts the edges filter allows, into targets when it is given.
func (g *Graph) countAllowed(edges []*Edge, filter OutlineEdgeFilter, targets map[string]bool) int {
	n := 0
	for _, e := range edges {
		if e == nil || targets != nil && !targets[e.To] {
			continue
		}
		var from, to *Node
		if len(filter.ExcludeNodeKinds) > 0 {
			from, to = g.GetNode(e.From), g.GetNode(e.To)
		}
		if filter.Allows(e, from, to) {
			n++
		}
	}
	return n
}
