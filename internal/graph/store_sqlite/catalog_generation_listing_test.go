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
