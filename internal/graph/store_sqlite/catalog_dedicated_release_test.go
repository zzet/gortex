package store_sqlite

import (
	"errors"
	"testing"
	"time"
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
	ctx := t.Context()
	start := time.Unix(7000, 0)
	first, found, err := f.c.NextUnusedDedicatedBase(ctx, "", start, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, first); err != nil || outcome != DedicatedBaseIdleStarted {
			t.Fatalf("first observation detached the head: outcome=%v err=%v", outcome, err)
		}
	}
	candidate, found, err := f.c.NextUnusedDedicatedBase(ctx, "", start.Add(time.Minute), time.Minute)
	if err != nil || !found || candidate.idleSince != start.Unix() {
		t.Fatalf("expected aged base: found=%v since=%d err=%v", found, candidate.idleSince, err)
	}
	return candidate
}

func TestDedicatedReleaseUpgradePreservesLivePublication(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	triggers := []string{
		"dedicated_base_ref_arrived", "dedicated_base_ref_moved", "dedicated_base_checkout_arrived",
		"dedicated_base_checkout_changed", "dedicated_base_demotion_started", "dedicated_base_attempt_changed",
	}
	for _, name := range triggers {
		f.exec(t, `DROP TRIGGER `+name)
	}
	f.exec(t, `DROP TABLE dedicated_base_idle`)
	for _, column := range []string{"release_epoch", "released_head_tree", "released_head_epoch"} {
		f.exec(t, `ALTER TABLE dedicated_base_publications DROP COLUMN `+column)
	}
	if err := setUserVersion(f.store.writerDB, edgeTextsOnceSchemaVersion); err != nil {
		t.Fatal(err)
	}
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
		for _, name := range triggers {
			var exists bool
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND name=?)`, name).Scan(&exists); err != nil || !exists {
				t.Fatalf("upgrade missing trigger %s: %v", name, err)
			}
		}
		candidate := releaseCandidate(t, f)
		p := candidate.Publication
		if p.ReleaseEpoch != 0 || p.Desire.Authority != f.authority || !p.StableHead(root.GenerationID) ||
			f.active(t) != root.GenerationID || f.state(t, root.GenerationID) != ViewGenerationReady {
			t.Fatalf("migration changed an adopted publication: %+v", p)
		}
		// The timer was due before the visit. Once the selector leaves, only
		// its insert trigger can distinguish the visit from uninterrupted idle.
		visitDedicatedBase(t, f)
		if outcome, err := f.c.ReleaseUnusedDedicatedBase(t.Context(), candidate); err != nil || outcome != DedicatedBaseUnchanged || f.active(t) != root.GenerationID {
			t.Fatalf("upgrade lost the ref timer reset: outcome=%v err=%v", outcome, err)
		}
	}
}

func visitDedicatedBase(t *testing.T, f *dedicatedPublicationFixture) {
	t.Helper()
	ctx := t.Context()
	ref := RefView{RefViewID: "reader", GraphID: f.graph.GraphID, SelectorKind: "git_ref",
		SelectorValue: "refs/heads/main", EnrichmentProfile: "default", State: RefViewPending, ExactView: true}
	if _, err := f.c.GetOrCreateRefView(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := f.c.DeleteRefView(ctx, ref.RefViewID); err != nil {
		t.Fatal(err)
	}
}

func TestDedicatedReleaseIdlePeriodSurvivesRestartAndResetsBetweenSweeps(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	ctx := t.Context()
	start := time.Unix(7000, 0)
	due := func(at time.Time) DedicatedBaseRelease {
		t.Helper()
		candidate, found, err := f.c.NextUnusedDedicatedBase(ctx, "", at, time.Minute)
		if err != nil || !found {
			t.Fatalf("no candidate at %v: %v", at, err)
		}
		return candidate
	}
	check := func(candidate DedicatedBaseRelease, want DedicatedBaseReleaseOutcome) {
		t.Helper()
		if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != want {
			t.Fatalf("outcome=%v want=%v err=%v", outcome, want, err)
		}
	}
	check(due(start), DedicatedBaseIdleStarted)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f.store, f.c = s, s.Catalog()
	if _, found, err := f.c.NextUnusedDedicatedBase(ctx, "", start.Add(59*time.Second), time.Minute); err != nil || found {
		t.Fatalf("restart reset or skipped the idle interval: found=%v err=%v", found, err)
	}
	stale := due(start.Add(time.Minute))
	visitDedicatedBase(t, f)
	check(stale, DedicatedBaseUnchanged)
	check(due(start.Add(2*time.Minute)), DedicatedBaseIdleStarted)
	if f.active(t) != root.GenerationID {
		t.Fatal("a brief return between observations did not cancel the old countdown")
	}
	check(due(start.Add(3*time.Minute)), DedicatedBaseReleased)
}

func TestDedicatedReleaseHoldsDemotingCheckout(t *testing.T) {
	for _, phase := range []string{"intent", "desired", "demoting"} {
		t.Run(phase, func(t *testing.T) {
			f, root := newPublishedReleaseFixture(t)
			ctx := t.Context()
			candidate := releaseCandidate(t, f)
			other := f.owner
			other.CheckoutID, other.AdminName = "other", "linked"
			switch phase {
			case "desired":
				other.DesiredMode = CheckoutModeAutomatic
			case "demoting":
				other.State = CheckoutStateDemoting
			}
			if err := f.c.UpsertCheckout(ctx, other); err != nil {
				t.Fatal(err)
			}
			if phase == "intent" {
				if err := f.c.BeginIntentTransition(ctx, IntentTransition{TransitionID: "demote", CheckoutID: other.CheckoutID,
					RequestedMode: CheckoutModeAutomatic, State: IntentTransitionPending, Cause: "untrack"}); err != nil {
					t.Fatal(err)
				}
			}
			if needed, err := f.c.DedicatedBaseConsumers(ctx, f.graph); err != nil || !needed {
				t.Fatalf("incoming automatic checkout not counted: needed=%v err=%v", needed, err)
			}
			if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != DedicatedBaseUnchanged || f.active(t) != root.GenerationID {
				t.Fatalf("demotion lost its base: outcome=%v err=%v", outcome, err)
			}
		})
	}
}

func TestDedicatedReleaseUnbindsInterruptedFirstPublication(t *testing.T) {
	for _, stage := range []string{"building", "published", "ready", "failed-payload"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			f := newDedicatedPublicationFixture(t)
			f.exec(t, `UPDATE repository_families SET state='family_ready' WHERE family_id=?`, f.graph.FamilyID)
			claim := f.claim(t, "interrupted", 0, 0)
			switch stage {
			case "published", "ready":
				f.publish(t, claim)
				if stage == "ready" {
					if err := f.c.FailDedicatedBaseBuild(ctx, FailDedicatedBaseBuildRequest{Claim: claim, Error: "cancelled"}); err != nil {
						t.Fatal(err)
					}
					claim = f.claim(t, "rebind", 0, 0)
					if claim.Status != "ready" {
						t.Fatalf("expected a rebound claim, got %+v", claim)
					}
				}
			case "failed-payload":
				if err := f.c.FailViewGeneration(ctx, claim.GenerationID, "failed", ViewGenerationBuilding); err != nil {
					t.Fatal(err)
				}
			}
			if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, releaseCandidate(t, f)); err != nil || outcome != DedicatedBaseReleased {
				t.Fatalf("stranded claim: outcome=%v err=%v", outcome, err)
			}
			if _, err := f.c.AdoptDedicatedBaseGeneration(ctx, AdoptDedicatedBaseGenerationRequest{claim}); !errors.Is(err, ErrCatalogStaleGuard) {
				t.Fatalf("an abandoned attempt could still adopt: %v", err)
			}
			if err := f.store.RetirePayloadGeneration(ctx, claim.GenerationID, nil); err != nil {
				t.Fatal(err)
			}
			p, found, err := f.c.DedicatedBasePublication(ctx, f.graph.GraphID)
			if err != nil || !found || p.StableHead(0) || f.count(t) != 0 {
				t.Fatalf("abandonment forged a release receipt or leaked payload: %+v err=%v", p, err)
			}
		})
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
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != DedicatedBaseUnchanged {
		t.Fatalf("pending selector did not protect the head: outcome=%v err=%v", outcome, err)
	}
	if err := f.c.DeleteRefView(ctx, ref.RefViewID); err != nil {
		t.Fatal(err)
	}
	// The same head can remain active through a desire change and a failed advance.
	next := f.desire.Identity
	next.TreeOID = "tree-b"
	f.observe(t, next)
	building := f.claim(t, "advance", root.GenerationID, 0)
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != DedicatedBaseUnchanged {
		t.Fatalf("building successor lost the base: outcome=%v err=%v", outcome, err)
	}
	if err := f.c.FailDedicatedBaseBuild(ctx, FailDedicatedBaseBuildRequest{Claim: building, Error: "advance failed"}); err != nil {
		t.Fatal(err)
	}
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != DedicatedBaseUnchanged || f.active(t) != root.GenerationID {
		t.Fatalf("stale publication snapshot won: outcome=%v err=%v", outcome, err)
	}
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, releaseCandidate(t, f)); err != nil || outcome != DedicatedBaseReleased || f.active(t) != 0 {
		t.Fatalf("failed advance stranded the old base: outcome=%v err=%v", outcome, err)
	}
}

func TestDedicatedReleaseRollbackAndSameHeadReturn(t *testing.T) {
	f, root := newPublishedReleaseFixture(t)
	ctx := t.Context()
	candidate := releaseCandidate(t, f)
	f.exec(t, `CREATE TRIGGER stop_release BEFORE UPDATE OF release_epoch ON dedicated_base_publications
		BEGIN SELECT RAISE(ABORT, 'stop release'); END`)
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err == nil || outcome != DedicatedBaseUnchanged {
		t.Fatalf("interrupted release committed: outcome=%v err=%v", outcome, err)
	}
	if f.active(t) != root.GenerationID || f.state(t, root.GenerationID) != ViewGenerationReady || releaseCandidate(t, f) != candidate {
		t.Fatal("an aborted release changed the head or binding")
	}
	f.exec(t, `DROP TRIGGER stop_release`)
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != DedicatedBaseReleased {
		t.Fatalf("release failed: outcome=%v err=%v", outcome, err)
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
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, candidate); err != nil || outcome != DedicatedBaseUnchanged || f.active(t) != root.GenerationID {
		t.Fatalf("old release removed a re-adopted ID: outcome=%v err=%v", outcome, err)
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
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(t.Context(), releaseCandidate(t, f)); err != nil || outcome != DedicatedBaseReleased {
		t.Fatalf("release delta: outcome=%v err=%v", outcome, err)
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
	if outcome, err := f.c.ReleaseUnusedDedicatedBase(ctx, releaseCandidate(t, f)); err != nil || outcome != DedicatedBaseReleased {
		t.Fatalf("release: outcome=%v err=%v", outcome, err)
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
