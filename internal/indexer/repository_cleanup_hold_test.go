//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// interruptedUntrackFixture is a restarted store holding one repository whose
// untrack a stop interrupted after the cleanup journal committed and before
// its payload was retired, beside one healthy repository.
type interruptedUntrackFixture struct {
	*lifecycleFixture
	goneRoot      string
	gonePrefix    string
	goneGraph     string
	goneBase      string
	healthyPrefix string
	healthyBase   string
	generation    int64
}

// newInterruptedUntrackFixture gives the untracked repository one published
// payload generation of rows nodes and rows edges, plus baseRows nodes and
// baseRows edges in the base corpus. The untrack is held pending by a pinned
// reader, the cleanup runtime is stopped as a daemon stop stops it, and only
// then does the reader let go — so the restart finds the journal, the base
// rows, and the whole payload still in place.
func newInterruptedUntrackFixture(t *testing.T, rows int) *interruptedUntrackFixture {
	return newInterruptedUntrackFixtureWithBase(t, rows, 0)
}

func newInterruptedUntrackFixtureWithBase(t *testing.T, payloadRows, baseRows int) *interruptedUntrackFixture {
	t.Helper()
	f := newLifecycleFixture(t)
	t.Cleanup(func() { f.close() })
	ctx := context.Background()

	goneRoot := f.gitRepo("held-gone")
	gone, err := f.lc.Register(ctx, config.RepoEntry{Path: goneRoot, Name: "held-gone"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, gone.CatalogErr)
	healthy, err := f.lc.Register(ctx, config.RepoEntry{Path: f.gitRepo("held-healthy"), Name: "held-healthy"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, healthy.CatalogErr)

	goneBase, healthyBase := sentinelNode(gone.Prefix, "GoneBase"), sentinelNode(healthy.Prefix, "HealthyBase")
	f.store.AddBatch([]*graph.Node{goneBase, healthyBase}, nil)

	const batch = 5000
	for start := 0; start < baseRows; start += batch {
		end := min(start+batch, baseRows)
		nodes := make([]*graph.Node, 0, end-start)
		edges := make([]*graph.Edge, 0, end-start)
		for i := start; i < end; i++ {
			node := sentinelNode(gone.Prefix, fmt.Sprintf("BaseRow%d", i))
			nodes = append(nodes, node)
			next := sentinelNode(gone.Prefix, fmt.Sprintf("BaseRow%d", (i+1)%baseRows))
			edges = append(edges, &graph.Edge{From: node.ID, To: next.ID, Kind: graph.EdgeCalls, FilePath: node.FilePath, Line: 1})
		}
		require.NoError(t, f.store.AddBatchChecked(nodes, edges))
	}

	generation, handle, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: "dedicated_graph", GraphID: gone.GraphID, CheckoutID: gone.CheckoutID,
		LayerID: "held-payload", GenerationKind: "dedicated", TreeOID: "tree", ConfigHash: "config",
		ExtractorVersions: `{"go":"1"}`, ResolverVersion: "resolver", CreatedAt: 1,
	})
	require.NoError(t, err)
	for start := 0; start < payloadRows; start += batch {
		end := min(start+batch, payloadRows)
		nodes := make([]*graph.Node, 0, end-start)
		edges := make([]*graph.Edge, 0, end-start)
		for i := start; i < end; i++ {
			node := sentinelNode(gone.Prefix, fmt.Sprintf("Payload%d", i))
			nodes = append(nodes, node)
			next := sentinelNode(gone.Prefix, fmt.Sprintf("Payload%d", (i+1)%payloadRows))
			edges = append(edges, &graph.Edge{From: node.ID, To: next.ID, Kind: graph.EdgeCalls, FilePath: node.FilePath, Line: 1})
		}
		require.NoError(t, handle.AddBatchChecked(nodes, edges))
	}
	require.NoError(t, f.store.PublishPayloadGeneration(ctx, generation, 1))

	pin := f.lc.ViewLeases().AcquireBaseCorpus(gone.Prefix)
	require.True(t, pin.OwnerPinned())
	out, err := f.lc.Untrack(ctx, goneRoot)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending, "the untrack finished under a pinned reader")
	f.lc.closeRepositoryCleanup()
	pin.Release()
	f.restart()

	ids, err := f.catalog.ListRepositoryCleanupGenerations(ctx, gone.GraphID)
	require.NoError(t, err)
	require.Equal(t, []int64{generation}, ids, "the stop did not interrupt the untrack before retirement")
	return &interruptedUntrackFixture{
		lifecycleFixture: f,
		goneRoot:         goneRoot,
		gonePrefix:       gone.Prefix,
		goneGraph:        gone.GraphID,
		goneBase:         goneBase.ID,
		healthyPrefix:    healthy.Prefix,
		healthyBase:      healthyBase.ID,
		generation:       generation,
	}
}

