package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/search"
)

func requirePublishedVectorStats(
	t *testing.T,
	sw *search.Swappable,
	wantVectorCount int,
	wantChunks bool,
) {
	t.Helper()
	backend, release := sw.AcquireBackend()
	defer release()
	hybrid, ok := backend.(*search.HybridBackend)
	require.True(t, ok, "shared search backend must publish one hybrid layer")
	require.NotNil(t, hybrid.VectorIndex())
	require.Equal(t, wantVectorCount, hybrid.VectorIndex().Count())
	require.Equal(t, wantChunks, hybrid.VectorIndex().HasChunks())
	require.Zero(t, hybrid.VectorSizeBytes(), "multi-repo publication must never retain a repo-local heap copy of the vectors")
}
