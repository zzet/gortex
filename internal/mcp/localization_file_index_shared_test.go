package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type boundedFileCall struct {
	path  string
	scope graph.LocalizationNodeScope
	limit int
}

type boundedFileStoreProbe struct {
	graph.Store
	calls []boundedFileCall
	read  func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error)
}

func (store *boundedFileStoreProbe) FindFileNodesBounded(
	ctx context.Context,
	path string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	store.calls = append(store.calls, boundedFileCall{path: path, scope: scope, limit: limit})
	return store.read(ctx, path, scope, limit)
}
