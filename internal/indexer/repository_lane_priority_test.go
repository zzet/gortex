package indexer

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// The canonical publication collector witnesses a physical grant in the
// cancellation test. The class uses the same marker as a real edit ticket.
func repositoryLaneEditContextForTest(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	record := NewPublicationPhaseRecorder(1, 1).Begin("", "queue-edit", PublicationSourceMCPEdit, time.Now())
	require.True(t, record.bindCanonicalTicket(1, time.Now()))
	return withInteractiveRepositoryLane(context.WithValue(ctx, publicationStampsKey{}, record.newCanonicalPatchStamps()))
}

func TestLaneAdmitsInteractiveBeforeQueuedBackground(t *testing.T) {
	for _, path := range []struct {
		name string
		run  func(*repositoryMutationCoordinator, context.Context, OutputMutationEntry, func() error) error
	}{
		{name: "batch and lane", run: (*repositoryMutationCoordinator).runExclusiveFor},
		{name: "lane only", run: (*repositoryMutationCoordinator).runExclusiveLaneOnlyFor},
	} {
		t.Run(path.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				order := make(chan string, 3)
				done := make(chan error, 3)
				finishGrant := make(chan struct{})
				defer close(finishGrant)
				c := newRepositoryMutationCoordinator(func(paths []string) (*IndexResult, error) {
					order <- "reconcile"
					<-finishGrant
					return &IndexResult{FileCount: len(paths)}, nil
				})
				var batchGate sync.RWMutex
				c.batchMutationGate = &batchGate
				release, held := c.tryExclusive(OutputEntryDeferredPasses)
				require.True(t, held)
				release = sync.OnceFunc(release)
				defer release()

				// A filesystem watcher patch has the same holder label as an
				// MCP edit. The label cannot promote both.
				go func() {
					done <- c.runExclusiveFor(t.Context(), OutputEntryWatcherPatchGraph, func() error {
						order <- "filesystem"
						<-finishGrant
						return nil
					})
				}()
				synctest.Wait()
				go func() {
					_, err := c.reconcile(t.Context(), []string{"changed.go"})
					done <- err
				}()
				synctest.Wait()
				editCtx := repositoryLaneEditContextForTest(t, t.Context())
				go func() {
					done <- path.run(c, editCtx, OutputEntryWatcherPatchGraph, func() error {
						order <- "edit"
						<-finishGrant
						return nil
					})
				}()
				synctest.Wait()
				status := c.laneStatus("repo", time.Now())
				require.Equal(t, 3, status.LaneWaiting)
				require.Zero(t, status.BatchAdmissionWaiting)
				require.Empty(t, order)
				release()

				// Check the nonblocking door during handoff, before any queued
				// body can finish and make another grant available.
				probe, ok := c.tryExclusive(OutputEntryContractRepair)
				if ok {
					probe()
				}
				require.False(t, ok, "nonblocking background try bypassed the waiting grant")
				got := make([]string, 0, 3)
				for range 3 {
					got = append(got, <-order)
					finishGrant <- struct{}{}
				}
				for range 3 {
					require.NoError(t, <-done)
				}
				synctest.Wait()
				require.Equal(t, []string{"edit", "filesystem", "reconcile"}, got)
				require.Equal(t, uint64(1), c.stats().CompletedGeneration)
				require.False(t, c.stats().Running)
				require.True(t, batchGate.TryLock(), "handoff or refused try leaked a batch read lock")
				batchGate.Unlock()
			})
		})
	}
}

func TestBackgroundAgingAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newRepositoryMutationCoordinator(nil)
		release, held := c.tryExclusive(OutputEntryDeferredPasses)
		require.True(t, held)
		release = sync.OnceFunc(release)
		defer release()

		grants := make(chan string, 6)
		done := make(chan error, 6)
		finishGrant := make(chan struct{})
		defer close(finishGrant)
		queue := func(ctx context.Context, holder OutputMutationEntry, name string) {
			go func() {
				done <- c.runExclusiveFor(ctx, holder, func() error {
					grants <- name
					<-finishGrant
					return nil
				})
			}()
			synctest.Wait()
		}
		queue(t.Context(), OutputEntryWatcherDirScan, "background 1")
		queue(t.Context(), OutputEntryWatcherDirScan, "background 2")
		queue(repositoryLaneEditContextForTest(t, t.Context()), OutputEntryWatcherPatchGraph, "edit 1")
		queue(repositoryLaneEditContextForTest(t, t.Context()), OutputEntryWatcherPatchGraph, "edit 2")
		queue(repositoryLaneEditContextForTest(t, t.Context()), OutputEntryWatcherPatchGraph, "edit 3")
		queue(repositoryLaneEditContextForTest(t, t.Context()), OutputEntryWatcherPatchGraph, "edit 4")

		time.Sleep(30*time.Second - time.Millisecond)
		release()
		first := <-grants
		time.Sleep(time.Millisecond)
		finishGrant <- struct{}{}
		second := <-grants
		time.Sleep(time.Millisecond)

		got := []string{first, second}
		for range 4 {
			finishGrant <- struct{}{}
			got = append(got, <-grants)
		}
		finishGrant <- struct{}{}
		for range 6 {
			require.NoError(t, <-done)
		}
		require.Equal(t, []string{"edit 1", "edit 2", "background 1", "edit 3", "background 2", "edit 4"}, got)
		require.Zero(t, c.laneStatus("repo", time.Now()).LaneWaiting)
	})
}

// This context parks at the existing physical-grant stamp, before the
// coordinator's last cancellation check can enter the executor. Nothing is
// injected between arbitrary calls to Err, and no wall-clock race is needed.
type repositoryLaneCancelAtGrant struct {
	context.Context
	grant chan struct{}
	once  sync.Once
}

