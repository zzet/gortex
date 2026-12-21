//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
)

// Background cycles over a moving working tree (checkout_motion.go) and the
// linked-worktree file watcher that reports the motion (checkout_watch.go).

func drainSignal(c *CheckoutCoordinator) {
	select {
	case <-c.signal:
	default:
	}
}

func requireRearmed(t *testing.T, c *CheckoutCoordinator) {
	t.Helper()
	select {
	case <-c.signal:
	default:
		t.Fatal("the held cycle did not re-arm the quiet window")
	}
}

// A background cycle that wakes while the watcher is still reporting changes
// is held before it samples, queues or builds, and the quiet window is armed
// again so the tree gets its cycle once it settles.
func TestABackgroundCycleIsHeldWhileTheWorkingTreeIsStillChanging(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()
	built := make(chan struct{}, 1)
	c, outcomes := startMotionCycle(t, gate, root, sampler, func(c *CheckoutCoordinator) {
		c.noteFilesystemChange([]string{filepath.Join(root, "pkg", "a.go")})
		drainSignal(c)
	}, func(ctx context.Context) {
		built <- struct{}{}
		<-ctx.Done()
	})
	out := awaitMotionOutcome(t, outcomes)
	if !out.Held || !out.Rescheduled || out.Err != nil {
		t.Fatalf("cycle = %+v, want held and rescheduled", out)
	}
	select {
	case <-built:
		t.Fatal("a held cycle reached its build")
	default:
	}
	if stats := gate.Stats(); stats.AdmittedBackground != 0 {
		t.Fatalf("a held cycle took the build lane (%d background admissions)", stats.AdmittedBackground)
	}
	if taken := sampler.SamplesTaken(); taken != 0 {
		t.Fatalf("a cycle held by the quiet window sampled the working copy %d times", taken)
	}
	requireRearmed(t, c)
}

// A reported path that moved again after it was reported (its event not
// delivered yet) holds the cycle even though the quiet window has passed.
func TestABackgroundCycleIsHeldWhenAReportedPathMovedAgain(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()
	target := filepath.Join(root, "pkg", "a.go")
	c, outcomes := startMotionCycle(t, gate, root, sampler, func(c *CheckoutCoordinator) {
		c.noteFilesystemChange([]string{target})
		drainSignal(c)
		c.motion.mu.Lock()
		c.motion.lastEvent = time.Now().Add(-time.Second)
		c.motion.mu.Unlock()
		// An atomic save: a new file renamed over the reported one.
		tmp := target + ".next"
		if err := os.WriteFile(tmp, []byte("package pkg\n\nfunc A() { _ = 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, target); err != nil {
			t.Fatal(err)
		}
	}, func(ctx context.Context) { <-ctx.Done() })
	out := awaitMotionOutcome(t, outcomes)
	if !out.Held || out.Err != nil {
		t.Fatalf("cycle = %+v, want held by the re-stat", out)
	}
	if stats := gate.Stats(); stats.AdmittedBackground != 0 {
		t.Fatalf("a held cycle took the build lane (%d background admissions)", stats.AdmittedBackground)
	}
	requireRearmed(t, c)
}

// A background cycle whose working-copy sample the tree moved under is held
// before it queues for the lane; a sample that fails for any other reason is
// left to the cycle to report as before.
func TestABackgroundCycleWhoseSampleTheTreeMovedUnderNeverQueues(t *testing.T) {
	root, sampler := motionRepo(t)
	moved := fmt.Errorf("gitstate: fingerprint dirty content in %s: %w: %w", root, gitstate.ErrDirtyUnavailable, fmt.Errorf("git dirty status changed while sampling: %w", gitstate.ErrDirtyMoved))
	for _, tc := range []struct {
		name string
		err  error
		held bool
	}{
		{"moved", moved, true},
		{"unavailable", fmt.Errorf("gitstate: read status: %w: not a git repository", gitstate.ErrDirtyUnavailable), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := NewViewBuildGate()
			gate.Open()
			building := make(chan struct{})
			c, outcomes := startMotionCycle(t, gate, root, sampler, func(c *CheckoutCoordinator) {
				c.holdSample = func(context.Context) error { return tc.err }
			}, func(ctx context.Context) {
				close(building)
				<-ctx.Done()
			})
			if tc.held {
				out := awaitMotionOutcome(t, outcomes)
				if !out.Held || out.Err != nil {
					t.Fatalf("cycle = %+v, want held", out)
				}
				if stats := gate.Stats(); stats.AdmittedBackground != 0 {
					t.Fatalf("a cycle whose sample was torn took the build lane (%d admissions)", stats.AdmittedBackground)
				}
				requireRearmed(t, c)
				return
			}
			select {
			case <-building:
			case <-time.After(3 * time.Second):
				t.Fatal("a cycle whose sample failed for another reason was held")
			}
		})
	}
}

