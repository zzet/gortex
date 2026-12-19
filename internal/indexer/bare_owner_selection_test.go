//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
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

func TestBareOwnerRecoveryAfterPublicationRebuildsAFullBaseWhenHeadMoves(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	require.NoError(t, f.lc.Seed(ctx))
	first, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.BareOwnerComplete, first.Phase)

	f.restart()
	// Completion writes only this row, so resetting it reproduces a crash between publication and completion.
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`UPDATE bare_owner_transitions SET phase='rebuilding',new_generation_id=0 WHERE graph_id=?`, f.graphID)
	require.NoError(t, err)
	git := familyTestGit(t)
	writeFile(t, filepath.Join(f.target, "later.go"), "package core\nfunc Later() { Native() }\n")
	git(f.target, "add", "later.go")
	git(f.target, "commit", "-qm", "advance HEAD after publication")

	installBareOwnerPublisher(t, f.lifecycleFixture)
	pending, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
	m, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.BareOwnerComplete, m.Phase)
	require.Greater(t, m.NewGenerationID, first.NewGenerationID)
	gen, found, err := f.catalog.GetViewGeneration(ctx, m.NewGenerationID)
	require.NoError(t, err)
	require.True(t, found)
	require.Zero(t, gen.BaseGenerationID)
	snap, err := gitstate.SampleDirty(ctx, f.target)
	require.NoError(t, err)
	require.Equal(t, snap.HeadTree, gen.TreeOID)
}

func TestBareOwnerIndependentlyConfiguredTargetNeverTransfers(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	require.NoError(t, f.cm.Global().AddRepo(config.RepoEntry{Path: f.target, Name: "independent"}))
	require.NoError(t, f.cm.Global().Save())

	pending, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
	_, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.False(t, found)
	g, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "bare-checkout", g.OwnerCheckoutID)
	require.Equal(t, f.oldGeneration, g.ActiveGenerationID)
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
