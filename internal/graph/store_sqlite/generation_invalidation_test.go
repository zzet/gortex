package store_sqlite

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGenerationInvalidationRetiredOnRetireAndQuantum(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var events []GenerationInvalidation
	unreg := RegisterGenerationInvalidationObserver(func(ev GenerationInvalidation) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	t.Cleanup(unreg)
	take := func() []GenerationInvalidation {
		mu.Lock()
		defer mu.Unlock()
		out := append([]GenerationInvalidation(nil), events...)
		events = nil
		return out
	}

	// 1. Synchronous RetirePayloadGeneration emits GenerationInvalidationRetired
	// with Store.CoreIdentity() matching root and AtGeneration handles.
	s1, gen1 := publishedStampGeneration(t)
	require.NotNil(t, s1.CoreIdentity())
	require.Equal(t, s1.CoreIdentity(), s1.AtGeneration(gen1).CoreIdentity())
	require.NoError(t, s1.RetirePayloadGeneration(ctx, gen1, nil))
	got := take()
	foundGen1 := false
	for _, ev := range got {
		if ev.StoreCore == s1.CoreIdentity() && ev.GenerationID == gen1 && ev.Kind == GenerationInvalidationRetired {
			foundGen1 = true
		}
	}
	require.True(t, foundGen1, "RetirePayloadGeneration did not emit Retired: %+v", got)

	// 2. Quantum retirement (RetirePayloadGenerationQuantum) emits Retired.
	s2, gen2 := quantumPayloadFixture(t)
	for attempt := 0; attempt < 512; attempt++ {
		progress, err := s2.RetirePayloadGenerationQuantum(ctx, gen2, nil)
		if progress.CatalogRemoved {
			require.NoError(t, err)
			break
		}
		require.ErrorIs(t, err, ErrPayloadSweepBudgetExhausted)
	}
	got2 := take()
	foundGen2 := false
	for _, ev := range got2 {
		if ev.StoreCore == s2.CoreIdentity() && ev.GenerationID == gen2 && ev.Kind == GenerationInvalidationRetired {
			foundGen2 = true
		}
	}
	require.True(t, foundGen2, "RetirePayloadGenerationQuantum did not emit Retired: %+v", got2)

	// 3. Fence-only + RetirePayloadGenerationQuantumFenced emits Retired both
	// when fenced and idempotently on CatalogRemoved.
	s3, gen3 := quantumPayloadFixture(t)
	require.NoError(t, s3.FencePayloadGenerationRetirement(ctx, gen3, nil))
	gotFence := take()
	foundFence := false
	for _, ev := range gotFence {
		if ev.StoreCore == s3.CoreIdentity() && ev.GenerationID == gen3 && ev.Kind == GenerationInvalidationRetired {
			foundFence = true
		}
	}
	require.True(t, foundFence, "FencePayloadGenerationRetirement did not emit Retired: %+v", gotFence)
	removed := false
	for attempt := 0; attempt < 512; attempt++ {
		progress, err := s3.RetirePayloadGenerationQuantumFenced(ctx, gen3, nil)
		if progress.CatalogRemoved {
			require.NoError(t, err)
			removed = true
			break
		}
		require.ErrorIs(t, err, ErrPayloadSweepBudgetExhausted)
	}
	require.True(t, removed)
	gotRemoved := take()
	foundRemoved := false
	for _, ev := range gotRemoved {
		if ev.StoreCore == s3.CoreIdentity() && ev.GenerationID == gen3 && ev.Kind == GenerationInvalidationRetired {
			foundRemoved = true
		}
	}
	require.True(t, foundRemoved, "RetirePayloadGenerationQuantumFenced did not emit Retired on CatalogRemoved: %+v", gotRemoved)
}

func TestGenerationInvalidationEpochAdvancedAfterWriteMu(t *testing.T) {
	ctx := context.Background()
	store, generationID := publishedStampGeneration(t)

	var mu sync.Mutex
	var events []GenerationInvalidation
	var writeMuFreeDuringObserver bool
	unreg := RegisterGenerationInvalidationObserver(func(ev GenerationInvalidation) {
		if ev.StoreCore != store.CoreIdentity() || ev.Kind != GenerationInvalidationEpochAdvanced {
			return
		}
		if store.writeMu.TryLock() {
			writeMuFreeDuringObserver = true
			store.writeMu.Unlock()
		}
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	t.Cleanup(unreg)

	// 1. Correction with ChangedChunks == 0 must NOT emit EpochAdvanced.
	noop, err := store.BeginDerivedCorrection(ctx, DerivedCorrectionRequest{
		GenerationID: generationID, Pass: "capability", FromVersion: 1, ToVersion: 2,
		EdgeKinds: []graph.EdgeKind{graph.EdgeAccessesField},
	})
	require.NoError(t, err)
	statsNoop, err := noop.Finish(ctx)
	require.NoError(t, err)
	require.Zero(t, statsNoop.ChangedChunks)
	mu.Lock()
	require.Empty(t, events, "ChangedChunks==0 must not emit EpochAdvanced")
	mu.Unlock()

	// 2. Correction with ChangedChunks > 0 emits EpochAdvanced with exact
	// NewEpoch strictly after store.writeMu is released.
	c, err := store.BeginDerivedCorrection(ctx, DerivedCorrectionRequest{
		GenerationID: generationID, Pass: "capability", FromVersion: 2, ToVersion: 3,
		EdgeKinds: []graph.EdgeKind{graph.EdgeAccessesField},
	})
	require.NoError(t, err)
	newEdge := &graph.Edge{From: stampSrcA, To: stampField2, Kind: graph.EdgeAccessesField, FilePath: stampFile, Line: 5}
	require.NoError(t, c.ReplaceSourceEdges(ctx, []string{stampSrcA}, []*graph.Edge{newEdge}, nil))
	stats, err := c.Finish(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, stats.ChangedChunks)

	mu.Lock()
	got := append([]GenerationInvalidation(nil), events...)
	mu.Unlock()
	require.Len(t, got, 1)
	require.Equal(t, GenerationInvalidation{
		StoreCore:    store.CoreIdentity(),
		GenerationID: generationID,
		NewEpoch:     1,
		Kind:         GenerationInvalidationEpochAdvanced,
	}, got[0])
	require.True(t, writeMuFreeDuringObserver, "EpochAdvanced observer fired while store.writeMu was still held")
}

func TestGenerationInvalidationStoreClosedAndUnregister(t *testing.T) {
	ctx := context.Background()
	store := openCatalogStore(t)
	core := store.CoreIdentity()
	require.NotNil(t, core)

	var mu sync.Mutex
	var events []GenerationInvalidation
	unreg := RegisterGenerationInvalidationObserver(func(ev GenerationInvalidation) {
		if ev.StoreCore != core {
			return
		}
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	t.Cleanup(unreg)

	// Verify OnGenerationReferencesReleased stays completely independent.
	var refReleases int
	OnGenerationReferencesReleased(func(GenerationReferenceRelease) {
		refReleases++
	})
	t.Cleanup(func() { OnGenerationReferencesReleased(nil) })

	// Closing a borrowed AtGeneration handle (ownsCore == false) must NOT emit StoreClosed.
	borrowed := store.AtGeneration(1)
	require.Equal(t, core, borrowed.CoreIdentity())
	require.NoError(t, borrowed.Close())
	mu.Lock()
	require.Empty(t, events, "closing borrowed AtGeneration handle emitted StoreClosed")
	mu.Unlock()

	// Closing the owning store emits GenerationInvalidationStoreClosed.
	require.NoError(t, store.Close())
	mu.Lock()
	require.Len(t, events, 1)
	require.Equal(t, GenerationInvalidation{
		StoreCore: core,
		Kind:      GenerationInvalidationStoreClosed,
	}, events[0])
	mu.Unlock()

	// Unregister stops future deliveries and leaves OnGenerationReferencesReleased working.
	unreg()
	unreg() // idempotent
	store2 := openCatalogStore(t)
	core2 := store2.CoreIdentity()
	var afterUnreg int
	unreg2 := RegisterGenerationInvalidationObserver(func(ev GenerationInvalidation) {
		if ev.StoreCore == core2 {
			afterUnreg++
		}
	})
	unreg2()
	catalog := store2.Catalog()
	seedFamilyAndCheckout(t, catalog, "fam2", "wt2", "inc-2")
	g1 := seedBuildingGeneration(t, catalog, "graph-2")
	g2 := seedBuildingGeneration(t, catalog, "graph-2")
	require.NoError(t, catalog.PublishViewGeneration(ctx, g1, 600))
	require.NoError(t, catalog.PublishViewGeneration(ctx, g2, 600))
	require.NoError(t, catalog.UpsertCheckoutRoute(ctx, CheckoutRoute{
		CheckoutID: "wt2", GraphID: "graph-2", CommitGenerationID: g1, State: RouteActive,
	}))
	require.NoError(t, catalog.FlipCheckoutRoute(ctx, FlipCheckoutRouteRequest{
		CheckoutID: "wt2", ExpectedRouteEpoch: 0, GraphID: "graph-2", CommitGenerationID: g2, State: RouteActive,
	}))
	require.Equal(t, 1, refReleases, "OnGenerationReferencesReleased stopped working after unregister")
	require.NoError(t, store2.Close())
	require.Zero(t, afterUnreg, "unregistered observer still received StoreClosed")
}

// Closed turns true for the owner and every handle sharing its core once the
// owner's Close begins, and is already true when an observer receives
// GenerationInvalidationStoreClosed; closing a borrowed handle changes
// nothing.
func TestGenerationInvalidationStoreClosedAfterClosedIsSet(t *testing.T) {
	store := openCatalogStore(t)
	core := store.CoreIdentity()
	require.NotNil(t, core)
	borrowed := store.AtGeneration(1)
	require.False(t, store.Closed())
	require.False(t, borrowed.Closed())

	var mu sync.Mutex
	var closedAtEvent []bool
	unreg := RegisterGenerationInvalidationObserver(func(ev GenerationInvalidation) {
		if ev.StoreCore != core || ev.Kind != GenerationInvalidationStoreClosed {
			return
		}
		mu.Lock()
		closedAtEvent = append(closedAtEvent, store.Closed(), borrowed.Closed())
		mu.Unlock()
	})
	t.Cleanup(unreg)

	require.NoError(t, borrowed.Close())
	require.False(t, store.Closed(), "closing a borrowed handle closed the store")
	require.False(t, borrowed.Closed(), "closing a borrowed handle closed the store")

	require.NoError(t, store.Close())
	require.True(t, store.Closed())
	require.True(t, borrowed.Closed())
	mu.Lock()
	require.Equal(t, []bool{true, true}, closedAtEvent, "StoreClosed was emitted before Closed turned true")
	mu.Unlock()

	var coreless *Store
	require.False(t, coreless.Closed())
}
