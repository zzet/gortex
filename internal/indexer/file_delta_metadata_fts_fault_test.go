//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/testdsn"
)

type symbolFTSFaultStore struct {
	*store_sqlite.Store
	afterFTS func([]graph.SymbolFTSItem, error) error
}

func (s *symbolFTSFaultStore) BatchUpsertSymbolFTS(items []graph.SymbolFTSItem) error {
	err := s.Store.BatchUpsertSymbolFTS(items)
	if s.afterFTS != nil {
		return s.afterFTS(items, err)
	}
	return err
}

func TestPartialPatchWriteCharacterizesMetadataBeforeFTS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.go")
	const before = "package main\n\n// old docs\nfunc Value() int { return 0 }\n"
	const after = "package main\n\n// new docs\nfunc Value() int { return 0 }\n"
	writeTestFile(t, path, before)
	backing, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backing.Close()) })
	store := &symbolFTSFaultStore{Store: backing}
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	cfg := config.Default()
	cfg.Index.Workers = 1
	idx := New(store, registry, cfg.Index, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err = idx.Index(dir)
	require.NoError(t, err)

	rel := idx.relKey(path)
	graphPath := idx.prefixPath(rel)
	prior := backing.GetFileNodes(graphPath)
	var symbolID string
	for _, node := range prior {
		if node != nil && node.Kind == graph.KindFunction && node.Name == "Value" {
			symbolID = node.ID
			break
		}
	}
	require.NotEmpty(t, symbolID)
	const oldTokens = "priorftsprobe"
	require.NoError(t, backing.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{{NodeID: symbolID, Tokens: oldTokens}}))

	// A separate read-only SQLite connection sees both persisted surfaces.
	reader, err := sql.Open("sqlite", testdsn.FileURI(backing.Path(), "mode=ro"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	persisted := func() (string, string) {
		t.Helper()
		var hash, tokens string
		require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT content_hash FROM files
			WHERE view_gen = 0 AND repo_prefix = ? AND file_path = ?`, idx.repoPrefix, graphPath).Scan(&hash))
		require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT f.tokens FROM symbol_fts f
			JOIN symbol_fts_rowid r ON r.fts_rowid = f.rowid
			WHERE r.view_gen = 0 AND r.node_id = ?`, symbolID).Scan(&tokens))
		return hash, tokens
	}
	hash, tokens := persisted()
	require.Equal(t, contentHashForSource([]byte(before)), hash)
	require.Equal(t, oldTokens, tokens)

	initial := indexedFileMtime(t, idx, path)
	updatedAt := initial.Add(2 * time.Second)
	writeTestFile(t, path, after)
	require.NoError(t, os.Chtimes(path, updatedAt, updatedAt))
	// The production FTS transaction replaces the rowid map after writing
	// the virtual table. A real SQLite abort here rolls the whole FTS
	// transaction back without changing the prior metadata commit.
	writer, err := sql.Open("sqlite", testdsn.FileURI(backing.Path(), "mode=rw"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `CREATE TRIGGER reject_symbol_fts
		BEFORE INSERT ON symbol_fts_rowid BEGIN
		SELECT RAISE(ABORT, 'cd1b symbol FTS fault'); END`)
	require.NoError(t, err)
	var writes []graph.SymbolFTSItem
	var ftsErr error
	calls := 0
	store.afterFTS = func(items []graph.SymbolFTSItem, err error) error {
		calls++
		writes = append(writes, items...)
		ftsErr = err
		if err != nil {
			return fmt.Errorf("fixture FTS phase: %w", context.DeadlineExceeded)
		}
		return nil
	}
	result, patchErr := idx.incrementalPointWatcherPath(dir, path)
	require.Equal(t, 1, calls, "the point patch must try one symbol FTS batch")
	require.ErrorContains(t, ftsErr, "cd1b symbol FTS fault", "the real point executor must hit the SQLite trigger")
	var attemptedTokens string
	for _, item := range writes {
		if item.NodeID == symbolID {
			attemptedTokens = item.Tokens
			break
		}
	}
	require.NotEmpty(t, attemptedTokens)
	require.NotEqual(t, oldTokens, attemptedTokens)
	hash, tokens = persisted()
	require.Equal(t, contentHashForSource([]byte(after)), hash, "metadata committed before FTS failed")
	require.Equal(t, oldTokens, tokens, "the failed SQLite transaction must leave the prior symbol FTS document")
	require.NoError(t, patchErr, "the current point executor logs the FTS deadline and returns success")
	require.NotNil(t, result)
	require.Positive(t, result.DerivedInvalidation.MetadataOnlyFiles)
	require.Empty(t, result.FailedFiles)
	require.Equal(t, updatedAt.UnixNano(), idx.FileMtimes()[rel])
	matches := idx.indexedFileReceiptMatches(path)
	require.True(t, matches, "current indexed receipt matches committed metadata and source despite stale FTS")

	retry, err := idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	require.NotNil(t, retry)
	require.Zero(t, retry.StaleFileCount, "ordinary single-path reindex has no reparse to clear a failed receipt")
	require.Equal(t, 1, calls, "the reindex does not retry the failed FTS write")
	hash, tokens = persisted()
	require.Equal(t, contentHashForSource([]byte(after)), hash)
	require.Equal(t, oldTokens, tokens)
	t.Logf("indexed receipt matches=%t, single-path stale files=%d, prior FTS tokens preserved", matches, retry.StaleFileCount)

	// Remove only the test-owned fault and prove the same real SQLite
	// operation can store the intended document.
	_, err = writer.ExecContext(t.Context(), `DROP TRIGGER reject_symbol_fts`)
	require.NoError(t, err)
	require.NoError(t, backing.BatchUpsertSymbolFTS(writes))
	hash, tokens = persisted()
	require.Equal(t, contentHashForSource([]byte(after)), hash)
	require.Equal(t, attemptedTokens, tokens)
}
