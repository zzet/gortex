package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func vectorPersistFixture(t *testing.T, files int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < files; i++ {
		writeFile(t, filepath.Join(dir, "app"+string(rune('a'+i))+".py"), `
def fetch(url):
    return url

def store(value):
    return value
`)
	}
	return dir
}

func newVectorPersistIndexer(t *testing.T, store graph.Store, emb *poolEmbedder) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewPythonExtractor())
	cfg := config.Default().Index
	cfg.Workers = 2
	idx := New(store, reg, cfg, zap.NewNop())
	idx.SetEmbedder(emb)
	return idx
}

func assertDelegatedVectorPublication(t *testing.T, idx *Indexer) {
	t.Helper()
	backend, release := idx.swappable().AcquireBackend()
	defer release()
	hybrid, ok := backend.(*search.HybridBackend)
	require.True(t, ok, "vector publication must install a hybrid backend")
	require.NotNil(t, hybrid.VectorIndex())
	require.Greater(t, hybrid.VectorIndex().Count(), 0)
	require.Zero(t, hybrid.VectorSizeBytes(), "durable delegation must retain no vectors on the heap")
}
