package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
)

const analysisWiringViewGeneration = int64(5)

// seedAnalysisWiringStore writes one small connected corpus into the base
// generation and a different one into analysisWiringViewGeneration, so a
// cache stamped with the wrong generation describes visibly wrong content.
func seedAnalysisWiringStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "analysis_view_gen.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.AddBatch([]*graph.Node{
		{ID: "pkg/base.go::BaseAlpha", Kind: graph.KindFunction, Name: "BaseAlpha", FilePath: "pkg/base.go", Language: "go"},
		{ID: "pkg/base.go::BaseBeta", Kind: graph.KindFunction, Name: "BaseBeta", FilePath: "pkg/base.go", Language: "go"},
	}, []*graph.Edge{
		{From: "pkg/base.go::BaseAlpha", To: "pkg/base.go::BaseBeta", Kind: graph.EdgeCalls, FilePath: "pkg/base.go", Line: 3},
	})

	overlay := store.AtGeneration(analysisWiringViewGeneration)
	require.NotNil(t, overlay)
	overlay.AddBatch([]*graph.Node{
		{ID: "pkg/overlay.go::OverlayAlpha", Kind: graph.KindFunction, Name: "OverlayAlpha", FilePath: "pkg/overlay.go", Language: "go"},
		{ID: "pkg/overlay.go::OverlayBeta", Kind: graph.KindFunction, Name: "OverlayBeta", FilePath: "pkg/overlay.go", Language: "go"},
	}, []*graph.Edge{
		{From: "pkg/overlay.go::OverlayAlpha", To: "pkg/overlay.go::OverlayBeta", Kind: graph.EdgeCalls, FilePath: "pkg/overlay.go", Line: 4},
	})
	return store
}

// newAnalysisWiringServer builds the real divergence: an indexer holding the
// base handle (what backendStore returns) and a server graph pinned to the
// routed generation (what the analysis passes walk).
func newAnalysisWiringServer(t *testing.T, store *store_sqlite.Store) (*Server, *store_sqlite.Store) {
	t.Helper()
	overlay := store.AtGeneration(analysisWiringViewGeneration)
	idx := indexer.New(store, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	require.Equal(t, int64(0), idx.Graph().(*store_sqlite.Store).ViewGeneration(),
		"the indexer must hold the base handle for this case to mean anything")

	server := NewServer(query.NewEngine(overlay), overlay, idx, nil, zap.NewNop(), nil)
	// Registered before the store's own Close cleanup runs (cleanups run LIFO,
	// and the store's was registered first), so the prune RunAnalysis spawns
	// finishes while the database is still open.
	t.Cleanup(server.DrainBackground)
	return server, overlay
}
