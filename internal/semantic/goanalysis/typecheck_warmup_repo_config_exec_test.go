package goanalysis

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/semantic"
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
	nested.RequireNotFired(t, "dirtyGoDirs in the tracked root")
}

// TestGoPackagesLoadRunsNoRepositoryPrograms loads a main package from a
// hostile checkout through the loaders Gortex uses. A go command that
// stamps version-control information runs git there, honouring the
// checkout's own fsmonitor and filters; every load must keep it off.
func TestGoPackagesLoadRunsNoRepositoryPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	if err := os.WriteFile(filepath.Join(repo.Dir, "go.mod"), []byte("module example.com/hostile\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := NewProvider(ModeTypeCheck, false, zap.NewNop())
	if _, err := p.runListing(context.Background(), repo.Dir, []string{"./..."}, nil); err != nil {
		t.Fatalf("runListing: %v", err)
	}
	repo.RequireNotFired(t, "type-check listing")
	repo.Dirty(t)
	if loadable, real, _ := p.probeGoPackagesLoadable(context.Background(), repo.Dir); !loadable || real < 1 {
		t.Fatalf("hostile module not loadable: loadable=%v real=%d", loadable, real)
	}
	if _, _, err := p.planWarmupTargets(context.Background(), repo.Dir, nil); err != nil {
		t.Fatalf("planWarmupTargets: %v", err)
	}
	repo.RequireNotFired(t, "metadata loads")
	if _, err := p.loadCompilerProgram(context.Background(), repo.Dir, nil, "./..."); err != nil {
		t.Fatalf("loadCompilerProgram: %v", err)
	}
	repo.RequireNotFired(t, "loadCompilerProgram")
	committedCtx := semantic.WithCheckoutCompilerScope(context.Background(), semantic.CheckoutCompilerScope{Committed: true})
	if _, err := p.loadCompilerProgram(committedCtx, repo.Dir, nil, "./..."); err != nil {
		t.Fatalf("loadCompilerProgram (committed): %v", err)
	}
	repo.RequireNotFired(t, "committed loadCompilerProgram")
}
