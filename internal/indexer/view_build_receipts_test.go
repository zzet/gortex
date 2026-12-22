//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func TestBuildReceiptCanceledPromotedWaiter(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()
	started, held := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(held) })
	defer unblock()
	_, outcomes, _ := startLaneYieldCycle(t, gate, 0, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		<-held // cancellation of the waiter wins before the lane is handed off
	})
	<-started
	entered := make(chan string, 1)
	selected, cancel := startCheckoutSelectionCycle(t, gate, entered, "selected", false)
	awaitCheckoutSelectionQueues(t, gate, 0, 1)
	selected.selectionRequests() <- "selection"
	for range 2 {
		if got := gate.RecentBuilds(); len(got) != 1 || got[0].YieldRequestedBy != nil || gate.Stats().InteractiveQueued != 0 {
			t.Fatalf("passive read promoted the waiter: %+v", got)
		}
	}
	// The same scheduling point as an arrival or explicit promotion. The
	// second, coalesced signal must not relabel the first.
	selected.prioritizeSelection("refresh_ticket")
	gate.mu.Lock()
	gate.grantNextLocked()
	gate.mu.Unlock()
	awaitCheckoutSelectionQueues(t, gate, 1, 0)
	cancel()
	awaitCheckoutSelectionStopped(t, selected)
	unblock()
	if out := awaitLaneYieldOutcome(t, outcomes); out.YieldedTo != laneYieldedToInteractive {
		t.Fatalf("holder did not yield: %+v", out)
	}
	got := gate.RecentBuilds()
	if len(got) != 1 || got[0].Kind != "poll" || got[0].TargetID != "background" || got[0].Outcome != "yielded" || len(entered) != 0 {
		t.Fatalf("canceled waiter reported as admitted or holder lost: %+v", got)
	}
	r := got[0].YieldRequestedBy
	if r == nil || r.AttemptID == got[0].AttemptID || r.TargetID != "selected" || r.OriginalPriority != "background" || r.PromotedBy != "selection" || r.PromotedAtUnixMS == 0 || r.PromotedAtUnixMS > got[0].YieldRequestedAtUnixMS {
		t.Fatalf("wrong yield requester: %+v", r)
	}
}

func TestBuildReceiptRefPublishesAfterFourWALResets(t *testing.T) {
	f := newRefViewFixture(t)
	commit, tree := f.commitTree(builderTreeB(), "B")
	const ref = "refs/heads/feature"
	f.setRef(ref, commit)
	gate := NewViewBuildGate()
	gate.Open()
	started := make(chan struct{})
	_, outcomes, _ := startLaneYieldCycle(t, gate, 0, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	})
	<-started
	parked, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	defer unblock()
	manager := f.managerTuned(t, func() { close(parked); <-proceed }, func(cfg *RefViewManagerConfig) {
		cfg.Gate = gate
		cfg.buildGrace = 15 * time.Second
	})
	done := make(chan error, 1)
	go func() {
		_, err := manager.EnsureRefView(t.Context(), f.request(ref))
		done <- err
	}()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("selection finished before adoption barrier: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("ref did not reach adoption barrier")
	}
	awaitLaneYieldOutcome(t, outcomes)
	before := f.generations()
	// A different writer can reset the same store while the private payload
	// is ready but the route has not been adopted.
	for i := range 4 {
		id := fmt.Sprintf("other.go::Other%d", i)
		if err := f.store.AddBatchChecked([]*graph.Node{{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "other.go"}}, nil); err != nil {
			t.Fatal(err)
		}
		if _, n := f.store.DBStats(); n <= 0 {
			t.Fatal("expected live WAL before reset")
		}
		if err := f.store.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}
		if _, n := f.store.DBStats(); n != 0 {
			t.Fatalf("WAL did not truncate: %d bytes", n)
		}
		got := gate.RecentBuilds()
		if len(got) != 2 || got[0].YieldRequestedBy == nil || *got[0].YieldRequestedBy != got[1].BuildLaneRequest || got[1].Kind != "ref_view" || got[1].TargetID != f.viewID(ref) {
			t.Fatalf("lost ref requester: %+v", got)
		}
		if a := got[1]; a.Outcome != "progressing" || a.RouteCommit != 0 || a.Commit == nil || a.Commit.Tree != tree || a.Commit.CommittedStage != "published" || a.Commit.RestartOf != 0 {
			t.Fatalf("reset %d confused payload and route: %+v payload=%+v", i, a, a.Commit)
		}
	}
	if after := f.generations(); len(after) != len(before) || len(after) != 1 || after[0].GenerationID != before[0].GenerationID {
		t.Fatalf("status caused a new generation: %v -> %v", before, after)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a := gate.RecentBuilds()[1]; a.Outcome != "published" || a.RouteCommit != before[0].GenerationID || a.RouteCommit != a.Commit.GenerationID {
		t.Fatalf("missing ref route: %+v", a)
	}
}

