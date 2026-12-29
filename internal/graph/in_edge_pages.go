package graph

import "strings"

// InEdgeCursor is a position among the incoming edges of one node. The zero
// value is before the first one.
type InEdgeCursor struct {
	Kind EdgeKind
	Row  int64
}

// Before reports whether c comes before other in the order of the pages.
func (c InEdgeCursor) Before(other InEdgeCursor) bool {
	if order := strings.Compare(string(c.Kind), string(other.Kind)); order != 0 {
		return order < 0
	}
	return c.Row < other.Row
}

// InEdgePageReader reads incoming edges in parts. An edge that is neither added
// nor rewritten while the caller pages is returned once; one that is may be
// returned again or not at all. No read stays open between two calls, so the
// caller may write to the graph there. After an error the edges of the call are
// incomplete, and a page must be read again from where it started.
type InEdgePageReader interface {
	// InEdgesPage returns at most limit edges behind after, and the cursor of
	// the last one. more is false when it read the last page.
	InEdgesPage(nodeID string, after InEdgeCursor, limit int) (edges []*Edge, next InEdgeCursor, more bool, err error)
	// RestubbedInEdges returns at most limit incoming edges of nodeIDs that
	// carry the restub stash (HasRestubProvenance).
	RestubbedInEdges(nodeIDs []string, limit int) ([]*Edge, error)
}
