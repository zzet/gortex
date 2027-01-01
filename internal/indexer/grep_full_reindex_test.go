//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestFullReindexIsNotHiddenByALaterPatch covers a full pass that changes many
// files without naming them, followed by one ordinary edit. Patching only the
// edited file must not mark the text index as current: every other file the
// full pass read would stay searchable by its old content alone.
func TestFullReindexIsNotHiddenByALaterPatch(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc Original() {}\n")
	writeTestFile(t, filepath.Join(dir, "other.go"), "package main\n\nfunc Other() {}\n")
	idx := newTestIndexer(graph.New())
	now := time.Unix(1_700_000_000, 0)
	idx.trigramBudgetOverride = newTestTrigramBudget(time.Hour, 3, &now)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	require.Len(t, idx.GrepText(t.Context(), "Original", 10), 1)
	require.NotNil(t, idx.trigramSearcher)

	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc ChangedByCheckout() {}\n")
	_, err = idx.Index(dir)
	require.NoError(t, err)
	require.Zero(t, idx.trigramBudgetOverride.live(), "the budget must not count an index that is gone")
	require.Zero(t, idx.trigramBudgetOverride.stats().Bytes)
	writeTestFile(t, filepath.Join(dir, "other.go"), "package main\n\nfunc EditedLater() {}\n")
	idx.noteTrigramDirty("other.go")
	idx.indexGen.Add(1)

	requireOneMatch(t, idx.GrepText(t.Context(), "EditedLater", 10), "other.go", 3)
	requireOneMatch(t, idx.GrepText(t.Context(), "ChangedByCheckout", 10), "main.go", 3)
}
