//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func seedBacklogTestGeneration(
	t testing.TB,
	store *store_sqlite.Store,
	layerID string,
	baseGenID int64,
	sourceBytes int64,
	nodeCount, edgeCount int,
	publish bool,
	finalState store_sqlite.ViewGenerationState,
) int64 {
	t.Helper()
	ctx := context.Background()
	req := store_sqlite.PayloadGenerationRequest{
		OwnerKind:        "dedicated_graph",
		GraphID:          "graph-backlog-test",
		LayerID:          layerID,
		CheckoutID:       "checkout-backlog-test",
		GenerationKind:   "commit",
		BaseGenerationID: baseGenID,
		TreeOID:          "tree-" + layerID,
		CreatedAt:        time.Now().Unix(),
	}
	genID, handle, err := store.BeginPayloadGeneration(ctx, req)
	require.NoError(t, err)
	defer func() { _ = handle.Close() }()

	if sourceBytes > 0 {
		require.NoError(t, handle.SetFileMetas("repo", []graph.FileMetaRow{{
			FilePath:    "repo/" + layerID + ".go",
			ContentHash: "hash-" + layerID,
			Size:        int(sourceBytes),
			NodeCount:   nodeCount,
		}}))
	}
	if nodeCount > 0 || edgeCount > 0 {
		nodes := make([]*graph.Node, nodeCount)
		for i := range nodeCount {
			nodes[i] = &graph.Node{
				ID:          fmt.Sprintf("repo/%s.go::Sym%04d", layerID, i),
				Kind:        graph.KindFunction,
				Name:        fmt.Sprintf("Sym%04d", i),
				FilePath:    "repo/" + layerID + ".go",
				StartLine:   i*5 + 1,
				EndLine:     i*5 + 4,
				Language:    "go",
				RepoPrefix:  "repo",
				WorkspaceID: "ws",
				ProjectID:   "proj",
			}
		}
		edges := make([]*graph.Edge, edgeCount)
		for i := range edgeCount {
			edges[i] = &graph.Edge{
				From:     fmt.Sprintf("repo/%s.go::Sym%04d", layerID, i%max(nodeCount, 1)),
				To:       fmt.Sprintf("repo/%s.go::Sym%04d", layerID, (i+1)%max(nodeCount, 1)),
				Kind:     graph.EdgeCalls,
				FilePath: "repo/" + layerID + ".go",
				Line:     i + 1,
				Origin:   "ast",
			}
		}
		require.NoError(t, handle.AddBatchChecked(nodes, edges))
	}
	require.NoError(t, handle.Close())

	if publish {
		require.NoError(t, store.PublishPayloadGeneration(ctx, genID, time.Now().Unix()))
		if finalState != "" && finalState != store_sqlite.ViewGenerationReady {
			require.NoError(t, store.Catalog().SetViewGenerationState(ctx, genID, finalState, store_sqlite.ViewGenerationReady))
		}
		return genID
	}
	if finalState != "" && finalState != store_sqlite.ViewGenerationBuilding {
		require.NoError(t, store.Catalog().SetViewGenerationState(ctx, genID, finalState, store_sqlite.ViewGenerationBuilding))
	}
	return genID
}

