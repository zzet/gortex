package indexer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// unpublishedDirtyGeneration reserves a working-tree generation the way an
// interactive build of c does and fails it the way abandon does. withPayload
// writes one node first, as a build cancelled after its first batch has.
func unpublishedDirtyGeneration(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, attempt string, withPayload bool) int64 {
	t.Helper()
	ctx := context.Background()
	route := f.route()
	identity := c.dirtyIdentity(route.GraphID, route.CommitGenerationID)
	generationID, handle, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: identity.OwnerKind, GraphID: identity.GraphID, LayerID: identity.LayerID,
		CheckoutID: identity.CheckoutID, GenerationKind: identity.GenerationKind,
		BaseGenerationID:     route.CommitGenerationID,
		LowerViewFingerprint: "cancelled-" + attempt, TreeOID: f.treeA,
		ConfigHash: identity.ConfigHash, ExtractorVersions: identity.ExtractorVersions,
		ResolverVersion: identity.ResolverVersion, DependencyRevision: identity.DependencyRevision,
		CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		t.Fatalf("reserve working-tree generation %s: %v", attempt, err)
	}
	if withPayload {
		file := builderRepoPrefix + "::cancelled_" + attempt + ".go"
		handle.AddBatch([]*graph.Node{{
			ID: file + "::Cancelled", Kind: graph.KindFunction, Name: "Cancelled",
			FilePath: file, RepoPrefix: builderRepoPrefix, Language: "go",
		}}, nil)
	}
	if err := f.catalog.FailViewGeneration(ctx, generationID, "a newer save superseded the build", store_sqlite.ViewGenerationBuilding); err != nil {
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
	if backlog.BytesEstimate <= 0 {
		t.Fatalf("backlog bytes_estimate = %d with two unpublished generations holding payload", backlog.BytesEstimate)
	}
}
