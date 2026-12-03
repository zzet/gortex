package indexer

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
)

func TestTrackRepoStoreSpace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	t.Run("zero_before_index_and_positive_retry", func(t *testing.T) {
		dbDir := t.TempDir()
		store := openTrackSpaceTestStore(t, filepath.Join(dbDir, "graph.sqlite"))
		mi := newTrackSpaceTestIndexer(t, store)
		existing := config.RepoEntry{Path: setupRepoDir(t, "existing"), Name: "existing"}
		candidate := config.RepoEntry{Path: setupRepoDir(t, "candidate"), Name: "candidate"}
		require.NotEqual(t, dbDir, candidate.Path)
		require.Equal(t, dbDir, filepath.Dir(store.Path()))

		var available uint64 = 1
		var probed []string
		mi.trackDiskAvail = func(dir string) (uint64, error) {
			probed = append(probed, dir)
			return available, nil
		}
		result, err := mi.TrackRepoCtx(t.Context(), existing)
		require.NoError(t, err)
		require.NotNil(t, result)
		existingMeta := mi.GetMetadata(existing.Name)
		require.NotNil(t, existingMeta)
		const existingNode = "existing/main.go::Hello"
		const candidateNode = "candidate/main.go::Hello"
		require.NotNil(t, store.GetNode(existingNode))
		nodesBefore := store.NodeCount()

		available = 0
		probed = nil
		reporter := &recordingReporter{}
		ctx := progress.WithReporter(t.Context(), reporter)
		result, err = mi.TrackRepoCtx(ctx, existing)
		require.NoError(t, err)
		require.Nil(t, result, "an already registered root needs no new index")
		require.Empty(t, probed, "dedup must happen before the volume check")
		require.Empty(t, reporter.stages())

		result, err = mi.TrackRepoCtx(ctx, candidate)
		assert.ErrorIs(t, err, ErrTrackStoreSpace)
		assert.Nil(t, result)
		assertTrackSpaceProbeDir(t, dbDir, probed)
		assert.Empty(t, reporter.stages(), "refuse before the full-index walk")
		assert.Nil(t, mi.GetMetadata(candidate.Name))
		assert.Nil(t, mi.configMgr.Global().FindRepoByPath(candidate.Path))
		assert.Nil(t, store.GetNode(candidateNode))
		assert.Equal(t, nodesBefore, store.NodeCount())
		require.Same(t, existingMeta, mi.GetMetadata(existing.Name))
		require.NotNil(t, store.GetNode(existingNode))
		if !errors.Is(err, ErrTrackStoreSpace) {
			return
		}

		available = 1
		probed = nil
		result, err = mi.TrackRepoCtx(ctx, candidate)
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, candidate.Name, result.RepoPrefix)
		assertTrackSpaceProbeDir(t, dbDir, probed)
		assert.Contains(t, reporter.stages(), "walking files")
		assert.NotNil(t, mi.GetMetadata(candidate.Name))
		assert.NotNil(t, store.GetNode(candidateNode))
	})

	t.Run("escaped_uri_probe_error_is_unknown", func(t *testing.T) {
		dbDir := filepath.Join(t.TempDir(), "graph store")
		require.NoError(t, os.Mkdir(dbDir, 0o700))
		file := filepath.Join(dbDir, "graph.sqlite")
		path := filepath.ToSlash(file)
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		dsn := (&url.URL{Scheme: "file", Path: path}).String()
		store := openTrackSpaceTestStore(t, dsn)
		require.FileExists(t, file)
		mi := newTrackSpaceTestIndexer(t, store)
		var probed []string
		mi.trackDiskAvail = func(dir string) (uint64, error) {
			probed = append(probed, dir)
			return 0, errors.New("disk availability is unknown")
		}
		entry := config.RepoEntry{Path: setupRepoDir(t, "unknown"), Name: "unknown"}
		result, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.NotNil(t, store.GetNode("unknown/main.go::Hello"))
		assertTrackSpaceProbeDir(t, dbDir, probed)
	})

	t.Run("file_alias_uses_target_directory", func(t *testing.T) {
		dbDir := t.TempDir()
		dbPath := filepath.Join(dbDir, "graph.sqlite")
		require.NoError(t, os.WriteFile(dbPath, nil, 0o600))
		aliasPath := filepath.Join(t.TempDir(), "graph-alias.sqlite")
		if err := os.Symlink(dbPath, aliasPath); err != nil {
			t.Skipf("file symlinks unavailable: %v", err)
		}
		store := openTrackSpaceTestStore(t, aliasPath)
		mi := newTrackSpaceTestIndexer(t, store)
		var probed []string
		mi.trackDiskAvail = func(dir string) (uint64, error) {
			probed = append(probed, dir)
			return 0, nil
		}
		entry := config.RepoEntry{Path: setupRepoDir(t, "alias"), Name: "alias"}
		result, err := mi.TrackRepoCtx(t.Context(), entry)
		assert.ErrorIs(t, err, ErrTrackStoreSpace)
		assert.Nil(t, result)
		assertTrackSpaceProbeDir(t, dbDir, probed)
		assert.Nil(t, store.GetNode("alias/main.go::Hello"))
	})

	t.Run("memory_sqlite_skips_probe", func(t *testing.T) {
		store := openTrackSpaceTestStore(t, ":memory:")
		mi := newTrackSpaceTestIndexer(t, store)
		probeCalls := 0
		mi.trackDiskAvail = func(string) (uint64, error) {
			probeCalls++
			return 0, nil
		}
		entry := config.RepoEntry{Path: setupRepoDir(t, "memory"), Name: "memory"}
		result, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.NotNil(t, store.GetNode("memory/main.go::Hello"))
		assert.Zero(t, probeCalls)
	})
}

func assertTrackSpaceProbeDir(t *testing.T, dir string, probed []string) {
	t.Helper()
	if !assert.Len(t, probed, 1, "expected one SQLite volume probe") {
		return
	}
	want, err := os.Stat(dir)
	require.NoError(t, err)
	actual, err := os.Stat(probed[0])
	require.NoError(t, err)
	assert.True(t, os.SameFile(want, actual), "probed %q, want SQLite directory %q", probed[0], dir)
}

func openTrackSpaceTestStore(t *testing.T, path string) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func newTrackSpaceTestIndexer(t *testing.T, store graph.Store) *MultiIndexer {
	t.Helper()
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	return mi
}
