package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// Startup orphan maintenance must not keep the daemon from serving (#2301):
// the configured repositories load and the graph becomes queryable while an
// orphaned prefix's purge is still in progress, and a re-track of a prefix
// whose purge is pending is fenced so the purge cannot delete the rows the
// new track wrote.

const (
	orphanPurgeWait = 10 * time.Second
	orphanPrefix    = "gone"
	orphanNodeID    = orphanPrefix + "/main.go::Orphaned"
	reTrackedNodeID = orphanPrefix + "/main.go::ReTracked"
)

// heldOrphanPurge parks the startup orphan purge at admission — before any
// SQL, holding no lock — until the test releases it or the daemon cancels
// it. From the daemon's side that is a large prefix mid-purge: in progress
// and not finished for as long as the test needs. Once released, whatever
// the daemon asked for is the real purge. finished receives a prefix once
// its real purge has run; returned once the daemon's purge call came back,
// whether it purged or was canceled.
type heldOrphanPurge struct {
	*store_sqlite.Store
	entered     chan string
	released    chan struct{}
	finished    chan string
	returned    chan string
	releaseOnce sync.Once
}

func (p *heldOrphanPurge) release() { p.releaseOnce.Do(func() { close(p.released) }) }

// hold reports the purge as entered and waits for the release. It answers
// the daemon's cancellation like a real purge would.
func (p *heldOrphanPurge) hold(ctx context.Context, prefix string) error {
	p.entered <- prefix
	select {
	case <-p.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *heldOrphanPurge) PurgeRepo(prefix string) error {
	defer func() { p.returned <- prefix }()
	if err := p.hold(context.Background(), prefix); err != nil {
		return err
	}
	err := p.Store.PurgeRepo(prefix)
	p.finished <- prefix
	return err
}

func (p *heldOrphanPurge) PurgeRepoContext(ctx context.Context, prefix string) error {
	defer func() { p.returned <- prefix }()
	if err := p.hold(ctx, prefix); err != nil {
		return err
	}
	err := p.Store.PurgeRepoContext(ctx, prefix)
	p.finished <- prefix
	return err
}

// seedOrphan leaves one orphaned prefix behind in the store: rows under a
// prefix no configured repository names, which startup maintenance purges.
func seedOrphan(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	store.AddNode(&graph.Node{ID: orphanNodeID, Kind: graph.KindFunction, Name: "Orphaned", FilePath: orphanPrefix + "/main.go", RepoPrefix: orphanPrefix})
	require.NotNil(t, store.GetNode(orphanNodeID))
	require.Equal(t, []string{orphanPrefix}, store.OrphanRepoPrefixes([]string{"live"}),
		"the fixture must hold exactly one orphaned prefix")
}

// holdOrphanPurges routes the daemon state's graph through the holding purge.
// The fixture's raw store stays available for assertions.
func holdOrphanPurges(t *testing.T, f *warmupWALRetryFixture) *heldOrphanPurge {
	t.Helper()
	purger := &heldOrphanPurge{
		Store: f.g, entered: make(chan string, 4), released: make(chan struct{}),
		finished: make(chan string, 4), returned: make(chan string, 4),
	}
	f.state.graph = purger
	return purger
}

// heldWarmup is a warmup whose orphan purge is parked at admission.
type heldWarmup struct {
	purger *heldOrphanPurge
	// ready closes when warmup reports the graph queryable.
	ready <-chan struct{}
	// done closes when warmup returns on its own.
	done <-chan struct{}
	// join releases the purge, cancels and waits for the warmup producer.
	// Registered as the test's first cleanup, so the producer is gone before
	// any store it used closes. Safe to call more than once.
	join func()
}

// startHeldWarmup runs warmup over the fixture and returns once the purge of
// the orphaned prefix is pending.
func startHeldWarmup(t *testing.T, f *warmupWALRetryFixture, purger *heldOrphanPurge) heldWarmup {
	t.Helper()
	readyCh := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		warmupDaemonStateContext(ctx, f.state, zap.NewNop(), func() { once.Do(func() { close(readyCh) }) }, nil)
	}()
	join := func() {
		cancel()
		purger.release()
		select {
		case <-doneCh:
		case <-time.After(orphanPurgeWait):
			t.Error("warmup did not join after the purge was released")
		}
	}
	t.Cleanup(join)
	select {
	case prefix := <-purger.entered:
		require.Equal(t, orphanPrefix, prefix, "the orphaned prefix is the one purged")
	case <-time.After(orphanPurgeWait):
		t.Fatal("startup never reached the orphaned prefix's purge")
	}
	return heldWarmup{purger: purger, ready: readyCh, done: doneCh, join: join}
}

