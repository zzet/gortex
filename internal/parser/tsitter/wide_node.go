package tsitter

import (
	"sort"

	ts "github.com/gortexhq/go-tree-sitter"
)

// wideFrom is the child position from which Child and NamedChild answer from a
// list. Tree-sitter counts children from the first one on every call, so a loop
// over all positions costs the square of their number. That matters where text
// does not parse: tens of thousands of tokens then hang on one node.
const wideFrom = 256

// wideNode holds the children of one node until the tree is closed.
type wideNode struct {
	all   []ts.Node
	named []int32 // positions in all
}

// childAt returns the i-th child of n, or the i-th named one.
func (n *Node) childAt(i int, named bool) (ts.Node, bool) {
	if i < wideFrom || n.arena == nil || n.inner.Id() == 0 {
		if named {
			return namedChildDirect(n.inner, i)
		}
		return childDirect(n.inner, i)
	}
	w := n.children()
	if named {
		if i >= len(w.named) {
			return ts.Node{}, false
		}
		i = int(w.named[i])
	}
	if i >= len(w.all) {
		return ts.Node{}, false
	}
	return w.all[i], true
}

// children returns the list for n, which must have an arena.
func (n *Node) children() *wideNode {
	if w := n.arena.wide[n.inner.Id()]; w != nil {
		return w
	}
	w := &wideNode{all: make([]ts.Node, 0, n.inner.ChildCount())}
	if n.arena.wide == nil {
		n.arena.wide = make(map[uintptr]*wideNode)
	}
	n.arena.wide[n.inner.Id()] = w
	cursor := n.inner.Walk()
	defer cursor.Close()
	for ok := cursor.GotoFirstChild(); ok; ok = cursor.GotoNextSibling() {
		c := cursorCurrentNode(cursor)
		if c.IsNamed() {
			w.named = append(w.named, int32(len(w.all)))
		}
		w.all = append(w.all, c)
	}
	return w
}

// next returns the node after n under the same parent, or the next named one.
// Tree-sitter looks for it from the root, so in a deep tree the children of n's
// parent answer. known is false where tree-sitter has to be asked. Like
// tree-sitter, next passes over empty nodes that directly follow n.
func (n *Node) next(named bool) (c ts.Node, ok, known bool) {
	if n.arena == nil || !n.arena.deep || n.inner.Id() == 0 {
		return c, false, false
	}
	p := n.Parent()
	if p == nil {
		return c, false, true
	}
	all, start := p.children().all, startOf(&n.inner)
	i := sort.Search(len(all), func(i int) bool { return startOf(&all[i]) >= start })
	for i < len(all) && all[i].Id() != n.inner.Id() {
		i++
	}
	if i == len(all) {
		return c, false, false
	}
	for _, s := range all[i+1:] {
		if s.EndByte() <= n.inner.EndByte() {
			continue
		}
		if !named || s.IsNamed() {
			return s, true, true
		}
		if s.NamedChildCount() > 0 {
			return c, false, false // tree-sitter answers from inside this node
		}
	}
	return c, false, true
}