// A refresh ticket's cycle is never held: a caller is waiting on it, and it
// completes only against a sample taken after it arrived anyway.
func TestATicketCycleIsNeverHeldByTheWorkingTreeMoving(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()
	building := make(chan struct{})
	startMotionCycle(t, gate, root, sampler, func(c *CheckoutCoordinator) {
		c.noteFilesystemChange([]string{filepath.Join(root, "pkg", "a.go")})
		if _, err := c.enqueueCheckoutRefresh(&checkoutRefreshRequest{
			ticket: &CheckoutRefreshTicket{Ticket: &MutationTicket{}}, done: make(chan MutationResult, 1),
		}, false); err != nil {
			t.Fatal(err)
		}
	}, func(ctx context.Context) {
		close(building)
		<-ctx.Done()
	})
	select {
	case <-building:
	case <-time.After(3 * time.Second):
		t.Fatal("a ticket's cycle was held while the working tree was changing")
	}
	if stats := gate.Stats(); stats.AdmittedInteractive != 1 {
		t.Fatalf("interactive admissions = %d, want the ticket's cycle", stats.AdmittedInteractive)
	}
}

// An admitted background build is abandoned as soon as the watcher reports a
// change to a path it reads (a dirty file's directory), not for a change
// elsewhere; it publishes nothing, is rescheduled, and re-arms the window.
func TestABackgroundBuildIsAbandonedWhenAPathItReadsChanges(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()
	building := make(chan struct{})
	canceled := make(chan time.Time, 1)
	c, outcomes := startMotionCycle(t, gate, root, sampler, nil, func(ctx context.Context) {
		close(building)
		<-ctx.Done()
		canceled <- time.Now()
	})
	select {
	case <-building:
	case <-time.After(3 * time.Second):
		t.Fatal("background cycle was not admitted")
	}
	c.noteFilesystemChange([]string{filepath.Join(root, "third", "c.go")})
	select {
	case <-canceled:
		t.Fatal("a change to a path the build does not read abandoned it")
	case <-time.After(150 * time.Millisecond):
	}
	drainSignal(c)
	reported := time.Now()
	c.noteFilesystemChange([]string{filepath.Join(root, "pkg", "new.go")})
	select {
	case at := <-canceled:
		t.Logf("the build observed the abort %s after the change was reported", at.Sub(reported))
	case <-time.After(3 * time.Second):
		t.Fatal("a change in a directory the build reads did not abandon it")
	}
	out := awaitMotionOutcome(t, outcomes)
	if out.Err != nil || !out.Rescheduled || out.YieldedTo != treeMovedReason {
		t.Fatalf("abandoned cycle = %+v, want rescheduled with yielded_to=%s", out, treeMovedReason)
	}
	requireRearmed(t, c)
}

// A build past its commit point is never abandoned for movement.
func TestABackgroundBuildPastItsCommitPointIsNotAbandoned(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()
	committed := make(chan struct{})
	finish := make(chan struct{})
	result := make(chan bool, 1)
	c, _ := startMotionCycle(t, gate, root, sampler, nil, func(ctx context.Context) {
		reachBuildCommitPoint(ctx)
		close(committed)
		<-finish
		result <- ctx.Err() != nil
		<-ctx.Done()
	})
	select {
	case <-committed:
	case <-time.After(3 * time.Second):
		t.Fatal("background cycle was not admitted")
	}
	c.noteFilesystemChange([]string{filepath.Join(root, "pkg", "a.go")})
	time.Sleep(100 * time.Millisecond)
	close(finish)
	if <-result {
		t.Fatal("a build past its commit point was abandoned")
	}
}

// Aborts for a change git does not see (the next sample has the aborted
// build's fingerprint) stop arming builds after maxTreeMovedAborts; a real
// change resets the run.
func TestMovementAbortsForChangesGitDoesNotSeeAreBounded(t *testing.T) {
	root, sampler := motionRepo(t)
	c := &CheckoutCoordinator{root: root, sampler: sampler, logger: zap.NewNop(), lifetime: t.Context()}
	c.motion.watch = &checkoutWatch{}
	started := time.Now()
	snap, err := sampler.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	arm := func() bool {
		_, y := c.armTreeMoveAbort(t.Context(), started)
		defer c.disarmTreeMoveAbort(y)
		return y != nil
	}
	for i := 1; i < maxTreeMovedAborts; i++ {
		c.motion.abortedFingerprint = snap.Fingerprint
		if !arm() {
			t.Fatalf("a build was not armed after %d unseen aborts", i)
		}
	}
	c.motion.abortedFingerprint = snap.Fingerprint
	if arm() {
		t.Fatalf("a build was armed after %d aborts git did not see", maxTreeMovedAborts)
	}
	c.motion.abortedFingerprint = "a-state-git-saw-move"
	if !arm() {
		t.Fatal("an abort git saw did not reset the run")
	}
}

