//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type coldReadCounter struct {
	source.ContentSource
	mu    sync.Mutex
	reads map[string]int
}

func (s *coldReadCounter) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	s.mu.Lock()
	s.reads[path]++
	s.mu.Unlock()
	return s.ContentSource.Open(path)
}

func TestFirstIndexPublicationFailureDoesNotOwnLaterEdits(t *testing.T) {
	for _, core := range []bool{false, true} {
		for _, watch := range []bool{false, true} {
			t.Run(fmt.Sprintf("core=%t/watch=%t", core, watch), func(t *testing.T) {
				store, _ := newFirstIndexStore(t)
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				root := t.TempDir()
				for i := 0; i < 3; i++ {
					writeFile(t, filepath.Join(root, fmt.Sprintf("file%04d.py", i)), fmt.Sprintf("def value%d():\n    return %d\n", i, i))
				}
				idx := newFirstIndexBulkIndexer(t, store, "repo")
				if core {
					idx.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
				}
				db, err := sql.Open("sqlite", store.Path())
				require.NoError(t, err)
				defer db.Close()
				_, err = db.Exec("CREATE TRIGGER refuse_cold_publication BEFORE INSERT ON repo_index_state BEGIN SELECT RAISE(ABORT,'publication refused'); END")
				require.NoError(t, err)
				_, err = idx.IndexCtx(t.Context(), root)
				require.ErrorContains(t, err, "publication refused")
				require.True(t, idx.coldCompletionPending.Load())
				_, err = db.Exec("DROP TRIGGER refuse_cold_publication")
				require.NoError(t, err)
				writeFile(t, filepath.Join(root, "file0001.py"), "def unobserved_save():\n    return 100\n")
				path := filepath.Join(root, "file0000.py")
				writeFile(t, path, "def edited():\n    return 99\n")
				fs, err := source.NewFilesystemSource(root)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, fs.Close()) })
				reads := &coldReadCounter{ContentSource: fs, reads: make(map[string]int)}
				idx.SetContentSource(reads)
				if watch {
					watcher, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
					require.NoError(t, err)
					// Exercise the real patch door without starting an OS event loop.
					err = watcher.patchGraph(path, ChangeModified)
					require.NoError(t, err)
				} else {
					require.NoError(t, idx.IndexFile(path))
				}
				reads.mu.Lock()
				defer reads.mu.Unlock()
				require.NotZero(t, reads.reads["file0000.py"])
				require.Zero(t, reads.reads["file0001.py"], "unrelated save must not enter this edit's read set")
				require.Zero(t, reads.reads["file0002.py"])
				require.False(t, idx.coldCompletionReady.Load())
				require.True(t, idx.coldCompletionPending.Load())
				if core {
					row, found, err := store.ContractBoundaryReceiptContext(t.Context(), "repo", "", "repo/file0000.py")
					require.NoError(t, err)
					require.True(t, found)
					require.True(t, row.Accepted)
				}
				_, found, err := store.GetRepoIndexState("repo")
				require.NoError(t, err)
				require.False(t, found)
			})
		}
	}
}

// The metadata projection is the entrance to the expensive source/hash/AST
// proof. Observe it without replacing the real filesystem source or census.
func TestFirstIndexFreshCompletionDoesNotValidateFreshInputs(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := firstIndexFixtureRepo(t)
	counted := &coldMetadataCounter{Store: store, paths: make(map[string]int)}
	idx := newFirstIndexBulkIndexer(t, counted, "repo")
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.Len(t, store.LoadFileMtimes("repo"), 1)
	require.Empty(t, counted.paths, "fresh files must not enter retained-source proof")
	require.Zero(t, counted.rebuilds, "fresh completion must not rebuild reference facts for the whole repository")
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
}

func TestFirstIndexDispatchRefusalNeverPublishes(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := firstIndexFixtureRepo(t)
	idx := newFirstIndexBulkIndexer(t, store, "repo")
	refused := errors.New("dispatch no longer needed")
	checks := 0
	idx.passCheckNeeded = func(context.Context) error { checks++; return refused }
	_, err := idx.IndexCtx(t.Context(), root)
	require.ErrorIs(t, err, refused)
	require.Equal(t, 1, checks)
	require.Empty(t, store.LoadFileMtimes("repo"))
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found)
	require.False(t, idx.coldCompletionReady.Load())
}

type coldMetadataCounter struct {
	*store_sqlite.Store
	paths      map[string]int
	proofPaths map[string]int
	rebuilds   int
}

func (s *coldMetadataCounter) RebuildRefFactsForRepos(repos []string) error {
	s.rebuilds++
	return s.Store.RebuildRefFactsForRepos(repos)
}

func (s *coldMetadataCounter) FileMetasByPaths(repo string, paths []string) (map[string]graph.FileMetaRow, error) {
	for _, path := range paths {
		s.paths[path]++
		if len(paths) > 1 {
			if s.proofPaths == nil {
				s.proofPaths = make(map[string]int)
			}
			s.proofPaths[path]++
		}
	}
	return s.Store.FileMetasByPaths(repo, paths)
}

func TestFirstIndexRecoveryProvesRetainedInputsOnce(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprint(batch), func(t *testing.T) {
			store, _, root, prior := partialColdRecoveryFixture(t, false)
			counted := &coldMetadataCounter{Store: store, paths: make(map[string]int)}
			registry := parser.NewRegistry()
			registry.Register(languages.NewPythonExtractor())
			mi := NewMultiIndexer(counted, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			if batch {
				mi.BeginParallelBatch()
			}
			_, err := mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
			require.NoError(t, err)
			if batch {
				require.NoError(t, mi.RunPreEnrichResolve(t.Context(), map[string]struct{}{"repo": {}}, nil))
				mi.RunDeferredPassesAllResult(t.Context())
				require.NoError(t, mi.RunGlobalResolveContext(t.Context()))
				mi.EndBatchContext(t.Context())
				require.NoError(t, mi.CompleteColdIndexes(t.Context()))
			}
			require.Zero(t, counted.rebuilds, "cold completion must not eagerly materialize an optional whole-repository sidecar")
			// This two-file fixture distinguishes the batched historical proof
			// from singleton checks of bytes already consumed by contract readers.
			require.Len(t, prior, 2)
			for path := range prior {
				require.Equal(t, 1, counted.proofPaths["repo/"+path], "retained proof must not repeat at prepare or publication")
			}
		})
	}
}