func TestRetirementBacklogAccountingDifferentiatesDebtShapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backlog-shapes.sqlite")
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	require.NoError(t, store.EnsureRowCounters(ctx))
	now := time.Now()
	lc := newGenerationRetirementLifecycle(store, now)

	// Idle path: no debt -> ViewsHealth omits RetirementBacklog.
	idleHealth, err := lc.ViewsHealth(ctx)
	require.NoError(t, err)
	require.Nil(t, idleHealth.RetirementBacklog)

	// 1) Equal source bytes, different indexed payload (two superseded owed generations).
	const sameSource int64 = 4096
	smallSup := seedBacklogTestGeneration(t, store, "sup-small", 0, sameSource, 2, 1, true, store_sqlite.ViewGenerationSuperseded)
	denseSup := seedBacklogTestGeneration(t, store, "sup-dense", 0, sameSource, 12, 20, true, store_sqlite.ViewGenerationSuperseded)

	// 2) Failed nonempty build (storage_bytes = 0, real nodes/edges).
	failedGen := seedBacklogTestGeneration(t, store, "failed-nonempty", 0, 0, 9, 15, false, store_sqlite.ViewGenerationFailed)

	// 3) Empty reservation (zero maintained nodes and edges -> GraphEmptyGenerations).
	emptyGen := seedBacklogTestGeneration(t, store, "empty-res", 0, 0, 0, 0, false, store_sqlite.ViewGenerationFailed)

	// 4) Partially retired build (chunk deletion shrinks counts while staying retiring).
	partGen := seedBacklogTestGeneration(t, store, "part-retiring", 0, 2048, 20, 24, true, store_sqlite.ViewGenerationSuperseded)
	for range 8 {
		_, qErr := store.RetirePayloadGenerationQuantum(ctx, partGen, nil)
		require.ErrorIs(t, qErr, store_sqlite.ErrPayloadSweepBudgetExhausted)
		batch, bErr := store.Catalog().GenerationPayloadCosts(ctx, []int64{partGen})
		require.NoError(t, bErr)
		if batch.Costs[partGen].Edges < 24 {
			break
		}
	}
	partBatch, err := store.Catalog().GenerationPayloadCosts(ctx, []int64{partGen})
	require.NoError(t, err)
	partCost := partBatch.Costs[partGen]
	require.Equal(t, store_sqlite.ViewGenerationRetiring, partCost.State)
	require.Less(t, partCost.Edges, int64(24))

	// 5) Pinned parent (referenced by a child generation) -> parked debt vs eligible debt.
	pinnedParent := seedBacklogTestGeneration(t, store, "pinned-parent", 0, 1024, 6, 8, true, store_sqlite.ViewGenerationSuperseded)
	childReady := seedBacklogTestGeneration(t, store, "child-ready", pinnedParent, 512, 1, 0, true, store_sqlite.ViewGenerationReady)
	_ = childReady

	// Register owed generations and park the pinned parent on its real catalog refusal.
	lc.coordMu.Lock()
	lc.owed[smallSup] = struct{}{}
	lc.owed[denseSup] = struct{}{}
	lc.owed[failedGen] = struct{}{}
	lc.owed[emptyGen] = struct{}{}
	lc.owed[partGen] = struct{}{}
	lc.owed[pinnedParent] = struct{}{}
	lc.coordMu.Unlock()

	refusal := store.RetirePayloadGeneration(ctx, pinnedParent, nil)
	require.ErrorIs(t, refusal, store_sqlite.ErrCatalogGenerationReferenced)
	lc.parkReferencedRetirement(pinnedParent, now, retirementReleaseSeq(), refusal)

	// Snapshot catalog count before status collection to prove zero eviction / catalog mutation.
	beforeRows, err := lc.listAllViewGenerations(ctx)
	require.NoError(t, err)

	backlog, err := lc.RetirementBacklog(ctx)
	require.NoError(t, err)
	health, err := lc.ViewsHealth(ctx)
	require.NoError(t, err)
	require.NotNil(t, health.RetirementBacklog)

	afterRows, err := lc.listAllViewGenerations(ctx)
	require.NoError(t, err)
	require.Equal(t, len(beforeRows), len(afterRows), "status must perform zero eviction or catalog mutation")

	// Check totals and exact eligible vs parked split.
	wantEligibleNodes := int64(2+12+9+0) + partCost.Nodes
	wantEligibleEdges := int64(1+20+15+0) + partCost.Edges
	wantEligibleSource := sameSource + sameSource + 0 + 0 + 2048
	wantParkedNodes := int64(6)
	wantParkedEdges := int64(8)
	wantParkedSource := int64(1024)

	for _, got := range []RetirementBacklog{backlog, *health.RetirementBacklog} {
		require.Equal(t, 6, got.Generations)
		require.Equal(t, 5, got.Eligible)
		require.Equal(t, 1, got.Parked)
		require.Equal(t, 1, got.Retiring)
		require.Equal(t, 1, got.GraphEmptyGenerations)
		require.Equal(t, 0, got.UnknownGenerations)
		require.Equal(t, string(store_sqlite.PayloadCostKnown), got.Accounting)
		require.Equal(t, string(store_sqlite.PayloadCostKnown), got.SplitAccounting)
		require.Empty(t, got.AccountingError)
		require.NotNil(t, got.EligibleDebt)
		require.NotNil(t, got.ParkedDebt)
		require.Equal(t, wantEligibleSource+wantParkedSource, got.SourceBytes)
		require.Equal(t, got.SourceBytes, got.BytesEstimate)
		require.Equal(t, wantEligibleNodes+wantParkedNodes, got.Nodes)
		require.Equal(t, wantEligibleEdges+wantParkedEdges, got.Edges)
		require.Equal(t,
			store_sqlite.EstimateIndexedPayloadBytes(got.Nodes, got.Edges),
			got.IndexedBytesEstimate)

		require.Equal(t, 5, got.EligibleDebt.Generations)
		require.Equal(t, 1, got.EligibleDebt.GraphEmptyGenerations)
		require.Equal(t, 0, got.EligibleDebt.UnknownGenerations)
		require.Equal(t, wantEligibleSource, got.EligibleDebt.SourceBytes)
		require.Equal(t, wantEligibleNodes, got.EligibleDebt.Nodes)
		require.Equal(t, wantEligibleEdges, got.EligibleDebt.Edges)
		require.Equal(t, store_sqlite.EstimateIndexedPayloadBytes(wantEligibleNodes, wantEligibleEdges), got.EligibleDebt.IndexedBytesEstimate)
		require.Equal(t, string(store_sqlite.PayloadCostKnown), got.EligibleDebt.Accounting)

		require.Equal(t, 1, got.ParkedDebt.Generations)
		require.Equal(t, 0, got.ParkedDebt.GraphEmptyGenerations)
		require.Equal(t, 0, got.ParkedDebt.UnknownGenerations)
		require.Equal(t, wantParkedSource, got.ParkedDebt.SourceBytes)
		require.Equal(t, wantParkedNodes, got.ParkedDebt.Nodes)
		require.Equal(t, wantParkedEdges, got.ParkedDebt.Edges)
		require.Equal(t, store_sqlite.EstimateIndexedPayloadBytes(wantParkedNodes, wantParkedEdges), got.ParkedDebt.IndexedBytesEstimate)
		require.Equal(t, string(store_sqlite.PayloadCostKnown), got.ParkedDebt.Accounting)
	}

	// Verify equal-source generations differ in indexed estimate when inspected individually.
	pairCosts, err := store.Catalog().GenerationPayloadCosts(ctx, []int64{smallSup, denseSup, failedGen, emptyGen})
	require.NoError(t, err)
	require.Equal(t, pairCosts.Costs[smallSup].SourceBytes, pairCosts.Costs[denseSup].SourceBytes)
	require.Greater(t, pairCosts.Costs[denseSup].IndexedBytesEstimate, pairCosts.Costs[smallSup].IndexedBytesEstimate)
	require.Zero(t, pairCosts.Costs[failedGen].SourceBytes)
	require.Positive(t, pairCosts.Costs[failedGen].IndexedBytesEstimate)
}

