package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// inertTestWatcher builds a steady-state indexed repo. The explicit IndexFile
// stamps the tiered fingerprints; separate coverage below proves an old DB's
// first patch remains conservative.
func inertTestWatcher(t *testing.T, fileName, content string) (string, *Indexer, *Watcher) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, fileName)
	writeTestFile(t, path, content)

	g := graph.New()
	idx := newTestIndexer(g)
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	require.NoError(t, idx.IndexFile(path))

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	return dir, idx, w
}

func nodeByName(t *testing.T, idx *Indexer, relPath, name string) *graph.Node {
	t.Helper()
	for _, n := range idx.graph.GetFileNodes(relPath) {
		if n.Name == name {
			return n
		}
	}
	t.Fatalf("node %q not found in %s", name, relPath)
	return nil
}

func callEdge(t *testing.T, idx *Indexer, from string) *graph.Edge {
	t.Helper()
	for _, edge := range idx.graph.GetOutEdges(from) {
		if edge.Kind == graph.EdgeCalls {
			return edge
		}
	}
	t.Fatalf("call edge not found for %s", from)
	return nil
}
