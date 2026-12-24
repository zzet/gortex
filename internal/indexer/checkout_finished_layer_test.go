//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// While another worktree waits with a whole build, a finished commit layer goes
// into use first, and so does the small working-tree layer on top of it, even if
// somebody asks for the other worktree meanwhile. An edit elsewhere gets the lane
// at once. The other build has its turn right after the last layer, and the cycle
// does not wait for it.
func TestFinishedLayersGoIntoUseBeforeTheNextWholeBuild(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Gate: gate})
	var before store_sqlite.CheckoutRoute
	for _, layers := range []string{"of a new worktree", "after a commit"} {
		t.Run(layers, func(t *testing.T) {
			if before.CommitGenerationID > 0 {
				f.commitTreeB()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			demand := make(chan string, 1)
			next := gate.withAttempt(ctx, "poll", "next", demand)
			ended, result := make(chan struct{}), make(chan error, 1)
			c.cycleBarrier = func(context.Context) {
				go func() {
					release, err := gate.Acquire(next, ViewBuildBackground)
					if err == nil {
						var route store_sqlite.CheckoutRoute
						route, _, err = f.catalog.GetCheckoutRoute(ctx, f.checkoutID)
						if err == nil && (route.CommitGenerationID == before.CommitGenerationID ||
							route.DirtyGenerationID <= 0 || route.DirtyGenerationID == before.DirtyGenerationID) {
							err = fmt.Errorf("the next build began before both new layers were in use: %+v", route)
						}
						select {
						case <-ended:
						case <-time.After(10 * time.Second):
							err = errors.Join(err, errors.New("the cycle waited for the build after it"))
						}
						release()
					}
					result <- err
				}()
				awaitCheckoutSelectionQueues(t, gate, 0, 1)
			}
			edits := 0
			c.prewarm = func(context.Context, []int64) {
				if got := gate.Stats(); got.Active || got.Holder == nil || got.Holder.CheckoutID != f.checkoutID {
					t.Errorf("the lane is not shown as kept for this checkout: %+v", got)
				}
				editCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				defer stop()
				release, err := gate.Acquire(gate.withAttempt(editCtx, "checkout_mutation", "edited", nil), ViewBuildInteractive)
				if err != nil {
					t.Errorf("an edit waited for a finished layer: %v", err)
					return
				}
				release()
				edits++
			}
			asked := false
			c.dirtyBarrier = func() {
				asked = true
				demand <- "selection"
				gate.promoteDemanded()
				if got := gate.Stats(); got.InteractiveQueued != 1 || got.YieldRequests != 0 {
					t.Errorf("the build that was asked for did not just wait: %+v", got)
				}
				if !gate.interactiveWaiting() {
					t.Error("a cycle that waits for the log would not hear of the build that was asked for")
				}
			}
			c.importPublicationTailBarrier = func(context.Context) {
				awaitCheckoutSelectionQueues(t, gate, 0, 0)
			}
			c.cycle(t.Context())
			close(ended)
			select {
			case err := <-result:
				if err != nil {
					t.Error(err)
				}
			case <-ctx.Done():
				t.Fatal("the next build never had its turn")
			}
			if edits == 0 || !asked {
				t.Fatalf("the cycle did not get as far as its two layers: edits=%d asked=%v", edits, asked)
			}
			before = f.route()
		})
	}
}

// Every one of these builds comes back with a finished layer ahead of the queue.
// The one that nobody asked for still has its turn after as many others as
// without that, although one of them never comes back.
func TestFinishedLayersDoNotStarveAWaitingBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		gate := NewViewBuildGate()
		gate.backgroundStarvation = 0
		gate.Open()
		first, err := gate.Acquire(ctx, ViewBuildBackground)
		if err != nil {
			t.Fatal(err)
		}
		const stopped = "2"
		var builds sync.WaitGroup
		var got, want []string
		queue := func(name string, asked bool) {
			demand := make(chan string, 1)
			if asked {
				demand <- "selection"
			}
			ctx := gate.withAttempt(ctx, "poll", name, demand)
			builds.Go(func() {
				release, err := gate.Acquire(ctx, ViewBuildBackground)
				if err != nil {
					t.Errorf("build %s: %v", name, err)
					return
				}
				got = append(got, name)
				gate.keepLaneFor(attemptFrom(ctx))
				defer gate.letLaneGo(attemptFrom(ctx))
				release()
				time.Sleep(time.Millisecond)
				if name == stopped {
					return
				}
				release, err = gate.Acquire(ctx, ViewBuildBackground)
				if err != nil {
					t.Errorf("build %s on its way back: %v", name, err)
					return
				}
				got = append(got, name+" in use")
				release()
			})
			synctest.Wait()
		}
		queue("waiting", false)
		for i := range maxInteractiveBuildBurst + 2 {
			if i == maxInteractiveBuildBurst {
				want = append(want, "waiting", "waiting in use")
			}
			name := strconv.Itoa(i + 1)
			queue(name, true)
			want = append(want, name)
			if name != stopped {
				want = append(want, name+" in use")
			}
		}
		first()
		builds.Wait()
		if !slices.Equal(got, want) {
			t.Errorf("order of the builds:\n got %q\nwant %q", got, want)
		}
	})
}