func TestViewsHealthDegradesBacklogOnCostLookupError(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	dbPath := filepath.Join(t.TempDir(), "backlog-degrade.sqlite")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	require.NoError(t, store.EnsureRowCounters(ctx))

	failedGen := seedBacklogTestGeneration(t, store, "degrade-failed", 0, 0, 5, 8, false, store_sqlite.ViewGenerationFailed)
	readyGen := seedBacklogTestGeneration(t, store, "degrade-ready", 0, 4096, 3, 4, true, store_sqlite.ViewGenerationReady)
	_ = readyGen

	lc := newGenerationRetirementLifecycle(store, now)
	lc.owed[failedGen] = struct{}{}

	// Deadline exceeded on cost lookup degrades to unknown + bounded error reason.
	rows, err := lc.listAllViewGenerations(ctx)
	require.NoError(t, err)
	expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancelExpired()
	degradedDeadline := lc.retirementBacklogFrom(expiredCtx, rows, now)
	require.Equal(t, 1, degradedDeadline.Generations)
	require.Equal(t, 1, degradedDeadline.Eligible)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), degradedDeadline.Accounting)
	require.Equal(t, "deadline_exceeded", degradedDeadline.AccountingError)
	require.Equal(t, 1, degradedDeadline.UnknownGenerations)
	require.Zero(t, degradedDeadline.Nodes)
	require.Zero(t, degradedDeadline.Edges)
	require.Zero(t, degradedDeadline.IndexedBytesEstimate)
	require.NotNil(t, degradedDeadline.EligibleDebt)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), degradedDeadline.EligibleDebt.Accounting)

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	degradedCancel := lc.retirementBacklogFrom(canceledCtx, rows, now)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), degradedCancel.Accounting)
	require.Equal(t, "canceled", degradedCancel.AccountingError)

	// End-to-end ViewsHealth: even if GenerationPayloadCosts returns a query/scan error,
	// ViewsHealth must keep the full census instead of dropping the views block.
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer func() { _ = rawDB.Close() }()
	_, err = rawDB.ExecContext(ctx, `UPDATE generation_row_counts SET nodes = 'corrupt' WHERE view_gen = ?`, failedGen)
	require.NoError(t, err)
	health, err := lc.ViewsHealth(ctx)
	require.NoError(t, err, "cost-lookup failure must degrade backlog rather than dropping ViewsHealth")
	require.Equal(t, 1, health.Generations[string(store_sqlite.ViewGenerationReady)])
	require.Equal(t, 1, health.Generations[string(store_sqlite.ViewGenerationFailed)])
	require.NotNil(t, health.RetirementBacklog)
	require.Equal(t, 1, health.RetirementBacklog.Generations)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), health.RetirementBacklog.Accounting)
	require.Equal(t, "cost_lookup_failed", health.RetirementBacklog.AccountingError)
	require.Equal(t, 1, health.RetirementBacklog.UnknownGenerations)
}

