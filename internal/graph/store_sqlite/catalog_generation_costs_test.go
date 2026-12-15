package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func seedCostTestGeneration(
	t testing.TB,
	store *Store,
	base PayloadGenerationRequest,
	layerID string,
	sourceBytes int64,
	nodeCount, edgeCount int,
	publish bool,
	finalState ViewGenerationState,
) int64 {
	t.Helper()
	ctx := context.Background()
	req := base
	req.LayerID = layerID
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
			id := fmt.Sprintf("repo/%s.go::Fn%04d", layerID, i)
			nodes[i] = &graph.Node{
				ID:          id,
				Kind:        graph.KindFunction,
				Name:        fmt.Sprintf("Fn%04d", i),
				QualName:    fmt.Sprintf("pkg/%s.Fn%04d", layerID, i),
				FilePath:    "repo/" + layerID + ".go",
				StartLine:   i*10 + 1,
				EndLine:     i*10 + 8,
				Language:    "go",
				RepoPrefix:  "repo",
				WorkspaceID: "ws",
				ProjectID:   "proj",
			}
		}
		edges := make([]*graph.Edge, edgeCount)
		for i := range edgeCount {
			fromIdx := i % max(nodeCount, 1)
			toIdx := (i + 1) % max(nodeCount, 1)
			edges[i] = &graph.Edge{
				From:     fmt.Sprintf("repo/%s.go::Fn%04d", layerID, fromIdx),
				To:       fmt.Sprintf("repo/%s.go::Fn%04d", layerID, toIdx),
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
		if finalState != "" && finalState != ViewGenerationReady {
			require.NoError(t, store.Catalog().SetViewGenerationState(ctx, genID, finalState, ViewGenerationReady))
		}
		return genID
	}
	if finalState != "" && finalState != ViewGenerationBuilding {
		require.NoError(t, store.Catalog().SetViewGenerationState(ctx, genID, finalState, ViewGenerationBuilding))
	}
	return genID
}

func TestRetainedLayerShapesParityAndPaging(t *testing.T) {
	store, req := payloadLifecycleRaceStore(t, "retained-shapes")
	stopStoreBackgroundReaders(store)
	ctx := t.Context()
	require.NoError(t, store.EnsureRowCounters(ctx))
	catalog := store.Catalog()
	base, err := catalog.CreateViewGeneration(ctx, ViewGeneration{
		OwnerKind: req.OwnerKind, GraphID: req.GraphID, GenerationKind: "dedicated", State: ViewGenerationReady,
	})
	require.NoError(t, err)
	req.BaseGenerationID = base
	commit := seedCostTestGeneration(t, store, req, "commit-layer", 4096, 3, 5, true, ViewGenerationReady)
	req.BaseGenerationID = commit
	req.GenerationKind = "dirty"
	dirty := seedCostTestGeneration(t, store, req, "dirty-layer", 1024, 2, 1, true, ViewGenerationSuperseded)

	// Neither the base nor the child is in the commit's page. Missing and
	// duplicate IDs must not create additional entries.
	ids := make([]int64, retirementShapesBatch+2)
	for i := range ids {
		ids[i] = dirty + 1 + int64(i)
	}
	ids[0], ids[1] = commit, commit
	ids[retirementShapesBatch], ids[retirementShapesBatch+1] = dirty, base
	retirement, err := catalog.RetirementCandidateShapes(ctx, ids)
	require.NoError(t, err)
	costs, err := catalog.GenerationPayloadCosts(ctx, ids)
	require.NoError(t, err)

	// Both projections must honor the bound reader pool.
	release := holdReaderPool(t, store.db)
	defer release()
	bg, cancel := context.WithTimeout(graph.WithBackgroundReadPool(ctx), 5*time.Second)
	defer cancel()
	bound := graph.BindReadContext(store, bg).(*Store).Catalog()
	plain, err := bound.RetainedLayerSnapshot(bg, nil, ids, false)
	require.NoError(t, err)
	priced, err := bound.RetainedLayerSnapshot(bg, nil, ids, true)
	require.NoError(t, err)
	require.Len(t, plain.Layers, 3)
	require.Len(t, priced.Layers, 3)
	for _, id := range []int64{base, commit, dirty} {
		want := retirement[id]
		require.Equal(t, RetainedLayerShape{State: want.State, HasChildren: want.HasChildren}, plain.Layers[id])
		require.Equal(t, want.State, priced.Layers[id].State)
		require.Equal(t, want.HasChildren, priced.Layers[id].HasChildren)
		require.Equal(t, costs.Costs[id], priced.Layers[id].Cost)
	}
	require.Equal(t, EstimateIndexedPayloadBytes(3, 5), priced.Layers[commit].Cost.IndexedBytesEstimate)
	require.True(t, priced.Layers[commit].HasChildren)
	require.False(t, priced.Layers[dirty].HasChildren)
	require.Equal(t, req.OwnerKind, priced.Layers[commit].OwnerKind)
	require.Equal(t, "commit", priced.Layers[commit].GenerationKind)
	require.Equal(t, base, priced.Layers[commit].BaseGenerationID)
	require.Equal(t, "dedicated", priced.Layers[commit].BaseGenerationKind)
	require.Equal(t, commit, priced.Layers[dirty].BaseGenerationID)
	require.Equal(t, "commit", priced.Layers[dirty].BaseGenerationKind)
	require.Equal(t, req.CheckoutID, priced.Layers[dirty].CheckoutID)
	require.Equal(t, "dirty-layer", priced.Layers[dirty].LayerID)
	require.Empty(t, priced.Layers[base].CheckoutID)
	require.Empty(t, priced.Layers[base].LayerID)
	require.Zero(t, priced.Layers[base].BaseGenerationID)
	require.Empty(t, priced.Layers[base].BaseGenerationKind)
	require.Equal(t, PayloadCostKnown, priced.Layers[base].Cost.Accounting)
	require.Zero(t, priced.Layers[base].Cost.IndexedBytesEstimate)
}

