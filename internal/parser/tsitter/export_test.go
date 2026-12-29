package tsitter

const (
	MaxDepth   = maxDepth
	MaxNesting = maxNesting
	WideFrom   = wideFrom
)

// ChildLists returns how many nodes of the tree of n had their children listed.
func ChildLists(n *Node) int { return len(n.arena.wide) }

// Indexed reports whether the tree of n has an index of its named nodes.
func Indexed(n *Node) bool { return n.indexed() >= 0 }

// TreatAsDeep makes RootNode read t like a tree with many levels.
func TreatAsDeep(t *Tree) { t.deep = true }
