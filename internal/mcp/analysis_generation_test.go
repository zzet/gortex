//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// The analysis cache's request-surface half of the payload-view-generation
// axis: the cache is keyed by the payload view generation it was computed
// over, because the store's coarse mutation revision cannot stand in for one.
//
// backendStore() hands back the INDEXER's handle, which reads the base corpus.
// The analysis passes walk s.graph (analysis_persistence.go:
// `analysisGraph := s.graph`). When the server serves a routed view those are
// two different payload generations, and persisting through the base handle
// stamps the cache with a generation the analysis was never computed over.
// The store's mutation revision cannot catch that: it is one coarse
// process-local counter shared by every generation handle.

// TestAnalysisGenerationBackendsFollowTheSelectedViewGeneration pins the
// selector: the analysis writer/query pair is the backend re-pinned to the
// generation s.graph reads, not the indexer's base handle.
//
// Revert-red: point analysisGenerationBackends back at s.backendStore() and
// the asserted generation drops to 0.
func TestAnalysisGenerationBackendsFollowTheSelectedViewGeneration(t *testing.T) {
	store := seedAnalysisWiringStore(t)
	server, _ := newAnalysisWiringServer(t, store)

	require.Equal(t, analysisWiringViewGeneration, server.analysisViewGeneration())

	writer, queryStore := server.analysisGenerationBackends()
	require.NotNil(t, writer)
	require.NotNil(t, queryStore)

	writerHandle, ok := writer.(*store_sqlite.Store)
	require.True(t, ok, "analysis writer must be the sqlite store")
	require.Equal(t, analysisWiringViewGeneration, writerHandle.ViewGeneration(),
		"the analysis writer is pinned to the base corpus, not to the selected view")

	queryHandle, ok := queryStore.(*store_sqlite.Store)
	require.True(t, ok, "analysis query store must be the sqlite store")
	require.Equal(t, analysisWiringViewGeneration, queryHandle.ViewGeneration())

	for name, selected := range map[string]*Server{"base": {graph: store}, "selected-view": server} {
		t.Run(name+"-context-binding", func(t *testing.T) {
			writer, _ := selected.analysisGenerationBackends()
			handle, ok := writer.(*store_sqlite.Store)
			require.True(t, ok, "production selector must retain a concrete bindable SQLite handle")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			bound := bindAnalysisWriteContext(writer, ctx)
			require.Equal(t, handle.ViewGeneration(), bound.(*store_sqlite.Store).ViewGeneration())
			_, accepted, err := bound.BeginAnalysisGeneration(writer.AnalysisMutationRevision(), graph.AnalysisGenerationHeader{FormatVersion: 77})
			require.False(t, accepted)
			require.ErrorIs(t, err, context.Canceled, "selected production writer did not receive the operation context")
		})
	}
}

// TestRunAnalysisPersistsUnderTheSelectedViewGeneration is the
// production-entrypoint trace: the exported RunAnalysis path reaches
// BeginAnalysisGeneration through a generation-pinned handle, so the resulting
// cache is addressable from the selected view and invisible from the base one.
func TestRunAnalysisPersistsUnderTheSelectedViewGeneration(t *testing.T) {
	store := seedAnalysisWiringStore(t)
	server, overlay := newAnalysisWiringServer(t, store)

	server.RunAnalysis()

	header, found, err := overlay.LoadActiveAnalysisHeader(analysisGenerationFormatVersion)
	require.NoError(t, err)
	require.True(t, found, "the selected view has no active analysis after RunAnalysis")
	require.NotZero(t, header.GenerationID)

	// The base corpus never asked for an analysis and must not have gained one.
	_, baseFound, err := store.LoadActiveAnalysisHeader(analysisGenerationFormatVersion)
	require.NoError(t, err)
	require.False(t, baseFound, "the base corpus was handed the routed view's analysis")

	// The cached rows are the selected view's content, not the base's.
	metrics, err := overlay.AnalysisNodeMetrics(header.GenerationID, []string{
		"pkg/overlay.go::OverlayAlpha", "pkg/base.go::BaseAlpha",
	})
	require.NoError(t, err)
	seen := make(map[string]bool, len(metrics))
	for _, metric := range metrics {
		seen[metric.NodeID] = true
	}
	require.True(t, seen["pkg/overlay.go::OverlayAlpha"], "the cached analysis is missing the selected view's node")
	require.False(t, seen["pkg/base.go::BaseAlpha"], "the cached analysis carries a base-corpus node")

	// And the base handle cannot read the routed view's analysis at all.
	_, err = store.AnalysisNodeMetrics(header.GenerationID, []string{"pkg/overlay.go::OverlayAlpha"})
	require.ErrorIs(t, err, graph.ErrAnalysisGenerationInactive)
}

type durableAnalysisReadBindingProbe struct {
	*store_sqlite.Store
	contexts []context.Context
}

func (r *durableAnalysisReadBindingProbe) BindReadContext(ctx context.Context) graph.Reader {
	r.contexts = append(r.contexts, ctx)
	return r.WithReadContext(ctx)
}

func TestPopulateAnalysisBindsColdSelectedProjectionToBackgroundPool(t *testing.T) {
	store := seedAnalysisWiringStore(t)
	server, selected := newAnalysisWiringServer(t, store)
	probe := &durableAnalysisReadBindingProbe{Store: selected}
	server.graph = probe
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cold := server.populateAnalysisContext(ctx, true, true)
	require.False(t, cold.cacheHit)
	require.Equal(t, 1, cold.attempts)
	require.NoError(t, cold.cacheSaveErr)
	header, found, err := selected.LoadActiveAnalysisHeader(analysisGenerationFormatVersion)
	require.NoError(t, err)
	require.True(t, found)
	require.NotZero(t, header.GenerationID)
	_, baseFound, err := store.LoadActiveAnalysisHeader(analysisGenerationFormatVersion)
	require.NoError(t, err)
	require.False(t, baseFound, "the pass may only publish against its selected view")
	metrics, err := selected.AnalysisNodeMetrics(header.GenerationID, []string{
		"pkg/overlay.go::OverlayAlpha", "pkg/base.go::BaseAlpha",
	})
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	require.Equal(t, "pkg/overlay.go::OverlayAlpha", metrics[0].NodeID)
	require.Len(t, probe.contexts, 1)
	coldContext := probe.contexts[0]
	probe.contexts = nil

	warm := server.populateAnalysisContext(ctx, true, true)
	require.True(t, warm.cacheHit)
	require.Empty(t, probe.contexts, "the header hit does not bind or scan a cold projection")

	cancel()
	require.ErrorIs(t, coldContext.Err(), context.Canceled)
	require.True(t, graph.BackgroundReadPoolRequested(coldContext),
		"the cold durable analysis must explicitly bind its selected projection to the background pool")
}