func TestRetainedLayerPointReadsHonorBoundPool(t *testing.T) {
	store, req := payloadLifecycleRaceStore(t, "retained-point-reads")
	stopStoreBackgroundReaders(store)
	cat := store.Catalog()
	const family = "retained-point-family"
	require.NoError(t, cat.UpsertRepositoryFamily(t.Context(), RepositoryFamily{FamilyID: family, CommonDirIdentity: "common", State: "ready"}))
	require.NoError(t, cat.UpsertCheckout(t.Context(), Checkout{
		CheckoutID: req.CheckoutID, FamilyID: family, Incarnation: "first", State: CheckoutStateReady,
		DesiredMode: CheckoutModeAutomatic, EffectiveMode: CheckoutModeAutomatic,
	}))
	parent := seedCostTestGeneration(t, store, req, "gap", 100, 2, 1, true, ViewGenerationReady)
	req.BaseGenerationID = parent
	tip := seedCostTestGeneration(t, store, req, "tip", 100, 2, 1, true, ViewGenerationReady)
	for _, tc := range []struct {
		name       string
		held       *sql.DB
		background bool
	}{
		{"interactive occupied", store.db, true},
		{"background occupied", store.backgroundDB, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := holdReaderPool(t, tc.held)
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			reader := cat
			if tc.background {
				reader = store.WithReadContext(graph.WithBackgroundReadPool(ctx)).Catalog()
			}
			snapshot, err := reader.RetainedLayerSnapshot(ctx, nil, []int64{tip}, true)
			require.NoError(t, err)
			require.NotContains(t, snapshot.Layers, parent)
			row, found, err := reader.GetViewGeneration(ctx, snapshot.Layers[tip].BaseGenerationID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, parent, row.GenerationID)
			checkout, found, err := reader.GetCheckout(ctx, row.CheckoutID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, family, checkout.FamilyID)
		})
	}
}

