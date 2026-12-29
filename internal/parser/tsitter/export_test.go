package tsitter

const (
	MaxDepth   = maxDepth
	MaxNesting = maxNesting
	WideFrom   = wideFrom
)

// ChildLists returns how many nodes of the tree of n had their children listed.
func ChildLists(n *Node) int { return len(n.arena.wide) }
