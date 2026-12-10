package store_sqlite_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

const (
	storedSelectorRepo      = "repo"
	storedSelectorCheckout  = "checked-search-worktree"
	storedSelectorGraph     = "checked-search-graph"
	storedSelectorFamily    = "checked-search-family"
	storedSelectorFile      = "repo/widget.go"
	storedSelectorCurrent   = "repo/widget.go::CurrentWidget"
	storedSelectorOld       = "repo/widget.go::OldWidget"
	storedSelectorContext   = "repo/context.go"
	storedSelectorUntouched = storedSelectorContext + "::Unchanged"
)

func seedStoredSelector(t *testing.T, writer *store_sqlite.Store) (int64, int64) {
	t.Helper()
	ctx := t.Context()
	catalog := writer.Catalog()
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: storedSelectorFamily, CommonDirIdentity: "identity/" + storedSelectorFamily,
		State: "family_ready", CreatedAt: 10, LastSeen: 10,
	}))
	root := t.TempDir()
	require.NoError(t, catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID: storedSelectorCheckout, Incarnation: "inc-1", FamilyID: storedSelectorFamily,
		RootPath: root, GitDir: filepath.Join(root, ".git"), AdminName: storedSelectorCheckout,
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated,
		HeadRef:       "refs/heads/main", HeadCommit: "commit", HeadTree: "tree-commit", LastSeen: 10,
	}))
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID: storedSelectorGraph, OwnerCheckoutID: storedSelectorCheckout,
		RepoPrefix: storedSelectorRepo, FamilyID: storedSelectorFamily, State: "graph_ready",
	}))

	write := func(kind, id, name string, base int64) int64 {
		generation, handle, err := writer.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
			OwnerKind: "dedicated_graph", GraphID: storedSelectorGraph, LayerID: kind,
			CheckoutID: storedSelectorCheckout, GenerationKind: kind,
			BaseGenerationID: base, TreeOID: "tree-" + kind, CreatedAt: 10,
		})
		require.NoError(t, err)
		nodes := []*graph.Node{
			{ID: id, Name: name, Kind: graph.KindFunction, FilePath: storedSelectorFile, RepoPrefix: storedSelectorRepo},
		}
		masks := []store_sqlite.FileMask{
			{RepoPrefix: storedSelectorRepo, FilePath: storedSelectorFile, Mode: store_sqlite.OwnershipReplace},
		}
		if base == 0 {
			nodes = append(nodes, &graph.Node{
				ID: storedSelectorUntouched, Name: "Unchanged", Kind: graph.KindFunction,
				FilePath: storedSelectorContext, RepoPrefix: storedSelectorRepo,
			})
			masks = append(masks, store_sqlite.FileMask{
				RepoPrefix: storedSelectorRepo, FilePath: storedSelectorContext, Mode: store_sqlite.OwnershipReplace,
			})
		} else {
			masks = append(masks, store_sqlite.FileMask{
				RepoPrefix: storedSelectorRepo, FilePath: storedSelectorContext, Mode: store_sqlite.OwnershipContext,
			})
		}
		handle.AddBatch(nodes, nil)
		require.NoError(t, handle.SetFileMasks(masks))
		require.NoError(t, writer.PublishPayloadGeneration(ctx, generation, 20))
		return generation
	}
	commit := write("commit", storedSelectorOld, "OldWidget", 0)
	dirty := write("dirty", storedSelectorCurrent, "CurrentWidget", commit)
	require.NoError(t, catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
		CheckoutID: storedSelectorCheckout, GraphID: storedSelectorGraph,
		CommitGenerationID: commit, DirtyGenerationID: dirty, State: store_sqlite.RouteActive,
	}))
	return commit, dirty
}

func TestCheckedStoredCheckoutEnumerationSurfacesBusy(t *testing.T) {
	folded := func(ctx context.Context, t *testing.T, r graph.Reader) ([]string, error) {
		reader, ok := r.(graph.FoldedNameCandidateReader)
		require.True(t, ok)
		nodes, more, err := reader.FindFoldedNameCandidatesContext(ctx, "widget", 1,
			graph.NameSearchFilter{RepoAllow: map[string]bool{storedSelectorRepo: true}})
		require.False(t, more, "the covered commit node must be excluded before the limit")
		var ids []string
		for _, node := range nodes {
			ids = append(ids, node.ID)
		}
		return ids, err
	}
	keys := func(ctx context.Context, _ *testing.T, r graph.Reader) ([]string, error) {
		var ids []string
		err := graph.ScanNodeSearchKeys(ctx, r, 8, func(page []graph.NodeSearchKey) bool {
			for _, key := range page {
				ids = append(ids, key.ID)
			}
			return true
		})
		return ids, err
	}
	for _, tc := range []struct {
		name string
		read func(context.Context, *testing.T, graph.Reader) ([]string, error)
		want []string
	}{
		{name: "name-only folded head", read: folded, want: []string{storedSelectorCurrent}},
		{name: "no-FTS compact scan", read: keys, want: []string{storedSelectorCurrent, storedSelectorUntouched}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, err := store_sqlite.Open(filepath.Join(t.TempDir(), "stored-search.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, writer.Close()) })
			commit, dirty := seedStoredSelector(t, writer)
			openReader := func() (*graphview.RepoView, *store_sqlite.Store, *store_sqlite.StoredSelectorReadFault) {
				t.Helper()
				payload, fault := store_sqlite.StoredSelectorFixtureReader(t, writer)
				m := &graphview.Materializer{Store: payload, Catalog: writer.Catalog(), Leases: graphview.NewLeaseManager()}
				view, err := m.MaterializeCheckout(t.Context(), storedSelectorCheckout)
				require.NoError(t, err)
				t.Cleanup(func() { view.Close() })
				require.Equal(t, []int64{commit, dirty}, view.Generations())
				require.IsType(t, &graph.OverlaidView{}, view.Reader)
				return view, payload, fault
			}

			ctx := graph.WithSymbolSearchRead(t.Context())
			healthy, healthyStore, _ := openReader()
			ids, err := tc.read(ctx, t, healthy.Reader)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, ids)
			require.Zero(t, healthyStore.SymbolSearchErrors())

			cold, payload, fault := openReader()
			fault.Generation = dirty
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				ids, err = tc.read(ctx, t, cold.Reader)
			}()
			require.NotEmpty(t, fault.Statement, "a real dirty-generation payload SELECT must reach the injected reader")
			t.Logf("dirty payload statement=%q marked=%v error=%v panic=%v", fault.Statement, fault.Marked, err, panicked)
			require.Nil(t, panicked, "retryable SQLite contention must not enter the fatal handler")
			require.ErrorIs(t, err, store_sqlite.ErrSymbolSearchBusy)
			require.Empty(t, ids)
			require.True(t, fault.Marked)
			require.Equal(t, store_sqlite.SymbolSearchErrorCounts{Busy: 1}, payload.SymbolSearchErrors())
		})
	}
}
