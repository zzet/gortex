package indexer

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// methodsBelowLimit is how many definitions of one name are read from the
// layer below. The ones a caller can reach decide, so the first two are not
// enough; a name with this many is ambiguous for nearly every caller.
const methodsBelowLimit = 256

// methodsBelowLayer looks up, for a layer's resolver, the methods and
// functions of one name in the files the build leaves to the layer below.
type methodsBelowLayer struct {
	ctx      context.Context
	base     graph.Reader
	repo     string
	ownFiles map[string]struct{}
	failed   atomic.Pointer[error] // the first read that failed; it fails the build
}

// leaveOut names the files that do not count: one the build reads speaks for
// itself, and one the commit deletes is gone.
func (l *methodsBelowLayer) leaveOut(read, deleted []string) {
	l.ownFiles = make(map[string]struct{}, len(read)+len(deleted))
	for _, rel := range slices.Concat(read, deleted) {
		l.ownFiles[builderGraphPath(l.repo, rel)] = struct{}{}
	}
}

func (l *methodsBelowLayer) find(name string) []*graph.Node {
	base := l.base
	if wrapped, ok := base.(interface{ Unwrap() graph.Reader }); ok {
		base = wrapped.Unwrap()
	}
	var ids []string
	err := graph.VisitNodeDeclarationsByNamesInRepoContext(l.ctx, base, []string{name}, l.repo, func(n *graph.Node) bool {
		if _, own := l.ownFiles[n.FilePath]; !own && (n.Kind == graph.KindMethod || n.Kind == graph.KindFunction) {
			ids = append(ids, n.ID)
		}
		return len(ids) < methodsBelowLimit
	})
	if err != nil {
		l.failed.CompareAndSwap(nil, &err)
		return nil
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	rows := base.GetNodesByIDs(ids)
	nodes := make([]*graph.Node, 0, len(ids))
	for _, id := range ids {
		if n := rows[id]; n != nil {
			nodes = append(nodes, n)
		}
	}
	return nodes
}