func TestRetainedLayerShapesUnknownCounters(t *testing.T) {
	store, req := payloadLifecycleRaceStore(t, "retained-counters")
	stopStoreBackgroundReaders(store)
	ctx := t.Context()
	require.NoError(t, store.EnsureRowCounters(ctx))
	catalog := store.Catalog()
	base := seedListedGeneration(t, store, req, req.GraphID, "base")
	req.BaseGenerationID = base
	layer := seedCostTestGeneration(t, store, req, "layer", 2048, 3, 4, true, ViewGenerationReady)
	ids := []int64{base, layer}

	// Unseeded counters cannot price even a physically present counter row.
	store.rowCountersReady.Store(false)
	unseeded, err := catalog.RetainedLayerSnapshot(ctx, nil, ids, true)
	require.NoError(t, err)
	require.Equal(t, PayloadCostUnknown, unseeded.Layers[base].Cost.Accounting)
	require.Equal(t, PayloadCostUnknown, unseeded.Layers[layer].Cost.Accounting)
	require.Equal(t, int64(2048), unseeded.Layers[layer].Cost.SourceBytes)
	require.Zero(t, unseeded.Layers[layer].Cost.IndexedBytesEstimate)
	store.rowCountersReady.Store(true)

	_, err = store.writerDB.ExecContext(ctx, `UPDATE `+rowCountsTable+` SET nodes = ? WHERE view_gen = ?`, int64(math.MaxInt64), layer)
	require.NoError(t, err)
	saturated, err := catalog.RetainedLayerSnapshot(ctx, nil, []int64{layer}, true)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), saturated.Layers[layer].Cost.IndexedBytesEstimate)

	_, err = store.writerDB.ExecContext(ctx, `UPDATE `+rowCountsTable+` SET edges = -1 WHERE view_gen = ?`, layer)
	require.NoError(t, err)
	partial, err := catalog.GenerationPayloadCosts(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, PayloadCostPartial, partial.Accounting)
	priced, err := catalog.RetainedLayerSnapshot(ctx, nil, ids, true)
	require.NoError(t, err)
	require.Equal(t, partial.Costs[base], priced.Layers[base].Cost)
	require.Equal(t, partial.Costs[layer], priced.Layers[layer].Cost)
	require.Equal(t, unseeded.Layers[layer].Cost, priced.Layers[layer].Cost)

	_, err = store.writerDB.ExecContext(ctx, `DROP TABLE `+rowCountsTable)
	require.NoError(t, err)
	plain, err := catalog.RetainedLayerSnapshot(ctx, nil, ids, false)
	require.NoError(t, err)
	require.True(t, plain.Layers[base].HasChildren)
	require.True(t, store.RowCountersReady(), "unpriced lookups must not probe counters")
	fallback, err := catalog.RetainedLayerSnapshot(ctx, nil, ids, true)
	require.NoError(t, err)
	require.False(t, store.RowCountersReady())
	require.Equal(t, unseeded, fallback)
}

