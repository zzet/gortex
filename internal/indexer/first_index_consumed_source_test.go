//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"database/sql"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/indexer/source"
)

// Inject bytes at the read boundary, without a filesystem race or another scan.
type coldConsumedSource struct {
	source.ContentSource
	bytes string
	reads int
}

func (s *coldConsumedSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	s.reads++
	meta, err := s.Stat(path)
	return io.NopCloser(strings.NewReader(s.bytes)), meta, err
}

func TestFirstIndexConsumedSourceMetadataScope(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := firstIndexFixtureRepo(t)
	idx := newFirstIndexBulkIndexer(t, store, "repo")
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	// Unparsed auxiliary config remains outside the parser identity domain.
	writeFile(t, filepath.Join(root, "application.properties"), "server.port=8080\n")
	data, err := idx.coldRecoverySource("repo/application.properties")
	require.NoError(t, err)
	require.Equal(t, "server.port=8080\n", string(data))
	// A missing identity for existing parser output must never get that exemption.
	require.NoError(t, store.DeleteFileMetasByFiles("repo", []string{"repo/app.py"}))
	_, err = idx.coldRecoverySource("repo/app.py")
	require.ErrorContains(t, err, "missing accepted file metadata")
}

func TestFirstIndexConsumedSourceIdentity(t *testing.T) {
	for _, core := range []bool{false, true} {
		for _, mismatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("core=%t/mismatch=%t", core, mismatch), func(t *testing.T) {
				store, _ := newFirstIndexStore(t)
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				root := t.TempDir()
				accepted := "def value():\n    return 1\n"
				writeFile(t, filepath.Join(root, "app.py"), accepted)
				idx := newFirstIndexBulkIndexer(t, store, "repo")
				if core {
					idx.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
				}
				_, err := idx.IndexCtx(t.Context(), root)
				require.NoError(t, err)
				db, err := sql.Open("sqlite", store.Path())
				require.NoError(t, err)
				defer db.Close()
				_, err = db.Exec("DELETE FROM repo_index_state")
				require.NoError(t, err)
				fs, err := source.NewFilesystemSource(root)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, fs.Close()) })
				// Raw bytes differ even in the matching case: metadata is post-transform.
				consumed := &coldConsumedSource{ContentSource: fs, bytes: "\xef\xbb\xbf" + accepted}
				if mismatch {
					consumed.bytes = "\xef\xbb\xbfdef value():\n    return 2\n"
				}
				idx.SetContentSource(consumed)
				idx.coldCompletionPending.Store(true)
				idx.coldCompletionReady.Store(true)
				err = idx.withOutputGeneration(t.Context(), OutputEntryIndexCtx, func() error {
					data := idx.contractFileSrc("repo/app.py")
					if mismatch {
						require.Nil(t, data)
					} else {
						require.Equal(t, accepted, string(data))
					}
					return nil // Consumers may remember the error instead of returning it.
				})
				require.Equal(t, 1, consumed.reads, "only the actual downstream read is performed")
				require.False(t, idx.coldCompletionReady.Load())
				_, found, stateErr := store.GetRepoIndexState("repo")
				require.NoError(t, stateErr)
				if mismatch {
					require.ErrorContains(t, err, "consumed source differs from accepted parser input")
					require.True(t, idx.coldCompletionPending.Load())
					require.False(t, found)
				} else {
					require.NoError(t, err)
					require.False(t, idx.coldCompletionPending.Load())
					require.True(t, found)
				}
			})
		}
	}
}
