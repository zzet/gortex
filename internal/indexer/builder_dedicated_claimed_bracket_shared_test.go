package indexer

import (
	"errors"
	"os"
	"testing"
)

// walBytes is the size of the store's write-ahead log. A TRUNCATE checkpoint
// resets it to zero; a PASSIVE one copies frames back and leaves the file
// where it is, which is the whole difference this file measures.
func walBytes(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("stat the write-ahead log %s: %v", path, err)
	}
	return info.Size()
}
