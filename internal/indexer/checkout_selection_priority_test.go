//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

// These seams exercise the real coordinator admission path without opening a
// store or parsing a repository. Once admitted, a cycle waits at its barrier;
// cancellation releases it before reconcile can touch the nil catalog.
func startCheckoutSelectionCycle(t testing.TB, gate *ViewBuildGate, entered chan<- string, name string, selected bool) (*CheckoutCoordinator, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	c := &CheckoutCoordinator{
		checkoutID:     name,
		gate:           gate,
		logger:         zap.NewNop(),
		signal:         make(chan struct{}, 1),
		done:           make(chan struct{}),
		lifetime:       ctx,
		cyclePreflight: func(context.Context) (CheckoutCycle, bool) { return CheckoutCycle{}, false },
		cycleBarrier: func(ctx context.Context) {
			entered <- name
			<-ctx.Done()
		},
	}
	if selected {
		c.PrioritizeSelection()
	}
	go func() {
		defer close(c.done)
		c.cycle(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-c.done:
		case <-time.After(3 * time.Second):
			t.Errorf("coordinator cycle %s did not stop", name)
		}
	})
	return c, cancel
}

func awaitCheckoutSelectionName(t testing.TB, entered <-chan string, want string) {
	t.Helper()
	select {
	case got := <-entered:
		if got != want {
			t.Fatalf("admitted %s before selected %s", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("selected coordinator %s was not admitted", want)
	}
}

func awaitCheckoutSelectionStopped(t testing.TB, c *CheckoutCoordinator) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		t.Fatal("selected cycle did not release admission after cancellation")
	}
}

func TestCheckoutSelectionPromotesExistingQueuedCoordinator(t *testing.T) {
	for _, startedOnly := range []bool{false, true} {
		name := "registered"
		if startedOnly {
			name = "transition_started"
		}
		t.Run(name, func(t *testing.T) {
			gate := NewViewBuildGate()
			gate.Open()
			release, err := gate.Acquire(t.Context(), ViewBuildBackground)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			entered := make(chan string, 2)
			background, cancelBackground := startCheckoutSelectionCycle(t, gate, entered, "background", false)
			awaitCheckoutSelectionQueues(t, gate, 0, 1)
			selected, cancelSelected := startCheckoutSelectionCycle(t, gate, entered, "selected", false)
			awaitCheckoutSelectionQueues(t, gate, 0, 2)

			lifecycle := &CheckoutLifecycle{}
			if startedOnly {
				lifecycle.started = map[string][]*CheckoutCoordinator{"selected": {selected}}
			} else {
				lifecycle.coordinators = map[string]*CheckoutCoordinator{"selected": selected}
			}
			for i := 0; i < 100; i++ {
				if !lifecycle.ActivateCheckout("selected", "test selection") {
					t.Fatal("existing coordinator selection was refused")
				}
			}
			if len(selected.signal) != 0 {
				t.Fatal("selection reset the coordinator debounce signal")
			}
			// ActivateCheckout calls PromoteDemanded, moving the selected cycle
			// into the interactive queue immediately before release.
			awaitCheckoutSelectionQueues(t, gate, 1, 1)
			release()
			awaitCheckoutSelectionName(t, entered, "selected")

			for i := 0; i < 100; i++ {
				if !lifecycle.ActivateCheckout("selected", "selected while active") {
					t.Fatal("active coordinator selection was refused")
				}
			}
			if selected.lifetime.Err() != nil || !selected.Running() {
				t.Fatal("repeated selection cancelled the admitted cycle")
			}
			if len(selected.signal) != 0 {
				t.Fatal("active selection scheduled another debounce cycle")
			}
			if got := len(selected.selectionRequests()); got != 1 {
				t.Fatalf("active selections did not coalesce into one pending token: %d", got)
			}
			select {
			case other := <-entered:
				t.Fatalf("%s entered while selected cycle still owns admission", other)
			default:
			}
			cancelSelected()
			awaitCheckoutSelectionStopped(t, selected)
			awaitCheckoutSelectionName(t, entered, "background")
			cancelBackground()
			awaitCheckoutSelectionStopped(t, background)
		})
	}
}