// waitPurged blocks until the real purge of prefix has run to its end.
func (w heldWarmup) waitPurged(t *testing.T) {
	t.Helper()
	select {
	case got := <-w.purger.finished:
		require.Equal(t, orphanPrefix, got)
	case <-time.After(orphanPurgeWait):
		t.Fatalf("the purge of %q did not run after it was released", orphanPrefix)
	}
}

// waitPurgeReturned blocks until the daemon's purge call for the orphaned
// prefix has come back, purged or canceled.
func (w heldWarmup) waitPurgeReturned(t *testing.T) {
	t.Helper()
	select {
	case got := <-w.purger.returned:
		require.Equal(t, orphanPrefix, got)
	case <-time.After(orphanPurgeWait):
		t.Fatalf("the daemon's purge call for %q did not come back", orphanPrefix)
	}
}

// waitFinished blocks until warmup returns on its own.
func (w heldWarmup) waitFinished(t *testing.T) {
	t.Helper()
	select {
	case <-w.done:
	case <-time.After(orphanPurgeWait):
		t.Fatal("warmup did not finish after the purge was released")
	}
}

// A configured repository is served while an orphaned prefix's purge is still
// pending; the purge runs to its end afterwards.
func TestWarmupServesConfiguredRepoWhileOrphanPurgeIsPending(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "live")
	purger := holdOrphanPurges(t, f)
	seedOrphan(t, f.g)
	w := startHeldWarmup(t, f, purger)

	// The first request: the configured repository is loaded and the graph
	// queryable while the purge is still parked.
	require.Eventually(t, func() bool {
		load, ok := f.mi.RepoLoadFor(f.repos["live"])
		return ok && load.State == indexer.RepoLoadReady && f.mi.GetMetadata("live") != nil && len(f.g.GetRepoNodes("live")) > 0
	}, orphanPurgeWait, 10*time.Millisecond,
		"the first repository must be served while an orphaned prefix's purge is pending")
	select {
	case <-w.ready:
	case <-time.After(orphanPurgeWait):
		t.Fatal("the graph must become queryable while an orphaned prefix's purge is pending")
	}
	require.NotEmpty(t, f.g.GetRepoNodes(orphanPrefix), "the purge is still pending: its rows are untouched until it runs")

	// Afterwards the purge runs to its end.
	purger.release()
	w.waitPurged(t)
	w.waitFinished(t)
	w.join()
	require.Empty(t, f.g.GetRepoNodes(orphanPrefix), "the orphaned prefix is purged after serving")
	require.NotEmpty(t, f.g.GetRepoNodes("live"))
}

// A re-track of a prefix while its orphan purge is pending is fenced: the rows
// the new track wrote are still there once the purge has run.
func TestWarmupPendingOrphanPurgeIsFencedAgainstRetrack(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "live")
	purger := holdOrphanPurges(t, f)
	seedOrphan(t, f.g)
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		Graph: purger, MultiIndexer: f.mi, ConfigManager: f.state.configManager, Logger: zap.NewNop(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lifecycle.Close()) })
	retrack := filepath.Join(t.TempDir(), orphanPrefix)
	require.NoError(t, os.MkdirAll(retrack, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(retrack, "main.go"), []byte("package gone\n\nfunc ReTracked() {}\n"), 0o644))
	w := startHeldWarmup(t, f, purger)

	// Re-track the prefix while its purge is pending.
	type outcome struct {
		prefix string
		err    error
	}
	trackCtx, cancelTrack := context.WithCancel(context.Background())
	tracked := make(chan outcome, 1)
	go func() {
		out, err := lifecycle.Register(trackCtx, config.RepoEntry{Path: retrack, Name: orphanPrefix}, indexer.TrackSourceMCP)
		tracked <- outcome{prefix: out.Prefix, err: err}
	}()
	// Runs before the warmup join, which releases the purge.
	t.Cleanup(cancelTrack)
	var got outcome
	trackedWhilePending := false
	select {
	case got = <-tracked:
		trackedWhilePending = true
	case <-time.After(orphanPurgeWait):
		// The track waits for the pending purge (a fence by ordering); the
		// release below lets both finish.
	}
	purger.release()
	if !trackedWhilePending {
		select {
		case got = <-tracked:
		case <-time.After(orphanPurgeWait):
			t.Fatal("the re-track did not complete once the purge was released")
		}
	}
	cancelTrack()
	t.Logf("re-track completed while its purge was pending: %t", trackedWhilePending)
	require.NoError(t, got.err)
	require.Equal(t, orphanPrefix, got.prefix)
	require.NotNil(t, f.g.GetNode(reTrackedNodeID), "the re-track writes its rows")
	w.waitPurgeReturned(t)
	w.waitFinished(t)
	w.join()
	require.NotNil(t, f.g.GetNode(reTrackedNodeID),
		"a pending orphan purge must not delete the rows a re-track wrote")
}

