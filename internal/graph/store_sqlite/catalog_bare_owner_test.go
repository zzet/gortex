package store_sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func readBareOwnerFixture(t *testing.T, c *Catalog) BareOwnerObservation {
	t.Helper()
	ctx := context.Background()
	g, ok, err := c.GetDedicatedGraph(ctx, "graph")
	if err != nil || !ok {
		t.Fatalf("graph: %v", err)
	}
	p, ok, err := c.DedicatedBasePublication(ctx, "graph")
	if err != nil || !ok {
		t.Fatalf("publication: %v", err)
	}
	src, ok, err := c.GetCheckout(ctx, "owner")
	if err != nil || !ok {
		t.Fatalf("source: %v", err)
	}
	target, ok, err := c.GetCheckout(ctx, "target")
	if err != nil || !ok {
		t.Fatalf("target: %v", err)
	}
	return BareOwnerObservation{Graph: g, Source: p.Desire.Authority.Owner, Target: DedicatedBaseOwner{target.CheckoutID, target.Incarnation}, CommonDir: src.GitDir, BareRoot: src.RootPath, TargetRoot: target.RootPath, TargetGitDir: target.GitDir, TargetAdminName: target.AdminName, HeadRef: target.HeadRef, ConfigRevision: "cfg", Publication: p}
}

func legacyBareOwner(t *testing.T) (*dedicatedPublicationFixture, BareOwnerObservation) {
	f, _ := seedBareOwnerFixture(t)
	return f, readBareOwnerFixture(t, f.c)
}

func TestBareOwnerTransferPreservesOldHeadAndRejectsStaleWriter(t *testing.T) {
	ctx := context.Background()
	f, o := legacyBareOwner(t)
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.AdoptDedicatedBaseGeneration(ctx, AdoptDedicatedBaseGenerationRequest{o.Publication.Claim}); !errors.Is(err, ErrCatalogStaleGuard) {
		t.Fatalf("old writer during drain: %v", err)
	}
	m, err = f.c.TransferBareOwner(ctx, m, "next", 12)
	if err != nil {
		t.Fatal(err)
	}
	old, found, err := f.c.GetViewGeneration(ctx, o.Graph.ActiveGenerationID)
	if err != nil || !found || old.State != ViewGenerationSuperseded || old.BaseGenerationID == 0 {
		t.Fatalf("displaced head: %+v, %v", old, err)
	}
	if m.Phase != BareOwnerRebuilding || f.active(t) != 0 {
		t.Fatalf("after transfer: %+v", m)
	}
	if _, err := f.c.AdoptDedicatedBaseGeneration(ctx, AdoptDedicatedBaseGenerationRequest{o.Publication.Claim}); !errors.Is(err, ErrCatalogStaleGuard) {
		t.Fatalf("old writer after transfer: %v", err)
	}
}

func TestBareOwnerGuardsLeaveOriginalPublication(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"different family directory", "UPDATE repository_families SET common_dir_identity='/other'"},
		{"changed primary epoch", "UPDATE repository_families SET primary_epoch=primary_epoch+1"},
		{"unavailable family", "UPDATE repository_families SET state='closing'"},
		{"retiring target", "UPDATE checkouts SET removal_deadline=1 WHERE checkout_id='target'"},
		{"replaced target", "UPDATE checkouts SET incarnation='new' WHERE checkout_id='target'"},
		{"two linked checkouts", "UPDATE checkouts SET admin_name='other' WHERE checkout_id='owner'"},
		{"different branch", "UPDATE checkouts SET head_ref='refs/heads/feature' WHERE checkout_id='target'"},
		{"target already owns a graph", "INSERT INTO dedicated_graphs(graph_id,owner_checkout_id,repo_prefix,family_id,state) VALUES('other','target','other','family','graph_ready')"},
		{"extra tracking intent", "INSERT INTO tracking_intents(intent_id,checkout_id,source_kind,source_locator,active) VALUES('cli','target','manual_cli','cli',1)"},
		{"cleanup in progress", `INSERT INTO cleanup_journal(cleanup_id,opaque_target_ids,reason,phase) VALUES('cleanup','{"kind":"retire_graph","graph_id":"graph"}','retire_graph','pending')`},
		{"busy publication", "UPDATE dedicated_base_publications SET attempt_state='building'"},
		{"new authority", "UPDATE dedicated_base_publications SET authority_epoch=authority_epoch+1"},
		{"old generation below floor", "UPDATE dedicated_base_publications SET owner_generation_floor=generation_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, o := legacyBareOwner(t)
			m, err := f.c.StageBareOwnerTransition(t.Context(), o)
			require.NoError(t, err)
			f.exec(t, tc.sql)
			_, err = f.c.TransferBareOwner(t.Context(), m, "new-token", 3)
			require.ErrorIs(t, err, ErrCatalogStaleGuard)
			require.Equal(t, o.Graph.ActiveGenerationID, f.active(t))
			require.Equal(t, ViewGenerationReady, f.state(t, o.Graph.ActiveGenerationID))
			record, found, err := f.c.BareOwnerTransition(t.Context(), "graph")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, m, record)
		})
	}
}

