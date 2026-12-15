package indexer

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// reserveDirtyGeneration reserves a generation on layer (c's working-tree
// layer when empty) the way an interactive build of c does, created at
// createdAt. withPayload writes one node, as a build stopped after its first
// batch has.
func reserveDirtyGeneration(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, layer, attempt string, createdAt time.Time, withPayload bool) int64 {
	t.Helper()
	ctx := context.Background()
	route := f.route()
	identity := c.dirtyIdentity(route.GraphID, route.CommitGenerationID)
	if layer == "" {
		layer = identity.LayerID
	}
	generationID, handle, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: identity.OwnerKind, GraphID: identity.GraphID, LayerID: layer,
		CheckoutID: identity.CheckoutID, GenerationKind: identity.GenerationKind,
		BaseGenerationID:     route.CommitGenerationID,
		LowerViewFingerprint: "attempt-" + attempt, TreeOID: f.treeA,
		ConfigHash: identity.ConfigHash, ExtractorVersions: identity.ExtractorVersions,
		ResolverVersion: identity.ResolverVersion, DependencyRevision: identity.DependencyRevision,
		CreatedAt: createdAt.Unix(),
	})
	if err != nil {
		t.Fatalf("reserve generation %s: %v", attempt, err)
	}
	if withPayload {
		file := builderRepoPrefix + "::attempt_" + attempt + ".go"
		handle.AddBatch([]*graph.Node{{
			ID: file + "::Attempt", Kind: graph.KindFunction, Name: "Attempt",
			FilePath: file, RepoPrefix: builderRepoPrefix, Language: "go",
		}}, nil)
	}
	return generationID
}

// unpublishedDirtyGeneration is a working-tree reservation failed the way
// abandon fails it.
func unpublishedDirtyGeneration(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, attempt string, withPayload bool) int64 {
	t.Helper()
	generationID := reserveDirtyGeneration(t, f, c, "", attempt, time.Now(), withPayload)
	if err := f.catalog.FailViewGeneration(context.Background(), generationID, "a newer save superseded the build", store_sqlite.ViewGenerationBuilding); err != nil {
		t.Fatalf("fail working-tree generation %d: %v", generationID, err)
	}
	return generationID
}

func coordinatorOwes(c *CheckoutCoordinator, generationID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, owed := c.backlog[generationID]
	return owed
}

// Most cancelled interactive builds never wrote anything. Those leave no row
// at all; the ones that did are owed to the sweep, and once it drains, no
// cancelled build has left a row or a payload row behind.
func TestCancelledBuildsLeaveAtMostOneUnpublishedRow(t *testing.T) {
	ctx := context.Background()
	f := newCoordinatorFixture(t)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)

	const (
		deletedKey  = viewmetrics.GenerationScratchTotal + "{outcome=" + viewmetrics.ScratchDeletedInline + "}"
		deferredKey = viewmetrics.GenerationScratchTotal + "{outcome=" + viewmetrics.ScratchDeferred + "}"
	)
	before := viewmetrics.Read().Counters
	var cancelled []int64
	for i := range 6 {
		withPayload := i%3 == 2
		generationID := unpublishedDirtyGeneration(t, f, c, fmt.Sprint(i), withPayload)
		cancelled = append(cancelled, generationID)
		want := unpublishedDeletedInline
		if withPayload {
			want = unpublishedDeferred
		}
		if got := c.disposeUnpublished(ctx, generationID, false, "failed working-tree build"); got != want {
			t.Fatalf("cancelled build %d (payload %v) settled as %q, want %q", generationID, withPayload, got, want)
		}
		_, found := f.generation(generationID)
		if found != withPayload {
			t.Fatalf("cancelled build %d (payload %v): row present = %v", generationID, withPayload, found)
		}
		if coordinatorOwes(c, generationID) != withPayload {
			t.Fatalf("cancelled build %d (payload %v): owed = %v", generationID, withPayload, !withPayload)
		}
	}

	after := viewmetrics.Read().Counters
	if got := after[deletedKey] - before[deletedKey]; got < 4 {
		t.Errorf("%s rose by %d, want the 4 empty cancelled builds", deletedKey, got)
	}
	if got := after[deferredKey] - before[deferredKey]; got < 2 {
		t.Errorf("%s rose by %d, want the 2 cancelled builds that wrote payload", deferredKey, got)
	}

	for range 8 {
		if c.SweepRetirements(ctx) == 0 {
			break
		}
	}
	for _, generationID := range cancelled {
		if row, found := f.generation(generationID); found {
			t.Errorf("cancelled build %d left its row behind (%s)", generationID, row.State)
		}
		if got := contentIdentities(f.store.AtGeneration(generationID), builderRepoPrefix); len(got) != 0 {
			t.Errorf("cancelled build %d left payload behind: %v", generationID, got)
		}
	}
	unpublished := 0
	for _, row := range f.generations() {
		if row.CheckoutID == f.checkoutID && row.PublishedAt == 0 && row.State != store_sqlite.ViewGenerationReady {
			unpublished++
		}
	}
	if unpublished > 1 {
		t.Fatalf("%d unpublished generations remain for one coordinator, want at most 1", unpublished)
	}
}

