package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// laneHeld reports whether the lane has an owner, including a waiter it was
// handed to that has not woken yet.
func (c *repositoryMutationCoordinator) laneHeld() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.laneBusy
}

func (c *repositoryMutationCoordinator) laneQueuesEmpty() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.laneQueues {
		if c.laneQueues[i].first != nil || c.laneQueues[i].last != nil {
			return false
		}
	}
	return true
}

const (
	lanePriorityBypassKey = "views_repository_lane_priority_total{outcome=bypass}"
	lanePriorityAgedKey   = "views_repository_lane_priority_total{outcome=aged}"
)

func laneCounterDelta(before, after viewmetrics.Snapshot, key string) int64 {
	return after.Counters[key] - before.Counters[key]
}

// laneOrder records the order lane holders entered in.
type laneOrder struct {
	mu    sync.Mutex
	names []string
}

func (o *laneOrder) enter(name string) func() error {
	return func() error {
		o.mu.Lock()
		o.names = append(o.names, name)
		o.mu.Unlock()
		return nil
	}
}

func (o *laneOrder) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.names...)
}

func laneTestCoordinator(order *laneOrder) *repositoryMutationCoordinator {
	return newRepositoryMutationCoordinator(func([]string) (*IndexResult, error) {
		_ = order.enter("drain")()
		return &IndexResult{}, nil
	})
}

// An interactive waiter is granted the lane ahead of background work queued
// before it, whichever door the background work came through, and a release
// hands the lane straight to it, so a try cannot slip in between.
func TestLaneAdmitsInteractiveBeforeQueuedBackground(t *testing.T) {
	edit := func(c *repositoryMutationCoordinator, order *laneOrder, laneOnly bool) error {
		ctx := withInteractiveRepositoryLane(context.Background())
		if laneOnly {
			return c.runExclusiveLaneOnlyFor(ctx, OutputEntryWatcherPatchGraph, order.enter("edit"))
		}
		return c.runExclusiveFor(ctx, OutputEntryWatcherPatchGraph, order.enter("edit"))
	}
	for _, row := range []struct {
		name       string
		laneOnly   bool
		background func(*repositoryMutationCoordinator, *laneOrder) error
		want       string
	}{
		{name: "batch and lane door", background: func(c *repositoryMutationCoordinator, o *laneOrder) error {
			return c.runExclusiveFor(context.Background(), OutputEntryDeferredPasses, o.enter("background"))
		}, want: "background"},
		{name: "lane-only door", laneOnly: true, background: func(c *repositoryMutationCoordinator, o *laneOrder) error {
			return c.runExclusiveLaneOnlyFor(context.Background(), OutputEntryRepositoryTopology, o.enter("background"))
		}, want: "background"},
		{name: "reconcile drain", background: func(c *repositoryMutationCoordinator, _ *laneOrder) error {
			_, err := c.reconcile(context.Background(), []string{"a.go"})
			return err
		}, want: "drain"},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				order := &laneOrder{}
				c := laneTestCoordinator(order)
				release, held := c.tryExclusive(OutputEntryContractRepair)
				require.True(t, held)
				errs := make(chan error, 2)
				go func() { errs <- row.background(c, order) }()
				synctest.Wait() // the background contender is queued first
				go func() { errs <- edit(c, order, row.laneOnly) }()
				synctest.Wait()
				require.Equal(t, 2, c.laneStatus("repo", time.Now()).LaneWaiting)

				before := viewmetrics.Read()
				release()
				_, slipped := c.tryExclusive(OutputEntryContractRepair)
				require.False(t, slipped, "a try passed a waiter the lane was handed to")
				require.NoError(t, <-errs)
				require.NoError(t, <-errs)
				synctest.Wait()
				require.Equal(t, []string{"edit", row.want}, order.get())
				require.GreaterOrEqual(t, laneCounterDelta(before, viewmetrics.Read(), lanePriorityBypassKey), int64(1))
				require.False(t, c.laneHeld())
				require.True(t, c.laneQueuesEmpty())
			})
		})
	}
}

