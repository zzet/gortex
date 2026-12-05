package graph

// reserveNewOutgoingRun returns the length of the initial same-source run
// with strictly increasing line numbers. That ordering proves distinct edge
// identities without tracking a second per-batch set. Only reserve storage
// for a dense run into a new bucket. The caller holds the source shard lock.
func (s *shard) reserveNewOutgoingRun(edges []*Edge) int {
	from := edges[0].From
	n := 1
	for n < len(edges) && edges[n].From == from && edges[n].Line > edges[n-1].Line {
		n++
	}
	if n >= 16 && s.outEdgeIdx[from] == nil && len(s.outEdges[from]) == 0 {
		s.outEdges[from] = make([]*Edge, 0, n)
		s.outEdgeKeys[from] = make([]edgeHash, 0, n)
		s.outEdgeIdx[from] = make(map[edgeHash]int, n)
	}
	return n
}
