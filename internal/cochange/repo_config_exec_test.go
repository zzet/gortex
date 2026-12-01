package cochange

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// TestMineRunsNoRepositoryPrograms mines history in a repository whose own
// config turns on signature display with a planted gpg program.
func TestMineRunsNoRepositoryPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	_, _ = MineContext(context.Background(), repo.Dir, Options{})
	repo.RequireNotFired(t, "co-change mining")
}
