package indexer

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestBareOwnerCompletionRefusesFormerOwnerGenerationsAndKeepsHeldLease(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	mat := graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.lc.ViewLeases(), Logger: f.lc.logger}
	held, err := mat.MaterializeRefView(ctx, f.graphID, f.oldGeneration)
	require.NoError(t, err)
	defer held.Close()

	require.NoError(t, f.lc.Seed(ctx))
	m, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.BareOwnerComplete, m.Phase)

	_, err = mat.MaterializeRefView(ctx, f.graphID, f.oldGeneration)
	var viewErr *graphview.ViewError
	require.ErrorAs(t, err, &viewErr)
	require.Equal(t, graphview.CodeViewBuilding, viewErr.ErrorCode())
	require.NotNil(t, held.Reader.GetNode("src:retained"))
	_, found, err = f.catalog.GetViewGeneration(ctx, f.oldGeneration)
	require.NoError(t, err)
	require.True(t, found)

	current, err := mat.MaterializeRefView(ctx, f.graphID, m.NewGenerationID)
	require.NoError(t, err)
	defer current.Close()
	require.Nil(t, current.Reader.GetNode("src:retained"))
}

func TestThePinRefusesABaseFromBeforeACompletedOwnerTransfer(t *testing.T) {
	f := newCommittedBaseFixture(t)
	c, _, builtAgainst, current, route := pinnedDependent(t, f)
	assertPinsTheBaseItWasBuiltAgainst(t, c, current, route, builtAgainst, "before the transfer")

	db, err := sql.Open("sqlite", f.storePath+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`INSERT INTO bare_owner_transitions(graph_id,repo_prefix,source_id,observation,phase,new_generation_id)
		SELECT graph_id,repo_prefix,'former-owner','{}','complete',? FROM dedicated_graphs WHERE graph_id=?`, current.generationID, current.graphID)
	require.NoError(t, err)
	assertRefusesThePin(t, c, current, route, "the routed delta stands on the former owner's base")

	_, err = db.Exec(`DELETE FROM bare_owner_transitions WHERE graph_id=?`, current.graphID)
	require.NoError(t, err)
	assertPinsTheBaseItWasBuiltAgainst(t, c, current, route, builtAgainst, "without a completed transfer")
}
