package semantic

import (
	"reflect"
	"testing"
	"testing/synctest"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// acquireCommitted admits one committed pass and fails the test when it was
// refused.
func acquireCommitted(t *testing.T, w *CheckoutWorkspaces, language, root string, preempt func()) func() {
	t.Helper()
	release, ok := w.AcquireCommitted(language, root, preempt)
	if !ok {
		t.Fatalf("the cap refused a committed pass over %s at %s", language, root)
	}
	return release
}

// neverPreempted is the preemption of a committed pass nothing may end.
func neverPreempted(t *testing.T, root string) func() {
	return func() { t.Errorf("the committed pass at %s was preempted", root) }
}

// An admission for an edit takes a committed pass's slot while the pass holds
// it, ending the pass instead of stopping a server.
func TestCommittedWorkspaceEntryYieldsToAnEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopper := &recordingStopper{}
		w := NewCheckoutWorkspaces(2, zap.NewNop())
		w.SetStopper(stopper)

		holdOne := acquire(t, w, "go", famRoot("first"))
		defer holdOne()
		preempted := 0
		releaseCommitted, ok := w.AcquireCommitted("go", famRoot("first"), func() { preempted++ })
		if !ok {
			t.Fatal("a committed pass was refused a free slot")
		}
		// The committed entry is its own: the checkout's pair is still held
		// once, by the edit.
		if got := len(w.Live()); got != 2 {
			t.Fatalf("live entries %d, want 2 (the checkout's pair and the committed entry)", got)
		}
		// Both slots are held now: a second committed pass is refused rather
		// than evicting anything.
		if _, ok := w.AcquireCommitted("go", famRoot("second"), func() {}); ok {
			t.Fatal("a committed pass was admitted while both slots were held")
		}

		release := acquire(t, w, "go", famRoot("second"))
		defer release()
		synctest.Wait()
		if preempted != 1 {
			t.Errorf("the committed pass was preempted %d times, want 1", preempted)
		}
		if got := stopper.calls(); len(got) != 0 {
			t.Errorf("a server was stopped for a committed entry: %v", got)
		}
		// The released committed hold of an evicted entry changes nothing.
		releaseCommitted()
		if got := len(w.Live()); got != 2 {
			t.Errorf("live entries %d after the release, want 2", got)
		}
	})
}

// A committed entry gives its slot back as soon as no pass holds it.
func TestCommittedWorkspaceEntryLeavesWithItsLastHold(t *testing.T) {
	w := NewCheckoutWorkspaces(1, zap.NewNop())
	release, ok := w.AcquireCommitted("go", famRoot("first"), func() {})
	if !ok {
		t.Fatal("refused a free slot")
	}
	release()
	if got := len(w.Live()); got != 0 {
		t.Fatalf("live entries %d after the last hold, want 0", got)
	}
	release2 := acquire(t, w, "go", famRoot("first"))
	release2()
}

// Four checkouts whose edits are done keep their pairs warm and spend the
// default budget. A committed pass takes one of those slots instead of being
// refused for as long as they stay (#2745).
func TestCommittedPassTakesAnIdleWorkspacesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopper := &recordingStopper{}
		core, logs := observer.New(zapcore.InfoLevel)
		w := NewCheckoutWorkspaces(0, zap.New(core))
		w.SetStopper(stopper)

		for _, name := range []string{"first", "second", "third", "fourth"} {
			acquire(t, w, "go", famRoot(name))()
		}
		defer acquireCommitted(t, w, "go", famRoot("base"), neverPreempted(t, famRoot("base")))()

		synctest.Wait()
		if got := len(w.Live()); got != 4 {
			t.Errorf("live entries %d, want the 4 the cap allows", got)
		}
		if got := stopper.calls(); len(got) != 1 {
			t.Errorf("stopped %v, want one idle workspace", got)
		}
		evicted := logs.FilterMessage("checkout language-server workspace evicted").All()
		if len(evicted) != 1 {
			t.Fatalf("%d eviction lines, want 1", len(evicted))
		}
		if got, want := evicted[0].ContextMap()["reason"], "the workspace cap admitted a committed tree's pass"; got != want {
			t.Errorf("the eviction's reason is %q, want %q", got, want)
		}
	})
}

