package indexer

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// backdateTree moves every modification time under root an hour into the
// past, as in a workspace nobody edited just now. Stamps taken within
// manifestRacyWindow of a change cannot prove a file unchanged, so a fixture
// written a moment ago would be read again on every pass.
func backdateTree(t *testing.T, root string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	require.NoError(t, filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, old, old)
	}))
}