// A coalesced follower shares the leader's generation but owns none of it:
// its error neither deletes the leader's row nor owes it. The leader settles it.
func TestCoalescedFollowerLeavesLeaderRow(t *testing.T) {
	ctx := context.Background()
	f := newCoordinatorFixture(t)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)

	for _, withPayload := range []bool{false, true} {
		generationID := unpublishedDirtyGeneration(t, f, c, fmt.Sprintf("leader-%v", withPayload), withPayload)
		if got := c.disposeUnpublished(ctx, generationID, true, "failed working-tree build"); got != "" {
			t.Fatalf("follower settled the leader's generation %d as %q", generationID, got)
		}
		row, found := f.generation(generationID)
		if !found || row.State != store_sqlite.ViewGenerationFailed {
			t.Fatalf("leader's generation %d after the follower: found=%v state=%q", generationID, found, row.State)
		}
		if coordinatorOwes(c, generationID) {
			t.Fatalf("follower owed the leader's generation %d", generationID)
		}
		if got := c.disposeUnpublished(ctx, generationID, false, "failed working-tree build"); got == "" {
			t.Fatalf("the leader did not settle its own generation %d", generationID)
		}
	}
}

// Two failures in a row that both wrote payload are both owed — no row is
// retained beside them — and the backlog's size estimate counts their
// payload although neither recorded a storage size.
func TestBackToBackFailuresOweNonEmptyRows(t *testing.T) {
	ctx := context.Background()
	f := newCoordinatorFixture(t)
	if err := f.store.EnsureRowCounters(ctx); err != nil {
		t.Fatalf("EnsureRowCounters: %v", err)
	}
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)

	first := unpublishedDirtyGeneration(t, f, c, "first", true)
	second := unpublishedDirtyGeneration(t, f, c, "second", true)
	for _, generationID := range []int64{first, second} {
		if got := c.disposeUnpublished(ctx, generationID, false, "failed working-tree build"); got != unpublishedDeferred {
			t.Fatalf("failure %d settled as %q, want %q", generationID, got, unpublishedDeferred)
		}
		if !coordinatorOwes(c, generationID) {
			t.Fatalf("failure %d is not owed a retirement", generationID)
		}
	}

	l := &CheckoutLifecycle{
		catalog: f.catalog, store: f.store, owed: map[int64]struct{}{},
		coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c},
	}
	backlog, err := l.RetirementBacklog(ctx)
	if err != nil {
		t.Fatalf("RetirementBacklog: %v", err)
	}
	if backlog.Generations < 2 {
		t.Fatalf("backlog holds %d generations, want both failures", backlog.Generations)
	}
	if backlog.BytesEstimate != 0 || backlog.SourceBytes != 0 {
		t.Fatalf("unpublished payload recorded source bytes: legacy=%d source=%d", backlog.BytesEstimate, backlog.SourceBytes)
	}
	if backlog.Accounting != "known" || backlog.Nodes < 2 || backlog.IndexedBytesEstimate <= 0 {
		t.Fatalf("missing indexed payload accounting for two failed generations: %+v", backlog)
	}
}

// errWALRefusal is the error a build the WAL headroom refused returns.
var errWALRefusal = fmt.Errorf("%w: drain paused", store_sqlite.ErrWarmupWALPressure)

func discovered(t *testing.T, l *CheckoutLifecycle, generationID int64) bool {
	t.Helper()
	found, err := l.discoverDeferredRetirementsFor(context.Background(), nil, nil, l.coordinatorRetainedSet(l.registeredCoordinators()))
	if err != nil {
		t.Fatalf("discover deferred retirements: %v", err)
	}
	return slices.Contains(found, generationID)
}

