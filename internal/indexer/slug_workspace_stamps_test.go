package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// WorkspaceStamps is what index health reads: a repo whose grant changed is
// pending until the daemon re-stamps it, restamping while the re-index runs,
// failed once the re-index gave up, and absent once the stamps match.
func TestWorkspaceStampsReportsPendingRestampingAndFailed(t *testing.T) {
	repo := operatorRepo(t, "gamma")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	writeOperatorConfig(t, gp, fmt.Sprintf("repos:\n  - path: %q\n    name: gamma\n", repo))
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	mi := NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	if got := mi.WorkspaceStamps(); len(got) != 0 {
		t.Fatalf("a freshly tracked repo is stamped with its grant: %+v", got)
	}

	// `gortex workspace set` writes the repo's .gortex.yaml; the daemon sees
	// it once the config is loaded again, which is the first thing a reload
	// does before it starts the re-stamp.
	writeOperatorConfig(t, filepath.Join(repo, ".gortex.yaml"), "workspace: shared\nproject: shared\n")
	if got := mi.WorkspaceStamps(); len(got) != 0 {
		t.Fatalf("an edit the daemon has not loaded is not reported: %+v", got)
	}
	mi.configMgr.LoadWorkspaceConfig("gamma", repo)
	want := func(state string) {
		t.Helper()
		got := mi.WorkspaceStamps()
		if len(got) != 1 || got[0].Repo != "gamma" || got[0].State != state ||
			got[0].Workspace != "shared" || got[0].Project != "shared" || got[0].Files != operatorRepoFiles {
			t.Fatalf("WorkspaceStamps = %+v, want gamma %s (shared/shared, %d files)", got, state, operatorRepoFiles)
		}
	}
	want(WorkspaceStampPending)

	// The reconciler's own bookkeeping, set the way a running and a spent
	// re-stamp leave it.
	mi.slugRec.mu.Lock()
	mi.slugRec.running = true
	mi.slugRec.mu.Unlock()
	want(WorkspaceStampRestamping)
	mi.slugRec.markPending("gamma", true)
	want(WorkspaceStampRestamping)
	mi.slugRec.mu.Lock()
	mi.slugRec.running = false
	mi.slugRec.mu.Unlock()
	want(WorkspaceStampFailed)
	mi.slugRec.markPending("gamma", false)

	mi.RefreshRepoConfigs()
	waitFor(t, "the re-stamp to clear the report", func() bool { return len(mi.WorkspaceStamps()) == 0 })
}