func TestRetirementBacklogRestartAndPaginationPast512(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	// (a) Restart visibility: persisted failed, retiring, and abandoned building generations
	// appear on a fresh CheckoutLifecycle with zero in-memory owed set: unknown before
	// EnsureRowCounters, known with exact counts after, and split unknown until the first sweep.
	restartPath := filepath.Join(t.TempDir(), "backlog-restart.sqlite")
	store, err := store_sqlite.Open(restartPath)
	require.NoError(t, err)
	require.NoError(t, store.EnsureRowCounters(ctx))

	failedGen := seedBacklogTestGeneration(t, store, "restart-failed", 0, 0, 8, 12, false, store_sqlite.ViewGenerationFailed)
	abandonedBuildingGen := seedBacklogTestGeneration(t, store, "restart-abandoned-building", 0, 0, 4, 6, false, store_sqlite.ViewGenerationBuilding)
	retiringGen := seedBacklogTestGeneration(t, store, "restart-retiring", 0, 2048, 18, 20, true, store_sqlite.ViewGenerationSuperseded)
	_, qErr := store.RetirePayloadGenerationQuantum(ctx, retiringGen, nil)
	require.ErrorIs(t, qErr, store_sqlite.ErrPayloadSweepBudgetExhausted)
	wantCosts, err := store.Catalog().GenerationPayloadCosts(ctx, []int64{failedGen, abandonedBuildingGen, retiringGen})
	require.NoError(t, err)
	wantNodes := wantCosts.Costs[failedGen].Nodes + wantCosts.Costs[abandonedBuildingGen].Nodes + wantCosts.Costs[retiringGen].Nodes
	wantEdges := wantCosts.Costs[failedGen].Edges + wantCosts.Costs[abandonedBuildingGen].Edges + wantCosts.Costs[retiringGen].Edges
	require.NoError(t, store.Close())

	// Reopen with row counters disabled first to observe durable debt in "unknown" state right after restart.
	// Advance lifecycle clock past the old rows so abandonedBuildingGen predates buildingRecoveryCutoff.
	restartNow := now.Add(2 * time.Minute)
	t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "0")
	reopenedUnknown, err := store_sqlite.Open(restartPath)
	require.NoError(t, err)
	freshUnknownLC := newGenerationRetirementLifecycle(reopenedUnknown, restartNow)
	preBacklog, err := freshUnknownLC.RetirementBacklog(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, preBacklog.Generations)
	require.Equal(t, 1, preBacklog.Retiring)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), preBacklog.Accounting)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), preBacklog.SplitAccounting)
	require.Nil(t, preBacklog.EligibleDebt)
	require.Nil(t, preBacklog.ParkedDebt)
	require.Equal(t, 3, preBacklog.UnknownGenerations)
	require.Equal(t, 0, preBacklog.GraphEmptyGenerations)
	require.Equal(t, int64(2048), preBacklog.SourceBytes)
	require.NoError(t, reopenedUnknown.Close())

	// Reopen with row counters enabled and seeded -> exact persisted counts immediately visible,
	// active in-flight building generation excluded, and pre-sweep split marked unknown until first sweep.
	t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "1")
	reopenedKnown, err := store_sqlite.Open(restartPath)
	require.NoError(t, err)
	defer func() { _ = reopenedKnown.Close() }()
	require.NoError(t, reopenedKnown.EnsureRowCounters(ctx))
	activeReq := store_sqlite.PayloadGenerationRequest{
		OwnerKind:      "dedicated_graph",
		GraphID:        "graph-backlog-test",
		LayerID:        "restart-active-flight",
		CheckoutID:     "checkout-backlog-test",
		GenerationKind: "commit",
		TreeOID:        "tree-active-flight",
		CreatedAt:      restartNow.Unix(),
	}
	_, activeHandle, err := reopenedKnown.BeginPayloadGeneration(ctx, activeReq)
	require.NoError(t, err)
	defer func() { _ = activeHandle.Close() }()

	freshKnownLC := newGenerationRetirementLifecycle(reopenedKnown, restartNow)
	postBacklog, err := freshKnownLC.RetirementBacklog(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, postBacklog.Generations, "active in-flight build must not be counted as abandoned debt")
	require.Equal(t, 1, postBacklog.Retiring)
	require.Equal(t, string(store_sqlite.PayloadCostKnown), postBacklog.Accounting)
	require.Equal(t, string(store_sqlite.PayloadCostUnknown), postBacklog.SplitAccounting)
	require.Nil(t, postBacklog.EligibleDebt)
	require.Nil(t, postBacklog.ParkedDebt)
	require.Equal(t, wantNodes, postBacklog.Nodes)
	require.Equal(t, wantEdges, postBacklog.Edges)
	require.Equal(t, store_sqlite.EstimateIndexedPayloadBytes(wantNodes, wantEdges), postBacklog.IndexedBytesEstimate)

	// After the first sweep discovers durable debt, SplitAccounting transitions to "known".
	_, _, err = freshKnownLC.SweepDeferredRetirements(ctx)
	require.NoError(t, err)
	afterSweepBacklog, err := freshKnownLC.RetirementBacklog(ctx)
	require.NoError(t, err)
	require.Equal(t, string(store_sqlite.PayloadCostKnown), afterSweepBacklog.SplitAccounting)
	require.NotNil(t, afterSweepBacklog.EligibleDebt)
	require.NotNil(t, afterSweepBacklog.ParkedDebt)

	// (b) Pagination past 512: seed older debt behind 515 newer ready generations (520 total).
	pagePath := filepath.Join(t.TempDir(), "backlog-paginate-520.sqlite")
	pageStore, err := store_sqlite.Open(pagePath)
	require.NoError(t, err)
	defer func() { _ = pageStore.Close() }()
	require.NoError(t, pageStore.EnsureRowCounters(ctx))

	const olderDebtCount = 5
	const newerReadyCount = 515
	for i := range olderDebtCount {
		seedBacklogTestGeneration(t, pageStore, fmt.Sprintf("old-failed-%02d", i), 0, 0, 3, 4, false, store_sqlite.ViewGenerationFailed)
	}
	for i := range newerReadyCount {
		seedBacklogTestGeneration(t, pageStore, fmt.Sprintf("new-ready-%04d", i), 0, 0, 0, 0, false, store_sqlite.ViewGenerationReady)
	}

	pageLC := newGenerationRetirementLifecycle(pageStore, now)
	backlog520, err := pageLC.RetirementBacklog(ctx)
	require.NoError(t, err)
	require.Equal(t, olderDebtCount, backlog520.Generations, "older debt past row 512 must not be dropped")
	require.Equal(t, int64(olderDebtCount*3), backlog520.Nodes)
	require.Equal(t, int64(olderDebtCount*4), backlog520.Edges)

	health520, err := pageLC.ViewsHealth(ctx)
	require.NoError(t, err)
	require.Equal(t, newerReadyCount, health520.Generations[string(store_sqlite.ViewGenerationReady)])
	require.Equal(t, olderDebtCount, health520.Generations[string(store_sqlite.ViewGenerationFailed)])
	require.NotNil(t, health520.RetirementBacklog)
	require.Equal(t, olderDebtCount, health520.RetirementBacklog.Generations)

	clampedRows, err := listAllViewGenerationsPaged(ctx, pageStore.Catalog(), 1024)
	require.NoError(t, err)
	require.Len(t, clampedRows, olderDebtCount+newerReadyCount)

	// Exact-page-multiple case where lowest ID was retired (min(id) > 1).
	exactPath := filepath.Join(t.TempDir(), "backlog-exact-page.sqlite")
	exactStore, err := store_sqlite.Open(exactPath)
	require.NoError(t, err)
	defer func() { _ = exactStore.Close() }()
	droppedFirst := seedBacklogTestGeneration(t, exactStore, "drop-first", 0, 0, 0, 0, false, store_sqlite.ViewGenerationFailed)
	require.NoError(t, exactStore.RetirePayloadGeneration(ctx, droppedFirst, nil))
	const smallPage = 4
	var wantIDs []int64
	for i := range smallPage {
		wantIDs = append(wantIDs, seedBacklogTestGeneration(t, exactStore, fmt.Sprintf("exact-%d", i), 0, 0, 0, 0, false, store_sqlite.ViewGenerationReady))
	}
	paged, err := listAllViewGenerationsPaged(ctx, exactStore.Catalog(), smallPage)
	require.NoError(t, err)
	require.Len(t, paged, smallPage)
	require.Greater(t, paged[len(paged)-1].GenerationID, int64(1))
	for i, row := range paged {
		require.Equal(t, wantIDs[len(wantIDs)-1-i], row.GenerationID)
	}
}