func TestGenerationPayloadCostsShapesAndStates(t *testing.T) {
	store, req := payloadLifecycleRaceStore(t, "gen-costs-shapes")
	ctx := context.Background()
	require.NoError(t, store.EnsureRowCounters(ctx))
	catalog := store.Catalog()

	// Saturating estimate boundary checks.
	require.Equal(t, int64(0), EstimateIndexedPayloadBytes(-5, -9))
	require.Equal(t, int64(3)*IndexedEdgeCostBytes, EstimateIndexedPayloadBytes(-10, 3))
	require.Equal(t, int64(4)*IndexedNodeCostBytes, EstimateIndexedPayloadBytes(4, -2))
	require.Equal(t, int64(math.MaxInt64), EstimateIndexedPayloadBytes(math.MaxInt64, 1))
	require.Equal(t, int64(math.MaxInt64), EstimateIndexedPayloadBytes(1, math.MaxInt64))

	// Empty input makes zero SQL work and reports known.
	emptyBatch, err := catalog.GenerationPayloadCosts(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, emptyBatch.Costs)
	require.Equal(t, 0, emptyBatch.Missing)
	require.Equal(t, PayloadCostKnown, emptyBatch.Accounting)

	// Invalid IDs are rejected.
	for _, badID := range []int64{0, -1, -42} {
		_, err := catalog.GenerationPayloadCosts(ctx, []int64{1, badID})
		require.ErrorIs(t, err, ErrCatalogInvalidValue)
	}

	// Equal source bytes with different indexed payload.
	const sameSourceBytes int64 = 4096
	pubSmall := seedCostTestGeneration(t, store, req, "pub-small", sameSourceBytes, 2, 1, true, ViewGenerationSuperseded)
	pubDense := seedCostTestGeneration(t, store, req, "pub-dense", sameSourceBytes, 14, 24, true, ViewGenerationSuperseded)

	// Never-published failed build with substantial indexed payload (storage_bytes = 0).
	failedBuild := seedCostTestGeneration(t, store, req, "failed-nonempty", 0, 10, 18, false, ViewGenerationFailed)

	// Empty reservation (known 0 nodes, 0 edges).
	emptyGen := seedCostTestGeneration(t, store, req, "empty-reservation", 0, 0, 0, false, ViewGenerationFailed)

	// Partially retired build: advance through quantum deletions (edges first, then nodes).
	const partNodes = 24
	const partEdges = 28
	partGen := seedCostTestGeneration(t, store, req, "part-retiring", 2048, partNodes, partEdges, true, ViewGenerationSuperseded)

	beforeBatch, err := catalog.GenerationPayloadCosts(ctx, []int64{partGen})
	require.NoError(t, err)
	beforeCost := beforeBatch.Costs[partGen]
	require.Equal(t, int64(partNodes), beforeCost.Nodes)
	require.Equal(t, int64(partEdges), beforeCost.Edges)

	// Step quanta until edges shrink while nodes remain, then until nodes also shrink.
	sawEdgeShrink := false
	sawNodeShrink := false
	for range 64 {
		_, qErr := store.RetirePayloadGenerationQuantum(ctx, partGen, nil)
		require.ErrorIs(t, qErr, ErrPayloadSweepBudgetExhausted, "generation must remain mid-retirement during partial checks")
		curBatch, err := catalog.GenerationPayloadCosts(ctx, []int64{partGen})
		require.NoError(t, err)
		cur := curBatch.Costs[partGen]
		require.Equal(t, ViewGenerationRetiring, cur.State)
		if cur.Edges < beforeCost.Edges && cur.Nodes == beforeCost.Nodes {
			sawEdgeShrink = true
			require.Less(t, cur.IndexedBytesEstimate, beforeCost.IndexedBytesEstimate)
		}
		if cur.Nodes < beforeCost.Nodes && cur.Nodes > 0 {
			sawNodeShrink = true
			require.Less(t, cur.IndexedBytesEstimate, EstimateIndexedPayloadBytes(beforeCost.Nodes, cur.Edges))
			break
		}
	}
	require.True(t, sawEdgeShrink, "expected partial retirement to shrink edges before nodes")
	require.True(t, sawNodeShrink, "expected partial retirement to shrink nodes while still retiring")

	// Retired / missing ID.
	retiredGen := seedCostTestGeneration(t, store, req, "fully-retired", 0, 1, 0, false, ViewGenerationFailed)
	require.NoError(t, store.RetirePayloadGeneration(ctx, retiredGen, nil))

	// Query all shapes together with duplicate IDs to verify deduplication and Missing count.
	ids := []int64{pubDense, pubSmall, failedBuild, emptyGen, partGen, retiredGen, pubSmall, failedBuild}
	batch, err := catalog.GenerationPayloadCosts(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, PayloadCostKnown, batch.Accounting)
	require.Equal(t, 5, batch.Known)
	require.Equal(t, 0, batch.Unknown)
	require.Equal(t, 1, batch.Missing)
	require.Len(t, batch.Costs, 5)
	_, hasRetired := batch.Costs[retiredGen]
	require.False(t, hasRetired)

	smallCost := batch.Costs[pubSmall]
	denseCost := batch.Costs[pubDense]
	require.Equal(t, sameSourceBytes, smallCost.SourceBytes)
	require.Equal(t, sameSourceBytes, denseCost.SourceBytes)
	require.Equal(t, int64(2), smallCost.Nodes)
	require.Equal(t, int64(1), smallCost.Edges)
	require.Equal(t, int64(14), denseCost.Nodes)
	require.Equal(t, int64(24), denseCost.Edges)
	require.Greater(t, denseCost.IndexedBytesEstimate, smallCost.IndexedBytesEstimate)
	require.Equal(t, EstimateIndexedPayloadBytes(14, 24), denseCost.IndexedBytesEstimate)

	failedCost := batch.Costs[failedBuild]
	require.Equal(t, ViewGenerationFailed, failedCost.State)
	require.Equal(t, int64(0), failedCost.SourceBytes)
	require.Equal(t, PayloadCostKnown, failedCost.Accounting)
	require.Equal(t, int64(10), failedCost.Nodes)
	require.Equal(t, int64(18), failedCost.Edges)
	require.Equal(t, EstimateIndexedPayloadBytes(10, 18), failedCost.IndexedBytesEstimate)

	emptyCost := batch.Costs[emptyGen]
	require.Equal(t, PayloadCostKnown, emptyCost.Accounting)
	require.Equal(t, int64(0), emptyCost.Nodes)
	require.Equal(t, int64(0), emptyCost.Edges)
	require.Equal(t, int64(0), emptyCost.IndexedBytesEstimate)

	partCost := batch.Costs[partGen]
	require.Equal(t, ViewGenerationRetiring, partCost.State)
	require.Equal(t, PayloadCostKnown, partCost.Accounting)
	require.Less(t, partCost.Nodes, int64(partNodes))
	require.Zero(t, partCost.Edges)
	require.Positive(t, partCost.Nodes)
	require.Equal(t, EstimateIndexedPayloadBytes(partCost.Nodes, partCost.Edges), partCost.IndexedBytesEstimate)
}

func TestGenerationPayloadCostsUnknownPartialAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gen-costs-restart.sqlite")
	store, err := Open(path)
	require.NoError(t, err)
	stopStoreBackgroundReaders(store)

	ctx := context.Background()
	req := PayloadGenerationRequest{
		OwnerKind:      "dedicated_graph",
		GraphID:        "graph-restart",
		CheckoutID:     "checkout-restart",
		GenerationKind: "commit",
		TreeOID:        "tree-restart",
		CreatedAt:      time.Now().Unix(),
	}

	// Before EnsureRowCounters: RowCountersReady() is false -> explicit unknown, never zero.
	store.rowCountersReady.Store(false)
	g1 := seedCostTestGeneration(t, store, req, "g1", 1024, 5, 7, true, ViewGenerationSuperseded)
	g2 := seedCostTestGeneration(t, store, req, "g2", 0, 9, 13, false, ViewGenerationFailed)

	unknownBatch, err := store.Catalog().GenerationPayloadCosts(ctx, []int64{g1, g2})
	require.NoError(t, err)
	require.Equal(t, PayloadCostUnknown, unknownBatch.Accounting)
	require.Equal(t, 0, unknownBatch.Known)
	require.Equal(t, 2, unknownBatch.Unknown)
	require.Equal(t, int64(1024), unknownBatch.Costs[g1].SourceBytes)
	require.Equal(t, PayloadCostUnknown, unknownBatch.Costs[g1].Accounting)
	require.Equal(t, int64(0), unknownBatch.Costs[g1].IndexedBytesEstimate)
	require.Equal(t, PayloadCostUnknown, unknownBatch.Costs[g2].Accounting)

	// After EnsureRowCounters: exact counts are known.
	require.NoError(t, store.EnsureRowCounters(ctx))
	knownBatch, err := store.Catalog().GenerationPayloadCosts(ctx, []int64{g1, g2})
	require.NoError(t, err)
	require.Equal(t, PayloadCostKnown, knownBatch.Accounting)
	require.Equal(t, int64(5), knownBatch.Costs[g1].Nodes)
	require.Equal(t, int64(7), knownBatch.Costs[g1].Edges)
	require.Equal(t, int64(9), knownBatch.Costs[g2].Nodes)
	require.Equal(t, int64(13), knownBatch.Costs[g2].Edges)

	// Negative drifted counter row produces partial batch accounting.
	store.writeMu.Lock()
	txNeg, err := store.beginWrite()
	require.NoError(t, err)
	_, err = txNeg.ExecContext(ctx, `UPDATE `+rowCountsTable+` SET nodes = -1 WHERE view_gen = ?`, g2)
	require.NoError(t, err)
	require.NoError(t, txNeg.Commit())
	store.writeMu.Unlock()
	partialBatch, err := store.Catalog().GenerationPayloadCosts(ctx, []int64{g1, g2})
	require.NoError(t, err)
	require.Equal(t, PayloadCostPartial, partialBatch.Accounting)
	require.Equal(t, 1, partialBatch.Known)
	require.Equal(t, 1, partialBatch.Unknown)
	require.Equal(t, PayloadCostKnown, partialBatch.Costs[g1].Accounting)
	require.Equal(t, PayloadCostUnknown, partialBatch.Costs[g2].Accounting)
	require.Zero(t, partialBatch.Costs[g2].Nodes)
	require.Zero(t, partialBatch.Costs[g2].Edges)
	require.Zero(t, partialBatch.Costs[g2].IndexedBytesEstimate)

	// Repair counter back to exact before restart test.
	store.writeMu.Lock()
	txFix, err := store.beginWrite()
	require.NoError(t, err)
	_, err = txFix.ExecContext(ctx, `UPDATE `+rowCountsTable+` SET nodes = 9 WHERE view_gen = ?`, g2)
	require.NoError(t, err)
	require.NoError(t, txFix.Commit())
	store.writeMu.Unlock()
	require.NoError(t, store.Close())

	// Reopen simulates daemon restart: unknown before EnsureRowCounters, exact persisted counts after.
	reopened, err := Open(path)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	stopStoreBackgroundReaders(reopened)
	reopened.rowCountersReady.Store(false)

	preSeedBatch, err := reopened.Catalog().GenerationPayloadCosts(ctx, []int64{g1, g2})
	require.NoError(t, err)
	require.Equal(t, PayloadCostUnknown, preSeedBatch.Accounting)
	require.Equal(t, 2, preSeedBatch.Unknown)

	require.NoError(t, reopened.EnsureRowCounters(ctx))
	postSeedBatch, err := reopened.Catalog().GenerationPayloadCosts(ctx, []int64{g1, g2})
	require.NoError(t, err)
	require.Equal(t, PayloadCostKnown, postSeedBatch.Accounting)
	require.Equal(t, int64(5), postSeedBatch.Costs[g1].Nodes)
	require.Equal(t, int64(7), postSeedBatch.Costs[g1].Edges)
	require.Equal(t, int64(9), postSeedBatch.Costs[g2].Nodes)
	require.Equal(t, int64(13), postSeedBatch.Costs[g2].Edges)
	require.Equal(t, EstimateIndexedPayloadBytes(9, 13), postSeedBatch.Costs[g2].IndexedBytesEstimate)
}

