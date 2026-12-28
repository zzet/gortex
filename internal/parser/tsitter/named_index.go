package tsitter

import (
	"sort"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// namedIndex holds the named nodes of a tree in source order, a node before its
// children. Extractors that walk the same tree many times read it once.
type namedIndex struct {
	nodes []*Node
	// after[i] is the position behind the last descendant of nodes[i].
	after []int32
	// made is the arena position before the first wrapper of the index.
	made nodeArenaMark
}

// IndexNamed reads the named nodes of n's tree once and keeps them until the
// tree is closed. WalkNamed, NamedChildren, Parent and Type then answer for
// them without calling into C. n must be the root of its tree; any other node
// is left alone. An index made inside WithScratch ends with that scope.
func (n *Node) IndexNamed() {
	if n == nil || n.arena == nil || n.Inner() == nil || len(n.arena.named.nodes) > 0 {
		return
	}
	if _, inside := parentDirect(n.inner); inside {
		return
	}
	a := n.arena
	ix := &a.named
	ix.made = a.mark()
	var open []int32 // the positions of the ancestors of the next node
	namedNodes(n.inner, func(c ts.Node, depth int, kind uint16) {
		at := int32(len(ix.nodes))
		for len(open) > depth {
			ix.after[open[len(open)-1]] = at
			open = open[:len(open)-1]
		}
		w := a.alloc()
		w.inner = c
		w.arena = a
		w.kind = int32(kind) + 1
		w.at = at + 1
		if depth > 0 {
			w.parent = ix.nodes[open[depth-1]]
		}
		ix.nodes = append(ix.nodes, w)
		ix.after = append(ix.after, 0)
		open = append(open, at)
	})
	for _, i := range open {
		ix.after[i] = int32(len(ix.nodes))
	}
}

// indexed returns n's position in the index of its tree, or -1.
func (n *Node) indexed() int {
	if n.at > 0 {
		return int(n.at) - 1
	}
	if n.arena == nil || len(n.arena.named.nodes) == 0 || n.inner.Id() == 0 {
		return -1
	}
	nodes, start, id := n.arena.named.nodes, startOf(&n.inner), n.inner.Id()
	i := sort.Search(len(nodes), func(i int) bool { return startOf(&nodes[i].inner) >= start })
	for ; i < len(nodes) && startOf(&nodes[i].inner) == start; i++ {
		if nodes[i].inner.Id() == id {
			return i
		}
	}
	return -1
}

// WalkNamed calls visit for n and its named descendants in source order, a node
// before its children. A visit that returns false skips the descendants of that
// node.
func (n *Node) WalkNamed(visit func(*Node) bool) {
	if n == nil || n.Inner() == nil {
		return
	}
	if i := n.indexed(); i >= 0 {
		ix := &n.arena.named
		for end := int(ix.after[i]); i < end; {
			if visit(ix.nodes[i]) {
				i++
			} else {
				i = int(ix.after[i])
			}
		}
		return
	}
	if visit(n) {
		for c := range n.NamedChildren() {
			c.WalkNamed(visit)
		}
	}
}

// drop forgets an index that was made after mark, together with its wrappers.
func (ix *namedIndex) drop(mark nodeArenaMark) {
	if len(ix.nodes) == 0 || ix.made.ci < mark.ci || ix.made.ci == mark.ci && ix.made.used < mark.used {
		return
	}
	clear(ix.nodes)
	ix.nodes, ix.after = ix.nodes[:0], ix.after[:0]
}
