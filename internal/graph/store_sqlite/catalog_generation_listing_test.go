package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// payloadLifecycleRaceStore opens a fresh store and returns a seed
// PayloadGenerationRequest keyed by suffix. Shared by the catalog listing
// and route-batch tests.
func payloadLifecycleRaceStore(t testing.TB, suffix string) (*Store, PayloadGenerationRequest) {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), suffix+".sqlite"))
	if err != nil {
		t.Fatalf("open payload lifecycle store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, PayloadGenerationRequest{
		OwnerKind:      "dedicated_graph",
		GraphID:        "graph-" + suffix,
		LayerID:        "layer-" + suffix,
		CheckoutID:     "checkout-" + suffix,
		GenerationKind: "commit",
		TreeOID:        "tree-" + suffix,
		CreatedAt:      time.Now().Unix(),
	}
}

func seedListedGeneration(
	t testing.TB,
	store *Store,
	base PayloadGenerationRequest,
	graphID, layerID string,
) int64 {
	t.Helper()
	base.GraphID = graphID
	base.LayerID = layerID
	generationID, handle, adopted, err := store.BeginPayloadGenerationWithStatus(context.Background(), base)
	if err != nil {
		t.Fatalf("begin listed generation %s: %v", layerID, err)
	}
	if adopted {
		t.Fatalf("listed generation %s unexpectedly adopted generation %d", layerID, generationID)
	}
	if handle != nil {
		_ = handle.Close()
	}
	if err := store.Catalog().SetViewGenerationState(
		context.Background(), generationID, ViewGenerationReady, ViewGenerationBuilding,
	); err != nil {
		t.Fatalf("mark listed generation %s ready: %v", layerID, err)
	}
	return generationID
}

func TestListViewGenerationsBeforeCursorIsExclusiveWithMissingGraph(t *testing.T) {
	store, request := payloadLifecycleRaceStore(t, "catalog-cursor")
	ctx := context.Background()
	catalog := store.Catalog()
	const (
		familyID       = "family-catalog-cursor"
		healthyGraphID = "graph-catalog-cursor-healthy"
		missingGraphID = "graph-catalog-cursor-missing"
	)
	if err := catalog.UpsertRepositoryFamily(ctx, RepositoryFamily{
		FamilyID:          familyID,
		CommonDirIdentity: "common-catalog-cursor",
		State:             "ready",
	}); err != nil {
		t.Fatalf("upsert family: %v", err)
	}
	if err := catalog.UpsertDedicatedGraph(ctx, DedicatedGraph{
		GraphID:    healthyGraphID,
		RepoPrefix: "repo-catalog-cursor",
		FamilyID:   familyID,
		State:      "ready",
	}); err != nil {
		t.Fatalf("upsert healthy graph: %v", err)
	}

	oldMissing := seedListedGeneration(t, store, request, missingGraphID, "missing-old")
	healthy := seedListedGeneration(t, store, request, healthyGraphID, "healthy-middle")
	newMissing := seedListedGeneration(t, store, request, missingGraphID, "missing-new")

	page, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:       []ViewGenerationState{ViewGenerationReady},
		MissingGraph: true,
		Limit:        1,
	})
	if err != nil {
		t.Fatalf("first missing-graph page: %v", err)
	}
	if len(page) != 1 || page[0].GenerationID != newMissing {
		t.Fatalf("first missing-graph page = %+v, want generation %d", page, newMissing)
	}
	page, err = catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:             []ViewGenerationState{ViewGenerationReady},
		MissingGraph:       true,
		BeforeGenerationID: newMissing,
		Limit:              1,
	})
	if err != nil {
		t.Fatalf("second missing-graph page: %v", err)
	}
	if len(page) != 1 || page[0].GenerationID != oldMissing {
		t.Fatalf("second missing-graph page = %+v, want generation %d (healthy %d excluded)", page, oldMissing, healthy)
	}
	page, err = catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:             []ViewGenerationState{ViewGenerationReady},
		MissingGraph:       true,
		BeforeGenerationID: oldMissing,
		Limit:              1,
	})
	if err != nil {
		t.Fatalf("terminal missing-graph page: %v", err)
	}
	if len(page) != 0 {
		t.Fatalf("exclusive cursor repeated/skipped past terminal generation: %+v", page)
	}
	if _, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{BeforeGenerationID: -1}); !errors.Is(err, ErrCatalogInvalidValue) {
		t.Fatalf("negative cursor error = %v, want ErrCatalogInvalidValue", err)
	}
}

