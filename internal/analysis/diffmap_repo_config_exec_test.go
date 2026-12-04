package analysis

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// TestMapGitDiffRunsNoRepositoryPrograms maps diffs in a repository whose
// own config names a textconv driver, an external diff, clean filters and
// an fsmonitor hook.
func TestMapGitDiffRunsNoRepositoryPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	g := graph.New()
	for _, tc := range []struct{ scope, base string }{
		{"all", ""}, {"staged", ""}, {"unstaged", ""}, {"all", "HEAD~1"},
	} {
		repo.Reset(t)
		repo.Dirty(t)
		_, _ = MapGitDiff(g, repo.Dir, "", tc.scope, tc.base)
		_, _, _ = MapGitDiffWithLines(g, repo.Dir, "", tc.scope, tc.base)
		repo.RequireNotFired(t, "diff map "+tc.scope+" "+tc.base)
	}
}
