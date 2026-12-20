//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// Given a Go repository whose stored rows carry a go-types confirmation and
// whose stored "go" extractor version predates the last bump that must
// restate Go files, when the repository is reconciled, then its unchanged Go
// files are re-derived from source without reusing the prior resolutions
// (the confirmation is gone) and queued for semantic enrichment again, so the
// running go-types pass writes its current output. A directory discovery
// cannot read keeps the repository-wide snapshot unstamped, but the restated
// language is stamped on its own, so the next reconcile does not restate it
// again.
func TestGoExtractorBumpRestatesFilesAndQueuesGoTypes(t *testing.T) {
	t.Run("clean", func(t *testing.T) { testGoExtractorBumpRestates(t, false) })
	t.Run("unreadable_dir", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory permissions do not make a directory unreadable on Windows")
		}
		testGoExtractorBumpRestates(t, true)
	})
}

func testGoExtractorBumpRestates(t *testing.T, unreadableDir bool) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "main.go"), "package sample\n\nfunc Alpha() {}\n\nfunc Beta() { Alpha() }\n")
	entry := config.RepoEntry{Path: root, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	seed := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = seed.IndexAll()
	require.NoError(t, err)
	seedIdx := seed.GetIndexer("repo")
	prior := seedIdx.FileMtimes()

	call := func() *graph.Edge {
		t.Helper()
		for _, e := range store.GetOutEdges(seedIdx.prefixPath("main.go") + "::Beta") {
			if e.Kind == graph.EdgeCalls {
				return e
			}
		}
		t.Fatal("Beta's call edge is missing")
		return nil
	}
	confirmed := call()
	confirmed.Confidence, confirmed.ConfidenceLabel = 1.0, "EXTRACTED"
	if confirmed.Meta == nil {
		confirmed.Meta = map[string]any{}
	}
	confirmed.Meta["semantic_source"] = "go-types"
	store.PersistEdgeAttributesBatch([]*graph.Edge{confirmed})
	require.Equal(t, "go-types", call().Meta["semantic_source"])

	// The snapshot of the binary before the last restating "go" bump.
	state, found, err := store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	require.True(t, found)
	older := extractorVersionsSnapshot()
	older["go"] = extractorRestateVersions["go"] - 1
	encoded, err := json.Marshal(older)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))

	if unreadableDir {
		locked := filepath.Join(root, "locked")
		require.NoError(t, os.MkdirAll(locked, 0o755))
		writeFile(t, filepath.Join(locked, "x.go"), "package locked\n")
		require.NoError(t, os.Chmod(locked, 0))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if _, err := os.ReadDir(locked); err == nil {
			t.Skip("directory permissions are not enforced for this user")
		}
	}

	restarted := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = restarted.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)

	assert.Nil(t, call().Meta["semantic_source"], "the restage re-derives the file instead of keeping the prior confirmation")
	idx := restarted.GetIndexer("repo")
	files, _, _ := idx.deferredEnrichScope()
	assert.True(t, idx.pendingEnrich.Load(), "the restated files are queued for semantic enrichment")
	assert.Contains(t, files, idx.prefixPath("main.go"))

	state, _, err = store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	assert.NotContains(t, ExtractorVersionStaleLangs(state.ExtractorVersions), "go", "the restage fires once per bump")
	if !unreadableDir {
		assert.Empty(t, ExtractorVersionStaleLangs(state.ExtractorVersions))
	}
}
