package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// TestDaemonWarmupStartsWatchersAfterTheFirstBaseCopy pins #1050's ordering:
// the startup base's first copy attempt settles before watcher start, so no
// watcher write can be queued behind it. The copy is held open for a second
// after writing its payload; started at the publication release, as before,
// the watchers come up inside that second. The copy may still yield to another
// writer during the second, which also settles it, so the hook records the
// moment either way.
func TestDaemonWarmupStartsWatchersAfterTheFirstBaseCopy(t *testing.T) {
	base := startupPublicationEnv(t)
	root := startupPublicationRepo(t, base, "held")
	startupPublicationConsumer(t, base, root, "held-dependent")

	core, observed := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	state, err := buildDaemonState(logger)
	if err != nil {
		t.Fatalf("buildDaemonState: %v", err)
	}
	t.Cleanup(func() {
		if state.shared != nil {
			_ = state.shared.Close()
		}
	})
	store, ok := state.graph.(*store_sqlite.Store)
	if !ok {
		t.Fatal("the daemon's backend is not the sqlite store")
	}
	var copySettled atomic.Int64
	restore := store.SetInitialCopyHookForTest(func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		copySettled.CompareAndSwap(0, time.Now().UnixNano())
	})
	t.Cleanup(restore)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	registered, err := state.lifecycle.Register(ctx, config.RepoEntry{Path: root}, indexer.TrackSourceCLI)
	if err != nil {
		t.Fatalf("register the repository: %v", err)
	}
	if err := state.lifecycle.Seed(ctx); err != nil {
		t.Fatalf("seed the checkout catalog: %v", err)
	}
	mw, _ := warmupDaemonState(state, logger, func() {})
	if mw != nil {
		t.Cleanup(func() { _ = mw.Stop() })
	}
	if err := waitForScheduledPublications(t, ctx, state); err != nil {
		t.Fatalf("wait for the scheduled publications: %v", err)
	}
	var published indexer.InitialBasePublication
	for _, outcome := range state.basePublisher.Outcomes() {
		if outcome.RepoPrefix == registered.Prefix {
			published = outcome
		}
	}
	if published.Err != nil || published.Skipped != "" || published.GenerationID <= 0 {
		t.Fatalf("no committed base was published: %+v", published)
	}
	settled := copySettled.Load()
	if settled == 0 {
		t.Fatal("fixture precondition: the base was not built by a copy of generation 0")
	}

	starts := observed.FilterMessage("daemon: warmup step start").FilterField(zap.String("step", "watcher_start")).All()
	if len(starts) != 1 {
		t.Fatalf("want one watcher_start step, got %d", len(starts))
	}
	if started := starts[0].Time.UnixNano(); started < settled {
		t.Errorf("watchers started %s before the first base copy attempt settled",
			time.Duration(settled-started))
	}
	holds := observed.FilterMessage("daemon: warmup step complete").FilterField(zap.String("step", "initial_base_first_copy")).All()
	if len(holds) != 1 || holds[0].ContextMap()["outcome"] != "settled" {
		t.Fatalf("want one settled initial_base_first_copy step, got %+v", holds)
	}
}