func TestGenerationPayloadCostsMultiBatchAndConcurrentReadPool(t *testing.T) {
	store, req := payloadLifecycleRaceStore(t, "gen-costs-batch")
	stopStoreBackgroundReaders(store)
	ctx := context.Background()
	require.NoError(t, store.AddBatchChecked([]*graph.Node{{
		ID: "repo/sentinel.go::Sentinel", Kind: graph.KindFunction, Name: "Sentinel",
		RepoPrefix: "repo", FilePath: "repo/sentinel.go",
	}}, nil))
	require.NoError(t, store.EnsureRowCounters(ctx))

	const totalGens = 650
	ids := make([]int64, 0, totalGens)
	for i := range totalGens {
		genID := seedListedGeneration(t, store, req, req.GraphID, fmt.Sprintf("gen-%04d", i))
		ids = append(ids, genID)
	}
	// Seed row counter rows in one transaction so 650 generations test multi-chunk lookup quickly.
	store.writeMu.Lock()
	tx, err := store.beginWrite()
	require.NoError(t, err)
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO `+rowCountsTable+`(view_gen, nodes, edges) VALUES (?, ?, ?)`)
	require.NoError(t, err)
	for i, id := range ids {
		_, err := stmt.ExecContext(ctx, id, int64(i+1), int64((i+1)*2))
		require.NoError(t, err)
	}
	require.NoError(t, stmt.Close())
	require.NoError(t, tx.Commit())
	store.writeMu.Unlock()

	batch, err := store.Catalog().GenerationPayloadCosts(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, PayloadCostKnown, batch.Accounting)
	require.Equal(t, totalGens, batch.Known)
	require.Equal(t, 0, batch.Missing)
	require.Len(t, batch.Costs, totalGens)
	require.Equal(t, int64(totalGens), batch.Costs[ids[totalGens-1]].Nodes)
	require.Equal(t, int64(totalGens*2), batch.Costs[ids[totalGens-1]].Edges)

	// Cancelled context aborts cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.Catalog().GenerationPayloadCosts(canceledCtx, ids)
	require.ErrorIs(t, err, context.Canceled)

	// Concurrent readers across both pools succeed cleanly.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			rctx := ctx
			if worker%2 == 0 {
				rctx = graph.WithBackgroundReadPool(ctx)
			}
			bound := graph.BindReadContext(store, rctx).(*Store).Catalog()
			got, gErr := bound.GenerationPayloadCosts(rctx, ids)
			if gErr != nil {
				errs <- gErr
				return
			}
			if len(got.Costs) != totalGens {
				errs <- fmt.Errorf("worker %d got %d costs, want %d", worker, len(got.Costs), totalGens)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for gErr := range errs {
		require.NoError(t, gErr)
	}

	// Explicit pool routing check: background-bound lookup progresses while interactive pool is held,
	// and queues/cancels when backgroundDB is held (and vice versa).
	for _, tc := range []struct {
		name       string
		held       *sql.DB
		background bool
		wantQueue  bool
	}{
		{name: "background cost lookup progresses with interactive held", held: store.db, background: true},
		{name: "background cost lookup cancels with background held", held: store.backgroundDB, background: true, wantQueue: true},
		{name: "interactive cost lookup progresses with background held", held: store.backgroundDB},
		{name: "interactive cost lookup cancels with interactive held", held: store.db, wantQueue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := holdReaderPool(t, tc.held)
			before := tc.held.Stats().WaitCount
			qctx, qcancel := context.WithTimeout(t.Context(), 5*time.Second)
			if tc.background {
				qctx = graph.WithBackgroundReadPool(qctx)
			}
			bound := graph.BindReadContext(store, qctx).(*Store).Catalog()
			type res struct {
				batch GenerationPayloadCostBatch
				err   error
			}
			done := make(chan res, 1)
			go func() {
				b, gErr := bound.GenerationPayloadCosts(qctx, ids[:10])
				done <- res{batch: b, err: gErr}
				close(done)
			}()
			defer func() {
				qcancel()
				release()
				for range done {
				}
			}()

			waitForCondition(t, "cost lookup completion or physical pool queue", func() bool {
				return len(done) != 0 || tc.held.Stats().WaitCount > before
			})
			queued := tc.held.Stats().WaitCount > before
			require.Equal(t, tc.wantQueue, queued)
			if queued {
				qcancel()
				got := <-done
				require.ErrorIs(t, got.err, context.Canceled)
			} else {
				got := <-done
				require.NoError(t, got.err)
				require.Len(t, got.batch.Costs, 10)
			}
		})
	}
}

func liveSQLiteBytes(t testing.TB, store *Store) int64 {
	t.Helper()
	var pageCount, freelistCount, pageSize int64
	require.NoError(t, store.db.QueryRow(`PRAGMA page_count`).Scan(&pageCount))
	require.NoError(t, store.db.QueryRow(`PRAGMA freelist_count`).Scan(&freelistCount))
	require.NoError(t, store.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize))
	return (pageCount - freelistCount) * pageSize
}

func TestGenerationPayloadCostWeightCalibration(t *testing.T) {
	store, req := payloadLifecycleRaceStore(t, "gen-costs-calibration")
	stopStoreBackgroundReaders(store)
	ctx := context.Background()
	require.NoError(t, store.EnsureRowCounters(ctx))

	const (
		gens         = 3
		nodesPerGen  = 600
		edgesPerGen  = 1200
		totalNodes   = gens * nodesPerGen
		totalEdges   = gens * edgesPerGen
		minSanityMul = 0.20
		maxSanityMul = 5.00
	)

	// Open generation handles and warm schema tables first so initial page overhead is amortized.
	genHandles := make([]*Store, gens)
	genIDs := make([]int64, gens)
	for g := range gens {
		r := req
		r.LayerID = fmt.Sprintf("cal-gen-%d", g)
		id, h, err := store.BeginPayloadGeneration(ctx, r)
		require.NoError(t, err)
		genIDs[g] = id
		genHandles[g] = h
		t.Cleanup(func() { _ = h.Close() })
	}

	// Phase 1: insert realistic nodes across all 3 generations and measure live page delta.
	beforeNodes := liveSQLiteBytes(t, store)
	for g := range gens {
		nodes := make([]*graph.Node, nodesPerGen)
		for i := range nodesPerGen {
			file := fmt.Sprintf("repo/internal/service/module_%02d/handler_%02d.go", g, i%25)
			name := fmt.Sprintf("HandleAccountTransferBatch_%04d", i)
			qual := fmt.Sprintf("github.com/example/monorepo/internal/service/module_%02d.%s", g, name)
			nodes[i] = &graph.Node{
				ID:          fmt.Sprintf("%s::%s", file, name),
				Kind:        graph.KindMethod,
				Name:        name,
				QualName:    qual,
				FilePath:    file,
				StartLine:   i*15 + 1,
				EndLine:     i*15 + 14,
				StartColumn: 1,
				EndColumn:   42,
				Language:    "go",
				RepoPrefix:  "repo",
				WorkspaceID: "workspace-main",
				ProjectID:   "service-api",
				Meta: map[string]any{
					"signature":  fmt.Sprintf("func (s *TransferService) %s(ctx context.Context, req *TransferRequest) (*TransferResponse, error)", name),
					"doc":        "Validates idempotency keys, checks account balances, and commits ledger entries.",
					"visibility": "public",
					"receiver":   "*TransferService",
				},
			}
		}
		require.NoError(t, genHandles[g].AddBatchChecked(nodes, nil))
	}
	afterNodes := liveSQLiteBytes(t, store)
	nodeDelta := afterNodes - beforeNodes
	require.Positive(t, nodeDelta)
	measuredBytesPerNode := float64(nodeDelta) / float64(totalNodes)

	// Phase 2: insert realistic edges across the same 3 generations and measure live page delta.
	for g := range gens {
		edges := make([]*graph.Edge, edgesPerGen)
		for i := range edgesPerGen {
			fromIdx := i % nodesPerGen
			toIdx := (i*7 + 3) % nodesPerGen
			fromFile := fmt.Sprintf("repo/internal/service/module_%02d/handler_%02d.go", g, fromIdx%25)
			toFile := fmt.Sprintf("repo/internal/service/module_%02d/handler_%02d.go", g, toIdx%25)
			edges[i] = &graph.Edge{
				From:       fmt.Sprintf("%s::HandleAccountTransferBatch_%04d", fromFile, fromIdx),
				To:         fmt.Sprintf("%s::HandleAccountTransferBatch_%04d", toFile, toIdx),
				Kind:       graph.EdgeCalls,
				FilePath:   fromFile,
				Line:       fromIdx*15 + (i % 10) + 2,
				Confidence: 0.95,
				Origin:     "ast",
				Tier:       "ast",
			}
		}
		require.NoError(t, genHandles[g].AddBatchChecked(nil, edges))
	}
	afterEdges := liveSQLiteBytes(t, store)
	edgeDelta := afterEdges - afterNodes
	require.Positive(t, edgeDelta)
	measuredBytesPerEdge := float64(edgeDelta) / float64(totalEdges)

	t.Logf("calibration fixture (%d gens, %d nodes, %d edges): measured %.1f B/node (constant=%d, ratio=%.2fx), %.1f B/edge (constant=%d, ratio=%.2fx)",
		gens, totalNodes, totalEdges,
		measuredBytesPerNode, IndexedNodeCostBytes, float64(IndexedNodeCostBytes)/measuredBytesPerNode,
		measuredBytesPerEdge, IndexedEdgeCostBytes, float64(IndexedEdgeCostBytes)/measuredBytesPerEdge)

	nodeRatio := float64(IndexedNodeCostBytes) / measuredBytesPerNode
	edgeRatio := float64(IndexedEdgeCostBytes) / measuredBytesPerEdge
	require.GreaterOrEqual(t, nodeRatio, minSanityMul, "IndexedNodeCostBytes=%d is too low vs measured %.1f B/node", IndexedNodeCostBytes, measuredBytesPerNode)
	require.LessOrEqual(t, nodeRatio, maxSanityMul, "IndexedNodeCostBytes=%d is too high vs measured %.1f B/node", IndexedNodeCostBytes, measuredBytesPerNode)
	require.GreaterOrEqual(t, edgeRatio, minSanityMul, "IndexedEdgeCostBytes=%d is too low vs measured %.1f B/edge", IndexedEdgeCostBytes, measuredBytesPerEdge)
	require.LessOrEqual(t, edgeRatio, maxSanityMul, "IndexedEdgeCostBytes=%d is too high vs measured %.1f B/edge", IndexedEdgeCostBytes, measuredBytesPerEdge)
}

func BenchmarkGenerationPayloadCosts(b *testing.B) {
	store, req := payloadLifecycleRaceStore(b, "gen-costs-bench")
	stopStoreBackgroundReaders(store)
	ctx := context.Background()
	require.NoError(b, store.EnsureRowCounters(ctx))

	const maxGens = 600
	ids := make([]int64, 0, maxGens)
	for i := range maxGens {
		ids = append(ids, seedListedGeneration(b, store, req, req.GraphID, fmt.Sprintf("bench-%04d", i)))
	}
	store.writeMu.Lock()
	tx, err := store.beginWrite()
	require.NoError(b, err)
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO `+rowCountsTable+`(view_gen, nodes, edges) VALUES (?, ?, ?)`)
	require.NoError(b, err)
	for i, id := range ids {
		_, err := stmt.ExecContext(ctx, id, int64(100+i), int64(250+i*2))
		require.NoError(b, err)
	}
	require.NoError(b, stmt.Close())
	require.NoError(b, tx.Commit())
	store.writeMu.Unlock()

	catalog := store.Catalog()
	for _, n := range []int{1, 64, 600} {
		subset := ids[:n]
		b.Run(fmt.Sprintf("ids=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				batch, err := catalog.GenerationPayloadCosts(ctx, subset)
				if err != nil {
					b.Fatalf("GenerationPayloadCosts: %v", err)
				}
				if len(batch.Costs) != n {
					b.Fatalf("got %d costs, want %d", len(batch.Costs), n)
				}
			}
		})
	}
}