// A reservation the WAL headroom refused stays building for its retry. Its
// coordinator retains it — the one unpublished generation it may — so the
// orphan discovery leaves it alone however old it is, while an unretained
// one of the same age is collected. Failures beside it are not retained;
// an attempt on its layer with another identity fails it and owes it.
func TestWALRefusedKeptReservationIsTheScratch(t *testing.T) {
	ctx := context.Background()
	f := newCoordinatorFixture(t)
	if err := f.store.EnsureRowCounters(ctx); err != nil {
		t.Fatalf("EnsureRowCounters: %v", err)
	}
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	started := time.Now()
	old := started.Add(-2 * time.Minute)
	layer := dirtyLayerID(f.checkoutID)

	kept := reserveDirtyGeneration(t, f, c, "", "kept", old, true)
	c.noteReservation(ctx, layer, kept, BuildReport{GenerationID: kept}, errWALRefusal)
	if got := c.keptReservationID(); got != kept {
		t.Fatalf("retained reservation = %d, want the WAL-refused %d", got, kept)
	}
	orphan := reserveDirtyGeneration(t, f, c, "orphan-layer", "orphan", old, false)

	l := newGenerationRetirementLifecycle(f.store, started)
	l.coordinators = map[string]*CheckoutCoordinator{f.checkoutID: c}
	if !discovered(t, l, orphan) {
		t.Fatalf("an unretained building generation %d past the grace was not discovered", orphan)
	}
	if discovered(t, l, kept) {
		t.Fatalf("discovery swept the retained reservation %d", kept)
	}
	if !c.retirementInUseContext(ctx, kept) {
		t.Fatalf("the retained reservation %d is not in use for retirement", kept)
	}
	backlog, err := l.RetirementBacklog(ctx)
	if err != nil || backlog.RetainedScratch != 1 {
		t.Fatalf("backlog retained_scratch = %d (err %v), want 1", backlog.RetainedScratch, err)
	}
	if payload := backlog.RetainedScratchPayload; payload == nil || payload.Nodes != 1 || payload.IndexedBytesEstimate <= 0 {
		t.Fatalf("retained scratch payload accounting = %+v, want one indexed node", payload)
	}
	if backlog.Nodes != 0 {
		t.Fatalf("retirement debt counts %d nodes, want no nodes from the held reservation", backlog.Nodes)
	}

	// A follower neither replaces a hold nor clears the leader's own hold.
	follower := reserveDirtyGeneration(t, f, c, "", "follower", started, false)
	for _, id := range []int64{kept, follower} {
		c.noteReservation(ctx, layer, id, BuildReport{GenerationID: id, Coalesced: true}, context.Canceled)
		if got := c.keptReservationID(); got != kept {
			t.Fatalf("retained reservation after follower %d = %d, want %d", id, got, kept)
		}
	}

	// A failure on another layer is owed, not retained.
	other := reserveDirtyGeneration(t, f, c, "other-layer", "other", started, true)
	if err := f.catalog.FailViewGeneration(ctx, other, "cancelled", store_sqlite.ViewGenerationBuilding); err != nil {
		t.Fatalf("fail generation %d: %v", other, err)
	}
	c.noteReservation(ctx, "other-layer", other, BuildReport{GenerationID: other}, context.Canceled)
	if got := c.disposeUnpublished(ctx, other, false, "failed working-tree build"); got != unpublishedDeferred {
		t.Fatalf("a failure beside the reservation settled as %q, want %q", got, unpublishedDeferred)
	}
	if got := c.keptReservationID(); got != kept {
		t.Fatalf("retained reservation after an unrelated failure = %d, want %d", got, kept)
	}

	// An attempt on the reservation's layer with another identity releases it.
	next := reserveDirtyGeneration(t, f, c, "", "next", started, false)
	c.noteReservation(ctx, layer, next, BuildReport{GenerationID: next}, nil)
	if got := c.keptReservationID(); got != 0 {
		t.Fatalf("retained reservation after another identity built = %d, want none", got)
	}
	row, found := f.generation(kept)
	if !found || row.State != store_sqlite.ViewGenerationFailed {
		t.Fatalf("released reservation %d: found=%v state=%q, want failed", kept, found, row.State)
	}
	if !coordinatorOwes(c, kept) {
		t.Fatalf("released reservation %d holding payload is not owed", kept)
	}
}

