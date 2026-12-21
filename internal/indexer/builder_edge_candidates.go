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
	edges   []*graph.Edge
	taken   []bool
	first   int
	skipped int
	head    map[builderEdgeKey]int
	next    []int
}

func (c *builderEdgeCandidates) forEdge(want *graph.Edge) iter.Seq2[int, *graph.Edge] {
	return func(yield func(int, *graph.Edge) bool) {
		key := builderKeyOf(want)
		// Pay for an index only after scanning past several lists' worth
		// of unrelated rows. A few early hits or one repeated key don't
		// benefit from hashing the whole file.
		if c.head == nil && (len(c.edges) <= 16 || c.skipped < 4*len(c.edges)) {
			// Matches are never released, even between matching passes.
			for c.first < len(c.edges) && c.taken[c.first] {
				c.first++
			}
			for i := c.first; i < len(c.edges); i++ {
				if c.taken[i] || builderKeyOf(c.edges[i]) != key {
					c.skipped++
					continue
				}
				if !yield(i, c.edges[i]) {
					return
				}
			}
			return
		}
		if c.head == nil {
			c.index()
		}
		for pos := c.head[key]; pos != 0; pos = c.next[pos-1] {
			if !c.taken[pos-1] && !yield(pos-1, c.edges[pos-1]) {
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