func TestBareOwnerGuardAcceptsTheReconcilersSpellingOfTheSamePaths(t *testing.T) {
	ctx := t.Context()
	f, o := legacyBareOwner(t)
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	for _, id := range []string{"owner", "target"} {
		co, found, err := f.c.GetCheckout(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		f.exec(t, "UPDATE checkouts SET root_path=?,git_dir=? WHERE checkout_id=?", gitSpelling(co.RootPath), gitSpelling(co.GitDir), id)
	}
	m, err = f.c.TransferBareOwner(ctx, m, "next", 12)
	require.NoError(t, err)
	require.Equal(t, BareOwnerRebuilding, m.Phase)
	f.exec(t, "UPDATE checkouts SET root_path=? WHERE checkout_id='target'", filepath.Join(o.TargetRoot, "moved"))
	_, err = f.c.RecordBareOwnerMutableReceipt(ctx, m, "receipt")
	require.ErrorIs(t, err, ErrCatalogStaleGuard)
}

// gitSpelling is how git prints a path in worktree list on Windows, with a trailing slash so it differs on every platform.
func gitSpelling(p string) string { return filepath.ToSlash(p) + "/" }

func TestBareOwnerTransferAcceptsIntentsInGitsSpelling(t *testing.T) {
	ctx := t.Context()
	f, o := legacyBareOwner(t)
	// Promotion records the checkout row's root, which reconciliation stores in git's spelling.
	for _, id := range []string{"owner", "target"} {
		co, found, err := f.c.GetCheckout(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		f.exec(t, "UPDATE tracking_intents SET source_locator=? WHERE checkout_id=?", gitSpelling(co.RootPath), id)
	}
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	_, err = f.c.TransferBareOwner(ctx, m, "next", 12)
	require.NoError(t, err)
	intents, err := f.c.ListTrackingIntents(ctx, "owner")
	require.NoError(t, err)
	require.Len(t, intents, 1)
	require.False(t, intents[0].Active)
}

func TestBareOwnerRefusesAnIntentAtADifferentPath(t *testing.T) {
	for _, id := range []string{"owner", "target"} {
		t.Run(id, func(t *testing.T) {
			ctx := t.Context()
			f, o := legacyBareOwner(t)
			co, found, err := f.c.GetCheckout(ctx, id)
			require.NoError(t, err)
			require.True(t, found)
			f.exec(t, "UPDATE tracking_intents SET source_locator=? WHERE checkout_id=?", filepath.Join(co.RootPath, "elsewhere"), id)
			_, err = f.c.StageBareOwnerTransition(ctx, o)
			require.ErrorIs(t, err, ErrCatalogStaleGuard)
		})
	}
}

func TestBareOwnerAcceptsAnObservationSpelledUnlikeTheCatalog(t *testing.T) {
	ctx := t.Context()
	f, o := legacyBareOwner(t)
	o.CommonDir, o.TargetGitDir = gitSpelling(o.CommonDir), gitSpelling(o.TargetGitDir)
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	_, err = f.c.TransferBareOwner(ctx, m, "next", 12)
	require.NoError(t, err)

	f, o = legacyBareOwner(t)
	f.exec(t, "UPDATE repository_families SET common_dir_identity=?", filepath.Join(o.CommonDir, "elsewhere"))
	_, err = f.c.StageBareOwnerTransition(ctx, o)
	require.ErrorIs(t, err, ErrCatalogStaleGuard)

	// The bare root in another spelling is still the bare root, never a separate target.
	f, o = legacyBareOwner(t)
	o.TargetRoot = gitSpelling(o.BareRoot)
	f.exec(t, "UPDATE checkouts SET root_path=? WHERE checkout_id='target'", o.TargetRoot)
	f.exec(t, "UPDATE tracking_intents SET source_locator=? WHERE checkout_id='target'", o.TargetRoot)
	_, err = f.c.StageBareOwnerTransition(ctx, o)
	require.ErrorIs(t, err, ErrCatalogStaleGuard)
}

func TestBareOwnerConcurrentTransferAndRecoveryReceipts(t *testing.T) {
	ctx := t.Context()
	f, o := legacyBareOwner(t)
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	require.ErrorIs(t, f.store.PurgeRepoContext(ctx, o.Graph.RepoPrefix), ErrCatalogStaleGuard)
	_, _, err = f.c.BeginRepositoryCleanup(ctx, o.Graph.GraphID)
	require.ErrorIs(t, err, ErrCatalogStaleGuard)
	errs := make(chan error, 2)
	for _, token := range []string{"worker-a", "worker-b"} {
		go func() { _, err := f.c.TransferBareOwner(ctx, m, token, 5); errs <- err }()
	}
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, ErrCatalogStaleGuard)
	m, _, err = f.c.BareOwnerTransition(ctx, "graph")
	require.NoError(t, err)
	require.NoError(t, f.c.SetBareOwnerTransitionReason(ctx, m, "restore the recorded worktree", true))
	require.ErrorIs(t, f.c.CancelBareOwnerDrain(ctx, m), ErrCatalogStaleGuard)
	m, _, err = f.c.BareOwnerTransition(ctx, "graph")
	require.NoError(t, err)
	_, err = f.c.RecordBareOwnerMutableReceipt(ctx, m, "mutable")
	require.ErrorIs(t, err, ErrCatalogStaleGuard)
	require.NoError(t, f.c.SetBareOwnerTransitionReason(ctx, m, "", false))
	m, _, err = f.c.BareOwnerTransition(ctx, "graph")
	require.NoError(t, err)
	f.store.AddNode(&graph.Node{ID: "legacy-only", Kind: graph.KindFunction, FilePath: "legacy.go", RepoPrefix: o.Graph.RepoPrefix})
	f.exec(t, `INSERT INTO file_mtimes(view_gen,repo_prefix,file_path,mtime_ns) VALUES(0,'repo','legacy.go',1),(?,'repo','legacy.go',1)`, o.Graph.ActiveGenerationID)
	witness, err := f.store.PayloadInputRevisionContext(ctx)
	require.NoError(t, err)
	_, err = f.store.EvictBareOwnerMutableWithRestubs(ctx, m, witness, nil)
	require.NoError(t, err)
	require.Nil(t, f.store.GetNode("legacy-only"))
	require.NotNil(t, f.store.AtGeneration(o.Graph.ActiveGenerationID).GetNode("retained"))
	var gen int64
	require.NoError(t, f.store.db.QueryRow("SELECT view_gen FROM file_mtimes WHERE file_path='legacy.go'").Scan(&gen))
	require.Equal(t, o.Graph.ActiveGenerationID, gen)
	require.ErrorIs(t, f.c.CompleteBareOwnerTransition(ctx, m, o.Graph.ActiveGenerationID, "delta"), ErrCatalogStaleGuard)
	m, err = f.c.RecordBareOwnerMutableReceipt(ctx, m, "mutable")
	require.NoError(t, err)
	require.ErrorIs(t, f.c.CompleteBareOwnerTransition(ctx, m, o.Graph.ActiveGenerationID, "delta"), ErrCatalogStaleGuard)
	pub, ok, err := f.c.DedicatedBasePublication(ctx, "graph")
	require.NoError(t, err)
	require.True(t, ok)
	f.authority = pub.Desire.Authority
	f.desire = pub.Desire
	identity := o.Publication.Desire.Identity
	identity.TreeOID = "new-tree"
	f.observe(t, identity)
	full := f.claim(t, "new-full", 0, 0)
	f.publish(t, full)
	f.adopt(t, full)
	require.ErrorIs(t, f.c.CompleteBareOwnerTransition(ctx, m, full.GenerationID, "stale-tree"), ErrCatalogStaleGuard)
	require.NoError(t, f.c.CompleteBareOwnerTransition(ctx, m, full.GenerationID, identity.TreeOID))
	require.Error(t, f.c.UpsertTrackingIntent(ctx, TrackingIntent{IntentID: "again", CheckoutID: "owner", SourceKind: IntentSourceManualConfig, SourceLocator: o.BareRoot, Active: true}))
	require.Error(t, f.c.DeleteCheckout(ctx, "owner"))
	record, ok, err := f.c.BareOwnerTransition(ctx, "graph")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, BareOwnerComplete, record.Phase)
	require.Equal(t, full.GenerationID, record.NewGenerationID)
	pending, err := f.c.ListPendingBareOwnerTransitions(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestBareOwnerTransferRollsBackAndCanCancel(t *testing.T) {
	ctx := t.Context()
	f, o := legacyBareOwner(t)
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	f.exec(t, `CREATE TRIGGER interrupt_bare_owner BEFORE INSERT ON dedicated_base_publications BEGIN SELECT RAISE(ABORT,'interrupted handoff'); END`)
	_, err = f.c.TransferBareOwner(ctx, m, "rotate", 4)
	require.ErrorContains(t, err, "interrupted handoff")
	g, ok, err := f.c.GetDedicatedGraph(ctx, "graph")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, o.Graph, g)
	require.Equal(t, ViewGenerationReady, f.state(t, g.ActiveGenerationID))
	require.NoError(t, f.c.CancelBareOwnerDrain(ctx, m))
	_, ok, err = f.c.BareOwnerTransition(ctx, "graph")
	require.NoError(t, err)
	require.False(t, ok)
	f.adopt(t, o.Publication.Claim)
	next, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	require.NotEqual(t, m.TransitionID, next.TransitionID)
	require.ErrorIs(t, f.c.CancelBareOwnerDrain(ctx, m), ErrCatalogStaleGuard)
}

func TestBareOwnerPinnedHistoricalDeltaRemainsReadableUntilReleased(t *testing.T) {
	ctx := t.Context()
	f, o := legacyBareOwner(t)
	head, lower := o.Graph.ActiveGenerationID, o.Publication.Claim.BaseGenerationID
	feature := f.owner
	feature.CheckoutID, feature.Incarnation, feature.AdminName = "feature", "feature-inc", "feature"
	require.NoError(t, f.c.UpsertCheckout(ctx, feature))
	require.NoError(t, f.c.UpsertCheckoutRoute(ctx, CheckoutRoute{CheckoutID: feature.CheckoutID, GraphID: o.Graph.GraphID, CommitGenerationID: head, State: RouteActive}))
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	_, err = f.c.TransferBareOwner(ctx, m, "new-authority", 5)
	require.NoError(t, err)
	require.ErrorIs(t, f.store.FencePayloadGenerationRetirement(ctx, head, nil), ErrCatalogGenerationReferenced)
	require.ErrorIs(t, f.store.FencePayloadGenerationRetirement(ctx, lower, nil), ErrCatalogGenerationReferenced)
	require.NoError(t, f.c.DeleteCheckoutRoute(ctx, feature.CheckoutID))
	require.ErrorIs(t, f.store.FencePayloadGenerationRetirement(ctx, head, func(id int64) bool { return id == head }), ErrPayloadGenerationInUse)
	require.NotNil(t, f.store.AtGeneration(head).GetNode("retained"))
	for _, id := range []int64{head, lower} {
		require.NoError(t, f.store.RetirePayloadGeneration(ctx, id, nil))
		_, exists, err := f.c.GetViewGeneration(ctx, id)
		require.NoError(t, err)
		require.False(t, exists)
	}
}

func TestBareOwnerMutableReplacementScopesPayloadAndRestubsIncomingCalls(t *testing.T) {
	ctx := t.Context()
	f, _ := seedBareOwnerFixture(t, func(head *Store) { seedSidecarRows(t, head) })
	o := readBareOwnerFixture(t, f.c)
	m, err := f.c.StageBareOwnerTransition(ctx, o)
	require.NoError(t, err)
	m, err = f.c.TransferBareOwner(ctx, m, "target-authority", 5)
	require.NoError(t, err)
	s := f.store
	seedSidecarRows(t, s)
	core := s.AtGeneration(o.Graph.ActiveGenerationID)
	sibling := "sibling/a.go::Caller"
	local := "sibling/a.go::Kept"
	provider := "repo/a.go::Alpha"
	s.AddBatch([]*graph.Node{{ID: sibling, RepoPrefix: "sibling", Kind: graph.KindFunction}, {ID: local, RepoPrefix: "sibling", Kind: graph.KindFunction}}, nil)
	incoming := graph.Edge{From: sibling, To: provider, Kind: graph.EdgeCalls, FilePath: "sibling/a.go", Line: 1, Confidence: 1}
	s.AddEdge(&incoming)
	s.AddEdge(&graph.Edge{From: sibling, To: local, Kind: graph.EdgeCalls, Line: 2})
	require.NoError(t, s.BulkSetFileMtimes("sibling", map[string]int64{"a.go": 99}))
	for _, pair := range []struct {
		gen  int64
		repo string
	}{{0, "repo"}, {0, "sibling"}, {o.Graph.ActiveGenerationID, "repo"}} {
		f.exec(t, `INSERT INTO generation_contract_boundary_baseline VALUES(?,?,'','legacy','fingerprint')`, pair.gen, pair.repo)
	}
	f.exec(t, `INSERT INTO contract_attachments VALUES('repo','owner','legacy','fingerprint',?)`, o.Graph.ActiveGenerationID)
	require.NoError(t, s.EnsureRowCounters(ctx))
	witness, err := s.PayloadInputRevisionContext(ctx)
	require.NoError(t, err)
	oldWitness, err := core.PayloadInputRevisionContext(ctx)
	require.NoError(t, err)
	stub := incoming
	stub.To = "unresolved::Alpha"
	batches := [][]graph.EdgeReindex{{{Edge: &stub, OldTo: incoming.To}}}
	committed, err := s.EvictBareOwnerMutableWithRestubs(ctx, m, witness, batches)
	require.NoError(t, err)
	require.True(t, committed)
	nextWitness, err := core.PayloadInputRevisionContext(ctx)
	require.NoError(t, err)
	require.Equal(t, oldWitness, nextWitness)
	_, err = s.EvictBareOwnerMutableWithRestubs(ctx, m, witness, batches)
	require.ErrorIs(t, err, ErrPayloadInputChanged)
	for _, sidecar := range viewGenSidecars {
		var base, historical int
		q := "SELECT count(*) FILTER(WHERE view_gen=0),count(*) FILTER(WHERE view_gen=?) FROM " + sidecar.table + " WHERE repo_prefix='repo'"
		require.NoError(t, s.db.QueryRowContext(ctx, q, o.Graph.ActiveGenerationID).Scan(&base, &historical))
		require.Zero(t, base, sidecar.table)
		require.Positive(t, historical, sidecar.table)
	}
	for _, fts := range []string{"symbol_fts", "content_fts"} {
		var physical, owned int
		require.NoError(t, s.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM "+fts+" WHERE repo_prefix='repo'),count(*) FROM "+fts+"_rowid WHERE repo_prefix='repo'").Scan(&physical, &owned))
		require.Equal(t, owned, physical, fts)
	}
	edges := s.GetOutEdges(sibling)
	var targets []string
	for _, edge := range edges {
		targets = append(targets, edge.To)
	}
	require.ElementsMatch(t, []string{local, stub.To}, targets)
	require.Nil(t, s.GetNode(provider))
	require.NotNil(t, core.GetNode(provider))
	require.NotNil(t, s.GetNode(sibling))
	var mtime, contracts, attachments int
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT mtime_ns FROM file_mtimes WHERE view_gen=0 AND repo_prefix='sibling'").Scan(&mtime))
	require.Equal(t, 99, mtime)
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM generation_contract_boundary_baseline WHERE (view_gen=0 AND repo_prefix='sibling') OR (view_gen=? AND repo_prefix='repo')", o.Graph.ActiveGenerationID).Scan(&contracts))
	require.Equal(t, 2, contracts)
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM contract_attachments WHERE payload_generation=?", o.Graph.ActiveGenerationID).Scan(&attachments))
	require.Equal(t, 1, attachments)
	counts, err := s.CheckRowCounters(ctx, false)
	require.NoError(t, err)
	require.True(t, counts.Ready)
	require.Empty(t, counts.Drift)
}
