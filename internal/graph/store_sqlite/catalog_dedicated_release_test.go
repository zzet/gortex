package store_sqlite

import (
	"errors"
	"testing"
)

func newPublishedReleaseFixture(t *testing.T) (*dedicatedPublicationFixture, DedicatedBaseBuildClaim) {
	t.Helper()
	f := newDedicatedPublicationFixture(t)
	f.exec(t, `UPDATE repository_families SET state='family_ready' WHERE family_id=?`, f.graph.FamilyID)
	root := f.claimAt(t, "root", "commit-a", 5000, 0)
	f.publish(t, root)
	f.adopt(t, root)
	return f, root
}

func releaseCandidate(t *testing.T, f *dedicatedPublicationFixture) DedicatedBaseRelease {
	t.Helper()
	candidate, found, err := f.c.NextUnusedDedicatedBase(t.Context(), "")
	if err != nil || !found {
		t.Fatalf("expected unused base: found=%v err=%v", found, err)
	}
	return candidate
}

func TestDedicatedReleaseUpgradePreservesLivePublication(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	for _, column := range []string{"release_epoch", "released_head_tree", "released_head_epoch"} {
		f.exec(t, `ALTER TABLE dedicated_base_publications DROP COLUMN `+column)
	}
	f.exec(t, `PRAGMA user_version=50`)
	for range 2 {
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := Open(f.path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		f.store, f.c = s, s.Catalog()
		p := releaseCandidate(t, f).Publication
		if p.ReleaseEpoch != 0 || p.Desire.Authority != f.authority || !p.StableHead(root.GenerationID) ||
			f.active(t) != root.GenerationID || f.state(t, root.GenerationID) != ViewGenerationReady {
			t.Fatalf("migration changed an adopted publication: %+v", p)
		}
	}
}

func TestDedicatedReleaseRechecksConsumerAndPublication(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	ctx := t.Context()
	candidate := releaseCandidate(t, f)
	ref := RefView{RefViewID: "pending", GraphID: f.graph.GraphID, SelectorKind: "git_ref",
		SelectorValue: "refs/heads/main", EnrichmentProfile: "default", State: RefViewPending, ExactView: true}
	if _, err := f.c.GetOrCreateRefView(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || released {
		t.Fatalf("pending selector did not protect the head: released=%v err=%v", released, err)
	}
	if err := f.c.DeleteRefView(ctx, ref.RefViewID); err != nil {
		t.Fatal(err)
	}
	// The same head can remain active through a desire change and a failed advance.
	next := f.desire.Identity
	next.TreeOID = "tree-b"
	f.observe(t, next)
	building := f.claim(t, "advance", root.GenerationID, 0)
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || released {
		t.Fatalf("building successor lost the base: released=%v err=%v", released, err)
	}
	if err := f.c.FailDedicatedBaseBuild(ctx, FailDedicatedBaseBuildRequest{Claim: building, Error: "advance failed"}); err != nil {
		t.Fatal(err)
	}
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || released || f.active(t) != root.GenerationID {
		t.Fatalf("stale publication snapshot won: released=%v err=%v", released, err)
	}
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, releaseCandidate(t, f)); err != nil || !released || f.active(t) != 0 {
		t.Fatalf("failed advance stranded the old base: released=%v err=%v", released, err)
	}
}

func TestDedicatedReleaseRollbackAndSameHeadReturn(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	ctx := t.Context()
	candidate := releaseCandidate(t, f)
	f.exec(t, `CREATE TRIGGER stop_release BEFORE UPDATE OF release_epoch ON dedicated_base_publications
		BEGIN SELECT RAISE(ABORT, 'stop release'); END`)
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err == nil || released {
		t.Fatalf("interrupted release committed: released=%v err=%v", released, err)
	}
	if f.active(t) != root.GenerationID || f.state(t, root.GenerationID) != ViewGenerationReady || releaseCandidate(t, f) != candidate {
		t.Fatal("an aborted release changed the head or binding")
	}
	f.exec(t, `DROP TRIGGER stop_release`)
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || !released {
		t.Fatalf("release failed: released=%v err=%v", released, err)
	}
	p, found, err := f.c.DedicatedBasePublication(ctx, f.graph.GraphID)
	if err != nil || !found || !p.StableHead(0) || p.Desire.Authority != f.authority || p.Desire.Epoch <= f.desire.Epoch ||
		f.state(t, root.GenerationID) != ViewGenerationSuperseded || f.active(t) != 0 {
		t.Fatalf("unexpected released publication: %+v err=%v", p, err)
	}
	f.desire = p.Desire
	f.observe(t, root.Desire.Identity)
	back := f.claim(t, "new", 0, 0)
	if back.GenerationID != root.GenerationID || back.AlreadyAdopted || back.Status != "ready" {
		t.Fatalf("unsealed root was not rebound for reuse: %+v", back)
	}
	f.adopt(t, back)
	if _, err := f.c.AdoptDedicatedBaseGeneration(ctx, AdoptDedicatedBaseGenerationRequest{root}); !errors.Is(err, ErrCatalogStaleGuard) {
		t.Fatalf("old claim authorized a new publication of the same ID: %v", err)
	}
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || released || f.active(t) != root.GenerationID {
		t.Fatalf("old release removed a re-adopted ID: released=%v err=%v", released, err)
	}
}

func TestDedicatedReleaseColdReturnSkipsUnsealedDelta(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	id := f.desire.Identity
	id.TreeOID = "tree-b"
	f.observe(t, id)
	delta := f.claim(t, "delta", root.GenerationID, root.GenerationID)
	f.publish(t, delta)
	f.adopt(t, delta)
	if released, err := f.c.ReleaseUnusedDedicatedBase(t.Context(), releaseCandidate(t, f)); err != nil || !released {
		t.Fatalf("release delta: released=%v err=%v", released, err)
	}
	p, found, err := f.c.DedicatedBasePublication(t.Context(), f.graph.GraphID)
	if err != nil || !found {
		t.Fatalf("read released publication: found=%v err=%v", found, err)
	}
	f.desire = p.Desire
	back := f.claim(t, "cold", 0, 0)
	if back.Status != "allocated" || back.BaseGenerationID != 0 || back.GenerationID == delta.GenerationID {
		t.Fatalf("initial publisher bound an unusable delta: %+v", back)
	}
	f.publish(t, back)
	f.adopt(t, back)
	if f.active(t) != back.GenerationID || f.state(t, root.GenerationID) != ViewGenerationReady {
		t.Fatal("cold return damaged the still-referenced parent")
	}
}

func TestDedicatedReleaseHeadFenceSurvivesDrainAndRestart(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	ctx := t.Context()
	if released, err := f.c.ReleaseUnusedDedicatedBase(ctx, releaseCandidate(t, f)); err != nil || !released {
		t.Fatalf("release: released=%v err=%v", released, err)
	}
	if err := f.store.RetirePayloadGeneration(ctx, root.GenerationID, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	f.store, f.c = reopened, reopened.Catalog()
	f.fenceTwice(t, "stale")
	pass, err := f.c.UpdateCheckoutObservationWithReport(ctx, f.observationPass(1402, "stale"))
	if err != nil || !pass.HeadRefused || pass.HeadEpoch != 5000 || f.ownerHead(t).HeadTree != root.Desire.Identity.TreeOID {
		t.Fatalf("regression crossed the released head fence: %+v err=%v", pass, err)
	}
	pass, err = f.c.UpdateCheckoutObservationWithReport(ctx, f.observationPass(6000, "fresh"))
	if err != nil || pass.HeadRefused || f.ownerHead(t).HeadTree != "fresh" {
		t.Fatalf("fence refused a newer observation: %+v err=%v", pass, err)
	}
}
