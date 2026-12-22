package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

func writeWatcherExclusionFixture(t testing.TB, root string) {
	t.Helper()
	for _, dir := range []string{"src", "node_modules/pkg/a/b/c/d/e/f", ".claude"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"src/main.go", "node_modules/pkg/index.js", "node_modules/pkg/a/b/c/d/e/f/index.js", ".claude/mcp.json"} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte("fixture\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
