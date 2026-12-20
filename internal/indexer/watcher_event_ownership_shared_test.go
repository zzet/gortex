package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func watcherSymbolNames(nodes []*graph.Node) []string {
	names := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node != nil && node.Kind != graph.KindFile && node.Kind != graph.KindImport {
			names = append(names, node.Name)
		}
	}
	return names
}

func indexedFileMtime(t *testing.T, idx *Indexer, path string) time.Time {
	t.Helper()
	mtime, ok := idx.FileMtimes()[idx.relKey(path)]
	require.True(t, ok)
	return time.Unix(0, mtime)
}

func requireNoWatcherEvent(t *testing.T, w *Watcher) {
	t.Helper()
	select {
	case event := <-w.Events():
		t.Fatalf("unexpected watcher event: %+v", event)
	default:
	}
}
