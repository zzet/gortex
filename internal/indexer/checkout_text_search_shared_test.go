package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/search/trigram"
)

// worktreeWrite replaces one file in a checkout without committing it.
func worktreeWrite(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// grepPaths returns the paths a search matched, sorted by the searcher's own
// order, so an assertion reads as a set of files rather than as line offsets.
func grepPaths(matches []trigram.Match) []string {
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.Path)
	}
	return out
}
