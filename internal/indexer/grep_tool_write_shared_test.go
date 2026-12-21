package indexer

import (
	"path/filepath"
	"testing"
	"time"
)

// toolWriteTestIndexer indexes main.go and other.go with a trigram budget
// that builds on first demand, or never when maxLive is zero.
func toolWriteTestIndexer(t *testing.T, maxLive int) (string, *Indexer) {
	t.Helper()
	now := time.Unix(1_700_000_000, 0)
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc Original() int { return 0 }\n")
	writeTestFile(t, filepath.Join(dir, "other.go"), "package main\n\nfunc Other() {}\n")
	return dir, &Indexer{
		rootPath:              dir,
		fileMtimes:            map[string]int64{"main.go": 1, "other.go": 1},
		trigramBudgetOverride: newTestTrigramBudget(time.Hour, maxLive, &now),
	}
}