// An edit stops a cycle between its two layers as it stops any background build,
// and so does a build that was queued already, once a ticket waits for it. The lane
// is then open to every build again, although one layer is missing.
func TestAnEditBetweenTheTwoLayersFreesTheLane(t *testing.T) {
	for _, urgent := range []string{"an edit", "a ticket"} {
		t.Run(urgent, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			gate := NewViewBuildGate()
			gate.Open()
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Gate: gate})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var cycleCtx context.Context
			c.cycleBarrier = func(ctx context.Context) { cycleCtx = ctx }
			kind, priority, demand := "checkout_mutation", ViewBuildInteractive, make(chan string, 1)
			if urgent == "a ticket" {
				kind, priority = "poll", ViewBuildBackground
			}
			served := make(chan error, 1)
			c.dirtyBarrier = func() {
				go func() {
					release, err := gate.Acquire(gate.withAttempt(ctx, kind, "edited", demand), priority)
					if err == nil {
						release()
					}
					served <- err
				}()
				if urgent == "a ticket" {
					awaitCheckoutSelectionQueues(t, gate, 0, 1)
					demand <- "refresh_ticket"
					gate.promoteDemanded()
				}
				select {
				case <-cycleCtx.Done():
				case <-ctx.Done():
				}
			}
			c.cycle(t.Context())
			select {
			case err := <-served:
				if err != nil {
					t.Fatalf("the cycle was not stopped: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("the cycle did not get as far as its second layer")
			}
			if route := f.route(); route.CommitGenerationID <= 0 || route.DirtyGenerationID > 0 {
				t.Fatalf("the cycle did not end between its two layers: %+v", route)
			}
			release, err := gate.Acquire(gate.withAttempt(ctx, "poll", "next", nil), ViewBuildBackground)
			if err != nil {
				t.Fatalf("the lane is still kept for a cycle that has ended: %v", err)
			}
			release()
		})
	}
}

// While the lane is kept but free, an edit gets it, and so does a queued build as
// soon as a ticket waits for it. The finished layer is next after both, even if that
// build has one as well, before another build and before cleanup that has waited long
// enough to go ahead of other work.
func TestAFinishedLayerIsNextAfterAnEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var builds sync.WaitGroup
		defer builds.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		gate := NewViewBuildGate()
		gate.backgroundStarvation = 0
		gate.Open()
		finished := gate.withAttempt(ctx, "poll", "finished", nil)
		release, err := gate.Acquire(finished, ViewBuildBackground)
		if err != nil {
			t.Fatal(err)
		}
		gate.keepLaneFor(attemptFrom(finished))
		release()
		var got []string
		queue := func(name string, acquire func() (func(), error)) {
			builds.Go(func() {
				release, err := acquire()
				if err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
				got = append(got, name)
				release()
			})
			synctest.Wait()
		}
		demand := make(chan string, 1)
		asked := gate.withAttempt(ctx, "poll", "asked", demand)
		queue("a ticket's build", func() (func(), error) {
			release, err := gate.Acquire(asked, ViewBuildBackground)
			gate.keepLaneFor(attemptFrom(asked))
			return release, err
		})
		before := len(got)
		demand <- "refresh_ticket"
		gate.promoteDemanded()
		synctest.Wait()
		if before != 0 || len(got) != 1 {
			t.Errorf("a queued build has to get the free lane once a ticket waits for it: %d before, %d after", before, len(got))
		}
		edit, err := gate.Acquire(gate.withAttempt(ctx, "checkout_mutation", "edited", nil), ViewBuildInteractive)
		if err != nil {
			t.Fatal(err)
		}
		queue("another build", func() (func(), error) {
			return gate.Acquire(gate.withAttempt(ctx, "poll", "other", nil), ViewBuildBackground)
		})
		queue("cleanup", func() (func(), error) { return gate.acquireRetirement(ctx, 0) })
		queue("the finished layer", func() (func(), error) { return gate.Acquire(finished, ViewBuildBackground) })
		edit()
		synctest.Wait()
		if want := []string{"a ticket's build", "the finished layer"}; !slices.Equal(got, want) {
			t.Errorf("after the edit these builds have had their turn: %q, want %q", got, want)
		}
		gate.letLaneGo(attemptFrom(finished))
		synctest.Wait()
		if len(got) != 4 {
			t.Errorf("a build is still waiting, only these had their turn: %q", got)
		}
	})
}
