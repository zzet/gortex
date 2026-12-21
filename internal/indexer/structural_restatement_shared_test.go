package indexer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func structuralRestatementSave(t *testing.T, f *contractJobFixture, name, source string, round int) *IndexResult {
	t.Helper()
	path := filepath.Join(f.root, name)
	writeFile(t, path, source)
	mtime := time.Now().Add(time.Duration(round+1) * time.Minute)
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	// Reuse the real per-file delta's structural mode, retaining normal prior
	// binding reuse rather than clearing resolutions or adding a test hook.
	idx := f.mi.indexers["fixture"]
	previous := idx.reparseKeepingResolutions
	idx.reparseKeepingResolutions = map[string]struct{}{filepath.Clean(path): {}}
	defer func() { idx.reparseKeepingResolutions = previous }()
	result, err := f.mi.IncrementalReindexRepo("fixture", []string{path})
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	return result
}
