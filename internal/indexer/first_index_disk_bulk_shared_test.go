package indexer

import (
	"fmt"
	"path/filepath"
	"testing"
)

func diskBulkRepo(t *testing.T, count int) string {
	t.Helper()
	dir := t.TempDir()
	for i := range count {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("file%04d.py", i)), fmt.Sprintf("def fetch%d(url):\n    return url\n", i))
	}
	return dir
}
