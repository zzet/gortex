package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/rerank"
)

func contractCoreExclusionReader(reader graph.Reader, ctx context.Context, cache *contractCoreExclusionCache, timing *rerank.CoreEdgeTiming) graph.Reader {
	return wrapContractCoreEdges(&contractCoreEdges{Reader: reader, ctx: ctx, edgeTiming: timing, exclusions: cache})
}