func (g *repositoryLaneCancelAtGrant) Err() error {
	stamps := PublicationStampsFrom(g.Context)
	stamps.mu.Lock()
	acquired := !stamps.laneWait.acquired.IsZero()
	stamps.mu.Unlock()
	if acquired {
		g.once.Do(func() {
			close(g.grant)
			<-g.Context.Done()
		})
	}
	return g.Context.Err()
}

func TestRepositoryLaneQueueCancellationReleasesGrant(t *testing.T) {
	for _, raceGrant := range []bool{false, true} {
		name := "before grant"
		if raceGrant {
			name = "after grant before executor"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newRepositoryMutationCoordinator(nil)
				var batchGate sync.RWMutex
				c.batchMutationGate = &batchGate
				release, held := c.tryExclusive(OutputEntryDeferredPasses)
				require.True(t, held)
				release = sync.OnceFunc(release)
				defer release()

				editCtx, cancel := context.WithCancel(repositoryLaneEditContextForTest(t, t.Context()))
				defer cancel()
				waiterCtx := editCtx
				var grant <-chan struct{}
				if raceGrant {
					controlled := &repositoryLaneCancelAtGrant{Context: editCtx, grant: make(chan struct{})}
					waiterCtx = controlled
					grant = controlled.grant
				}
				ran := make(chan struct{}, 1)
				waiterDone := make(chan error, 1)
				go func() {
					waiterDone <- c.runExclusiveFor(waiterCtx, OutputEntryWatcherPatchGraph, func() error {
						ran <- struct{}{}
						return nil
					})
				}()
				synctest.Wait()
				survivorDone := make(chan error, 1)
				go func() {
					survivorDone <- c.runExclusiveFor(t.Context(), OutputEntryWatcherDirScan, func() error { return nil })
				}()
				synctest.Wait()
				require.Equal(t, 2, c.laneStatus("repo", time.Now()).LaneWaiting)

				if raceGrant {
					release()
					synctest.Wait()
					select {
					case <-grant:
					default:
						t.Fatal("interactive waiter did not reach the physical grant boundary")
					}
					require.Empty(t, survivorDone, "survivor bypassed the outstanding grant")
				}
				cancel()
				require.ErrorIs(t, <-waiterDone, context.Canceled)
				require.Empty(t, ran, "canceled waiter entered the executor")
				stamps := PublicationStampsFrom(editCtx)
				stamps.mu.Lock()
				acquired := !stamps.laneWait.acquired.IsZero()
				stamps.mu.Unlock()
				require.Equal(t, raceGrant, acquired)
				release()
				require.NoError(t, <-survivorDone)
				require.Zero(t, c.laneStatus("repo", time.Now()).LaneWaiting)
				next, ok := c.tryExclusive(OutputEntryContractRepair)
				require.True(t, ok, "cancellation lost the repository grant")
				next()
				require.True(t, batchGate.TryLock(), "cancellation leaked its batch read lock")
				batchGate.Unlock()
			})
		})
	}
}

func TestRepositoryLaneQueueCancellationPreservesOrder(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		cancel []string
	}{
		{name: "head", cancel: []string{"edit 1", "background 1"}},
		{name: "middle", cancel: []string{"edit 2", "background 2"}},
		{name: "tail", cancel: []string{"edit 3", "background 3"}},
		{name: "empty and refill one class", cancel: []string{"edit 2", "background 1", "edit 1", "edit 3"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newRepositoryMutationCoordinator(nil)
				var batchGate sync.RWMutex
				c.batchMutationGate = &batchGate
				release, held := c.tryExclusive(OutputEntryDeferredPasses)
				require.True(t, held)
				release = sync.OnceFunc(release)
				defer release()

				cancel := make(map[string]context.CancelFunc)
				done := make(map[string]<-chan error)
				order := make(chan string, 8)
				queue := func(name string, interactive bool) {
					ctx, cancelWait := context.WithCancel(t.Context())
					if interactive {
						ctx = withInteractiveRepositoryLane(ctx)
					}
					settled := make(chan error, 1)
					cancel[name], done[name] = cancelWait, settled
					go func() {
						settled <- c.runExclusiveFor(ctx, OutputEntryWatcherPatchGraph, func() error {
							order <- name
							return nil
						})
					}()
					synctest.Wait()
				}
				queue("background 1", false)
				queue("edit 1", true)
				queue("background 2", false)
				queue("edit 2", true)
				queue("background 3", false)
				queue("edit 3", true)
				require.Equal(t, 6, c.laneStatus("repo", time.Now()).LaneWaiting)

				for _, name := range scenario.cancel {
					cancel[name]()
					require.ErrorIs(t, <-done[name], context.Canceled)
				}
				queue("background 4", false)
				queue("edit 4", true)
				require.Equal(t, 8-len(scenario.cancel), c.laneStatus("repo", time.Now()).LaneWaiting)
				require.Empty(t, order)

				release()
				want := []string{"edit 1", "edit 2", "edit 3", "edit 4", "background 1", "background 2", "background 3", "background 4"}
				want = slices.DeleteFunc(want, func(name string) bool { return slices.Contains(scenario.cancel, name) })
				got := make([]string, 0, len(want))
				for _, name := range want {
					got = append(got, <-order)
					require.NoError(t, <-done[name])
					cancel[name]()
				}
				require.Equal(t, want, got)
				require.Empty(t, order)
				require.Zero(t, c.laneStatus("repo", time.Now()).LaneWaiting)
				require.False(t, c.laneBusy.Load())
				next, ok := c.tryExclusive(OutputEntryContractRepair)
				require.True(t, ok, "cancellation left the lane unavailable")
				next()
				require.True(t, batchGate.TryLock())
				batchGate.Unlock()
			})
		})
	}
}