// The idle pair used longest ago goes, not the newest.
func TestCommittedPassEvictsTheLeastRecentlyUsedIdleWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopper := &recordingStopper{}
		w := NewCheckoutWorkspaces(3, zap.NewNop())
		w.SetStopper(stopper)

		for _, name := range []string{"first", "second", "third"} {
			acquire(t, w, "go", famRoot(name))()
		}
		// Touching the first pair again makes the second the oldest.
		acquire(t, w, "go", famRoot("first"))()

		defer acquireCommitted(t, w, "go", famRoot("base"), neverPreempted(t, famRoot("base")))()

		synctest.Wait()
		want := []CheckoutWorkspaceRef{{Language: "go", Root: famRoot("second")}}
		if got := stopper.calls(); !reflect.DeepEqual(got, want) {
			t.Errorf("stopped %v, want %v", got, want)
		}
	})
}

// The idle pair of the committed pass's own checkout is a victim like any
// other. Its server is stopped and the committed entry stays admitted.
func TestCommittedPassTakesItsOwnCheckoutsIdleSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopper := &recordingStopper{}
		w := NewCheckoutWorkspaces(1, zap.NewNop())
		w.SetStopper(stopper)

		acquire(t, w, "go", famRoot("first"))()
		defer acquireCommitted(t, w, "go", famRoot("first"), neverPreempted(t, famRoot("first")))()

		synctest.Wait()
		wantLive := []CheckoutWorkspaceRef{{Language: "go", Root: famRoot("first"), Committed: true}}
		if got := w.Live(); !reflect.DeepEqual(got, wantLive) {
			t.Errorf("live = %v, want %v", got, wantLive)
		}
		wantStopped := []CheckoutWorkspaceRef{{Language: "go", Root: famRoot("first")}}
		if got := stopper.calls(); !reflect.DeepEqual(got, wantStopped) {
			t.Errorf("stopped %v, want %v", got, wantStopped)
		}
	})
}

// A committed pass is refused when the pairs nobody holds cannot free the slots
// it needs. The refusal stops no server, and its log line says how many pairs
// were held and how many idle.
func TestRefusedCommittedPassStopsNothing(t *testing.T) {
	withCheckoutWorkspaceWeights(t, map[string]int{"java": 2})
	for _, tc := range []struct {
		name       string
		language   string
		held, idle []string
	}{
		{"every slot held", "go", []string{"first", "second", "third", "fourth"}, nil},
		{"too little idle weight", "java", []string{"first", "second", "third"}, []string{"fourth"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stopper := &recordingStopper{}
				core, logs := observer.New(zapcore.InfoLevel)
				w := NewCheckoutWorkspaces(4, zap.New(core))
				w.SetStopper(stopper)

				for _, name := range tc.held {
					defer acquire(t, w, "go", famRoot(name))()
				}
				for _, name := range tc.idle {
					acquire(t, w, "go", famRoot(name))()
				}
				before := w.Live()

				if _, ok := w.AcquireCommitted(tc.language, famRoot("base"), neverPreempted(t, famRoot("base"))); ok {
					t.Fatal("a committed pass was admitted without the slots it needs")
				}

				synctest.Wait()
				if got := stopper.calls(); len(got) != 0 {
					t.Errorf("the refusal stopped %v, want nothing", got)
				}
				if got := w.Live(); !reflect.DeepEqual(got, before) {
					t.Errorf("live = %v after the refusal, want %v", got, before)
				}
				refused := logs.FilterMessage("committed tree's pass refused a workspace slot").All()
				if len(refused) != 1 {
					t.Fatalf("%d refusal lines, want 1", len(refused))
				}
				fields := refused[0].ContextMap()
				if fields["held"] != int64(len(tc.held)) || fields["idle"] != int64(len(tc.idle)) {
					t.Errorf("the refusal logged held=%v idle=%v, want %d and %d",
						fields["held"], fields["idle"], len(tc.held), len(tc.idle))
				}
			})
		})
	}
}

