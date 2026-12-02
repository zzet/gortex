package indexer

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/runtimeactivity"
)

func openTestViewBuildGate() *ViewBuildGate {
	g := NewViewBuildGate()
	g.Open()
	return g
}

func yieldFired(yield <-chan struct{}) bool {
	if yield == nil {
		return false
	}
	select {
	case <-yield:
		return true
	default:
		return false
	}
}

// queueInteractive starts an interactive Acquire in the background and waits
// until it is queued. The returned func waits for its grant and releases it.
func queueInteractive(t *testing.T, g *ViewBuildGate) func() {
	t.Helper()
	granted := make(chan func(), 1)
	go func() {
		release, err := g.Acquire(context.Background(), ViewBuildInteractive)
		if err != nil {
			t.Errorf("interactive acquire: %v", err)
			granted <- func() {}
			return
		}
		granted <- release
	}()
	deadline := time.Now().Add(2 * time.Second)
	for g.Stats().InteractiveQueued == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the interactive build never queued")
		}
		time.Sleep(time.Millisecond)
	}
	return func() {
		select {
		case release := <-granted:
			release()
		case <-time.After(2 * time.Second):
			t.Fatal("the interactive build was never granted the lane")
		}
	}
}

func TestArmedViewBuildYieldsToSharedInteractivePressure(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		priority  ViewBuildPriority
		yields    int
		pressured bool
		rearm     bool
		committed bool
		wantYield bool
	}{
		{name: "receipt before arm", pressured: true, wantYield: true},
		{name: "receipt after arm", wantYield: true},
		{name: "receipt after rearm", rearm: true, wantYield: true},
		{name: "committed holder", committed: true},
		{name: "interactive holder", priority: ViewBuildInteractive},
		{name: "exhausted holder", yields: maxViewBuildYields},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := openTestViewBuildGate()
				release, err := gate.Acquire(t.Context(), scenario.priority)
				require.NoError(t, err)
				defer release()
				for range 2 {
					runtimeactivity.BeginDispatch()
					defer runtimeactivity.EndDispatch()
				}
				busy, _ := runtimeactivity.InteractivePressure()
				require.False(t, busy, "two ordinary grants are below the pressure threshold")
				if scenario.pressured {
					runtimeactivity.BeginEditReceipt()
					defer runtimeactivity.EndEditReceipt()
				}
				var ctx context.Context
				var holder *backgroundLaneYield
				if scenario.rearm {
					ctx, holder = privateImportLaneContext(t.Context())
					initial := holder
					defer initial.close()
					holder, err = rearmBackgroundLaneYield(ctx, gate, holder)
					require.NoError(t, err)
				} else {
					ctx, holder = armBackgroundLaneYield(t.Context(), gate, scenario.yields)
					defer holder.close()
				}
				synctest.Wait()
				if !scenario.pressured {
					require.NoError(t, ctx.Err(), "subthreshold grants must not preempt the holder")
					require.False(t, holder.Yielded())
					if scenario.committed {
						require.NotNil(t, holder)
						reachBuildCommitPoint(ctx)
					}
					runtimeactivity.BeginEditReceipt()
					defer runtimeactivity.EndEditReceipt()
					synctest.Wait()
				}
				stats := gate.Stats()
				require.Zero(t, stats.InteractiveQueued, "the trigger must be receipt pressure, not a queued view build")
				require.True(t, stats.Active, "a yield signal does not physically return the holder's permit")
				if scenario.wantYield {
					require.NotNil(t, holder)
					assert.ErrorIs(t, ctx.Err(), context.Canceled)
					assert.True(t, holder.Yielded())
					assert.EqualValues(t, 1, stats.YieldRequests)
				} else {
					require.NoError(t, ctx.Err())
					require.False(t, holder.Yielded())
					require.Zero(t, stats.YieldRequests)
				}
			})
		})
	}
}