func TestListViewGenerationsByKindAndTree(t *testing.T) {
	store, _ := payloadLifecycleRaceStore(t, "catalog-tree")
	ctx := context.Background()
	catalog := store.Catalog()
	create := func(kind, tree string) int64 {
		t.Helper()
		id, err := catalog.CreateViewGeneration(ctx, ViewGeneration{
			OwnerKind: "dedicated_graph", GraphID: "graph-tree", LayerID: "layer-" + kind + tree,
			GenerationKind: kind, TreeOID: tree, State: ViewGenerationBuilding,
		})
		require.NoError(t, err)
		return id
	}
	oldest := create("commit", "tree-a")
	create("commit", "tree-b")
	newest := create("commit", "tree-a")
	create("dirty", "tree-a")

	rows, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		GraphID: "graph-tree", GenerationKind: "commit", TreeOID: "tree-a", Limit: 2,
	})
	require.NoError(t, err)
	var got []int64
	for _, row := range rows {
		got = append(got, row.GenerationID)
	}
	require.Equal(t, []int64{newest, oldest}, got)
}

func TestRetirementDiscoveryListingUsesExplicitReaderPool(t *testing.T) {
	store, request := payloadLifecycleRaceStore(t, "retirement-pool")
	stopStoreBackgroundReaders(store)
	catalog := store.Catalog()
	const healthyGraph = "graph-retirement-pool-healthy"
	const missingGraph = "graph-retirement-pool-missing"
	const foregroundID = "repo/foreground.go::Sentinel"
	require.NoError(t, store.AddBatchChecked([]*graph.Node{{
		ID: foregroundID, Kind: graph.KindFunction, RepoPrefix: "repo", FilePath: "repo/foreground.go",
	}}, nil))
	require.NoError(t, catalog.UpsertRepositoryFamily(t.Context(), RepositoryFamily{
		FamilyID: "retirement-pool-family", CommonDirIdentity: "common-retirement-pool", State: "ready",
	}))
	require.NoError(t, catalog.UpsertDedicatedGraph(t.Context(), DedicatedGraph{
		GraphID: healthyGraph, FamilyID: "retirement-pool-family", RepoPrefix: "retirement-pool", State: "ready",
	}))
	oldMissing := seedListedGeneration(t, store, request, missingGraph, "missing-old")
	healthy := seedListedGeneration(t, store, request, healthyGraph, "healthy-middle")
	newMissing := seedListedGeneration(t, store, request, missingGraph, "missing-new")
	selected := store.AtGeneration(healthy)

	for _, tc := range []struct {
		name       string
		held       *sql.DB
		background bool
		wantQueue  bool
	}{
		{name: "bound discovery progresses with interactive held", held: store.db, background: true},
		{name: "bound discovery cancels with background held", held: store.backgroundDB, background: true, wantQueue: true},
		{name: "ordinary discovery progresses with background held", held: store.backgroundDB},
		{name: "ordinary discovery cancels with interactive held", held: store.db, wantQueue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := holdReaderPool(t, tc.held)
			before := tc.held.Stats().WaitCount
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			if tc.background {
				ctx = graph.WithBackgroundReadPool(ctx)
			}
			bound := graph.BindReadContext(selected, ctx).(*Store).Catalog()
			type result struct {
				ids   []int64
				pages int
				err   error
			}
			done := make(chan result, 1)
			go func() {
				got := result{}
				filter := ViewGenerationFilter{
					States: []ViewGenerationState{ViewGenerationReady}, MissingGraph: true, Limit: 1,
				}
				for range 3 {
					rows, err := bound.ListViewGenerations(ctx, filter)
					got.pages++
					if err != nil {
						got.err = err
						break
					}
					if len(rows) == 0 {
						break
					}
					for _, row := range rows {
						got.ids = append(got.ids, row.GenerationID)
					}
					filter.BeforeGenerationID = rows[len(rows)-1].GenerationID
				}
				done <- got
				close(done)
			}()
			defer func() {
				cancel()
				release()
				for range done {
				}
			}()

			if tc.held == store.backgroundDB {
				rows, err := store.GetNodeKindsByIDsContext(ctx, []string{foregroundID})
				require.NoError(t, err)
				require.Equal(t, graph.KindFunction, rows[foregroundID].Kind)
			}
			waitForCondition(t, "retirement catalog page or physical pool queue", func() bool {
				return len(done) != 0 || tc.held.Stats().WaitCount > before
			})
			queued := tc.held.Stats().WaitCount > before
			require.Equal(t, tc.wantQueue, queued, "retirement discovery queued at the wrong physical pool")
			if queued {
				cancel()
				got := <-done
				require.ErrorIs(t, got.err, context.Canceled)
				require.Empty(t, got.ids)
			} else {
				got := <-done
				require.NoError(t, got.err)
				require.Equal(t, []int64{newMissing, oldMissing}, got.ids)
				require.Equal(t, 3, got.pages, "two pages and an empty terminal page")
			}
			require.Equal(t, tc.held.Stats().MaxOpenConnections, tc.held.Stats().InUse,
				"outcome must be observed before any held connection is released")
		})
	}
}