func TestBuildReceiptRepeatedFailureIsNotResumption(t *testing.T) {
	f := newSparseBuildFlightFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	req := f.request
	req.PrePublish = func(context.Context, int64) error { return errCommitTargetMoved }
	for _, revision := range []string{"first", "first", "second"} {
		req.Identity.DependencyRevision = revision
		ctx := gate.withAttempt(t.Context(), "poll", req.Identity.CheckoutID, nil)
		release, err := gate.Acquire(ctx, ViewBuildBackground)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = f.builder.Build(ctx, req)
		attemptFrom(ctx).finish(&CheckoutCycle{}, err)
		release()
		if !errors.Is(err, errCommitTargetMoved) {
			t.Fatalf("unexpected build failure: %v", err)
		}
	}
	got := gate.RecentBuilds()
	for _, a := range got {
		if a.Outcome != "failed" || a.RouteCommit != 0 || a.Commit == nil || a.Commit.GenerationID == 0 || a.Commit.Phase != "semantic_done" || a.Commit.CommittedStage != "reserved" || a.Commit.Failure != "head_moved" {
			t.Fatalf("unexpected durable progress: %+v payload=%+v", a, a.Commit)
		}
	}
	if len(got) != 3 || got[1].Commit.RestartOf != got[0].AttemptID || got[1].Commit.GenerationID == got[0].Commit.GenerationID || got[2].Commit.RestartOf != 0 || got[2].Commit.InputID == got[1].Commit.InputID {
		t.Fatalf("restart or changed dependency misidentified: %+v", got)
	}
}

