package indexer

import (
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/search/trigram"
)

func textChainCoordinator(t *testing.T) (*coordinatorFixture, *CheckoutCoordinator) {
	t.Helper()
	f := newCoordinatorFixture(t)
	return f, f.coordinator(t, CheckoutCoordinatorConfig{})
}

// textCleanSearcher indexes the worktree from scratch and builds a searcher
// over the file set that index holds: the oracle a checkout searcher must
// agree with.
func textCleanSearcher(t *testing.T, f *coordinatorFixture, label string) *trigram.Searcher {
	t.Helper()
	clean := builderOpenStore(t, "text-clean-"+label)
	builderIndex(t, clean, f.worktree)
	rows, err := clean.FileMetasForRepo(builderRepoPrefix)
	if err != nil {
		t.Fatalf("read the clean file inventory: %v", err)
	}
	var paths []string
	for _, row := range rows {
		if rel, owned := builderRelPath(builderRepoPrefix, row.FilePath); owned {
			paths = append(paths, rel)
		}
	}
	sort.Strings(paths)
	return trigram.Build(f.worktree, paths)
}