// Multiple orphaned prefixes are all purged after warmupDaemonStateContext
// returns on a warm restart, and status reports live progress until done.
func TestWarmupPurgesMultipleOrphansAndReportsProgressAfterWarmupReturns(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "live")
	noopWatcher := func(context.Context, *indexer.MultiWatcher) error { return nil }
	// Complete an initial warmup so the second startup takes the warm-restart
	// fast path where warmupDaemonStateContext returns immediately.
	warmupDaemonStateContext(context.Background(), f.state, zap.NewNop(), func() {}, noopWatcher)

	const prefixA, prefixB = "gone-a", "gone-b"
	f.g.AddNode(&graph.Node{ID: prefixA + "/main.go::OrphanA", Kind: graph.KindFunction, Name: "OrphanA", FilePath: prefixA + "/main.go", RepoPrefix: prefixA})
	f.g.AddNode(&graph.Node{ID: prefixB + "/main.go::OrphanB", Kind: graph.KindFunction, Name: "OrphanB", FilePath: prefixB + "/main.go", RepoPrefix: prefixB})
	require.ElementsMatch(t, []string{prefixA, prefixB}, f.g.OrphanRepoPrefixes([]string{"live"}))

	purger := holdOrphanPurges(t, f)
	readyCh := make(chan struct{})
	var readyOnce sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		warmupDaemonStateContext(ctx, f.state, zap.NewNop(), func() { readyOnce.Do(func() { close(readyCh) }) }, noopWatcher)
	}()
	t.Cleanup(func() {
		cancel()
		purger.release()
		select {
		case <-doneCh:
		case <-time.After(orphanPurgeWait):
			t.Error("warmup did not join")
		}
		f.state.orphanPurge.wait()
	})

	var firstEntered string
	select {
	case firstEntered = <-purger.entered:
	case <-time.After(orphanPurgeWait):
		t.Fatal("startup never reached the first orphaned prefix's purge")
	}
	select {
	case <-readyCh:
	case <-time.After(orphanPurgeWait):
		t.Fatal("warm startup did not mark ready while orphan purge was held")
	}
	select {
	case <-doneCh:
	case <-time.After(orphanPurgeWait):
		t.Fatal("warm startup did not return while orphan purge was held")
	}

	snap := f.state.orphanPurge.snapshot()
	require.NotNil(t, snap, "status must report orphan purge progress while pending")
	require.Equal(t, firstEntered, snap.CurrentPrefix)
	require.Equal(t, 0, snap.Purged)
	require.Equal(t, 2, snap.Total)
	require.False(t, snap.Done)

	purger.release()
	for i := 0; i < 2; i++ {
		select {
		case <-purger.finished:
		case <-time.After(orphanPurgeWait):
			t.Fatalf("orphan prefix %d did not finish purging after release", i+1)
		}
	}
	f.state.orphanPurge.wait()
	require.Nil(t, f.state.orphanPurge.snapshot(), "status omits orphan purge once finished")
	require.Empty(t, f.g.GetRepoNodes(prefixA))
	require.Empty(t, f.g.GetRepoNodes(prefixB))
	require.NotEmpty(t, f.g.GetRepoNodes("live"))
}

// A track that claims a prefix before RegisterPendingOrphanPurges runs keeps
// the startup orphan purge from admitting that prefix concurrently.
func TestOrphanPurgeFencePreventsPurgeStartedWhileTrackClaimed(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "live")
	ctx := context.Background()
	release, err := f.mi.FenceOrphanPurge(ctx, "gone")
	require.NoError(t, err)

	f.mi.RegisterPendingOrphanPurges(ctx, []string{"gone", "other"})
	_, _, okGone := f.mi.AcquireOrphanPurge("gone")
	require.False(t, okGone, "claimed prefix must not be queued or acquired for purge")

	otherCtx, finishOther, okOther := f.mi.AcquireOrphanPurge("other")
	require.True(t, okOther, "unclaimed orphan prefix remains acquirable")
	require.NoError(t, otherCtx.Err())
	finishOther()

	release()
	_, _, okGoneAfter := f.mi.AcquireOrphanPurge("gone")
	require.False(t, okGoneAfter, "claimed prefix must stay excluded after track release")
}
