//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/pathkey"
)

// macOS and Windows fold case, but their volumes can be case-sensitive. Two
// names that differ only in case are one root only if they resolve to one.
func TestSameMutationRootResolvesNamesThatDifferInCase(t *testing.T) {
	base := pathkey.CanonicalExistingRoot(t.TempDir())
	upper, lower, other := filepath.Join(base, "Repo"), filepath.Join(base, "repo"), filepath.Join(base, "other")
	for _, dir := range []string{lower, other} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, upper); err != nil {
		t.Skipf("needs a case-sensitive volume with symlinks: %v", err)
	}
	folds := pathkey.CaseInsensitivePaths
	pathkey.CaseInsensitivePaths = true
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = folds })
	if sameMutationRoot(upper, lower) {
		t.Fatalf("%s links to %s and was taken for %s", upper, other, lower)
	}
	if !sameMutationRoot(upper, other) || !sameMutationRoot(lower, lower) {
		t.Fatal("a link and its target, or one root and itself, were told apart")
	}
}