// A coordinator going away retains nothing: its reservation is failed and
// handed over with the rest of what it owes. A coordinator that vanished
// without that hand-over (a restart) holds nothing either, and discovery
// collects what it left.
func TestParkOwesScratchRow(t *testing.T) {
	ctx := context.Background()
	f := newCoordinatorFixture(t)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	started := time.Now()
	old := started.Add(-2 * time.Minute)
	layer := dirtyLayerID(f.checkoutID)

	kept := reserveDirtyGeneration(t, f, c, "", "kept", old, true)
	c.noteReservation(ctx, layer, kept, BuildReport{GenerationID: kept}, errWALRefusal)
	if got := c.keptReservationID(); got != kept {
		t.Fatalf("retained reservation before park = %d, want %d", got, kept)
	}
	// finishPark closes the coordinator before transferring parked caches.
	if err := c.Close(); err != nil {
		t.Fatalf("close coordinator for park: %v", err)
	}
	parked, owed := c.takeParkedLayers()
	if parked.routedCommit == kept || parked.routedDirty == kept {
		t.Fatalf("parked layers carry the unpublished reservation %d", kept)
	}
	if !slices.Contains(owed, kept) {
		t.Fatalf("parked retirements %v omit the retained reservation %d", owed, kept)
	}
	if got := c.keptReservationID(); got != 0 {
		t.Fatalf("retained reservation after the park = %d, want none", got)
	}
	if row, found := f.generation(kept); !found || row.State != store_sqlite.ViewGenerationFailed {
		t.Fatalf("parked reservation %d: found=%v state=%q, want failed", kept, found, row.State)
	}

	// A reservation whose coordinator never handed it over.
	former := f.coordinator(t, CheckoutCoordinatorConfig{})
	stranded := reserveDirtyGeneration(t, f, former, "", "stranded", old, true)
	former.noteReservation(ctx, layer, stranded, BuildReport{GenerationID: stranded}, errWALRefusal)
	if got := former.keptReservationID(); got != stranded {
		t.Fatalf("retained reservation before losing the coordinator = %d, want %d", got, stranded)
	}
	restarted := newGenerationRetirementLifecycle(f.store, started)
	for _, generationID := range []int64{kept, stranded} {
		if !discovered(t, restarted, generationID) {
			t.Fatalf("after a restart, discovery did not collect generation %d", generationID)
		}
	}
}

// Replacing a hold must not mutate a reservation a new writer already adopted.
func TestReleaseKeptLeavesAdoptedFlight(t *testing.T) {
	ctx := t.Context()
	f := newCoordinatorFixture(t)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	layer := dirtyLayerID(f.checkoutID)
	started := time.Now()
	kept := reserveDirtyGeneration(t, f, c, "", "adopted", started, false)
	c.noteReservation(ctx, layer, kept, BuildReport{GenerationID: kept}, errWALRefusal)

	if got := c.keptReservationID(); got != kept {
		t.Fatalf("retained reservation before adoption = %d, want %d", got, kept)
	}
	flight, leader, ready, err := f.store.JoinPayloadBuildFlight(ctx, kept, true)
	if err != nil || !leader || ready {
		t.Fatalf("adopt reservation %d: leader=%v ready=%v err=%v", kept, leader, ready, err)
	}
	t.Cleanup(func() { flight.Complete(context.Canceled) })
	next := reserveDirtyGeneration(t, f, c, "", "replacement", started, false)
	c.noteReservation(ctx, layer, next, BuildReport{GenerationID: next}, errWALRefusal)
	if got := c.keptReservationID(); got != next {
		t.Fatalf("replacement reservation = %d, want %d", got, next)
	}
	if row, found := f.generation(kept); !found || row.State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("adopted reservation %d: found=%v state=%q, want building", kept, found, row.State)
	}
	if coordinatorOwes(c, kept) {
		t.Fatalf("coordinator owes adopted reservation %d", kept)
	}
	flight.Complete(context.Canceled)
	if owed := c.DrainRetirements(); !slices.Contains(owed, next) {
		t.Fatalf("drained retirements %v omit replacement reservation %d", owed, next)
	}
}
