package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// restartDormant stops the stack's lifecycle and serves the same store,
// indexer and config through a fresh lifecycle and server, the way a daemon
// restart does. The worktree keeps its route and nothing selects it, so the
// restarted daemon holds no coordinator for it. configure adjusts the fresh
// lifecycle's config.
func (w *worktreeSearchStack) restartDormant(t *testing.T, configure ...func(*indexer.CheckoutLifecycleConfig)) *worktreeSearchStack {
	t.Helper()
	ctx := context.Background()
	if err := w.lifecycle.Close(); err != nil {
		t.Fatalf("stop the first lifecycle: %v", err)
	}
	leases := graphview.NewLeaseManager()
	cfg := indexer.CheckoutLifecycleConfig{
		MultiIndexer:  w.srv.multiIndexer,
		ConfigManager: w.srv.configManager,
		Graph:         w.store,
		Logger:        zap.NewNop(),
		ViewLeases:    leases,
	}
	for _, change := range configure {
		change(&cfg)
	}
	lifecycle, err := indexer.NewCheckoutLifecycle(cfg)
	if err != nil {
		t.Fatalf("build the restarted lifecycle: %v", err)
	}
	t.Cleanup(func() { _ = lifecycle.Close() })
	if err := lifecycle.Seed(ctx); err != nil {
		t.Fatalf("seed the restarted lifecycle: %v", err)
	}
	if live := lifecycle.LiveCoordinators(""); live != 0 {
		t.Fatalf("fixture: the restart started %d coordinators for a routed, unselected worktree", live)
	}
	route, found, err := w.store.Catalog().GetCheckoutRoute(ctx, w.checkoutID)
	if err != nil || !found || !graphview.RouteReady(route) {
		t.Fatalf("fixture: the worktree's route did not survive the restart: found=%v err=%v route=%+v", found, err, route)
	}

	eng := query.NewEngine(w.store)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, w.store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:      w.srv.multiIndexer,
		ConfigManager:     w.srv.configManager,
		CheckoutLifecycle: lifecycle,
	})
	srv.SetMaterializer(&graphview.Materializer{Store: w.store, Catalog: w.store.Catalog(), Leases: leases})
	restarted := *w
	restarted.srv, restarted.lifecycle = srv, lifecycle
	return &restarted
}

// TestSearchTextStartsADormantRoutedCheckout: after a restart a routed
// worktree has no live coordinator, and its first search_text starts one and
// answers out of its working copy, instead of refusing because nothing
// indexes it.
func TestSearchTextStartsADormantRoutedCheckout(t *testing.T) {
	stack := newWorktreeSearchStack(t)
	const marker = "zephyr-dormant-routed-marker"
	previous := stack.dirtyGeneration(t)
	refWriteFiles(t, stack.worktree, map[string]string{
		"keep.go": "package repo\n\nfunc Keeper() {\n\t// " + marker + "\n}\n",
	})
	if err := os.Remove(filepath.Join(stack.worktree, "gone.go")); err != nil {
		t.Fatalf("remove gone.go from the worktree: %v", err)
	}
	stack.awaitDirtyGenerationAfter(t, previous)

	restarted := stack.restartDormant(t)
	if got := restarted.search(t, stack.worktree, marker); len(got) != 1 || got[0] != "repo/keep.go" {
		t.Fatalf("the dormant worktree's search answered %v, want repo/keep.go", got)
	}
	if live := restarted.lifecycle.LiveCoordinators(""); live != 1 {
		t.Fatalf("the search left %d live coordinators, want the one it started", live)
	}
	// Its working copy, not the canonical checkout's: the deleted file is gone.
	if got := restarted.search(t, stack.worktree, "func Gone"); len(got) != 0 {
		t.Fatalf("a file deleted in the worktree answered %v", got)
	}
}
