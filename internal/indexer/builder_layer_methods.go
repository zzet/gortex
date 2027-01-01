package indexer

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// lowerLayerMethodLimit is how many methods and functions of one name are read
// from the layer below. The ones that a caller can reach decide, so the first
// two are not enough; a name with this many is ambiguous for nearly every
// caller.
const lowerLayerMethodLimit = 256

// lowerLayerMethods looks up, for the sparse pass, the methods and functions of
// one name in the layer below. Files that the build changed or deleted don't
// count: the pass speaks for them.
type lowerLayerMethods struct {
	ctx        context.Context
	base       LayerBase
	repo       string
	superseded map[string]struct{}
	failed     atomic.Pointer[error] // the first read that failed; it fails the build
}

// layerMethodLookupBelow returns nil where the pass doesn't ask: an index of
// the whole tree has nothing below it, and a save of source files keeps the
// links of the commit it stands on. A save that also changes a go.mod or go.work
// asks: it can take unchanged files along (collectRebound), whose calls would
// else bind to the only method of a name that the pass happens to have read.
func layerMethodLookupBelow(ctx context.Context, req BuildRequest, plan buildPlan) *lowerLayerMethods {
	keepsLinks := req.Identity.GenerationKind == DirtyLayerGenerationKind &&
		!slices.ContainsFunc(req.Changes, func(c LayerPathChange) bool { return changeSetHasManifest([]string{c.Path}) })
	if req.Base == nil || keepsLinks || layerBaseIsEmpty(req.Base) {
		return nil
	}
	return &lowerLayerMethods{ctx: ctx, base: req.Base, repo: req.RepoPrefix, superseded: supersededPaths(req, plan)}
}

func (l *lowerLayerMethods) find(name string) []*graph.Node {
	reader := lowerLayerReader(l.base)
	var ids []string
	err := graph.VisitNodeDeclarationsByNamesInRepoContext(l.ctx, reader, []string{name}, l.repo, func(n *graph.Node) bool {
		if n == nil || n.Kind != graph.KindMethod && n.Kind != graph.KindFunction || !graph.IsAuditableRepoSourcePath(n.FilePath) {
			return true
		}
		if _, gone := l.superseded[n.FilePath]; !gone {
			ids = append(ids, n.ID)
		}
		return len(ids) < lowerLayerMethodLimit
	})
	if err != nil {
		l.failed.CompareAndSwap(nil, &err)
		return nil
	}
	if len(ids) == 0 {
		return nil
	}
	// The resolver also needs the language and the receiver, which the visit
	// doesn't promise.
	slices.Sort(ids)
	rows := reader.GetNodesByIDs(ids)
	nodes := make([]*graph.Node, 0, len(ids))
	for _, id := range slices.Compact(ids) {
		if n := rows[id]; n != nil {
			nodes = append(nodes, n)
		}
	}
	return nodes
}

func (l *lowerLayerMethods) err() error {
	if l == nil {
		return nil
	}
	if failed := l.failed.Load(); failed != nil {
		return *failed
	}
	return nil
}
