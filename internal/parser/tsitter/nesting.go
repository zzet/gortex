package tsitter

import (
	"errors"

	ts "github.com/gortexhq/go-tree-sitter"
)

const (
	// maxNesting is how many levels of a tree may start later in the source
	// than the level around them: calls in calls, blocks in blocks. Code that
	// walks a tree calls itself once per level, and Go ends the process when a
	// stack grows too large. Many extractors also look at everything below a
	// node for each node around it, so their time and memory grow with the
	// square of the depth: at this limit the slow ones take seconds and more
	// than 1 GB. Source written by people stays below a few hundred levels.
	maxNesting = 5_000

	// maxDepth bounds all levels together. A long chain such as a + b + c, a
	// union or a.b().c() has one level per term, and each starts where the
	// whole chain starts. Generated files hold chains of thousands of terms.
	maxDepth = 50_000

	// indexNesting is the depth from which a tree is indexed when it is read.
	// Tree-sitter finds a parent and the next sibling by searching down from
	// the root, so without the index a climb costs the square of the depth.
	indexNesting = 1_000
)

// ErrTooDeep is returned for a source whose tree is over maxNesting or maxDepth.
var ErrTooDeep = errors.New("tree-sitter: source is nested too deeply")

// tooDeep reports whether a tree is over maxNesting or maxDepth.
func tooDeep(tree *ts.Tree) bool {
	if !deeperThan(tree, maxNesting) {
		return false
	}
	type level struct {
		start   uint
		nesting int
	}
	cursor := tree.Walk()
	defer cursor.Close()
	path := []level{{start: cursor.Node().StartByte()}} // the root down to the cursor
	for {
		if cursor.GotoFirstChild() {
			path = append(path, level{})
		} else {
			for !cursor.GotoNextSibling() {
				if !cursor.GotoParent() {
					return false
				}
				path = path[:len(path)-1]
			}
		}
		parent, at := path[len(path)-2], level{start: cursor.Node().StartByte()}
		at.nesting = parent.nesting
		if at.start > parent.start {
			at.nesting++
		}
		if at.nesting > maxNesting || len(path)-1 > maxDepth {
			return true
		}
		path[len(path)-1] = at
	}
}

// deeperThan reports whether a tree has more than limit levels below its root.
// It is false for every tree within the limit and true for every tree deeper
// than limit*9/8; in between it may miss.
//
// In document order a node is at most one level deeper than the node before
// it. From a node at some depth, the next nodes up to the limit can therefore
// be skipped unseen, and a flat file costs one step per limit nodes.
func deeperThan(tree *ts.Tree, limit uint) bool {
	root := tree.RootNode()
	count := root.DescendantCount()
	if count <= limit {
		return false
	}
	cursor := root.Walk()
	defer cursor.Close()
	for at := limit + limit/8; at < count; {
		cursor.GotoDescendant(uint32(at))
		depth := uint(cursor.Depth())
		if depth > limit {
			return true
		}
		at += limit + limit/8 - depth
	}
	return false
}
