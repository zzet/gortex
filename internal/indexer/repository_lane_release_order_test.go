package indexer

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRepositoryLaneReleaseNotifiesAcrossDirectHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newRepositoryMutationCoordinator(nil)
		require.Nil(t, c.laneReleasedIfBusy())
		release, held := c.tryExclusive(OutputEntryDeferredPasses)
		require.True(t, held)
		release = sync.OnceFunc(release)
		defer release()

		first := c.laneReleasedIfBusy()
		require.NotNil(t, first)
		require.Equal(t, first, c.laneReleasedIfBusy())
		select {
		case <-first:
			t.Fatal("notification fired while the first owner still held the lane")
		default:
		}

		safeReturn := make(chan struct{})
		finish := sync.OnceFunc(func() { close(safeReturn) })
		defer finish()
		entered, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- c.runExclusiveFor(t.Context(), OutputEntryWatcherDirScan, func() error {
				close(entered)
				<-safeReturn
				return nil
			})
		}()
		synctest.Wait()
		require.Equal(t, 1, c.laneStatus("repo", time.Now()).LaneWaiting)
		release()
		<-entered
		select {
		case <-first:
		default:
			t.Fatal("release lost the observer when the next owner took the lane")
		}
		second := c.laneReleasedIfBusy()
		require.NotNil(t, second)
		require.NotEqual(t, first, second)
		c.closeAdmission()
		select {
		case <-second:
		default:
			t.Fatal("admission closure did not wake the parked observer")
		}
		require.Nil(t, c.laneReleasedIfBusy())
		require.ErrorIs(t, c.runExclusive(context.Background(), func() error {
			t.Error("closed lane admitted a new owner")
			return nil
		}), errRepositoryMutationCoordinatorClosed)
		finish()
		require.NoError(t, <-done, "closing admission revoked an admitted owner")
	})
}

func TestRepositoryMutationLanesReleaseInReverseOrder(t *testing.T) {
	for _, path := range []string{"try", "lane only"} {
		t.Run(path, func(t *testing.T) {
			mi := &MultiIndexer{}
			a, b := mi.repositoryMutationCoordinator("a"), mi.repositoryMutationCoordinator("b")

			// The requested order is deliberately reversed and includes a
			// duplicate. Both public paths canonicalize their acquisitions.
			repos := []string{"b", "a", "a"}
			var release func()
			defer func() {
				if release != nil {
					release()
				}
			}()
			done := make(chan error, 1)
			if path == "try" {
				var ok bool
				release, ok = mi.TryRepositoryMutationLanesFor(OutputEntryContractRepair, repos)
				require.True(t, ok)
				release = sync.OnceFunc(release)
			} else {
				entered := make(chan struct{})
				returnFromBody := make(chan struct{})
				release = sync.OnceFunc(func() { close(returnFromBody) })
				go func() {
					done <- mi.withRepositoryMutationLanesFor(t.Context(), OutputEntryRepositoryTopology, repos, func() error {
						close(entered)
						<-returnFromBody
						return nil
					})
				}()
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("multi-lane admission returned early: %v", err)
				case <-time.After(2 * time.Second):
					t.Fatal("multi-lane admission did not enter the body")
				}
			}
			aWake, bWake := a.laneReleasedIfBusy(), b.laneReleasedIfBusy()
			require.NotNil(t, aWake)
			require.NotNil(t, bWake)

			// Block release of A at its mutex. B must emit its notification
			// even while A is blocked. A watchdog detects the wrong order
			// without relying on the scheduling order of two woken waiters.
			a.mu.Lock()
			unblockA := sync.OnceFunc(a.mu.Unlock)
			defer unblockA()
			if path == "try" {
				go func() {
					release()
					done <- nil
				}()
			} else {
				release()
			}
			select {
			case <-bWake:
			case <-time.After(2 * time.Second):
				t.Fatal("B did not release before blocked A")
			}
			select {
			case <-aWake:
				t.Fatal("A released while its release mutex was held")
			default:
			}
			unblockA()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("multi-lane release did not finish")
			}
			select {
			case <-aWake:
			default:
				t.Fatal("A never notified its waiter")
			}
			if path == "try" {
				require.True(t, mi.batchMutationGate.TryLock(), "multi-lane release leaked a batch read lock")
				mi.batchMutationGate.Unlock()
			}
		})
	}
}

func TestRepositoryMutationLanesTryRollsBackPartialAcquisition(t *testing.T) {
	mi := &MultiIndexer{}
	a, b := mi.repositoryMutationCoordinator("a"), mi.repositoryMutationCoordinator("b")
	releaseB, held := b.tryExclusive(OutputEntryDeferredPasses)
	require.True(t, held)
	releaseB = sync.OnceFunc(releaseB)
	defer releaseB()

	release, ok := mi.TryRepositoryMutationLanesFor(OutputEntryContractRepair, []string{"b", "a"})
	if ok {
		release()
		t.Fatal("multi-lane try acquired a held lane")
	}
	require.Nil(t, release)
	require.Nil(t, a.laneStatus("a", time.Now()).Holder, "multi-lane refusal leaked its first grant")
	require.NotNil(t, b.laneStatus("b", time.Now()).Holder, "multi-lane refusal revoked the other owner")
	probeA, free := a.tryExclusive(OutputEntryContractRepair)
	require.True(t, free, "multi-lane refusal did not leave A reusable")
	probeA()
	releaseB()
	require.True(t, mi.batchMutationGate.TryLock(), "multi-lane refusal leaked a batch read lock")
	mi.batchMutationGate.Unlock()
}