// A background waiter passed over by interactive ones gets exactly one grant
// once it has waited past the aging bound, then interactive waiters go again;
// at the bound itself it does not age.
func TestBackgroundAgingAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := &laneOrder{}
		c := laneTestCoordinator(order)
		release, held := c.tryExclusive(OutputEntryContractRepair)
		require.True(t, held)
		errs := make(chan error, 5)
		background := func(name string) {
			go func() { errs <- c.runExclusiveFor(context.Background(), OutputEntryDeferredPasses, order.enter(name)) }()
			synctest.Wait()
		}
		interactive := func(name string, fn func() error) {
			go func() {
				errs <- c.runExclusiveFor(withInteractiveRepositoryLane(context.Background()), OutputEntryWatcherPatchGraph, fn)
			}()
			synctest.Wait()
		}
		background("background-1")
		background("background-2")

		time.Sleep(repositoryLaneAging - time.Millisecond)
		gate := make(chan struct{})
		interactive("edit-1", func() error {
			_ = order.enter("edit-1")()
			<-gate
			return nil
		})
		before := viewmetrics.Read()
		release() // the background head has waited just under the bound
		synctest.Wait()
		require.Equal(t, []string{"edit-1"}, order.get(), "no aging before the bound")

		interactive("edit-2", order.enter("edit-2"))
		interactive("edit-3", order.enter("edit-3"))
		time.Sleep(2 * time.Millisecond) // the background head is now past the bound
		close(gate)
		for range 5 {
			require.NoError(t, <-errs)
		}
		synctest.Wait()
		require.Equal(t, []string{"edit-1", "background-1", "edit-2", "background-2", "edit-3"}, order.get(),
			"one aged grant at a time, each followed by an interactive one")
		after := viewmetrics.Read()
		require.GreaterOrEqual(t, laneCounterDelta(before, after, lanePriorityAgedKey), int64(2))
		require.False(t, c.laneHeld())
		require.True(t, c.laneQueuesEmpty())
	})
}

// A waiter that stops waiting before its grant leaves the queue; one granted
// the lane in the same instant hands it on exactly once; and a closing lane
// still grants the waiters it admitted, so its drain completes.
func TestLaneWaiterCancelAndClose(t *testing.T) {
	t.Run("unlink before grant", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := laneTestCoordinator(&laneOrder{})
			release, held := c.tryExclusive(OutputEntryContractRepair)
			require.True(t, held)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- c.runExclusiveFor(ctx, OutputEntryDeferredPasses, func() error {
					t.Error("a cancelled waiter ran")
					return nil
				})
			}()
			synctest.Wait()
			require.False(t, c.laneQueuesEmpty())
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.True(t, c.laneQueuesEmpty())
			require.Zero(t, c.laneStatus("repo", time.Now()).LaneWaiting)
			release()
			require.False(t, c.laneHeld(), "the release found no waiter and left the lane idle")
		})
	})

	t.Run("grant races cancellation", func(t *testing.T) {
		c := laneTestCoordinator(&laneOrder{})
		c.mu.Lock()
		c.laneBusy = true // an owner holds the lane
		first := c.enqueueLaneLocked(repositoryLaneBackground)
		second := c.enqueueLaneLocked(repositoryLaneBackground)
		c.laneTelemetry.laneWaiting += 2
		c.handoffLaneLocked() // the owner releases: first is granted
		require.True(t, first.granted)
		// first's caller saw its cancellation before the grant.
		c.abandonLaneWaiterLocked(first)
		require.True(t, second.granted, "the abandoned grant was handed on")
		require.True(t, c.laneBusy)
		c.abandonLaneWaiterLocked(second)
		require.False(t, c.laneBusy, "the second abandoned grant left the lane idle")
		require.Zero(t, c.laneTelemetry.laneWaiting)
		c.mu.Unlock()
		require.True(t, c.laneQueuesEmpty())
		release, held := c.tryExclusive(OutputEntryContractRepair)
		require.True(t, held)
		release()
	})

	t.Run("close drains admitted waiters", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			order := &laneOrder{}
			c := laneTestCoordinator(order)
			release, held := c.tryExclusive(OutputEntryContractRepair)
			require.True(t, held)
			errs := make(chan error, 2)
			go func() {
				errs <- c.runExclusiveFor(context.Background(), OutputEntryDeferredPasses, order.enter("background"))
			}()
			go func() {
				errs <- c.runExclusiveFor(withInteractiveRepositoryLane(context.Background()), OutputEntryWatcherPatchGraph, order.enter("edit"))
			}()
			synctest.Wait()
			closed := make(chan error, 1)
			go func() { closed <- c.closeAndWait(context.Background()) }()
			synctest.Wait()
			select {
			case <-closed:
				t.Fatal("close returned while admitted waiters were queued")
			default:
			}
			release()
			require.NoError(t, <-errs)
			require.NoError(t, <-errs)
			require.NoError(t, <-closed)
			require.Equal(t, []string{"edit", "background"}, order.get())
			require.ErrorIs(t, c.runExclusive(context.Background(), func() error { return nil }), errRepositoryMutationCoordinatorClosed)
		})
	})
}

