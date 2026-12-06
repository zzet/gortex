package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The source-edit path through a checkout coordinator, counted in working-copy
// samples and coordinator cycles: what an edit lease (Begin, Prepare, disk
// write, EnqueueRefresh, Close) costs before its generation is published, and
// what require_fresh requests that arrive while that build is in flight cost.

// mutationEditSamples is where one lease edit's working-copy samples went.
type mutationEditSamples struct {
	Begin, Prepare, Enqueue, Cycle uint64
}

func (s mutationEditSamples) total() uint64 { return s.Begin + s.Prepare + s.Enqueue + s.Cycle }

// afterWrite is what the edit sampled once its bytes were on disk.
func (s mutationEditSamples) afterWrite() uint64 { return s.Enqueue + s.Cycle }

func TestCheckoutMutationEditSamplesTheWorkingCopyOnceAfterTheWrite(t *testing.T) {
	t.Run("native_change_stamps", func(t *testing.T) {
		testCheckoutMutationEditSamplesAfterTheWrite(t, false)
	})
	t.Run("untrusted_change_stamps", func(t *testing.T) {
		testCheckoutMutationEditSamplesAfterTheWrite(t, true)
	})
}

func testCheckoutMutationEditSamplesAfterTheWrite(t *testing.T, distrustChangeStamps bool) {
	f, c, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	if distrustChangeStamps {
		c.sampler.DistrustChangeStampsForTest()
	}
	headProof := c.sampler.CaptureHeadEvidence().Usable()
	sample, err := c.sampler.Sample(ctx)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := c.sampler.ConfirmReadSet(ctx, sample, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !proof.Confirmed && proof.Reason != "the checkout's filesystem gives no change stamps" {
		t.Fatalf("fixture cannot establish its read-set capability: %+v", proof)
	}
	wantBegin, wantCycle := uint64(0), uint64(1)
	if !headProof {
		wantBegin = 1 // Admission must sample HEAD without usable file evidence.
	}
	if !proof.Confirmed {
		wantCycle++ // Prepublish must fully sample without change stamps.
	}
	taken := c.sampler.SamplesTaken
	var got mutationEditSamples

	mark := taken()
	m, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	got.Begin, mark = taken()-mark, taken()
	if err := m.Prepare(ctx); err != nil {
		m.Close()
		t.Fatal(err)
	}
	got.Prepare, mark = taken()-mark, taken()
	builderWriteFile(t, f.worktree, "helper.go", chainHelperEdit)
	written := time.Now()
	ticket, err := m.EnqueueRefresh(ctx, filepath.Join(f.worktree, "helper.go"))
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	got.Enqueue, mark = taken()-mark, taken()

	cycles := 0
	c.cycleDone = func(CheckoutCycle) { cycles++ }
	c.cycle(ctx)
	result := awaitCheckoutRefresh(t, ticket)
	got.Cycle = taken() - mark
	published := time.Since(written)
	t.Logf("lease edit samples: begin=%d prepare=%d enqueue=%d cycle=%d total=%d after_write=%d cycles=%d write->ticket_completed=%v",
		got.Begin, got.Prepare, got.Enqueue, got.Cycle, got.total(), got.afterWrite(), cycles, published)

	if result.Err != nil || !result.Reindexed || int64(result.AppliedGeneration) != f.route().DirtyGenerationID {
		t.Fatalf("the edit's ticket = %+v, want the routed generation %d", result, f.route().DirtyGenerationID)
	}
	row, _ := f.generation(int64(result.AppliedGeneration))
	after, err := c.sampler.Sample(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row.LowerViewFingerprint != after.Fingerprint {
		t.Fatalf("the published generation describes %s, the working copy %s", row.LowerViewFingerprint, after.Fingerprint)
	}
	// With usable HEAD evidence admission samples nothing; otherwise it
	// samples once. Prepare validates the routed snapshot once,
	// right before the write (a stale tree, or an external edit after
	// admission, is refused there, TestCheckoutMutationRejectsWrongRootEpochAndExternalChanges);
	// enqueue binds the committed file without sampling the working copy.
	// The serving cycle takes its decision sample after ticket admission and
	// reuses it for completion. The build's pre-publish fence confirms its read
	// set against that sample without taking another (confirmDirtyBuildInputs),
	// or samples once more when the filesystem supplies no trusted change stamps.
	if got.Begin != wantBegin || got.Prepare != 1 || got.Enqueue != 0 || got.Cycle != wantCycle || cycles != 1 {
		t.Fatalf("lease edit samples = %+v in %d cycles, want begin=%d prepare=1 enqueue=0 cycle=%d in one cycle", got, cycles, wantBegin, wantCycle)
	}
	if before := got.Begin + got.Prepare; before != 1+wantBegin {
		t.Fatalf("the edit sampled %d times before its write, want %d (Prepare plus admission's HEAD fallback)", before, 1+wantBegin)
	}
	if got.afterWrite() != wantCycle {
		t.Fatalf("the edit sampled %d times after its write, want %d (cycle decision plus the prepublish fallback when stamps are unsupported)", got.afterWrite(), wantCycle)
	}
}

func TestFreshRequestsDuringAnEditBuildRideItsPublication(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	editOrigin := time.Now()
	editRecord := DefaultPublicationPhases().Begin(f.checkoutID, fmt.Sprintf("rider-edit-%d", editOrigin.UnixNano()), PublicationSourceMCPEdit, editOrigin)
	m, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Prepare(ctx); err != nil {
		m.Close()
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", chainHelperEdit)
	edit, err := m.EnqueueRefresh(WithPublicationRecord(ctx, editRecord), filepath.Join(f.worktree, "helper.go"))
	m.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Hold the edit's build after its payload is written, before the
	// pre-publish fence re-samples the working copy.
	inBuild, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	c.dirtyBarrier = func() {
		if armed.CompareAndSwap(true, false) {
			close(inBuild)
			<-release
		}
	}
	var cycles atomic.Int32
	c.cycleDone = func(CheckoutCycle) { cycles.Add(1) }
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		c.cycle(ctx)
	}()
	select {
	case <-inBuild:
	case <-time.After(30 * time.Second):
		t.Fatal("the edit's build never reached its payload")
	}

	// Six require_fresh requests arrive while the build is in flight: the
	// route is withdrawn, so each proof refuses (route_not_active) and each
	// request admits a ticket.
	const requests = 6
	before := c.sampler.SamplesTaken()
	arrival := time.Now()
	tickets := make([]*CheckoutRefreshTicket, requests)
	errs := make([]error, requests)
	reasons := make([]string, requests)
	records := make([]*PublicationPhaseRecord, requests)
	var wg sync.WaitGroup
	for i := range requests {
		records[i] = DefaultPublicationPhases().Begin(f.checkoutID, fmt.Sprintf("rider-%d-%d", arrival.UnixNano(), i), "fresh_request", arrival)
		wg.Add(1)
		go func() {
			defer wg.Done()
			rctx := WithPublicationRecord(WithFreshRequestArrival(ctx, arrival), records[i])
			proof, err := l.ProveCheckoutFresh(rctx, f.checkoutID, f.worktree)
			if err != nil {
				errs[i] = err
				return
			}
			reasons[i] = proof.Reason
			tickets[i], errs[i] = l.RequestCheckoutRefreshAfterProof(rctx, f.checkoutID, f.worktree, proof)
		}()
	}
	wg.Wait()
	admission := c.sampler.SamplesTaken() - before
	for i := range requests {
		if errs[i] != nil || tickets[i] == nil {
			t.Fatalf("request %d: proof %q, ticket %v, err %v", i, reasons[i], tickets[i], errs[i])
		}
		if reasons[i] != FreshProofRouteNotActive {
			t.Fatalf("request %d proof = %q, want %q while the edit's build is in flight", i, reasons[i], FreshProofRouteNotActive)
		}
	}
	close(release)
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("the edit's cycle never finished")
	}

	editResult := awaitCheckoutRefresh(t, edit)
	if editResult.Err != nil || !editResult.Reindexed {
		t.Fatalf("the edit's ticket = %+v", editResult)
	}
	firstCycle := 0
	for _, ticket := range tickets {
		select {
		case result := <-ticket.Ticket.Done:
			if result.Err != nil || result.AppliedGeneration != editResult.AppliedGeneration {
				t.Fatalf("a riding request = %+v, want the edit's generation %d", result, editResult.AppliedGeneration)
			}
			firstCycle++
		default:
		}
	}
	// Whatever the build's own cycle left owed is served the old way: one
	// more cycle (measured, so a regression reports what it costs).
	if firstCycle < requests {
		c.cycle(ctx)
		for _, ticket := range tickets {
			select {
			case result, ok := <-ticket.Ticket.Done:
				if ok && result.Err != nil {
					t.Fatalf("a request completed by a second cycle = %+v", result)
				}
			case <-time.After(10 * time.Second):
			}
		}
	}
	samples := c.sampler.SamplesTaken() - before
	t.Logf("%d require_fresh requests during the build: admission samples=%d, samples until all answered=%d (the fence included), completed by the build's cycle=%d/%d, cycles=%d",
		requests, admission, samples, firstCycle, requests, cycles.Load())

	if admission != 0 {
		t.Fatalf("admitting the requests during the build took %d samples, want 0", admission)
	}
	if firstCycle != requests || cycles.Load() != 1 {
		t.Fatalf("the build's cycle completed %d of %d requests in %d cycles, want all of them in one", firstCycle, requests, cycles.Load())
	}
	if samples != 1 {
		t.Fatalf("the requests cost %d samples beyond the build, want only the build's own pre-publish fence (1)", samples)
	}
	// The admitted edit and every exact-success rider name the same actual
	// publication event. Cycle start/admission happened before each rider's
	// origin, so those events must be absent rather than fabricated at enqueue.
	instant := func(record *PublicationPhaseRecord, phase PublicationPhase) (time.Time, bool) {
		record.mu.Lock()
		defer record.mu.Unlock()
		for _, mark := range record.marks {
			if mark.phase == phase {
				return mark.at, true
			}
		}
		return time.Time{}, false
	}
	published, found := instant(editRecord, PublicationPublished)
	if !found {
		t.Fatalf("edit record lacks the cycle's publication: %+v", editRecord.Snapshot().Phases)
	}
	for i, record := range records {
		offsets := phaseOffsets(record.Snapshot())
		enqueued, okE := offsets[PublicationTicketEnqueued]
		completed, okC := offsets[PublicationTicketCompleted]
		at, okP := instant(record, PublicationPublished)
		if !okE || !okC || !okP || completed < enqueued || !at.Equal(published) {
			t.Fatalf("rider %d lacks the actual publication %v: %+v", i, published, record.Snapshot().Phases)
		}
		if at.Before(arrival) || offsets[PublicationPublished] > completed {
			t.Fatalf("rider %d publication falls outside its lifetime: %+v", i, record.Snapshot().Phases)
		}
		for _, phase := range []PublicationPhase{PublicationCycleStarted, PublicationAdmitted} {
			if _, found := offsets[phase]; found {
				t.Fatalf("rider %d fabricated pre-origin %s: %+v", i, phase, record.Snapshot().Phases)
			}
		}
		// A require_fresh ticket keeps its own accounting: only a committed
		// write's receipt closes P and B from the cycle that served it.
		_, refusal := record.CoalescedPublicationEvidence()
		if window := record.Snapshot().EditTimings().Window; refusal != nil || window.PatchAccounting != nil {
			t.Fatalf("rider %d took an edit's accounting: B %+v, P %+v", i, refusal, window.PatchAccounting)
		}
	}
	// The edit was owed at the cycle's start, so its P is that cycle, from
	// the cycle_started instant on its timeline to its completion.
	edited := editRecord.Snapshot()
	if why := owedCycleWindowRefusal(edited); why != "" {
		window := edited.EditTimings().Window
		t.Fatalf("the edit's P is not its serving cycle (%s): P %+v wall %v, phases %+v", why, window.PatchAccounting, window.PatchWallMS, edited.Phases)
	}
	requireCheckoutBackgroundRefusal(t, "owed edit", editRecord, edit.Ticket.Generation, "physical_window_retained")
}

// owedCycleWindowRefusal reports why a committed edit's P is not the window of
// the cycle that owed its ticket, or "" when it is: the timeline holds the
// ticket's enqueue, the cycle's start and the ticket's completion, P names the
// checkout refresh cycle and spans cycle_started..ticket_completed, and the
// cycle did not start before the ticket was enqueued.
//
// The cycle reads the tickets it owes and only then takes its start instant,
// so the start may equal the enqueue: on a clock that advances in ticks (on
// Windows, Go's monotonic reading too), both can read the same tick.
func owedCycleWindowRefusal(snapshot PublicationPhaseSnapshot) string {
	offsets := phaseOffsets(snapshot)
	enqueued, okE := offsets[PublicationTicketEnqueued]
	started, okS := offsets[PublicationCycleStarted]
	completed, okC := offsets[PublicationTicketCompleted]
	window := snapshot.EditTimings().Window
	switch {
	case !okE || !okS || !okC:
		return "the timeline lacks ticket_enqueued, cycle_started or ticket_completed"
	case window.PatchAccounting == nil || window.PatchAccounting.ExecutionDisposition != "checkout_refresh_cycle":
		return "P does not name the checkout refresh cycle"
	case window.PatchWallMS == nil || *window.PatchWallMS != float64(completed-started)/1e6:
		return "P does not span cycle_started..ticket_completed"
	case started < enqueued:
		return "the cycle started before the ticket was enqueued"
	}
	return ""
}

// windowsClockTick is how far a Windows clock advances at its default timer
// resolution (64 Hz).
const windowsClockTick = 15625 * time.Microsecond

// An owed edit's P on a clock that steps in Windows ticks. The cycle that
// serves the edit takes its start instant right after it reads the tickets it
// owes, so the edit's enqueue and the cycle's start can share a tick; that is
// still the owed cycle's P. A cycle that started a tick before the enqueue, a
// P that is not the marked cycle's window, a timeline without the cycle's
// start, a ticket without P, and a ticket carried from an earlier cycle are
// refused on the same clock. Marks are first-wins, so cycle_started is the
// first cycle that owed the ticket; one served by a later cycle was carried
// and records no P.
func TestOwedEditCycleWindowOnACoarseClock(t *testing.T) {
	base := time.Now()
	read := func(elapsed time.Duration) time.Time { return base.Add(elapsed.Truncate(windowsClockTick)) }
	const ms = time.Millisecond
	for _, tc := range []struct {
		name                         string
		enqueued, started, completed time.Duration
		served                       time.Duration // the cycle start P is recorded from
		rider, unmarkedCycle         bool          // rider: the cycle did not run for the ticket
		want                         string        // the refusal, "" for the owed cycle's P
	}{
		{name: "enqueue and cycle start share a tick", enqueued: 17 * ms, started: 18 * ms, served: 18 * ms, completed: 70 * ms},
		{name: "enqueue, cycle start and origin share a tick", enqueued: 3 * ms, started: 4 * ms, served: 4 * ms, completed: 70 * ms},
		{name: "cycle starts a tick after the enqueue", enqueued: 17 * ms, started: 33 * ms, served: 33 * ms, completed: 70 * ms},
		{name: "cycle starts a tick before the enqueue", enqueued: 17 * ms, started: 3 * ms, served: 3 * ms, completed: 70 * ms,
			want: "the cycle started before the ticket was enqueued"},
		{name: "P is not the marked cycle's window", enqueued: 3 * ms, started: 18 * ms, served: 4 * ms, completed: 70 * ms,
			want: "P does not span cycle_started..ticket_completed"},
		{name: "ticket carried from a cycle a tick earlier", enqueued: 17 * ms, started: 18 * ms, served: 40 * ms, completed: 70 * ms,
			want: "P does not name the checkout refresh cycle"},
		{name: "cycle starts after the ticket completed", enqueued: 17 * ms, started: 80 * ms, served: 80 * ms, completed: 70 * ms,
			want: "P does not name the checkout refresh cycle"},
		{name: "cycle start unmarked", enqueued: 3 * ms, served: 4 * ms, completed: 70 * ms, unmarkedCycle: true,
			want: "the timeline lacks ticket_enqueued, cycle_started or ticket_completed"},
		{name: "ticket rode a cycle in flight", enqueued: 17 * ms, started: 18 * ms, completed: 70 * ms, rider: true,
			want: "P does not name the checkout refresh cycle"},
	} {
		recorder := NewPublicationPhaseRecorder(0, 0)
		record := recorder.Begin("checkout", "owed-edit", PublicationSourceMCPEdit, read(0))
		record.BindTicket(1)
		record.MarkAt(PublicationTicketEnqueued, read(tc.enqueued))
		if !tc.unmarkedCycle {
			record.MarkAt(PublicationCycleStarted, read(tc.started))
		}
		completed, served := read(tc.completed), read(tc.served)
		if tc.rider {
			served = time.Time{}
		}
		record.recordCheckoutPublication(1, served, completed)
		record.MarkAt(PublicationTicketCompleted, completed)
		// The record holds its recorder only weakly, and records no P once the
		// recorder is gone.
		runtime.KeepAlive(recorder)
		snapshot := record.Snapshot()
		if why := owedCycleWindowRefusal(snapshot); why != tc.want {
			t.Errorf("%s: refusal %q, want %q; phases %+v", tc.name, why, tc.want, snapshot.Phases)
		}
	}
}

// An edit whose ticket is admitted after a cycle has fixed what it owes rides
// that cycle's publication. The cycle did not run for it, so the edit's receipt
// names no P of that cycle, even though the edit was received before the cycle
// started, as a watcher's coalesced receipt does not borrow its winner's P. Its
// B is still the frozen refusal.
func TestCheckoutEditRidingACycleBorrowsNoPatchWindow(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	origin := time.Now()
	record := DefaultPublicationPhases().Begin(f.checkoutID, fmt.Sprintf("riding-edit-%d", origin.UnixNano()), PublicationSourceMCPEdit, origin)
	m, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", chainHelperEdit)

	// While the edit holds its lease, a cycle starts for a require_fresh
	// ticket and fixes what it owes before the edit's ticket exists.
	owed, err := l.RequestBoundCheckoutRefresh(ctx, f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	c.cyclePreflight = func(context.Context) (CheckoutCycle, bool) {
		close(entered)
		<-release
		return CheckoutCycle{}, false
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		c.cycle(ctx)
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the cycle never started")
	}
	edit, err := m.EnqueueRefresh(WithPublicationRecord(ctx, record), filepath.Join(f.worktree, "helper.go"))
	m.Close()
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("the cycle never finished")
	}
	c.cyclePreflight = nil

	for name, ticket := range map[string]*CheckoutRefreshTicket{"owed": owed, "riding edit": edit} {
		select {
		case result := <-ticket.Ticket.Done:
			if result.Err != nil || !result.Reindexed {
				t.Fatalf("%s ticket = %+v", name, result)
			}
		default:
			t.Fatalf("the %s ticket was not served by the cycle in flight", name)
		}
	}
	if edit.Ticket.Generation <= owed.Ticket.Generation {
		t.Fatalf("the edit's ticket %d must follow the cycle's owed ticket %d", edit.Ticket.Generation, owed.Ticket.Generation)
	}
	snapshot := record.Snapshot()
	// The cycle started after the edit was received, so only the rider rule,
	// not the record's origin, keeps the cycle's window off the receipt.
	if _, found := phaseOffsets(snapshot)[PublicationCycleStarted]; !found {
		t.Fatalf("the riding edit's record lacks the cycle that published it: %+v", snapshot.Phases)
	}
	if window := snapshot.EditTimings().Window; window.PatchWallMS != nil || window.PatchAccounting != nil {
		t.Fatalf("a riding edit borrowed its cycle's P: %+v", window)
	}
	requireCheckoutBackgroundRefusal(t, "riding edit", record, edit.Ticket.Generation, "no_accepted_witness")
}

func TestCheckoutMutationRefreshReportsTheLaneHolderItWaitedFor(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	m, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", chainHelperEdit)

	// Another checkout's build holds the lane when the lease queues for it.
	release, err := c.gate.Acquire(ctx, ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	withdraw := c.gate.NoteHolder(ViewBuildLaneHolder{Kind: "checkout_cycle", CheckoutID: "another-checkout", Generation: 42})
	const held = 150 * time.Millisecond
	go func() {
		time.Sleep(held)
		withdraw()
		release()
	}()
	out, err := m.Refresh(ctx)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	holder := out.Admission.LaneHeldBy
	t.Logf("the lease waited %v for the lane, held by %+v", out.Admission.Lane, holder)
	if out.Admission.Lane < held/2 || holder == nil || holder.Kind != "checkout_cycle" || holder.CheckoutID != "another-checkout" || holder.Generation != 42 {
		t.Fatalf("the lease's admission = %+v (holder %+v), want a lane wait attributed to another checkout's cycle", out.Admission, holder)
	}
}