// TestCheckoutSelectionPreemptsAYieldableBackgroundHolder: selecting a
// checkout whose cycle already queued behind another checkout's background
// build asks that build for the lane at once, while it still holds it, rather
// than leaving the selected cycle queued until the holder finishes.
func TestCheckoutSelectionPreemptsAYieldableBackgroundHolder(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()
	release, err := gate.Acquire(t.Context(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	yield, withdraw := gate.NoteYieldable(0)
	defer withdraw()
	entered := make(chan string, 1)
	selected, cancelSelected := startCheckoutSelectionCycle(t, gate, entered, "selected", false)
	awaitCheckoutSelectionQueues(t, gate, 0, 1)

	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{"selected": selected}}
	if !lifecycle.ActivateCheckout("selected", "test selection") {
		t.Fatal("existing coordinator selection was refused")
	}
	if !yieldFired(yield) {
		t.Fatal("selecting a queued checkout did not ask the yieldable background holder for the lane")
	}
	awaitCheckoutSelectionQueues(t, gate, 1, 0)

	release()
	awaitCheckoutSelectionName(t, entered, "selected")
	cancelSelected()
	awaitCheckoutSelectionStopped(t, selected)
}

// TestCheckoutSelectionKeepsLaneThroughCommitFlipAndDirtySlot guards against a
// promoted background cycle dropping the physical build lane inside flip()
// before prewarmRoute() and then stalling behind a competing background build
// when resumeImportBuildLane() re-queues with an already-drained selection
// demand token.
func TestCheckoutSelectionKeepsLaneThroughCommitFlipAndDirtySlot(t *testing.T) {
	f := newCoordinatorFixtureWithTree(t, map[string]string{
		"go.mod": "module example.com/sel\n\ngo 1.22\n",
		"a.go":   "package sel\n\nfunc A() int { return 1 }\n",
	})
	gate := NewViewBuildGate()
	gate.Open()

	// Create a linked worktree with a committed change so reconcile builds a
	// commit generation, flips it, and then builds its working-tree slot.
	selWT := filepath.Join(filepath.Dir(f.primary), "sel-keep-lane")
	builderGit(t, f.primary, "worktree", "add", "-b", "sel-keep-lane", selWT)
	builderWriteFile(t, selWT, "a.go", "package sel\n\nfunc A() int { return 2 }\n")
	builderGit(t, selWT, "add", "-A")
	builderGit(t, selWT, "commit", "-q", "-m", "sel change")
	now := time.Now().Unix()
	const selID = "checkout-sel-keep-lane"
	if err := f.catalog.AllocateCheckout(t.Context(), store_sqlite.Checkout{
		CheckoutID:     selID,
		Incarnation:    "incarnation-sel-keep-lane",
		FamilyID:       f.familyID,
		RootPath:       selWT,
		GitDir:         filepath.Join(f.primary, ".git", "worktrees", "sel-keep-lane"),
		AdminName:      "sel-keep-lane",
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		HeadRef:        "refs/heads/sel-keep-lane",
		HeadTree:       f.treeA,
		LastAccessible: now,
		LastSeen:       now,
	}); err != nil {
		t.Fatalf("allocate checkout: %v", err)
	}

	// Hold the lane with a yieldable background build while the selected
	// checkout queues behind it.
	holdRelease, err := gate.Acquire(t.Context(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer holdRelease()
	yield, withdraw := gate.NoteYieldable(0)
	defer withdraw()

	savedID, savedWT := f.checkoutID, f.worktree
	f.checkoutID, f.worktree = selID, selWT
	var orderMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		orderMu.Lock()
		events = append(events, ev)
		orderMu.Unlock()
	}
	selDone := make(chan CheckoutCycle, 1)
	var selDoneOnce sync.Once
	var activePriority ViewBuildPriority
	var holderPriority string
	selCoord := f.coordinator(t, CheckoutCoordinatorConfig{
		Gate:     gate,
		Debounce: 5 * time.Millisecond,
		cycleDone: func(cy CheckoutCycle) {
			if cy.Err != nil || (!cy.Rescheduled && !cy.Deferred && cy.YieldedTo == "" && cy.CommitGenerationID != 0 && cy.DirtyGenerationID != 0) {
				selDoneOnce.Do(func() {
					recordEvent("sel_done")
					selDone <- cy
				})
			}
		},
	})
	f.checkoutID, f.worktree = savedID, savedWT
	selCoord.cycleBarrier = func(context.Context) {
		activePriority = gate.ActivePriority()
		if h := gate.Stats().Holder; h != nil {
			holderPriority = h.Priority
		}
	}

	selCoord.Signal("queued before selection")
	awaitCheckoutSelectionQueues(t, gate, 0, 1)

	selCoord.PrioritizeSelection()
	if !yieldFired(yield) {
		t.Fatal("PrioritizeSelection did not ask the yieldable background holder for the lane")
	}
	awaitCheckoutSelectionQueues(t, gate, 1, 0)

	// Queue a competing background holder behind the promoted selection. If
	// flip() drops the lane mid-cycle, this waiter grabs it and blocks until
	// releaseBlocker, deadlocking the promoted selection's resume.
	blockerAcquired := make(chan struct{})
	releaseBlocker := make(chan struct{})
	blockerDone := make(chan struct{})
	go func() {
		defer close(blockerDone)
		rel, err := gate.Acquire(t.Context(), ViewBuildBackground)
		if err != nil {
			return
		}
		defer rel()
		recordEvent("blocker_acquired")
		close(blockerAcquired)
		<-releaseBlocker
	}()
	t.Cleanup(func() {
		select {
		case <-releaseBlocker:
		default:
			close(releaseBlocker)
		}
		<-blockerDone
	})
	awaitCheckoutSelectionQueues(t, gate, 1, 1)

	// Yield the initial background holder so the promoted selection runs.
	holdRelease()

	var cy CheckoutCycle
	select {
	case cy = <-selDone:
	case <-blockerAcquired:
		// If selDone already fired and released the lane before we entered
		// select, Go may pick blockerAcquired first. Confirm selDone is
		// already ready rather than treating scheduler order as a failure.
		select {
		case cy = <-selDone:
		case <-time.After(100 * time.Millisecond):
			t.Fatal("competing background waiter acquired the lane before the promoted selection finished its cycle")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("promoted selection timed out")
	}
	if cy.Err != nil {
		t.Fatalf("promoted selection cycle failed: %v", cy.Err)
	}
	if cy.CommitGenerationID <= 0 || cy.DirtyGenerationID <= 0 {
		t.Fatalf("promoted selection did not settle both slots: %+v", cy)
	}
	if activePriority != ViewBuildInteractive {
		t.Fatalf("promoted selection ActivePriority() = %v, want %v", activePriority, ViewBuildInteractive)
	}
	if holderPriority != "background" {
		t.Fatalf("promoted selection holder priority = %q, want %q (not reported as an edit cycle)", holderPriority, "background")
	}

	// After the promoted selection completes, the queued background waiter
	// must be granted the lane, strictly after sel_done was recorded.
	select {
	case <-blockerAcquired:
	case <-time.After(3 * time.Second):
		t.Fatal("queued background waiter was not granted the lane after promoted selection finished")
	}
	close(releaseBlocker)
	<-blockerDone

	orderMu.Lock()
	gotOrder := slices.Clone(events)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, []string{"sel_done", "blocker_acquired"}) {
		t.Fatalf("event order = %v, want [sel_done blocker_acquired]", gotOrder)
	}
}

// TestCheckoutSelectionPromotedBeforeGrantStillAbortsOnTreeMove verifies that
// promoting a background cycle to interactive on the build lane keeps the
// cycle's working-tree movement abort armed: the work is still a non-ticket
// build of a working tree that may be moving.
func TestCheckoutSelectionPromotedBeforeGrantStillAbortsOnTreeMove(t *testing.T) {
	root, sampler := motionRepo(t)
	gate := NewViewBuildGate()
	gate.Open()

	holdRelease, err := gate.Acquire(t.Context(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer holdRelease()

	building := make(chan struct{})
	canceled := make(chan struct{})
	var activePriority ViewBuildPriority
	var holderPriority string
	c, outcomes := startMotionCycle(t, gate, root, sampler, nil, func(ctx context.Context) {
		activePriority = gate.ActivePriority()
		if h := gate.Stats().Holder; h != nil {
			holderPriority = h.Priority
		}
		close(building)
		<-ctx.Done()
		close(canceled)
	})
	awaitCheckoutSelectionQueues(t, gate, 0, 1)

	c.PrioritizeSelection()
	awaitCheckoutSelectionQueues(t, gate, 1, 0)
	holdRelease()

	select {
	case <-building:
	case <-time.After(3 * time.Second):
		t.Fatal("promoted cycle was not admitted")
	}
	if activePriority != ViewBuildInteractive {
		t.Fatalf("promoted ActivePriority() = %v, want %v", activePriority, ViewBuildInteractive)
	}
	if holderPriority != "background" {
		t.Fatalf("promoted holder priority = %q, want %q", holderPriority, "background")
	}

	c.noteFilesystemChange([]string{filepath.Join(root, "pkg", "new.go")})
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("a change in a directory the promoted cycle reads did not abort it")
	}
	out := awaitMotionOutcome(t, outcomes)
	if out.Err != nil || !out.Rescheduled || out.YieldedTo != treeMovedReason {
		t.Fatalf("abandoned promoted cycle = %+v, want rescheduled with yielded_to=%s", out, treeMovedReason)
	}
}

// TestCheckoutSelectionMidCyclePromotionAndBackgroundReset verifies that:
//  1. When a detached background cycle is promoted on lane.reenter,
//     lane.promoted flips to true while ActivePriority() reports interactive
//     and the declared holder priority stays background.
//  2. If the lane is later released and re-acquired at background priority,
//     lane.promoted resets to false and background yield is re-armed.
func TestCheckoutSelectionMidCyclePromotionAndBackgroundReset(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()

	ctx, cancel := context.WithCancel(t.Context())
	c := &CheckoutCoordinator{
		checkoutID:     "mid-cycle-promote",
		gate:           gate,
		logger:         zap.NewNop(),
		signal:         make(chan struct{}, 1),
		done:           make(chan struct{}),
		lifetime:       ctx,
		cyclePreflight: func(context.Context) (CheckoutCycle, bool) { return CheckoutCycle{}, false },
	}
	errCh := make(chan error, 1)
	c.cycleBarrier = func(cycleCtx context.Context) {
		defer cancel()
		lane, _ := cycleCtx.Value(importBuildLaneKey{}).(*importBuildLane)
		if lane == nil {
			errCh <- fmt.Errorf("background cycle missing importBuildLane")
			return
		}
		if lane.promoted {
			errCh <- fmt.Errorf("initial background grant should not be promoted")
			return
		}

		// Detach, trigger selection demand, and reenter.
		lane.leave()
		c.PrioritizeSelection()
		if _, err := lane.reenter(cycleCtx, false); err != nil {
			errCh <- fmt.Errorf("promoted reenter failed: %w", err)
			return
		}
		if !lane.promoted || gate.ActivePriority() != ViewBuildInteractive {
			errCh <- fmt.Errorf("after promoted reenter: promoted=%v activePriority=%v, want true/interactive", lane.promoted, gate.ActivePriority())
			return
		}
		if h := gate.Stats().Holder; h == nil || h.Priority != "background" {
			errCh <- fmt.Errorf("holder after promoted reenter = %+v, want background", h)
			return
		}

		// Detach again and re-acquire at background (selection token was
		// consumed): promoted must reset, and yieldable reentry must re-arm
		// background yield.
		lane.leave()
		if lane.promoted {
			errCh <- fmt.Errorf("while detached: promoted=%v, want false", lane.promoted)
			return
		}
		if _, err := lane.reenter(cycleCtx, true); err != nil {
			errCh <- fmt.Errorf("background reenter failed: %w", err)
			return
		}
		if lane.promoted || gate.ActivePriority() != ViewBuildBackground {
			errCh <- fmt.Errorf("after background reenter: promoted=%v activePriority=%v, want false/background", lane.promoted, gate.ActivePriority())
			return
		}
		if h := gate.Stats().Holder; h == nil || h.Priority != "background" {
			errCh <- fmt.Errorf("holder after background reenter = %+v, want background", h)
			return
		}

		// Verify background yield was actually re-armed: an interactive
		// waiter must cancel cycleCtx.
		waitCtx, stopWait := context.WithCancel(t.Context())
		defer stopWait()
		go func() {
			rel, err := gate.Acquire(waitCtx, ViewBuildInteractive)
			if err == nil {
				rel()
			}
		}()
		select {
		case <-cycleCtx.Done():
			errCh <- nil
		case <-time.After(3 * time.Second):
			errCh <- fmt.Errorf("background yield was not re-armed after resetting promoted state")
		}
	}

	go func() {
		defer close(c.done)
		c.cycle(ctx)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("mid-cycle promotion test timed out")
	}
	awaitCheckoutSelectionStopped(t, c)
}

// TestCheckoutSelectionPromotedAtCommitFlipKeepsLaneIntoLargeDirtyBuild covers
// the real commit -> prewarmRoute -> promoted resume -> large dirty build
// transition (above importInteractivePaths). Once commit flip re-acquires the
// lane at interactive priority, prepareImportPlan and BuildEditDelta must keep
// the physical lane at interactive priority instead of detaching back into
// off-lane background preparation.
func TestCheckoutSelectionPromotedAtCommitFlipKeepsLaneIntoLargeDirtyBuild(t *testing.T) {
	oldPaths := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = oldPaths })

	f := newCoordinatorFixtureWithTree(t, map[string]string{
		"go.mod": "module example.com/seldirty\n\ngo 1.22\n",
		"a.go":   "package seldirty\n\nfunc A() int { return 1 }\n",
		"b.go":   "package seldirty\n\nfunc B() int { return 1 }\n",
		"c.go":   "package seldirty\n\nfunc C() int { return 1 }\n",
		"d.go":   "package seldirty\n\nfunc D() int { return 1 }\n",
	})
	gate := NewViewBuildGate()
	gate.Open()

	selWT := filepath.Join(filepath.Dir(f.primary), "sel-commit-dirty")
	builderGit(t, f.primary, "worktree", "add", "-b", "sel-commit-dirty", selWT)
	// Committed change triggers a commit-layer build and commit flip.
	builderWriteFile(t, selWT, "a.go", "package seldirty\n\nfunc A() int { return 2 }\n")
	builderGit(t, selWT, "add", "-A")
	builderGit(t, selWT, "commit", "-q", "-m", "commit change")
	// 3 dirty files (> importInteractivePaths == 2) trigger prepareImportPlan
	// and BuildEditDelta after the commit flip.
	builderWriteFile(t, selWT, "b.go", "package seldirty\n\nfunc B() int { return 2 }\n")
	builderWriteFile(t, selWT, "c.go", "package seldirty\n\nfunc C() int { return 2 }\n")
	builderWriteFile(t, selWT, "d.go", "package seldirty\n\nfunc D() int { return 2 }\n")

	now := time.Now().Unix()
	const selID = "checkout-sel-commit-dirty"
	if err := f.catalog.AllocateCheckout(t.Context(), store_sqlite.Checkout{
		CheckoutID:     selID,
		Incarnation:    "incarnation-sel-commit-dirty",
		FamilyID:       f.familyID,
		RootPath:       selWT,
		GitDir:         filepath.Join(f.primary, ".git", "worktrees", "sel-commit-dirty"),
		AdminName:      "sel-commit-dirty",
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		HeadRef:        "refs/heads/sel-commit-dirty",
		HeadTree:       f.treeA,
		LastAccessible: now,
		LastSeen:       now,
	}); err != nil {
		t.Fatalf("allocate checkout: %v", err)
	}

	var selCoord *CheckoutCoordinator
	var prewarmOnce sync.Once
	var prewarmCalled bool
	var dirtyOnce sync.Once
	var dirtyBarrierCalled bool
	var dirtyActive bool
	var dirtyPriority ViewBuildPriority
	var dirtyHolderPriority string
	cycleDoneCh := make(chan CheckoutCycle, 1)
	var cycleDoneOnce sync.Once

	savedID, savedWT := f.checkoutID, f.worktree
	f.checkoutID, f.worktree = selID, selWT
	selCoord = f.coordinator(t, CheckoutCoordinatorConfig{
		Gate:     gate,
		Debounce: 5 * time.Millisecond,
		PrewarmRoute: func(ctx context.Context, generations []int64) {
			prewarmOnce.Do(func() {
				prewarmCalled = true
				// The background commit flip just called lane.leave(). Select
				// the checkout here so resumeImportBuildLane() promotes it to
				// interactive right before the commit flip and dirty slot.
				selCoord.PrioritizeSelection()
			})
		},
		dirtyBarrier: func() {
			dirtyOnce.Do(func() {
				dirtyBarrierCalled = true
				st := gate.Stats()
				dirtyActive = st.Active
				dirtyPriority = gate.ActivePriority()
				if st.Holder != nil {
					dirtyHolderPriority = st.Holder.Priority
				}
			})
		},
		cycleDone: func(cy CheckoutCycle) {
			if cy.Err != nil || (cy.CommitGenerationID != 0 && cy.DirtyGenerationID != 0) {
				cycleDoneOnce.Do(func() { cycleDoneCh <- cy })
			}
		},
	})
	f.checkoutID, f.worktree = savedID, savedWT

	selCoord.Signal("start commit + large dirty")
	select {
	case cy := <-cycleDoneCh:
		if cy.Err != nil {
			t.Fatalf("cycle failed: %v", cy.Err)
		}
		if cy.CommitGenerationID <= 0 || cy.DirtyGenerationID <= 0 {
			t.Fatalf("expected commit and dirty generations, got %+v", cy)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("commit + large dirty cycle timed out")
	}

	if !prewarmCalled {
		t.Fatal("PrewarmRoute was not called during commit flip")
	}
	if !dirtyBarrierCalled {
		t.Fatal("dirtyBarrier was not called when the dirty build started")
	}
	if !dirtyActive || dirtyPriority != ViewBuildInteractive || dirtyHolderPriority != "background" {
		t.Fatalf("dirty build lane state = active:%v priority:%v holder:%q, want active:true priority:interactive holder:\"background\"",
			dirtyActive, dirtyPriority, dirtyHolderPriority)
	}
}

func TestCheckoutSelectionBeforeFirstCycleUsesInteractiveAdmission(t *testing.T) {
	gate := newViewBuildGateWithLimits(2, 2)
	gate.Open()
	release, err := gate.Acquire(t.Context(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	limit := gate.Stats().BackgroundLimit
	if limit < 1 || limit > 256 {
		t.Fatalf("unexpected background limit for bounded fixture: %d", limit)
	}
	entered := make(chan string, limit+1)
	for i := 0; i < limit; i++ {
		startCheckoutSelectionCycle(t, gate, entered, fmt.Sprintf("background-%d", i), false)
	}
	awaitCheckoutSelectionQueues(t, gate, 0, limit)
	selected, cancelSelected := startCheckoutSelectionCycle(t, gate, entered, "new-selection", true)
	awaitCheckoutSelectionQueues(t, gate, 1, limit)
	release()
	awaitCheckoutSelectionName(t, entered, "new-selection")
	cancelSelected()
	awaitCheckoutSelectionStopped(t, selected)
}

func TestCheckoutPromotionKeepsBackgroundHolder(t *testing.T) {
	for _, source := range []string{"selection", "refresh_ticket"} {
		t.Run(source, func(t *testing.T) {
			gate := NewViewBuildGate()
			gate.Open()
			release, err := gate.Acquire(t.Context(), ViewBuildBackground)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			entered := make(chan string, 1)
			c, cancel := startCheckoutSelectionCycle(t, gate, entered, "promoted", false)
			defer cancel()
			awaitCheckoutSelectionQueues(t, gate, 0, 1)
			c.prioritizeSelection(source)
			release()
			awaitCheckoutSelectionName(t, entered, "promoted")

			stats, history := gate.Stats(), gate.RecentBuilds()
			if stats.AdmittedInteractive != 1 || len(history) != 1 || history[0].PromotedBy != source || history[0].OriginalPriority != "background" {
				t.Fatalf("missing interactive promotion: %+v history=%+v", stats, history)
			}
			lifecycle := &CheckoutLifecycle{gate: gate}
			if lifecycle.EditCycleActive() || stats.Holder == nil || stats.Holder.Priority != "background" {
				t.Fatalf("promotion reclassified background work as an edit: %+v", stats.Holder)
			}
		})
	}
}

func TestCheckoutSelectionDemandCoalescesWithoutSignal(t *testing.T) {
	var absent *CheckoutCoordinator
	absent.PrioritizeSelection()
	c := &CheckoutCoordinator{signal: make(chan struct{}, 1)}
	var workers sync.WaitGroup
	for i := 0; i < 16; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := 0; i < 100; i++ {
				c.PrioritizeSelection()
			}
		}()
	}
	workers.Wait()
	if got := len(c.selectionRequests()); got != 1 {
		t.Fatalf("concurrent selections should retain one token, got %d", got)
	}
	if len(c.signal) != 0 {
		t.Fatal("selection must not send the dirty/debounce signal")
	}
}

func BenchmarkCheckoutSelectionDemand(b *testing.B) {
	c := &CheckoutCoordinator{}
	c.PrioritizeSelection()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.PrioritizeSelection()
	}
}

// BenchmarkSelectedCycleAdmissionBehindBackgroundBuild measures how long a
// selected checkout's queued cycle waits for the lane while another
// checkout's background build holds it. The holder works for
// benchSelectionHolderWork in benchSelectionHolderStep slices and checks its
// yield channel between slices, as a background build does between files.
// admission-ms is the time from the selection to the cycle's admission.
func BenchmarkSelectedCycleAdmissionBehindBackgroundBuild(b *testing.B) {
	const (
		benchSelectionHolderWork = 500 * time.Millisecond
		benchSelectionHolderStep = 10 * time.Millisecond
	)
	var total time.Duration
	for i := 0; i < b.N; i++ {
		gate := NewViewBuildGate()
		gate.Open()
		release, err := gate.Acquire(b.Context(), ViewBuildBackground)
		if err != nil {
			b.Fatal(err)
		}
		yield, withdraw := gate.NoteYieldable(0)
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			defer release()
			defer withdraw()
			step := time.NewTicker(benchSelectionHolderStep)
			defer step.Stop()
			deadline := time.Now().Add(benchSelectionHolderWork)
			for time.Now().Before(deadline) {
				<-step.C
				if yieldFired(yield) {
					return
				}
			}
		}()
		entered := make(chan string, 1)
		selected, cancelSelected := startCheckoutSelectionCycle(b, gate, entered, "selected", false)
		awaitCheckoutSelectionQueues(b, gate, 0, 1)
		started := time.Now()
		selected.PrioritizeSelection()
		awaitCheckoutSelectionName(b, entered, "selected")
		total += time.Since(started)
		cancelSelected()
		awaitCheckoutSelectionStopped(b, selected)
		<-holderDone
	}
	b.ReportMetric(total.Seconds()*1000/float64(b.N), "admission-ms")
}
