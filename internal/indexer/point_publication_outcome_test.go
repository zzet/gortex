//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func TestStandaloneSQLitePointReportsCommittedTarget(t *testing.T) {
	for _, ingest := range []string{"0", "1"} {
		t.Run(ingest, func(t *testing.T) {
			t.Setenv("GORTEX_SQLITE_JSONB_INGEST", ingest)
			idx, store := newSQLiteIndexer(t)
			t.Cleanup(idx.Close)
			idx.SetRepoPrefix("fixture")
			root := t.TempDir()
			path := filepath.Join(root, "point.go")
			const before = "package fixture\nfunc Original() {}\n"
			writeFile(t, path, before)
			_, err := idx.Index(root)
			require.NoError(t, err)
			watcher, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
			require.NoError(t, err)
			// Own the real watcher lifecycle while keeping native events off the edited file.
			require.NoError(t, watcher.Start([]string{t.TempDir()}))
			t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
			const id = "fixture/point.go::Added"
			require.Nil(t, store.GetNode(id))
			writeFile(t, path, before+"func Added() {}\n")

			result, err := watcher.reindexPointPathRaw(idx, path, 0, nil, nil, true, nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Empty(t, result.FailedFiles)
			require.NotNil(t, store.GetNode(id))
			require.True(t, result.pointPublicationCommitted)
		})
	}
}

func TestInMemoryPointPublicationRequiresAcceptedOwner(t *testing.T) {
	const target = "fixture/z.go"
	store := graph.New()
	idx := newTestIndexer(store)
	t.Cleanup(idx.Close)
	preserved := &graph.Node{ID: "fixture/string::shared", FilePath: "fixture/a.go", Kind: graph.KindString, Name: "shared"}
	store.AddNode(preserved)
	later := *preserved
	later.FilePath = target
	batch := &reparsePendingEnrichmentBatch{pointPublicationTarget: target}
	idx.addIncrementalNodes([]*graph.Node{&later}, nil, batch)
	require.Equal(t, preserved.FilePath, store.GetNode(preserved.ID).FilePath)
	require.False(t, batch.pointPublicationCommitted, "a suppressed shared copy cannot publish the target path")

	accepted := &graph.Node{ID: target + "::Point", FilePath: target, Kind: graph.KindFunction, Name: "Point"}
	idx.addIncrementalNodes([]*graph.Node{accepted}, nil, batch)
	require.Equal(t, target, store.GetNode(accepted.ID).FilePath)
	require.True(t, batch.pointPublicationCommitted)
}
