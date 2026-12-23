//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reconcile"
)

func TestDedicatedReleaseClockCorrectionRestartsGrace(t *testing.T) {
	t.Setenv("GORTEX_IDLE_CHECKOUT_MINUTES", "15")
	ctx := t.Context()
	f := newLegacyBareFixture(t, false)
	f.lc.markInitialInventory(reconcile.FamilyReport{FamilyID: FamilyIDFor(f.common), PrimaryGraphID: f.graphID})
	sweep := func(wantHead int64) {
		t.Helper()
		_, _, err := f.lc.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, wantHead, g.ActiveGenerationID)
	}

	f.clock.advance(24 * time.Hour)
	sweep(f.oldGeneration) // record the idle start
	sweep(f.oldGeneration) // arm the in-memory cooldown too
	stale, found, err := f.catalog.NextUnusedDedicatedBase(ctx, "", f.clock.Now().Add(staleBaseReleaseAfter), staleBaseReleaseAfter)
	require.NoError(t, err)
	require.True(t, found)

	f.clock.advance(-24 * time.Hour)
	sweep(f.oldGeneration)
	// The previous due snapshot must not be able to shorten the new interval.
	outcome, err := f.catalog.ReleaseUnusedDedicatedBase(ctx, stale)
	require.NoError(t, err)
	require.Equal(t, store_sqlite.DedicatedBaseUnchanged, outcome)
	f.clock.advance(staleBaseReleaseAfter - time.Second)
	sweep(f.oldGeneration)
	f.clock.advance(time.Second)
	f.lc.requestDedicatedReleaseScan()
	sweep(0)
}

func TestDedicatedReleaseBusyWaitsForIdleRetry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		gated, flight bool
	}{
		{"owner", false, false}, {"gated owner", true, false},
		{"flight", false, true}, {"gated flight", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newLegacyBareFixture(t, false)
			f.lc.markInitialInventory(reconcile.FamilyReport{FamilyID: FamilyIDFor(f.common), PrimaryGraphID: f.graphID})
			if tc.gated {
				gate := NewViewBuildGate()
				gate.Open()
				f.lc.SetBuildGate(gate)
			} else {
				f.lc.SetBuildGate(nil)
			}
			p, found, err := f.catalog.DedicatedBasePublication(ctx, f.graphID)
			require.NoError(t, err)
			require.True(t, found)
			var finish func()
			if tc.flight {
				identity := p.Desire.Identity
				identity.TreeOID = "advancing"
				desire, err := f.catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
					Authority: p.Desire.Authority, ExpectedDesiredEpoch: p.Desire.Epoch, Identity: identity,
				})
				require.NoError(t, err)
				claim, err := f.catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
					Desire: desire, AttemptToken: "advancing", ExpectedActiveGenerationID: f.oldGeneration, CreatedAt: f.clock.Now().Unix(),
				})
				require.NoError(t, err)
				flight, leader, _, err := f.store.JoinPayloadBuildFlight(ctx, claim.GenerationID, false)
				require.NoError(t, err)
				require.True(t, leader)
				finish = func() {
					require.NoError(t, f.catalog.PublishViewGeneration(ctx, claim.GenerationID, f.clock.Now().Unix()))
					flight.Complete(nil)
				}
			} else {
				runtime := f.lc.DedicatedBasePublisherRuntime().(*DedicatedBaseRuntime)
				finish, err = runtime.admitOwner(ctx, f.graphID, p.Desire.Authority.Owner)
				require.NoError(t, err)
			}

			_, pending, err := f.lc.SweepDeferredRetirements(ctx)
			finish()
			require.NoError(t, err)
			require.False(t, pending, "a busy graph alone must not request the one-second worker retry")
			f.clock.advance(29 * time.Second)
			_, pending, err = f.lc.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			require.False(t, pending, "a sweep for unrelated work must respect the release cooldown")
			f.clock.advance(time.Second)
			_, pending, err = f.lc.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			require.True(t, pending, "recording the timer permits scanning the next graph")
			f.clock.advance(15 * time.Minute)
			_, _, err = f.lc.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Zero(t, g.ActiveGenerationID)
		})
	}
}

