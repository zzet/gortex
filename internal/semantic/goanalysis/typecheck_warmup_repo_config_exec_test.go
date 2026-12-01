package goanalysis

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// TestDirtyGoDirsRunsNoRepositoryPrograms runs the warm-up's dirty-package
// probe in a hostile repository and in a hostile repository nested under a
// tracked root.
func TestDirtyGoDirsRunsNoRepositoryPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	dirtyGoDirs(context.Background(), repo.Dir)
	repo.RequireNotFired(t, "dirtyGoDirs")

	root, nested := hostilegit.NewNested(t)
	dirtyGoDirs(context.Background(), filepath.Join(nested.Dir))
	nested.RequireNotFired(t, "dirtyGoDirs in a nested repository")
	dirtyGoDirs(context.Background(), root)
	nested.RequireNotFiredExcept(t, "dirtyGoDirs in the tracked root", hostilegit.SubmoduleFilterResidual)
}