func TestListViewGenerationsExactPageHasNoDuplicatesOrSkips(t *testing.T) {
	store, request := payloadLifecycleRaceStore(t, "catalog-exact-page")
	ctx := context.Background()
	catalog := store.Catalog()
	const pageSize = 512
	want := make(map[int64]struct{}, pageSize)
	for i := 0; i < pageSize; i++ {
		generationID := seedListedGeneration(
			t, store, request, "graph-catalog-exact-page-missing", fmt.Sprintf("exact-%04d", i),
		)
		want[generationID] = struct{}{}
	}

	seen := make(map[int64]struct{}, pageSize)
	var beforeGenerationID int64
	pages := 0
	for {
		pages++
		rows, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
			States:             []ViewGenerationState{ViewGenerationReady},
			MissingGraph:       true,
			BeforeGenerationID: beforeGenerationID,
			Limit:              pageSize,
		})
		if err != nil {
			t.Fatalf("list page %d: %v", pages, err)
		}
		for i, row := range rows {
			if _, duplicate := seen[row.GenerationID]; duplicate {
				t.Fatalf("generation %d repeated on page %d", row.GenerationID, pages)
			}
			if _, expected := want[row.GenerationID]; !expected {
				t.Fatalf("unexpected generation %d on page %d", row.GenerationID, pages)
			}
			if i > 0 && rows[i-1].GenerationID <= row.GenerationID {
				t.Fatalf("page %d is not strictly descending at %d then %d", pages, rows[i-1].GenerationID, row.GenerationID)
			}
			seen[row.GenerationID] = struct{}{}
		}
		if len(rows) < pageSize {
			break
		}
		beforeGenerationID = rows[len(rows)-1].GenerationID
	}
	if pages != 2 {
		t.Fatalf("pages = %d, want full page plus empty terminal page", pages)
	}
	if len(seen) != len(want) {
		t.Fatalf("listed generations = %d, want %d", len(seen), len(want))
	}
}