func TestDedicatedReleaseUsesShorterIdleInterval(t *testing.T) {
	t.Setenv("GORTEX_IDLE_CHECKOUT_MINUTES", "5")
	ctx := t.Context()
	f := newLegacyBareFixture(t, false)
	f.lc.markInitialInventory(reconcile.FamilyReport{FamilyID: FamilyIDFor(f.common), PrimaryGraphID: f.graphID})
	check := func(want int64) {
		t.Helper()
		require.NoError(t, f.lc.sweepUnusedDedicatedBase(ctx))
		g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, want, g.ActiveGenerationID)
	}
	check(f.oldGeneration)
	f.clock.advance(5*time.Minute - time.Second)
	check(f.oldGeneration)
	f.clock.advance(time.Second)
	check(0)
}

func TestDedicatedReleaseFailureDoesNotStarveOrdinaryDebt(t *testing.T) {
	for _, mode := range []string{"gated", "ungated"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newLegacyBareFixture(t, false)
			f.lc.markInitialInventory(reconcile.FamilyReport{FamilyID: FamilyIDFor(f.common), PrimaryGraphID: f.graphID})
			if mode == "gated" {
				gate := NewViewBuildGate()
				gate.Open()
				f.lc.SetBuildGate(gate)
			} else {
				f.lc.SetBuildGate(nil)
			}
			core, logs := observer.New(zap.WarnLevel)
			f.lc.logger = zap.New(core)
			db, err := sql.Open("sqlite", f.dbPath)
			require.NoError(t, err)
			defer db.Close()
			_, err = db.Exec(`CREATE TRIGGER reject_release BEFORE UPDATE OF active_generation_id ON dedicated_graphs
				WHEN NEW.active_generation_id IS NULL BEGIN SELECT RAISE(ABORT,'reject release'); END`)
			require.NoError(t, err)

			// The first pass starts the idle interval. On the second and third
			// passes a persistent release error must not even delay the sibling.
			for range 3 {
				id, err := f.catalog.CreateViewGeneration(ctx, store_sqlite.ViewGeneration{
					GraphID: f.graphID, OwnerKind: "ref_view", GenerationKind: CommitLayerGenerationKind,
					State: store_sqlite.ViewGenerationFailed,
				})
				require.NoError(t, err)
				f.lc.requestDedicatedReleaseScan()
				retired, _, err := f.lc.SweepDeferredRetirements(ctx)
				require.NoError(t, err, "a release failure would put ordinary retirement on backoff")
				require.Equal(t, 1, retired)
				requireGenerationRetired(t, f.store, id)
				requireCatalogGenerationPresent(t, f.store, f.oldGeneration)
				f.clock.advance(15 * time.Minute)
			}
			require.Equal(t, 2, logs.FilterMessage("checkout lifecycle: dedicated base release deferred").Len())
		})
	}
}

func TestBareOwnerTransferAfterFailedReturn(t *testing.T) {
	ctx := t.Context()
	f := newLegacyBareFixture(t, false)
	f.lc.markInitialInventory(reconcile.FamilyReport{FamilyID: FamilyIDFor(f.common), PrimaryGraphID: f.graphID})
	require.NoError(t, f.lc.sweepUnusedDedicatedBase(ctx))
	f.clock.advance(15 * time.Minute)
	require.NoError(t, f.lc.sweepUnusedDedicatedBase(ctx))
	p, found, err := f.catalog.DedicatedBasePublication(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Positive(t, p.ReleaseEpoch)

	identity := p.Desire.Identity
	identity.TreeOID = "different-tree"
	desire, err := f.catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: p.Desire.Authority, ExpectedDesiredEpoch: p.Desire.Epoch, Identity: identity,
	})
	require.NoError(t, err)
	require.Greater(t, desire.Epoch, p.ReleaseEpoch)
	claim, err := f.catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "returned"})
	require.NoError(t, err)
	entry := f.cm.Global().ReposSnapshot()[0]
	_, staged, err := f.lc.stageBareOwner(ctx, 0, entry)
	require.Error(t, err, "a live claim cannot be transferred")
	require.False(t, staged)
	require.NoError(t, f.catalog.FailViewGeneration(ctx, claim.GenerationID, "failed", store_sqlite.ViewGenerationBuilding))
	require.NoError(t, f.catalog.FailDedicatedBaseBuild(ctx, store_sqlite.FailDedicatedBaseBuildRequest{Claim: claim, Error: "failed"}))
	require.NoError(t, f.store.RetirePayloadGeneration(ctx, claim.GenerationID, nil))

	require.NoError(t, f.lc.Seed(ctx))
	transfer, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.BareOwnerComplete, transfer.Phase)
	g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, transfer.Target.CheckoutID, g.OwnerCheckoutID)
	require.Greater(t, g.ActiveGenerationID, claim.GenerationID)
	require.NotEmpty(t, f.store.GetFileNodes("src/dirty.go"))
}