// journal reads the cleanup journal through the fixture's live store.
func (f *interruptedUntrackFixture) journal() []store_sqlite.CleanupEntry {
	f.t.Helper()
	entries, err := f.catalog.ListCleanupEntries(context.Background())
	require.NoError(f.t, err)
	return entries
}

// requireHeld asserts the interrupted untrack is still waiting: its journal,
// its graph row, its configuration entry and its payload are all in place.
func (f *interruptedUntrackFixture) requireHeld(why string) {
	f.t.Helper()
	ctx := context.Background()
	ids, err := f.catalog.ListRepositoryCleanupGenerations(ctx, f.goneGraph)
	require.NoError(f.t, err, why)
	require.Equal(f.t, []int64{f.generation}, ids, why)
	require.NotNil(f.t, f.store.GetNode(f.goneBase), why)
	require.Nil(f.t, f.store.WithWithdrawnFilter().GetNode(f.goneBase), why)
	require.NotEmpty(f.t, f.journal(), why)
	require.True(f.t, f.configLists(f.goneRoot), why)
}

// requireFinished waits for the untrack to converge exactly as an
// uninterrupted one ends.
func (f *interruptedUntrackFixture) requireFinished() {
	f.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, graphPresent, err := f.catalog.GetDedicatedGraph(ctx, f.goneGraph)
		require.NoError(f.t, err)
		if !graphPresent && !f.configLists(f.goneRoot) && len(f.journal()) == 0 {
			break
		}
		if time.Now().After(deadline) {
			resumeErr := f.lc.rec.Resume(ctx)
			f.t.Fatalf("the interrupted untrack never finished: graph=%v config=%v resumeErr=%v journal=%+v",
				graphPresent, f.configLists(f.goneRoot), resumeErr, f.journal())
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, found, err := f.catalog.GetViewGeneration(ctx, f.generation)
	require.NoError(f.t, err)
	require.False(f.t, found, "the payload generation survived the finished untrack")
	require.Nil(f.t, f.store.GetNode(f.goneBase), "the untracked repository's base rows survived")
	require.NotNil(f.t, f.store.GetNode(f.healthyBase), "the healthy repository lost its rows")
}

// TestDeferringSeedHoldsAnInterruptedUntrackUntilReleased pins the startup
// contract for an untrack a stop interrupted. A daemon's Seed (deferral
// enabled) returns without deleting the payload; the cleanup runtime's own
// passes keep it held, report a pure pending error and do not keep the runtime
// polling; nothing of the repository is served in the gap; and the release
// finishes the untrack.
//
// Revert-red, one hunk at a time:
//   - drop the hold check in releaseRepositoryGraph and Seed retires the
//     payload itself, so the first requireHeld fails;
//   - drop the held skip in actionable and the runtime counts the held state
//     as ready, so the actionable assertion fails;
//   - drop the signal in ReleaseHeldRepositoryCleanups and nothing wakes the
//     idle runtime, so requireFinished times out.
func TestDeferringSeedHoldsAnInterruptedUntrackUntilReleased(t *testing.T) {
	f := newInterruptedUntrackFixture(t, 64)
	ctx := context.Background()

	f.lc.EnableDeferredSeedRetirements()
	require.NoError(t, f.lc.Seed(ctx))
	f.requireHeld("Seed deleted the interrupted untrack's payload on the startup path")

	// The pass the runtime's retry loop runs leaves it held too, and says so
	// with nothing but the pending sentinel, so no caller treats the hold as a
	// failed untrack.
	err := f.lc.rec.Resume(ctx)
	require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	require.True(t, onlyRepositoryCleanupPending(err), "a held cleanup reported more than pending: %v", err)
	pending, err := f.lc.finalizeRepositoryCleanups(ctx, f.gonePrefix)
	require.NoError(t, err)
	require.True(t, pending)
	f.requireHeld("a runtime pass retired a held payload")

	// Once its producers have drained the held state is otherwise ready, and
	// still the runtime does not count it: a held state alone must not re-arm
	// the retry timer for the length of the hold.
	f.lc.repositoryCleanupMu.Lock()
	runtime := f.lc.repositoryCleanup
	f.lc.repositoryCleanupMu.Unlock()
	require.NotNil(t, runtime)
	runtime.mu.Lock()
	state := runtime.states[f.goneGraph]
	runtime.mu.Unlock()
	require.NotNil(t, state)
	select {
	case <-state.waitReady:
	case <-time.After(10 * time.Second):
		t.Fatal("the held cleanup's producers never drained")
	}
	require.False(t, runtime.actionable(f.lc.repositoryCleanupHeldFor),
		"the cleanup runtime counts a held state as ready and keeps polling it")

	// Nothing of the untracked repository is served while it is held, and the
	// healthy one is untouched.
	require.True(t, f.lc.RepositoryAdmissionClosed(f.gonePrefix))
	require.Nil(t, f.mi.GetMetadata(f.gonePrefix))
	gonePin := f.lc.ViewLeases().AcquireBaseCorpus(f.gonePrefix)
	require.False(t, gonePin.OwnerPinned(), "a reader was admitted to a held untrack")
	gonePin.Release()
	// Neither the track door nor the two loads warmup runs for every
	// configured entry (the held repository is still configured) bring it
	// back.
	goneEntry := config.RepoEntry{Path: f.goneRoot, Name: "held-gone"}
	_, err = f.lc.Register(ctx, goneEntry, TrackSourceCLI)
	require.ErrorIs(t, err, errRepositoryMutationCoordinatorClosed, "the held repository was tracked again")
	_, err = f.mi.TrackRepoCtx(ctx, goneEntry)
	require.ErrorIs(t, err, errRepositoryMutationCoordinatorClosed, "warmup's cold load indexed the held repository")
	_, err = f.mi.ReconcileRepoCtx(ctx, goneEntry, map[string]int64{"main.go": 1})
	require.ErrorIs(t, err, errRepositoryMutationCoordinatorClosed, "warmup's warm load indexed the held repository")
	require.Nil(t, f.mi.GetMetadata(f.gonePrefix), "warmup's loads registered the held repository")
	require.False(t, f.lc.RepositoryAdmissionClosed(f.healthyPrefix))
	healthyPin := f.lc.ViewLeases().AcquireBaseCorpus(f.healthyPrefix)
	require.True(t, healthyPin.OwnerPinned(), "the healthy repository stopped admitting readers")
	healthyPin.Release()
	f.requireHeld("the gap's reads changed the held cleanup")

	f.lc.ReleaseHeldRepositoryCleanups()
	f.requireFinished()
	_, hasLoad := f.mi.RepoLoadFor(f.goneRoot)
	require.False(t, hasLoad, "the finished untrack left a load record for the untracked root")
}

// TestSeedWithoutDeferralStillFinishesAnInterruptedUntrack keeps the hold to
// the daemon: a Seed that has not opted into deferral finishes the interrupted
// untrack with no release.
func TestSeedWithoutDeferralStillFinishesAnInterruptedUntrack(t *testing.T) {
	f := newInterruptedUntrackFixture(t, 64)
	_ = f.lc.Seed(context.Background())
	f.requireFinished()
}

// TestMeasureInterruptedUntrackStartup times a restart over an interrupted
// untrack with a large payload and base corpus: how long Seed takes, how long
// until a write to the healthy repository issued right after Seed completes,
// and the latency of healthy-repository writes issued while the post-ready
// delete runs (both payload retirement and base-row purge).
// It only runs when GORTEX_MEASURE_HELD_UNTRACK_ROWS names the payload size.
func TestMeasureInterruptedUntrackStartup(t *testing.T) {
	rows, _ := strconv.Atoi(os.Getenv("GORTEX_MEASURE_HELD_UNTRACK_ROWS"))
	if rows <= 0 {
		t.Skip("set GORTEX_MEASURE_HELD_UNTRACK_ROWS to the payload size to measure")
	}
	baseRows, _ := strconv.Atoi(os.Getenv("GORTEX_MEASURE_HELD_UNTRACK_BASE_ROWS"))
	if baseRows <= 0 {
		baseRows = rows
	}
	built := time.Now()
	f := newInterruptedUntrackFixtureWithBase(t, rows, baseRows)
	t.Logf("fixture: %d payload + %d base nodes/edges built in %s", rows, baseRows, time.Since(built).Round(time.Millisecond))
	ctx := context.Background()

	f.lc.EnableDeferredSeedRetirements()
	started := time.Now()
	require.NoError(t, f.lc.Seed(ctx))
	seeded := time.Since(started)

	write := sentinelNode(f.healthyPrefix, "WrittenAfterSeed")
	require.NoError(t, f.store.AddBatchChecked([]*graph.Node{write}, nil))
	require.NotNil(t, f.store.GetNode(write.ID))
	healthy := time.Since(started)

	// Issue writes to the healthy repository every 750 ms for the whole
	// post-ready delete (spanning both payload retirement and the chunked
	// base-row purge) so write_p50 and write_max cover both phases while
	// leaving enough quiet gap between ticks (and avoiding a 1 s phase-lock)
	// for PurgeRepoWithRestubsContext's pre-commit witness check to land.
	stopWrites := make(chan struct{})
	var writeMu sync.Mutex
	var writeDurs []time.Duration
	var writeErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(750 * time.Millisecond)
		defer ticker.Stop()
		for i := 0; ; i++ {
			select {
			case <-stopWrites:
				return
			case <-ticker.C:
			}
			wStart := time.Now()
			node := sentinelNode(f.healthyPrefix, fmt.Sprintf("DuringDelete%d", i))
			err := f.store.AddBatchChecked([]*graph.Node{node}, nil)
			dur := time.Since(wStart)
			writeMu.Lock()
			if err != nil && writeErr == nil {
				writeErr = err
			}
			writeDurs = append(writeDurs, dur)
			writeMu.Unlock()
		}
	}()

	// The release exists only with the hold; the same measurement then runs
	// against a tree without it.
	if releaser, ok := any(f.lc).(interface{ ReleaseHeldRepositoryCleanups() }); ok {
		releaser.ReleaseHeldRepositoryCleanups()
	}
	f.requireFinished()
	finished := time.Since(started)
	close(stopWrites)
	wg.Wait()
	require.NoError(t, writeErr)

	slices.Sort(writeDurs)
	var p50, maxDur time.Duration
	if len(writeDurs) > 0 {
		p50 = writeDurs[len(writeDurs)/2]
		maxDur = writeDurs[len(writeDurs)-1]
	}
	t.Logf("payload_rows=%d base_rows=%d seed=%s healthy_write_after_seed=%s untrack_finished=%s concurrent_writes=%d write_p50=%s write_max=%s",
		rows, baseRows, seeded.Round(time.Millisecond), healthy.Round(time.Millisecond), finished.Round(time.Millisecond),
		len(writeDurs), p50.Round(time.Microsecond), maxDur.Round(time.Microsecond))
}