// The class is decided by the producer, not the holder name: a point patch an
// MCP edit ticket waits on queues as interactive, while a patch with the same
// holder name and no edit waiting (an external file event) stays background.
func TestToolPatchInteractiveExternalEventBackground(t *testing.T) {
	dir, idx, w := inertMutationSetWatcher(t, "a.go", "package a\nfunc A(){}\n")
	t.Cleanup(func() { require.NoError(t, w.Stop()) })
	path := filepath.Join(dir, "a.go")

	// The producer's decision for each kind of generation.
	w.mu.Lock()
	if w.mutationWaiters == nil {
		w.mutationWaiters = make(map[string]map[uint64]mutationWaiter)
	}
	w.pendingGeneration[path] = 7
	w.mutationWaiters[path] = map[uint64]mutationWaiter{7: {tool: true}, 6: {tool: false}}
	w.mu.Unlock()
	// The fake waiters have no done channel: drop them on any exit, before the
	// watcher's Stop would try to complete them.
	t.Cleanup(func() {
		w.mu.Lock()
		delete(w.pendingGeneration, path)
		delete(w.mutationWaiters, path)
		w.mu.Unlock()
	})
	current, tool := w.generationToolTicket(path, 7)
	require.True(t, current && tool, "an edit ticket's current generation")
	current, tool = w.generationToolTicket(path, 6)
	require.False(t, current || tool, "a superseded generation")
	current, tool = w.generationToolTicket(path, 0)
	require.True(t, current)
	require.False(t, tool, "an unticketed patch")
	require.True(t, w.mutationSetHasCurrentToolTicket(map[string]uint64{path: 7}))
	require.False(t, w.mutationSetHasCurrentToolTicket(map[string]uint64{path: 6}))
	// A watcher event for the same file opens generation 8 over the edit's 7:
	// the edit's own patch is superseded and generation 8's patch completes
	// its waiter, so that patch is the edit's and carries its class. A tool
	// waiter above the current generation does not count.
	w.mu.Lock()
	w.mutationWaiters[path][8] = mutationWaiter{}
	w.pendingGeneration[path] = 8
	w.mu.Unlock()
	current, tool = w.generationToolTicket(path, 8)
	require.True(t, current && tool, "the generation that completes a superseded edit ticket")
	require.True(t, w.mutationSetHasCurrentToolTicket(map[string]uint64{path: 8}))
	w.mu.Lock()
	w.mutationWaiters[path] = map[uint64]mutationWaiter{8: {}, 9: {tool: true}}
	w.mu.Unlock()
	current, tool = w.generationToolTicket(path, 8)
	require.True(t, current)
	require.False(t, tool, "a tool waiter above the current generation")
	require.False(t, w.mutationSetHasCurrentToolTicket(map[string]uint64{path: 8}))
	w.mu.Lock()
	delete(w.pendingGeneration, path)
	delete(w.mutationWaiters, path)
	w.mu.Unlock()

	// The real edit path, against an external-event patch queued before it.
	lane := idx.repositoryMutations()
	release, held := lane.tryExclusive(OutputEntryDeferredPasses)
	require.True(t, held)
	release = sync.OnceFunc(release)
	t.Cleanup(release)
	sawBefore := make(chan string, 1)
	externalDone := make(chan error, 1)
	go func() {
		externalDone <- lane.runExclusiveFor(context.Background(), OutputEntryWatcherPatchGraph, func() error {
			last := lane.laneStatus("repo", time.Now()).Last
			kind := ""
			if last != nil {
				kind = last.Kind
			}
			sawBefore <- kind
			return nil
		})
	}()
	require.Eventually(t, func() bool { return lane.laneStatus("repo", time.Now()).LaneWaiting == 1 }, 5*time.Second, time.Millisecond)

	writeTestFile(t, path, "package a\nfunc A(){}\nfunc Edited(){}\n")
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	before := viewmetrics.Read()
	ticket, err := w.EnqueueToolMutation(context.Background(), path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	require.Eventually(t, func() bool { return lane.laneStatus("repo", time.Now()).LaneWaiting == 2 }, 5*time.Second, time.Millisecond)
	release()

	require.NoError(t, <-externalDone)
	require.Equal(t, string(OutputEntryWatcherPatchGraph), <-sawBefore,
		"the edit's patch must take the lane before the external-event patch queued ahead of it")
	result := awaitMutationSetTicket(t, ticket)
	require.NoError(t, result.Err)
	require.True(t, result.Reindexed)
	after := viewmetrics.Read()
	require.GreaterOrEqual(t, laneDurationDelta(before, after, laneHoldInteractive), int64(1), "the edit's patch held the lane as interactive")
	require.GreaterOrEqual(t, laneDurationDelta(before, after, laneHoldBackground), int64(1), "the external-event patch held it as background")
}

// A reconcile drain carrying a no-ticket source edit queues as interactive,
// and a source edit that joins a drain already queued as background promotes
// it.
func TestSourceEditDrainQueuesInteractive(t *testing.T) {
	sourceEdit := func(c *repositoryMutationCoordinator, path string) *repositorySourceEditWaiter {
		edit := &repositorySourceEditWaiter{path: path, done: make(chan CommittedFileReconcileResult, 1)}
		require.NoError(t, c.enqueueReconcile(context.Background(), []string{path}, &repositoryMutationWaiter{sourceEdit: edit}))
		return edit
	}
	t.Run("queued interactive", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			order := &laneOrder{}
			c := laneTestCoordinator(order)
			release, held := c.tryExclusive(OutputEntryContractRepair)
			require.True(t, held)
			backgroundDone := make(chan error, 1)
			go func() {
				backgroundDone <- c.runExclusiveFor(context.Background(), OutputEntryDeferredPasses, order.enter("background"))
			}()
			synctest.Wait()
			edit := sourceEdit(c, "a.go")
			synctest.Wait()
			release()
			require.NoError(t, (<-edit.done).Err)
			require.NoError(t, <-backgroundDone)
			synctest.Wait()
			require.Equal(t, []string{"drain", "background"}, order.get())
		})
	})
	t.Run("promoted while queued", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			order := &laneOrder{}
			c := laneTestCoordinator(order)
			release, held := c.tryExclusive(OutputEntryContractRepair)
			require.True(t, held)
			backgroundDone := make(chan error, 1)
			go func() {
				backgroundDone <- c.runExclusiveFor(context.Background(), OutputEntryDeferredPasses, order.enter("background"))
			}()
			synctest.Wait()
			reconciled := make(chan error, 1)
			go func() {
				_, err := c.reconcile(context.Background(), []string{"b.go"})
				reconciled <- err
			}()
			synctest.Wait() // the drain queues as background, behind the contender
			edit := sourceEdit(c, "a.go")
			before := viewmetrics.Read()
			release()
			require.NoError(t, (<-edit.done).Err)
			require.NoError(t, <-reconciled)
			require.NoError(t, <-backgroundDone)
			synctest.Wait()
			require.Equal(t, []string{"drain", "background"}, order.get(), "the joining source edit promoted the queued drain")
			require.GreaterOrEqual(t, laneCounterDelta(before, viewmetrics.Read(), lanePriorityBypassKey), int64(1))
		})
	})
}