func TestBuildReceiptPhaseBelongsToGeneration(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()
	ctx := gate.withAttempt(t.Context(), "poll", "checkout", nil)
	release, err := gate.Acquire(ctx, ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	a := attemptFrom(ctx)
	a.payload(GenerationIdentity{GenerationKind: CommitLayerGenerationKind}, 10, false)
	dirty := GenerationIdentity{GenerationKind: DirtyLayerGenerationKind, BaseGenerationID: 10}
	a.payload(dirty, 11, false)
	markPayloadPhase(ctx, 10, PublicationPublished)
	markPayloadPhase(ctx, 11, PublicationSemanticDone)
	first := gate.RecentBuilds()[0]
	if first.Commit == nil || first.Dirty == nil || first.Commit.CommittedStage != "published" || first.Dirty.CommittedStage != "reserved" || first.Dirty.Phase != "semantic_done" {
		t.Fatalf("phase crossed payloads: commit=%+v dirty=%+v", first.Commit, first.Dirty)
	}
	a.payload(dirty, 12, false)
	markPayloadPhase(ctx, 11, PublicationPublished)
	a.failed(11, context.Canceled)
	if p := gate.RecentBuilds()[0].Dirty; p == nil || p.GenerationID != 12 || p.Phase != "reserved" || p.Failure != "" {
		t.Fatalf("late events changed replacement: %+v", p)
	}
}

func TestBuildReceiptDirtyRestart(t *testing.T) {
	original := GenerationIdentity{GenerationKind: DirtyLayerGenerationKind, BaseGenerationID: 10, LowerViewFingerprint: "a"}
	for _, tc := range []struct {
		name        string
		generation  int64
		base        int64
		fingerprint string
		adopted     bool
		wantRestart bool
	}{
		{"fresh", 12, 10, "a", false, true},
		{"adopted", 12, 10, "a", true, false},
		{"same reservation", 11, 10, "a", false, false},
		{"changed input", 12, 10, "b", false, false},
		{"changed base", 12, 20, "a", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := NewViewBuildGate()
			gate.Open()
			record := func(identity GenerationIdentity, id int64, adopted bool, failure error) {
				ctx := gate.withAttempt(t.Context(), "poll", "checkout", nil)
				release, err := gate.Acquire(ctx, ViewBuildBackground)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				a := attemptFrom(ctx)
				a.payload(identity, id, adopted)
				if failure != nil {
					a.failed(id, failure)
				}
				a.finish(&CheckoutCycle{}, failure)
			}
			record(original, 11, false, context.Canceled)
			next := original
			next.BaseGenerationID, next.LowerViewFingerprint = tc.base, tc.fingerprint
			record(next, tc.generation, tc.adopted, nil)
			history := gate.RecentBuilds()
			var want uint64
			if tc.wantRestart {
				want = history[0].AttemptID
			}
			if got := history[1].Dirty.RestartOf; got != want {
				t.Fatalf("dirty restart_of = %d, want %d", got, want)
			}
		})
	}
}

func TestBuildReceiptPromotionOnReentry(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()
	demand := make(chan string, 1)
	ctx := gate.withAttempt(t.Context(), "poll", "import", demand)
	first, err := gate.Acquire(ctx, ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	first()
	initial := gate.RecentBuilds()
	demand <- "refresh_ticket"
	second, err := gate.Acquire(ctx, ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	got := gate.RecentBuilds()
	if len(got) != 1 || got[0].AttemptID != initial[0].AttemptID || got[0].PromotedBy != "refresh_ticket" || initial[0].PromotedBy != "" {
		t.Fatalf("reattachment lost or duplicated the promotion: %+v -> %+v", initial, got)
	}
}

func TestBuildReceiptHistoryRetainsOnlyRecentGrants(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()
	for i := range recentBuildLimit + 2 {
		ctx := gate.withAttempt(t.Context(), "lifecycle", fmt.Sprint(i), nil)
		release, err := gate.Acquire(ctx, ViewBuildInteractive)
		if err != nil {
			t.Fatal(err)
		}
		attemptFrom(ctx).finish(&CheckoutCycle{}, context.Canceled)
		release()
	}
	got := gate.RecentBuilds()
	if len(got) != recentBuildLimit || got[0].TargetID != "2" || got[len(got)-1].TargetID != fmt.Sprint(recentBuildLimit+1) {
		t.Fatalf("unexpected grant history: %+v", got)
	}
}

func TestBuildReceiptRefreshPublishesDirtyRoute(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, debounceDemand: true})
	coordinatorReconcile(t, c)
	l := &CheckoutLifecycle{gate: gate, catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	c.cycleBarrier = func(context.Context) {
		if !l.EditCycleActive() {
			t.Error("cycle started for a refresh ticket did not protect the edit")
		}
	}
	ticket := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc PublishedTicket() {}\n")
	c.cycle(t.Context())
	result := awaitCheckoutRefresh(t, ticket)
	got := gate.RecentBuilds()
	if result.Err != nil || len(got) != 1 || got[0].Kind != "refresh_ticket" || got[0].Outcome != "published" || got[0].RouteDirty != f.route().DirtyGenerationID || uint64(got[0].RouteDirty) != result.AppliedGeneration {
		t.Fatalf("wrong refresh receipt: %+v result=%+v", got, result)
	}
}
