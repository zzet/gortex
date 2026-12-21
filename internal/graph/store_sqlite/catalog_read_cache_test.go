package store_sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCheckoutMetadataCacheIsolatesInteractiveReadersAndInvalidates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := Open(filepath.Join(t.TempDir(), "catalog-cache.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	stopStoreBackgroundReaders(store)
	require.NoError(t, store.AddBatchChecked([]*graph.Node{{
		ID: "repo/file.go::sentinel", Name: "sentinel", Kind: graph.KindFunction,
		FilePath: "repo/file.go", RepoPrefix: "repo",
	}}, nil))

	catalog := store.Catalog()
	root := filepath.Join(t.TempDir(), "checkout")
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, RepositoryFamily{
		FamilyID: "family-1", CommonDirIdentity: "common-1", State: "family_ready",
	}))
	checkout := Checkout{
		CheckoutID: "checkout-1", Incarnation: "inc-1", FamilyID: "family-1",
		RootPath: root, HeadRef: "refs/heads/old",
		State: CheckoutStateReady, DesiredMode: CheckoutModeDedicated, EffectiveMode: CheckoutModeDedicated,
	}
	require.NoError(t, catalog.UpsertCheckout(ctx, checkout))

	// Cold lookups must not queue behind interactive graph reads.
	releaseInteractive := holdReaderPool(t, store.db)
	defer releaseInteractive()
	roots := []string{root}
	got, err := catalog.CheckoutsByRootPaths(ctx, roots)
	require.NoError(t, err)
	require.Equal(t, []Checkout{checkout}, got)
	got[0].HeadRef = "caller mutation"
	_, found, err := catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	require.False(t, found)
	graphs, err := catalog.ListDedicatedGraphs(ctx, checkout.FamilyID)
	require.NoError(t, err)
	require.Empty(t, graphs)

	// With both pools occupied, even negative results must be cache hits.
	releaseCatalog := holdReaderPool(t, store.catalogDB)
	other := store.AtGeneration(1).Catalog()
	got, err = other.CheckoutsByRootPaths(ctx, roots)
	require.NoError(t, err)
	require.Equal(t, []Checkout{checkout}, got)
	_, found, err = other.GetCheckoutRoute(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	require.False(t, found)
	graphs, err = other.ListDedicatedGraphs(ctx, checkout.FamilyID)
	require.NoError(t, err)
	require.Empty(t, graphs)

	canceled, stop := context.WithCancel(ctx)
	stop()
	_, err = other.CheckoutsByRootPaths(canceled, roots)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = other.GetCheckoutRoute(canceled, checkout.CheckoutID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = other.ListDedicatedGraphs(canceled, checkout.FamilyID)
	require.ErrorIs(t, err, context.Canceled)

	// An autocommit write invalidates every cache across generation handles.
	checkout.HeadRef = "refs/heads/new"
	require.NoError(t, catalog.UpsertCheckout(ctx, checkout))
	for _, lookup := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := other.CheckoutsByRootPaths(ctx, roots)
			return err
		},
		func(ctx context.Context) error {
			_, _, err := other.GetCheckoutRoute(ctx, checkout.CheckoutID)
			return err
		},
		func(ctx context.Context) error {
			_, err := other.ListDedicatedGraphs(ctx, checkout.FamilyID)
			return err
		},
	} {
		before := store.catalogDB.Stats().WaitCount
		short, stopWait := context.WithTimeout(ctx, 100*time.Millisecond)
		err := lookup(short)
		stopWait()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Greater(t, store.catalogDB.Stats().WaitCount, before)
	}
	releaseCatalog()
	got, err = other.CheckoutsByRootPaths(ctx, roots)
	require.NoError(t, err)
	require.Equal(t, []Checkout{checkout}, got)

	// Transactions must replace negative results, too.
	graphs, err = other.ListDedicatedGraphs(ctx, checkout.FamilyID)
	require.NoError(t, err)
	require.Empty(t, graphs)
	dedicated := DedicatedGraph{GraphID: "graph-1", FamilyID: checkout.FamilyID, RepoPrefix: "repo", State: "ready"}
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, dedicated))
	graphs, err = other.ListDedicatedGraphs(ctx, checkout.FamilyID)
	require.NoError(t, err)
	require.Equal(t, []DedicatedGraph{dedicated}, graphs)
	graphs[0].RepoPrefix = "caller mutation"
	graphs, err = other.ListDedicatedGraphs(ctx, checkout.FamilyID)
	require.NoError(t, err)
	require.Equal(t, []DedicatedGraph{dedicated}, graphs)
	_, found, err = other.GetCheckoutRoute(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	require.False(t, found)
	route := CheckoutRoute{CheckoutID: checkout.CheckoutID, GraphID: dedicated.GraphID, State: RoutePending, RouteEpoch: 1}
	require.NoError(t, catalog.UpsertCheckoutRoute(ctx, route))
	current, found, err := other.GetCheckoutRoute(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, route, current)

	// Reproduce a committed mutation followed by a driver error without
	// depending on cancellation landing in the brief post-commit window.
	_, err = catalog.exec(ctx, `DELETE FROM checkout_routes; SELECT * FROM missing_table`)
	require.Error(t, err)
	_, found, err = other.GetCheckoutRoute(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	require.False(t, found)
}