// A window re-armed by a stream of signals is not extended past the coalesce
// cap: a checkout that never stops changing still gets a cycle.
func TestAQuietWindowIsNotExtendedPastTheCoalesceCap(t *testing.T) {
	f := newCoordinatorFixture(t)
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var first time.Time
		start := time.Now()
		c := f.coordinator(t, CheckoutCoordinatorConfig{
			Debounce: 300 * time.Millisecond,
			cycleDone: func(CheckoutCycle) {
				mu.Lock()
				if first.IsZero() {
					first = time.Now()
				}
				mu.Unlock()
			},
		})
		for time.Since(start) < 2*backgroundCoalesceCapFloor {
			c.Signal("storm")
			time.Sleep(100 * time.Millisecond)
		}
		synctest.Wait()
		mu.Lock()
		got := first
		mu.Unlock()
		if got.IsZero() {
			t.Fatalf("no cycle ran during %s of signals every 100 ms", 2*backgroundCoalesceCapFloor)
		}
		if after := got.Sub(start); after > backgroundCoalesceCapFloor+time.Second {
			t.Fatalf("first cycle ran %s after the storm began, want within the %s cap", after, backgroundCoalesceCapFloor)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// A plain save in a linked worktree — no query, no MCP edit, no poll — is
// published by the checkout's own watcher.
func TestALinkedWorktreeSaveIsPublishedWithoutAQuery(t *testing.T) {
	linkedWorktreeSavePublication(t)
}

// A background cycle that has not queued for the lane yet steps aside the
// moment a refresh ticket of its checkout arrives: the loop runs one cycle at
// a time, and the ticket's cycle covers the same working tree.
func TestABackgroundCycleStepsAsideForATicketOfItsCheckout(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()
	inPreflight := make(chan struct{})
	c, outcomes := startMotionCycle(t, gate, root, sampler, func(c *CheckoutCoordinator) {
		// A slow preflight: it ends only when its context does.
		c.cyclePreflight = func(ctx context.Context) (CheckoutCycle, bool) {
			close(inPreflight)
			<-ctx.Done()
			return CheckoutCycle{}, false
		}
	}, func(ctx context.Context) { <-ctx.Done() })
	select {
	case <-inPreflight:
	case <-time.After(3 * time.Second):
		t.Fatal("the background cycle never reached its preflight")
	}
	arrived := time.Now()
	if _, err := c.enqueueCheckoutRefresh(&checkoutRefreshRequest{
		ticket: &CheckoutRefreshTicket{Ticket: &MutationTicket{}}, done: make(chan MutationResult, 1),
	}, false); err != nil {
		t.Fatal(err)
	}
	out := awaitMotionOutcome(t, outcomes)
	t.Logf("the background cycle stepped aside %s after the ticket arrived", time.Since(arrived))
	if out.Err != nil || !out.Rescheduled || out.YieldedTo != "refresh_ticket" {
		t.Fatalf("cycle = %+v, want it rescheduled for the refresh ticket", out)
	}
	if stats := gate.Stats(); stats.AdmittedBackground != 0 || stats.AdmittedInteractive != 0 {
		t.Fatalf("a cycle that stepped aside took the build lane: %+v", stats)
	}
}

// Every background build the moving tree abandoned in a row doubles the quiet
// time the next admission needs, and the coalesce cap with it; a build that
// runs to its end resets both.
func TestAbandonedBackgroundBuildsBackOffTheirAdmission(t *testing.T) {
	root, sampler := motionRepo(t)
	c := &CheckoutCoordinator{root: root, sampler: sampler, quiet: 300 * time.Millisecond, logger: zap.NewNop(), lifetime: t.Context(), signal: make(chan struct{}, 1)}
	c.motion.watch = &checkoutWatch{}
	baseQuiet, baseCap := c.backgroundAdmissionBounds()
	for i := 1; i <= 4; i++ {
		c.treeMovedCycle(CheckoutCycle{Err: context.Canceled}, cycleAdmission{}, "watcher")
		quiet, capped := c.backgroundAdmissionBounds()
		want := min(i, 3)
		if quiet != baseQuiet<<want || capped != baseCap<<want {
			t.Fatalf("after %d abandoned builds: quiet %s cap %s, want %s and %s", i, quiet, capped, baseQuiet<<want, baseCap<<want)
		}
	}
	c.motion.mu.Lock()
	c.motion.lastEvent = time.Now().Add(-2 * baseQuiet)
	c.motion.burstStart = c.motion.lastEvent
	c.motion.mu.Unlock()
	ctx := withCycleStart(t.Context(), time.Now())
	if _, held := c.holdBackgroundCycle(ctx); !held {
		t.Fatalf("a cycle %s after the last change was admitted while the backoff asks for %s", 2*baseQuiet, baseQuiet<<3)
	}
	c.settleTreeMoveAborts()
	if quiet, capped := c.backgroundAdmissionBounds(); quiet != baseQuiet || capped != baseCap {
		t.Fatalf("a completed build left the backoff at quiet %s cap %s", quiet, capped)
	}
	if _, held := c.holdBackgroundCycle(ctx); held {
		t.Fatal("a cycle past the quiet window was held after the backoff reset")
	}
}
