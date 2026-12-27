package store_sqlite

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"

	"github.com/zzet/gortex/internal/graph"
)

const (
	untrackBoundaryProvider = "provider/lib.go::Serve"
	untrackBoundaryCaller   = "consumer/app.go::Caller"
	untrackBoundarySpare    = "consumer/app.go::Alternate"
	untrackBoundaryStub     = "unresolved::extern::example.org/provider"
)

func untrackContextFixture(t *testing.T) (*Store, [][]graph.EdgeReindex) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "payload.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	call := &graph.Edge{From: untrackBoundaryCaller, To: untrackBoundaryProvider, Kind: graph.EdgeCalls, FilePath: "consumer/app.go", Line: 4, CrossRepo: true}
	require.NoError(t, s.AddBatchChecked([]*graph.Node{
		{ID: untrackBoundaryProvider, Name: "Serve", RepoPrefix: "provider", FilePath: "provider/lib.go", Kind: graph.KindFunction},
		{ID: untrackBoundaryCaller, Name: "Caller", RepoPrefix: "consumer", FilePath: "consumer/app.go", Kind: graph.KindFunction},
		{ID: untrackBoundarySpare, Name: "Alternate", RepoPrefix: "consumer", FilePath: "consumer/app.go", Kind: graph.KindFunction},
	}, []*graph.Edge{call}))
	restub := *call
	restub.To = untrackBoundaryStub
	restub.CrossRepo = false
	return s, [][]graph.EdgeReindex{{{Edge: &restub, OldTo: untrackBoundaryProvider}}}
}

func TestUncatalogedRepositoryPurgeRejectsStaleSurvivingCallerPlan(t *testing.T) {
	s, stalePlan := untrackContextFixture(t)
	revision, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	call := s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, call, 1)
	call[0].To = untrackBoundarySpare
	call[0].CrossRepo = false
	s.ReindexEdges([]graph.EdgeReindex{{Edge: call[0], OldTo: untrackBoundaryProvider}})
	updated := s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, updated, 1)
	require.Equal(t, untrackBoundarySpare, updated[0].To)

	committed, err := s.PurgeUncatalogedRepoWithRestubsContext(t.Context(), "provider", revision, stalePlan)
	require.ErrorIs(t, err, ErrPayloadInputChanged)
	require.False(t, committed)
	require.NotNil(t, s.GetNode(untrackBoundaryProvider))
	require.ElementsMatch(t, updated, s.GetOutEdges(untrackBoundaryCaller), "stale plan must not publish the old restub")

	current, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	committed, err = s.PurgeUncatalogedRepoWithRestubsContext(t.Context(), "provider", current, nil)
	require.NoError(t, err)
	require.True(t, committed)
	require.Nil(t, s.GetNode(untrackBoundaryProvider))
	require.ElementsMatch(t, updated, s.GetOutEdges(untrackBoundaryCaller))
}

func TestUncatalogedRepositoryPurgeRejectsBindingBeforeCommit(t *testing.T) {
	s, plan := untrackContextFixture(t)
	revision, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	_, err = s.writerDB.ExecContext(t.Context(), `
		INSERT INTO repository_families(family_id, common_dir_identity, state)
		VALUES ('late-family', 'late-family', 'ready');
		INSERT INTO dedicated_graphs(graph_id, repo_prefix, family_id, state)
		VALUES ('late-graph', 'provider', 'late-family', 'ready');`)
	require.NoError(t, err)
	committed, err := s.PurgeUncatalogedRepoWithRestubsContext(t.Context(), "provider", revision, plan)
	require.ErrorIs(t, err, ErrCatalogStaleGuard)
	require.False(t, committed)
	require.NotNil(t, s.GetNode(untrackBoundaryProvider))
	calls := s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, calls, 1)
	require.Equal(t, untrackBoundaryProvider, calls[0].To)
}

type untrackSQLCancellation struct {
	sawRestub bool
	cancel    context.CancelFunc
}

var untrackSQLCancellationObserver atomic.Pointer[untrackSQLCancellation]
var registerUntrackSQLCancellation sync.Once

func TestUncatalogedRepositoryPurgeCancelAfterRestubRollsBack(t *testing.T) {
	registerUntrackSQLCancellation.Do(func() {
		require.NoError(t, sqlite.RegisterScalarFunction("gortex_test_stop_repository_delete", 1,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if observed := untrackSQLCancellationObserver.Load(); observed != nil {
					observed.sawRestub = args[0] == int64(1)
					observed.cancel()
				}
				return int64(0), nil
			},
		))
	})
	s, plan := untrackContextFixture(t)
	const trigger = `CREATE TRIGGER test_stop_uncataloged_repository_delete
		BEFORE DELETE ON nodes WHEN OLD.id = 'provider/lib.go::Serve'
		BEGIN
			SELECT gortex_test_stop_repository_delete(EXISTS(
				SELECT 1 FROM edges_text WHERE from_id = 'consumer/app.go::Caller'
				AND to_id = 'unresolved::extern::example.org/provider'
			));
		END`
	_, err := s.writerDB.ExecContext(t.Context(), trigger)
	require.NoError(t, err)
	original := s.GetOutEdges(untrackBoundaryCaller)
	revision, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := &untrackSQLCancellation{cancel: cancel}
	untrackSQLCancellationObserver.Store(observed)
	defer untrackSQLCancellationObserver.Store(nil)
	committed, err := s.PurgeUncatalogedRepoWithRestubsContext(ctx, "provider", revision, plan)
	require.True(t, observed.sawRestub, "actual delete trigger must see the earlier transactional restub DML")
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Error(t, err)
	require.False(t, committed)
	require.NotNil(t, s.GetNode(untrackBoundaryProvider))
	require.ElementsMatch(t, original, s.GetOutEdges(untrackBoundaryCaller))
	restored, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	require.Equal(t, revision, restored, "canceling inside the transaction must not publish topology")
}
