//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// After a restart a routed worktree is answered from its stored route, and
// nothing watches its files. The first use starts its coordinator, which finds
// what was saved meanwhile.

// countCoordinatorStarts counts how often each checkout's coordinator was
// built. Call it before the fixture starts any.
func countCoordinatorStarts(t *testing.T) func(checkoutID string) int {
	t.Helper()
	var mu sync.Mutex
	starts := map[string]int{}
	saved := coordinatorBuiltBeforeInstall
	coordinatorBuiltBeforeInstall = func(checkoutID string, _ *CheckoutCoordinator) {
		mu.Lock()
		defer mu.Unlock()
		starts[checkoutID]++
	}
	t.Cleanup(func() { coordinatorBuiltBeforeInstall = saved })
	return func(checkoutID string) int {
		mu.Lock()
		defer mu.Unlock()
		return starts[checkoutID]
	}
}

// TestAUseStartsADormantRoutedCheckout asks question after question while
// another worktree's build has the lane. The first one starts the coordinator.
// The others start no second one and do not put its first cycle off, and none
// of them takes the lane from that build. A text search waits for the cycle, so
// it does.
func TestAUseStartsADormantRoutedCheckout(t *testing.T) {
	started := countCoordinatorStarts(t)
	f := newLifecycleFixture(t)
	defer f.close()
	ids := dormantRoutedFamily(t, f, CoordinatorLimits{}, "used-wt", "unused-wt")
	used, unused := ids[0], ids[1]
	usedBefore, unusedBefore := started(used), started(unused)
	gate := openTestViewBuildGate()
	f.lc.SetBuildGate(gate)
	release, err := gate.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	yield, withdraw := gate.NoteYieldable(0)
	defer withdraw()
	writeFile(t, filepath.Join(f.dir, "used-wt", "later.go"), "package a\n\n// "+firstLookMarker+"\nfunc Later() {}\n")

	require.Eventually(t, func() bool {
		f.lc.NoteCheckoutUse(used, "test")
		return gate.Stats().BackgroundQueued > 0
	}, 30*time.Second, 5*time.Millisecond, "the uses started nothing, or kept putting its first cycle off")
	require.False(t, yieldFired(yield), "a start nobody waits for interrupted another worktree's build")

	go func() {
		select {
		case <-yield:
		case <-t.Context().Done():
		}
		release()
	}()
	// Long, so a slow machine does not decide the test.
	f.lc.SetSearchActivationWait(30 * time.Second)
	require.Equal(t, []string{"later.go"}, firstLookFound(t, f.lc, used, firstLookMarker))
	require.Equal(t, usedBefore+1, started(used), "one worktree's coordinator was started more than once")
	require.Equal(t, unusedBefore, started(unused), "a worktree nobody used was started")
}

// TestAUseRetriesAFailedStartAfterAPause: a coordinator that cannot start is
// not tried again by every question, and comes up once the cause is gone.
func TestAUseRetriesAFailedStartAfterAPause(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "broken-wt")[0]
	tries := 0
	f.lc.configSnapshot = func(config.IndexConfig, string, string, string) (config.IndexConfig, string, error) {
		tries++
		return config.IndexConfig{}, "", errors.New("boom")
	}
	use := func(times int) int {
		for range times {
			f.lc.NoteCheckoutUse(id, "test")
			f.lc.coordinatorStartWG.Wait()
		}
		return tries
	}
	require.Equal(t, 1, use(5))
	f.clock.advance(coordinatorStartRetry)
	require.Equal(t, 2, use(5))

	f.lc.configSnapshot = nil
	f.clock.advance(coordinatorStartRetry)
	use(1)
	require.True(t, f.lc.coordinatorRegistered(id))
}

// TestAUseDoesNotStartAStoppedCheckout: a route can outlive the reason to
// watch its worktree.
func TestAUseDoesNotStartAStoppedCheckout(t *testing.T) {
	started := countCoordinatorStarts(t)
	f := newLifecycleFixture(t)
	defer f.close()
	names := []string{"moving-wt", "missing-wt", "dedicated-wt"}
	ids := dormantRoutedFamily(t, f, CoordinatorLimits{}, names...)
	defer f.lc.fenceActivation(ids[:1], searchStopPrimaryMoving)()
	setCheckoutState(t, f, ids[1], store_sqlite.CheckoutStateUnavailable)
	dedicated, found, err := f.catalog.GetCheckout(t.Context(), ids[2])
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.catalog.UpdateCheckoutState(t.Context(), store_sqlite.UpdateCheckoutStateRequest{
		CheckoutID:    dedicated.CheckoutID,
		Incarnation:   dedicated.Incarnation,
		State:         dedicated.State,
		DesiredMode:   store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated,
		LastSeen:      dedicated.LastSeen,
	}))

	for i, id := range ids {
		before := started(id)
		f.lc.NoteCheckoutUse(id, "test")
		f.lc.coordinatorStartWG.Wait()
		require.Equal(t, before, started(id), names[i])
		require.False(t, f.lc.coordinatorRegistered(id), names[i])
	}
}
