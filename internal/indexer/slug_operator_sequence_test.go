package indexer

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// These tests replay the operator sequence of #1769: a repository is indexed
// in its default workspace, the operator moves it into a shared workspace with
// `gortex workspace set` (which only writes config), and the daemon picks the
// change up on `gortex daemon reload` or a restart. Before the re-stamp
// existed, the nodes kept the old workspace stamp, workspace-scoped lookups
// missed almost every file, and an mtime-skipping reindex never repaired it.

const operatorRepoFiles = 6

// operatorRepo writes a small Go repo with one function per file.
func operatorRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range operatorRepoFiles {
		src := fmt.Sprintf("package app\n\nfunc Handler%d() int { return %d }\n", i, i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("handler_%d.go", i)), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// stampedFiles counts the repo's Go file nodes, and those stamped with
// workspace/project. Workspace-scoped file and symbol lookups filter on
// exactly these stamps.
func stampedFiles(g interface {
	NodesByKind(graph.NodeKind) iter.Seq[*graph.Node]
}, repo, workspace, project string) (stamped, total int) {
	for n := range g.NodesByKind(graph.KindFile) {
		if n == nil || n.RepoPrefix != repo || !strings.HasSuffix(n.FilePath, ".go") {
			continue
		}
		total++
		if n.WorkspaceID == workspace && n.ProjectID == project {
			stamped++
		}
	}
	return stamped, total
}

// waitFor polls cond until it holds or the deadline passes. The re-stamp runs
// on a background goroutine, as it does in the daemon.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// liveWorkspace is the workspace the repo's live indexer stamps new nodes with.
func liveWorkspace(mi *MultiIndexer, repo string) string {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	if idx := mi.indexers[repo]; idx != nil {
		return idx.WorkspaceID()
	}
	return ""
}

func writeOperatorConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// `gortex workspace set <repo> shared` (repo file) then `gortex daemon reload`.
func TestWorkspaceSetThenReloadRestampsEveryFile(t *testing.T) {
	repo := operatorRepo(t, "alpha")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	writeOperatorConfig(t, gp, fmt.Sprintf("repos:\n  - path: %q\n    name: alpha\n", repo))
	st, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	mi := NewMultiIndexer(st, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()); _ = st.Close() })
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	if ws := mi.indexers["alpha"].WorkspaceID(); ws == "shared" {
		t.Fatalf("fixture: the repo must start outside the shared workspace, got %q", ws)
	}

	// What `gortex workspace set` writes into the repo's .gortex.yaml.
	writeOperatorConfig(t, filepath.Join(repo, ".gortex.yaml"), "workspace: shared\nproject: shared\n")
	// What `gortex daemon reload` runs.
	mi.RefreshRepoConfigs()

	waitFor(t, "the reload to re-stamp the repo", func() bool {
		stamped, total := stampedFiles(st, "alpha", "shared", "shared")
		return liveWorkspace(mi, "alpha") == "shared" && total == operatorRepoFiles && stamped == total
	})
	if st.RepoSlugMismatch("alpha", "shared", "shared") {
		t.Fatal("stored nodes still carry the old workspace or project")
	}
}

// `gortex workspace set --global <repo> shared` while the daemon is down, then a
// restart that skips every unchanged file.
func TestWorkspaceSetGlobalThenRestartRestampsEveryFile(t *testing.T) {
	repo := operatorRepo(t, "beta")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
	writeOperatorConfig(t, gp, fmt.Sprintf("repos:\n  - path: %q\n    name: beta\n", repo))

	open := func() (*MultiIndexer, *store_sqlite.Store, *config.ConfigManager) {
		st, err := store_sqlite.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		cm, err := config.NewConfigManager(gp)
		if err != nil {
			t.Fatal(err)
		}
		return NewMultiIndexer(st, newTestRegistry(), search.NewNull(), cm, zap.NewNop()), st, cm
	}
	mi, st, cm := open()
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	prior := mi.repos["beta"].FileMtimes
	if stamped, _ := stampedFiles(st, "beta", "shared", "shared"); stamped != 0 {
		t.Fatalf("fixture: %d files already stamped shared", stamped)
	}
	_ = mi.Close(context.Background())
	_ = st.Close()

	// What `gortex workspace set --global` writes while the daemon is down.
	writeOperatorConfig(t, gp, fmt.Sprintf("repos:\n  - path: %q\n    name: beta\n    workspace: shared\n    project: shared\n", repo))

	mi, st, cm = open()
	t.Cleanup(func() { _ = mi.Close(context.Background()); _ = st.Close() })
	// Warm start: unchanged files are skipped by mtime, so their stored
	// nodes keep the old stamps...
	if _, err := mi.ReconcileRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0], prior); err != nil {
		t.Fatal(err)
	}
	// ...until the startup backfill flags the stored mismatch and the
	// background re-stamp re-indexes the repo.
	mi.BackfillWorkspaceSlugs()

	waitFor(t, "the restart to re-stamp the repo", func() bool {
		stamped, total := stampedFiles(st, "beta", "shared", "shared")
		return liveWorkspace(mi, "beta") == "shared" && total == operatorRepoFiles && stamped == total
	})
	if st.RepoSlugMismatch("beta", "shared", "shared") {
		t.Fatal("stored nodes still carry the old workspace or project")
	}
}
