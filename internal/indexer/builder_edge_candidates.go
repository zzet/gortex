package indexer

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// Both sides have already been grouped by recorded file. Exact and provider
// equality require these fields to match; import substitution does not.
type builderEdgeKey struct {
	from, to string
	kind     graph.EdgeKind
	line     int
}

func builderKeyOf(e *graph.Edge) builderEdgeKey {
	return builderEdgeKey{e.From, e.To, e.Kind, e.Line}
}

// One file, one direction. Keep original positions so duplicate edges can be
// consumed separately, and the caller can share its taken bits across passes.
type builderEdgeCandidates struct {
	edges []*graph.Edge
	head  map[builderEdgeKey]int
	next  []int
}

func (c *builderEdgeCandidates) forEdge(want *graph.Edge) iter.Seq2[int, *graph.Edge] {
	return func(yield func(int, *graph.Edge) bool) {
		key := builderKeyOf(want)
		// Avoid a map for short lists. Build lazily: a retained file may
		// have no eligible provider edge and never issue a lookup.
		if len(c.edges) <= 16 {
			for i, e := range c.edges {
				if builderKeyOf(e) == key && !yield(i, e) {
					return
				}
			}
			return
		}
		if c.head == nil {
			c.index()
		}
		for pos := c.head[key]; pos != 0; pos = c.next[pos-1] {
			if !yield(pos-1, c.edges[pos-1]) {
				return
			}
		}
	}
}

func (c *builderEdgeCandidates) index() {
	// One-based links leave zero as the end marker. Prepending in reverse
	// preserves scan order without allocating a slice per distinct key.
	c.head = make(map[builderEdgeKey]int, len(c.edges))
	c.next = make([]int, len(c.edges))
	for i := len(c.edges) - 1; i >= 0; i-- {
		k := builderKeyOf(c.edges[i])
		c.next[i] = c.head[k]
		c.head[k] = i + 1
	}
}
