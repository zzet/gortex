package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// builderDirtyCheckout builds a repository at tree A, indexes it into store
// while it is still clean, and then makes the working tree diverge from HEAD
// in every way git distinguishes: a staged modification, an unstaged one, an
// unstaged deletion, a staged rename, and an untracked add. The returned
// directory is the checkout the dirty layer describes.
func builderDirtyCheckout(t *testing.T, store *store_sqlite.Store) string {
	t.Helper()
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "checkout")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, builderTreeA())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")

	// The corpus is the committed content, so it is indexed before anything
	// diverges from it.
	builderIndex(t, store, repoDir)

	target := builderTreeB()
	builderWriteFile(t, repoDir, "core.go", target["core.go"])
	builderGit(t, repoDir, "add", "core.go")

	builderWriteFile(t, repoDir, "helper.go", `package fixture

func Helper() {
	// reworked in the working tree
}
`)
	if err := os.Remove(filepath.Join(repoDir, "gone.go")); err != nil {
		t.Fatalf("remove gone.go: %v", err)
	}
	builderGit(t, repoDir, "mv", "oldname.go", "newname.go")
	builderWriteFile(t, repoDir, "added.go", target["added.go"])
	return repoDir
}

func builderWriteFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func builderDirtyIdentity() GenerationIdentity {
	return GenerationIdentity{
		OwnerKind:  "dedicated_graph",
		GraphID:    "graph-fixture",
		LayerID:    "layer-worktree",
		CheckoutID: "checkout-fixture",
	}
}
