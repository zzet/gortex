package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func sparseShapeStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "sparse-proof.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.EnableContractProjectionHistory(t.Context(), 4096))
	return s
}

func sparseShapeLayer(t *testing.T, s *store_sqlite.Store, generation int64, nodes []*graph.Node, masks []store_sqlite.FileMask) (store_sqlite.ContractProjectionFootprint, *graphview.GenerationLayer) {
	t.Helper()
	h := s.AtGeneration(generation)
	h.AddBatch(nodes, nil)
	require.NoError(t, h.SetFileMasks(masks))
	footprint, err := h.ContractProjectionFootprintContext(t.Context(), 65536)
	require.NoError(t, err)
	layer, err := graphview.NewGenerationLayerContext(t.Context(), h)
	require.NoError(t, err)
	return footprint, layer
}

func sparseShapeRead(t *testing.T, reader graph.Reader, name string) []store_sqlite.ContractProjectionDeclaration {
	t.Helper()
	var out []store_sqlite.ContractProjectionDeclaration
	require.NoError(t, graph.VisitNodeDeclarationsByNamesContext(t.Context(), reader, []string{name}, func(n *graph.Node) bool {
		out = append(out, store_sqlite.ContractProjectionDeclaration{ID: n.ID, Name: n.Name, Kind: string(n.Kind), FilePath: n.FilePath, RepoPrefix: n.RepoPrefix})
		return true
	}))
	return out
}