// TestAnInteractiveWaiterAsksAYieldableBackgroundHolderToYield: the lane is
// held by background work that armed cooperative preemption; an edit's build
// queueing closes the holder's channel, and once the holder releases, the
// edit's build gets the lane ahead of the holder's re-queued attempt.
func TestAnInteractiveWaiterAsksAYieldableBackgroundHolderToYield(t *testing.T) {
	g := openTestViewBuildGate()
	release, err := g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	yield, withdraw := g.NoteYieldable(0)
	defer withdraw()
	if yield == nil || yieldFired(yield) {
		t.Fatal("an idle lane asked the holder to yield")
	}
	// Background demand does not preempt background work.
	bgDone := make(chan func(), 1)
	go func() {
		r, err := g.Acquire(context.Background(), ViewBuildBackground)
		if err != nil {
			t.Errorf("background acquire: %v", err)
		}
		bgDone <- r
	}()
	for g.Stats().BackgroundQueued == 0 {
		time.Sleep(time.Millisecond)
	}
	if yieldFired(yield) {
		t.Fatal("a queued background build preempted background work")
	}

	finish := queueInteractive(t, g)
	select {
	case <-yield:
	case <-time.After(2 * time.Second):
		t.Fatal("the holder was not asked to yield to a waiting interactive build")
	}
	if got := g.Stats().YieldRequests; got != 1 {
		t.Fatalf("YieldRequests = %d, want 1", got)
	}
	release() // the holder yields at its safe point
	finish()  // the interactive build is granted before the queued background one
	if r := <-bgDone; r != nil {
		r()
	}
}

func TestNoteYieldableFiresAtOnceWhenAnInteractiveBuildAlreadyWaits(t *testing.T) {
	g := openTestViewBuildGate()
	release, err := g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	finish := queueInteractive(t, g)
	yield, withdraw := g.NoteYieldable(1)
	defer withdraw()
	if !yieldFired(yield) {
		t.Fatal("arming with an interactive build already queued did not ask for the lane")
	}
	release()
	finish()
}

// TestInteractiveAndExhaustedHoldersAreNotPreempted: an interactive holder
// is never asked to yield, and background work that has already yielded
// maxViewBuildYields times runs to completion.
func TestInteractiveAndExhaustedHoldersAreNotPreempted(t *testing.T) {
	g := openTestViewBuildGate()
	release, err := g.Acquire(context.Background(), ViewBuildInteractive)
	if err != nil {
		t.Fatal(err)
	}
	if yield, _ := g.NoteYieldable(0); yield != nil {
		t.Fatal("an interactive holder was armed for preemption")
	}
	release()

	release, err = g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	yield, withdraw := g.NoteYieldable(maxViewBuildYields)
	defer withdraw()
	if yield != nil {
		t.Fatal("background work past its yield budget was armed for preemption")
	}
	finish := queueInteractive(t, g)
	if got := g.Stats(); got.YieldRequests != 0 || got.YieldRefusals != 1 {
		t.Fatalf("stats = requests %d refusals %d, want 0 and 1", got.YieldRequests, got.YieldRefusals)
	}
	release()
	finish()
}

// TestAWithdrawnOrReleasedYieldDoesNotFire: a holder past its commit point
// withdraws, and a later holder of the lane never inherits an earlier
// holder's channel.
func TestAWithdrawnOrReleasedYieldDoesNotFire(t *testing.T) {
	g := openTestViewBuildGate()
	release, err := g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	yield, withdraw := g.NoteYieldable(0)
	withdraw()
	finish := queueInteractive(t, g)
	if yieldFired(yield) {
		t.Fatal("a withdrawn yield fired")
	}
	release()
	finish()

	release, err = g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := g.NoteYieldable(0)
	release()
	release, err = g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	finish = queueInteractive(t, g)
	if yieldFired(first) {
		t.Fatal("an earlier holder's channel fired for the next holder's lane")
	}
	release()
	finish()
}
