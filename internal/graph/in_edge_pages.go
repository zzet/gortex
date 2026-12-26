package graph

// InEdgeCursor is a position among the incoming edges of one node. The zero
// value is before the first one.
type InEdgeCursor struct {
	Kind EdgeKind
	Row  int64
}

// InEdgePageReader reads the incoming edges of one node in pages. An edge that
// is neither added nor rewritten while the caller pages is returned once; one
// that is may be returned again or not at all. No read stays open between two
// pages, so the caller may write to the graph there.
type InEdgePageReader interface {
	// InEdgesPage returns at most limit edges behind after, and the cursor of
	// the last one. more is false when it read the last page.
	InEdgesPage(nodeID string, after InEdgeCursor, limit int) (edges []*Edge, next InEdgeCursor, more bool)
}
