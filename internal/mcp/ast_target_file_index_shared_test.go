package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type astTargetBoundedStore struct {
	graph.Store
	calls []boundedFileCall
	read  func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error)
}

func (store *astTargetBoundedStore) readReviewFileVersions(ctx context.Context, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	return readSelectedReviewFileVersions(ctx, store.Store, keys)
}

func (store *astTargetBoundedStore) AllNodes() []*graph.Node {
	panic("AST enclosing lookup must not call AllNodes")
}

func (store *astTargetBoundedStore) FindFileNodesBounded(
	ctx context.Context,
	path string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	store.calls = append(store.calls, boundedFileCall{path: path, scope: scope, limit: limit})
	return store.read(ctx, path, scope, limit)
}