func BenchmarkViewsHealthRetirementBacklog(b *testing.B) {
	ctx := context.Background()
	now := time.Now()

	setup := func(b *testing.B, readyCount, debtCount int) (*store_sqlite.Store, *CheckoutLifecycle) {
		b.Helper()
		store, err := store_sqlite.Open(filepath.Join(b.TempDir(), fmt.Sprintf("bench-%d-%d.sqlite", readyCount, debtCount)))
		require.NoError(b, err)
		b.Cleanup(func() { _ = store.Close() })
		require.NoError(b, store.EnsureRowCounters(ctx))

		lc := newGenerationRetirementLifecycle(store, now)
		for i := range debtCount {
			id := seedBacklogTestGeneration(b, store, fmt.Sprintf("debt-%04d", i), 0, 0, 1, 1, false, store_sqlite.ViewGenerationFailed)
			lc.owed[id] = struct{}{}
		}
		for i := range readyCount {
			seedBacklogTestGeneration(b, store, fmt.Sprintf("ready-%04d", i), 0, 0, 0, 0, false, store_sqlite.ViewGenerationReady)
		}
		return store, lc
	}

	b.Run("idle_16_gens", func(b *testing.B) {
		_, lc := setup(b, 16, 0)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			health, err := lc.ViewsHealth(ctx)
			if err != nil {
				b.Fatalf("ViewsHealth: %v", err)
			}
			if health.RetirementBacklog != nil {
				b.Fatalf("expected nil backlog on idle store")
			}
		}
	})

	for _, debtCount := range []int{64, 600} {
		b.Run(fmt.Sprintf("backlog_%d_gens", debtCount), func(b *testing.B) {
			_, lc := setup(b, 8, debtCount)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				health, err := lc.ViewsHealth(ctx)
				if err != nil {
					b.Fatalf("ViewsHealth: %v", err)
				}
				if health.RetirementBacklog == nil || health.RetirementBacklog.Generations != debtCount {
					b.Fatalf("unexpected backlog: %+v", health.RetirementBacklog)
				}
			}
		})
	}

	for _, withPoll := range []bool{false, true} {
		name := "concurrent_rw_without_status_poll"
		if withPoll {
			name = "concurrent_rw_with_status_poll"
		}
		b.Run(name, func(b *testing.B) {
			store, lc := setup(b, 8, 64)
			seedID := "repo/bench.go::Live"
			require.NoError(b, store.AddBatchChecked([]*graph.Node{{
				ID: seedID, Kind: graph.KindFunction, Name: "Live", FilePath: "repo/bench.go", RepoPrefix: "repo",
			}}, nil))

			stopPoll := make(chan struct{})
			var pollWG sync.WaitGroup
			if withPoll {
				pollWG.Add(1)
				go func() {
					defer pollWG.Done()
					for {
						select {
						case <-stopPoll:
							return
						default:
							_, _ = lc.ViewsHealth(ctx)
						}
					}
				}()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if _, err := store.GetNodeKindsByIDsContext(ctx, []string{seedID}); err != nil {
					b.Fatalf("read: %v", err)
				}
				if i%16 == 0 {
					if err := store.SetFileMtime("repo", "repo/bench.go", int64(i+1)); err != nil {
						b.Fatalf("write: %v", err)
					}
				}
			}
			b.StopTimer()
			close(stopPoll)
			pollWG.Wait()
		})
	}
}
