package gitstate

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// TestGitstateRunsNoRepositoryPrograms drives dirty sampling (status, the
// racy-index refresh, HEAD reads), worktree-family inventory and checkout
// HEAD reads against a repository whose own config names a program for
// every executable git key.
func TestGitstateRunsNoRepositoryPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	probes := map[string]func(t *testing.T){
		"dirty-sampler": func(t *testing.T) {
			s, err := NewDirtySampler(repo.Dir, "", "")
			if err != nil {
				t.Fatalf("NewDirtySampler: %v", err)
			}
			_, _ = s.Sample(context.Background())
		},
		"sample-dirty": func(t *testing.T) { _, _ = SampleDirty(context.Background(), repo.Dir) },
		"inventory":    func(t *testing.T) { _, _ = Inventory(context.Background(), repo.Dir) },
		"selector-git": func(t *testing.T) { _, _ = runLocalGit(context.Background(), repo.Dir, "rev-parse", "HEAD") },
	}
	for name, probe := range probes {
		t.Run(name, func(t *testing.T) {
			repo.Reset(t)
			repo.Dirty(t)
			probe(t)
			repo.RequireNotFired(t, name)
		})
	}
}