// A committed pass never takes another one's slot, not even that of a pass
// admitted before the idle pair it takes instead.
func TestCommittedPassNeverEvictsAnotherCommittedPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopper := &recordingStopper{}
		w := NewCheckoutWorkspaces(2, zap.NewNop())
		w.SetStopper(stopper)

		defer acquireCommitted(t, w, "go", famRoot("first"), neverPreempted(t, famRoot("first")))()
		acquire(t, w, "go", famRoot("second"))()
		defer acquireCommitted(t, w, "go", famRoot("third"), neverPreempted(t, famRoot("third")))()

		if _, ok := w.AcquireCommitted("go", famRoot("fourth"), func() {}); ok {
			t.Error("a committed pass was admitted over two others")
		}

		synctest.Wait()
		wantLive := []CheckoutWorkspaceRef{
			{Language: "go", Root: famRoot("first"), Committed: true},
			{Language: "go", Root: famRoot("third"), Committed: true},
		}
		if got := w.Live(); !reflect.DeepEqual(got, wantLive) {
			t.Errorf("live = %v, want %v", got, wantLive)
		}
		wantStopped := []CheckoutWorkspaceRef{{Language: "go", Root: famRoot("second")}}
		if got := stopper.calls(); !reflect.DeepEqual(got, wantStopped) {
			t.Errorf("stopped %v, want %v", got, wantStopped)
		}
	})
}

// A slot a committed pass took from an idle checkout goes back to the next edit
// that needs one: the edit ends the pass and stops no further server.
func TestEditTakesBackTheSlotACommittedPassEvicted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopper := &recordingStopper{}
		w := NewCheckoutWorkspaces(2, zap.NewNop())
		w.SetStopper(stopper)

		acquire(t, w, "go", famRoot("first"))()
		acquire(t, w, "go", famRoot("second"))()
		preempted := 0
		releaseCommitted := acquireCommitted(t, w, "go", famRoot("base"), func() { preempted++ })

		defer acquire(t, w, "go", famRoot("first"))()
		synctest.Wait()
		if preempted != 1 {
			t.Errorf("the committed pass was preempted %d times, want 1", preempted)
		}
		releaseCommitted()

		wantLive := []CheckoutWorkspaceRef{
			{Language: "go", Root: famRoot("first")},
			{Language: "go", Root: famRoot("second")},
		}
		if got := w.Live(); !reflect.DeepEqual(got, wantLive) {
			t.Errorf("live = %v, want %v", got, wantLive)
		}
		// Only the committed pass's own eviction stopped a server.
		wantStopped := []CheckoutWorkspaceRef{{Language: "go", Root: famRoot("first")}}
		if got := stopper.calls(); !reflect.DeepEqual(got, wantStopped) {
			t.Errorf("stopped %v, want %v", got, wantStopped)
		}
	})
}

// CommittedRoom has to agree with the admission it predicts, and take nothing.
func TestCommittedRoomPredictsTheAdmission(t *testing.T) {
	w := NewCheckoutWorkspaces(2, zap.NewNop())
	check := func(when string, want bool) {
		t.Helper()
		before := len(w.Live())
		if got := w.CommittedRoom("go"); got != want {
			t.Fatalf("%s: room = %t, want %t", when, got, want)
		}
		if got := len(w.Live()); got != before {
			t.Fatalf("%s: the probe changed %d live pairs to %d", when, before, got)
		}
	}
	check("empty", true)
	first, _ := w.Acquire("go", famRoot("first"))
	second, _ := w.Acquire("go", famRoot("second"))
	check("every slot held", false)
	first()
	check("one idle", true)
	release, ok := w.AcquireCommitted("go", famRoot("base"), func() {})
	if !ok {
		t.Fatal("the predicted admission was refused")
	}
	check("the slot went to another committed pass", false)
	release()
	second()
}