func TestListViewGenerationsMissingGraphExcludesAttachedContractAnalysis(t *testing.T) {
	store, request := payloadLifecycleRaceStore(t, "catalog-exclude-attached")
	ctx := context.Background()
	catalog := store.Catalog()

	nonContractMissing := seedListedGeneration(t, store, request, "graph-non-contract-missing", "non-contract")

	seedContract := func(layer string) int64 {
		req := request
		req.GraphID = "contract-analysis:missing-graph"
		req.LayerID = layer
		req.CheckoutID = "wt"
		req.GenerationKind = "contract_analysis"
		req.TreeOID = ""
		id, handle, err := store.BeginPayloadGeneration(ctx, req)
		require.NoError(t, err)
		if handle != nil {
			require.NoError(t, handle.SetProducerState(ProducerCompleteness{
				Producer: "graph.contracts",
				State:    ProducerStateComplete,
			}))
			require.NoError(t, handle.Close())
		}
		return id
	}

	attachedID := seedContract("attached")
	unattachedID := seedContract("unattached")
	require.NoError(t, catalog.SetViewGenerationState(ctx, unattachedID, ViewGenerationReady, ViewGenerationBuilding))

	state := attachmentState("attached-fp")
	require.NoError(t, store.BeginContractInputMutationContext(ctx, nil, state, nil))
	require.NoError(t, store.AcceptContractInputMutationContext(ctx, state))
	require.NoError(t, store.PublishContractAttachmentContext(ctx, state, attachmentFor(state, attachedID), nil, 1))

	filtered, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:                  []ViewGenerationState{ViewGenerationReady},
		MissingGraph:            true,
		ExcludeContractAttached: true,
	})
	require.NoError(t, err)
	filteredIDs := make([]int64, 0, len(filtered))
	for _, row := range filtered {
		filteredIDs = append(filteredIDs, row.GenerationID)
	}
	require.ElementsMatch(t, []int64{nonContractMissing, unattachedID}, filteredIDs)

	unfiltered, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:       []ViewGenerationState{ViewGenerationReady},
		MissingGraph: true,
	})
	require.NoError(t, err)
	unfilteredIDs := make([]int64, 0, len(unfiltered))
	for _, row := range unfiltered {
		unfilteredIDs = append(unfilteredIDs, row.GenerationID)
	}
	require.ElementsMatch(t, []int64{nonContractMissing, unattachedID, attachedID}, unfilteredIDs)

	// Advancing to next1, publishing an attachment for next1, and advancing to
	// next2 moves previous_input_fingerprint to next1, detaching attachedID
	// while keeping next1ID attached.
	next1 := attachmentState("next-1")
	require.NoError(t, store.BeginContractInputMutationContext(ctx, &state, next1, nil))
	require.NoError(t, store.AcceptContractInputMutationContext(ctx, next1))
	next1ID := seedContract("next1")
	require.NoError(t, store.PublishContractAttachmentContext(ctx, next1, attachmentFor(next1, next1ID), nil, 1))
	next2 := attachmentState("next-2")
	require.NoError(t, store.BeginContractInputMutationContext(ctx, &next1, next2, nil))
	require.NoError(t, store.AcceptContractInputMutationContext(ctx, next2))

	afterDetach, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:                  []ViewGenerationState{ViewGenerationReady},
		MissingGraph:            true,
		ExcludeContractAttached: true,
	})
	require.NoError(t, err)
	afterDetachIDs := make([]int64, 0, len(afterDetach))
	for _, row := range afterDetach {
		afterDetachIDs = append(afterDetachIDs, row.GenerationID)
	}
	require.ElementsMatch(t, []int64{nonContractMissing, unattachedID, attachedID}, afterDetachIDs)

	// Paginated cursor (Limit: 1) must step past the still-attached next1ID
	// without skipping or repeating rows.
	var pagedIDs []int64
	var before int64
	for {
		page, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
			States:                  []ViewGenerationState{ViewGenerationReady},
			MissingGraph:            true,
			ExcludeContractAttached: true,
			BeforeGenerationID:      before,
			Limit:                   1,
		})
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		pagedIDs = append(pagedIDs, page[0].GenerationID)
		before = page[0].GenerationID
	}
	require.Equal(t, []int64{unattachedID, attachedID, nonContractMissing}, pagedIDs)

	// Attachments kept alive via contract_attachment_inputs (cross-repo witness)
	// or contract_attachment_work (unacknowledged pending work) must also be excluded.
	sourceState := graph.ContractInputState{RepoPrefix: "src-repo", CheckoutID: "", InputVersion: "boundary-v1", InputFingerprint: "src-fp", Accepted: true}
	require.NoError(t, store.BeginContractInputMutationContext(ctx, nil, sourceState, nil))
	require.NoError(t, store.AcceptContractInputMutationContext(ctx, sourceState))

	depReq := request
	depReq.GraphID = "graph-dep-core"
	depReq.LayerID = "dep-core"
	depCore, depHandle, err := store.BeginPayloadGeneration(ctx, depReq)
	require.NoError(t, err)
	depOwn := graph.ContractInputState{RepoPrefix: "dep-repo", CheckoutID: "wt", InputVersion: "boundary-v1", InputFingerprint: "dep-own-fp", Accepted: true}
	require.NoError(t, store.AtGeneration(depCore).SetContractInputStateWithWorkContext(ctx, nil, depOwn, nil))
	if depHandle != nil {
		require.NoError(t, depHandle.Close())
	}
	require.NoError(t, catalog.SetViewGenerationState(ctx, depCore, ViewGenerationReady, ViewGenerationBuilding))
	depWitness := []graph.ContractInputWitness{
		{GenerationID: 0, State: sourceState, Found: true},
		{GenerationID: depCore, State: depOwn, Found: true},
	}
	depState, err := graph.ComposeContractInputState("dep-repo", "wt", depWitness)
	require.NoError(t, err)
	inputsAttachedID := seedContract("inputs-attached")
	require.NoError(t, store.AtGeneration(depCore).PublishContractAttachmentWithInputsContext(ctx, depState, depWitness, graph.ContractAttachment{
		RepoPrefix: depState.RepoPrefix, CheckoutID: depState.CheckoutID,
		InputVersion: depState.InputVersion, InputFingerprint: depState.InputFingerprint,
		PayloadGeneration: inputsAttachedID,
	}, nil, 1))

	workReq := request
	workReq.GraphID = "graph-work-core"
	workReq.LayerID = "work-core"
	workCore, workHandle, err := store.BeginPayloadGeneration(ctx, workReq)
	require.NoError(t, err)
	workState := graph.ContractInputState{RepoPrefix: "repo", CheckoutID: "work-wt", InputVersion: "boundary-v1", InputFingerprint: "work-fp", Accepted: true}
	workRow := contractWorkFixture("pending-work-token")
	workRow.CheckoutID = workState.CheckoutID
	workRow.OriginGeneration = workCore
	workRow.InputVersion = workState.InputVersion
	workRow.InputFingerprint = workState.InputFingerprint
	require.NoError(t, store.AtGeneration(workCore).SetContractInputStateWithWorkContext(ctx, nil, workState, []graph.ContractWork{workRow}))
	if workHandle != nil {
		require.NoError(t, workHandle.Close())
	}
	require.NoError(t, catalog.SetViewGenerationState(ctx, workCore, ViewGenerationReady, ViewGenerationBuilding))
	workAttachedID := seedContract("work-attached")
	require.NoError(t, store.AtGeneration(workCore).PublishContractAttachmentContext(ctx, workState, attachmentFor(workState, workAttachedID, workRow), []graph.ContractWork{workRow}, 1))

	// Remove workCore's input state row so retention depends solely on
	// contract_attachment_work matching the pending generation_contract_work row.
	_, err = store.writerDB.ExecContext(ctx, `DELETE FROM generation_contract_input_state WHERE view_gen=? AND repo_prefix=? AND checkout_id=?`,
		workCore, workState.RepoPrefix, workState.CheckoutID)
	require.NoError(t, err)

	withInputsAndWork, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:                  []ViewGenerationState{ViewGenerationReady},
		MissingGraph:            true,
		ExcludeContractAttached: true,
	})
	require.NoError(t, err)
	withInputsAndWorkIDs := make([]int64, 0, len(withInputsAndWork))
	for _, row := range withInputsAndWork {
		withInputsAndWorkIDs = append(withInputsAndWorkIDs, row.GenerationID)
	}
	require.ElementsMatch(t, []int64{nonContractMissing, unattachedID, attachedID, depCore, workCore}, withInputsAndWorkIDs)

	unfilteredWithInputsAndWork, err := catalog.ListViewGenerations(ctx, ViewGenerationFilter{
		States:       []ViewGenerationState{ViewGenerationReady},
		MissingGraph: true,
	})
	require.NoError(t, err)
	unfilteredWithInputsAndWorkIDs := make([]int64, 0, len(unfilteredWithInputsAndWork))
	for _, row := range unfilteredWithInputsAndWork {
		unfilteredWithInputsAndWorkIDs = append(unfilteredWithInputsAndWorkIDs, row.GenerationID)
	}
	require.Contains(t, unfilteredWithInputsAndWorkIDs, inputsAttachedID)
	require.Contains(t, unfilteredWithInputsAndWorkIDs, workAttachedID)
}
