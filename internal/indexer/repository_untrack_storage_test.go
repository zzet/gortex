//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/reconcile"
)

func TestUntrackRepositoryPayloadKeepsInboundAndAnalysisOnDeleteAbort(t *testing.T) {
	mi, g, repos := goModuleLifecycleFixture(t, "sqlite")
	store := g.(*store_sqlite.Store)
	mi.registry.Register(languages.NewTypeScriptExtractor())
	writePackageJSON(t, repos[1].Path, `{"name":"p","exports":"./index.ts"}`)
	writeWorkspaceFile(t, repos[1].Path, "index.ts", "export function f() { return 42; }\n")
	writePackageJSON(t, repos[0].Path, `{"name":"app","dependencies":{"p":"^1"}}`)
	writeWorkspaceFile(t, repos[0].Path, "app.ts", "import { f } from 'p'; export function run() { return f(); }\n")
	for _, entry := range repos[:2] {
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}

	const goCaller, goProvider = "a/main.go::Caller", "b/lib.go::Hello"
	const npmFile, npmCaller, npmProvider = "a/app.ts", "a/app.ts::run", "b/index.ts::f"
	goCall := goModuleLifecycleCall(t, store)
	require.Equal(t, goProvider, goCall.To)
	require.True(t, goCall.CrossRepo)
	require.NotEmpty(t, goCall.Meta["go_import"])
	require.Equal(t, []string{npmProvider}, revisionCallTargets(store, npmCaller, graph.EdgeCalls))
	require.Contains(t, revisionCallTargets(store, npmFile, graph.EdgeImports), npmProvider)
	goBefore := store.GetOutEdges(goCaller)
	npmBefore := store.GetOutEdges(npmCaller)
	importsBefore := store.GetOutEdges(npmFile)
	mtimesBefore := store.LoadFileMtimes("b")
	require.Contains(t, mtimesBefore, "lib.go")

	// All-generation payload cleanup must include this historical provider
	// row while retaining the other owner's row in the same generation.
	const historicalProvider, historicalSurvivor = "b/lib.go::History", "a/main.go::History"
	historical := store.AtGeneration(77)
	require.NoError(t, historical.AddBatchChecked([]*graph.Node{
		{ID: historicalProvider, Name: "History", Kind: graph.KindFunction, RepoPrefix: "b", FilePath: "b/lib.go"},
		{ID: historicalSurvivor, Name: "History", Kind: graph.KindFunction, RepoPrefix: "a", FilePath: "a/main.go"},
	}, nil))
	require.NotNil(t, historical.GetNode(historicalProvider))
	analysisID, revision := activateUntrackStorageAnalysis(t, store, goProvider)

	// Fail at the actual final node delete, after the purge's edge and sidecar
	// statements have run. The trigger is installed only in this test's store.
	// No hook substitutes for a repository owner or a SQLite write boundary.
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER test_untrack_payload_abort
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'b'
		BEGIN SELECT RAISE(ABORT, 'fixture provider payload delete refused'); END`)
	require.NoError(t, err)
	_, _, err = mi.UntrackRepoChecked(t.Context(), "b")
	require.ErrorContains(t, err, "fixture provider payload delete refused")

	assert.NotNil(t, store.GetNode(goProvider))
	assert.NotNil(t, store.GetNode(npmProvider))
	serving := store.WithWithdrawnFilter()
	assert.Nil(t, serving.GetNode(goProvider), "rollback retry must keep repo withdrawn on serving reads without visibility flapping")
	assert.Nil(t, serving.GetNode(npmProvider), "rollback retry must keep repo withdrawn on serving reads without visibility flapping")
	assert.NotNil(t, historical.GetNode(historicalProvider))
	assert.Equal(t, mtimesBefore, store.LoadFileMtimes("b"))
	assert.ElementsMatch(t, goBefore, store.GetOutEdges(goCaller), "rollback must preserve exact resolved Go edges and parallels")
	assert.ElementsMatch(t, npmBefore, store.GetOutEdges(npmCaller), "rollback must preserve exact resolved npm calls and parallels")
	assert.ElementsMatch(t, importsBefore, store.GetOutEdges(npmFile), "rollback must preserve exact npm import evidence")
	assert.Empty(t, serving.GetOutEdges(goCaller), "serving handle must keep hiding edges to withdrawn repo across rollback retries")
	assert.Equal(t, revision, store.AnalysisMutationRevision(), "rollback cannot publish a graph revision")
	header, found, err := store.LoadActiveAnalysisHeader(77)
	require.NoError(t, err)
	assert.True(t, found, "rollback must retain the persisted active analysis")
	assert.Equal(t, analysisID, header.GenerationID)

	// A later ordinary untrack must do real work and keep the surviving
	// consumers usable. This test asserts payload and analysis, and leaves
	// public owner admission and postcommit config to their separate witness.
	_, err = db.ExecContext(t.Context(), `DROP TRIGGER test_untrack_payload_abort`)
	require.NoError(t, err)
	_, _, err = mi.UntrackRepoChecked(t.Context(), "b")
	require.NoError(t, err)
	assert.Nil(t, store.GetNode(goProvider))
	assert.Nil(t, store.GetNode(npmProvider))
	assert.Nil(t, historical.GetNode(historicalProvider))
	assert.NotNil(t, historical.GetNode(historicalSurvivor))
	assert.Empty(t, store.LoadFileMtimes("b"))
	assert.Equal(t, "external-call::dep::example.org/library", goModuleLifecycleCall(t, store).To)
	assert.Empty(t, revisionCallTargets(store, goCaller, graph.EdgeCrossRepoCalls))
	assert.Equal(t, []string{"unresolved::f"}, revisionCallTargets(store, npmCaller, graph.EdgeCalls))
	assert.Empty(t, revisionCallTargets(store, npmCaller, graph.EdgeCrossRepoCalls))
	assert.Contains(t, revisionCallTargets(store, npmFile, graph.EdgeImports), "external::p::f")
	_, found, err = store.LoadActiveAnalysisHeader(77)
	require.NoError(t, err)
	assert.False(t, found, "committed removal must invalidate the old analysis")
}

func activateUntrackStorageAnalysis(t *testing.T, store *store_sqlite.Store, nodeID string) (int64, uint64) {
	t.Helper()
	revision := store.AnalysisMutationRevision()
	id, accepted, err := store.BeginAnalysisGeneration(revision, graph.AnalysisGenerationHeader{
		FormatVersion: 77, NodeCount: 1, CommunityCount: 1,
	})
	require.NoError(t, err)
	require.True(t, accepted)
	check := func(accepted bool, err error) {
		t.Helper()
		require.NoError(t, err)
		require.True(t, accepted)
	}
	check(store.AppendAnalysisCommunities(revision, id, []graph.AnalysisCommunitySummary{{ID: "provider", Label: "Provider", Size: 1}}))
	check(store.AppendAnalysisNodes(revision, id, []graph.AnalysisNodeMetric{{NodeID: nodeID, CommunityID: "provider"}}))
	check(store.PutAnalysisBlob(revision, id, graph.AnalysisBlob{Component: graph.AnalysisBlobAdjacency, Payload: []byte("adjacency")}))
	check(store.PutAnalysisBlob(revision, id, graph.AnalysisBlob{Component: graph.AnalysisBlobLeiden, Payload: []byte("leiden")}))
	for component, rows := range map[graph.AnalysisComponent]int{
		graph.AnalysisComponentNodes:       1,
		graph.AnalysisComponentCommunities: 1,
		graph.AnalysisComponentProcesses:   0,
		graph.AnalysisComponentConcepts:    0,
		graph.AnalysisComponentAdjacency:   1,
		graph.AnalysisComponentLeiden:      1,
	} {
		check(store.SealAnalysisComponent(revision, id, component, rows))
	}
	check(store.ActivateAnalysisGeneration(revision, id))
	header, found, err := store.LoadActiveAnalysisHeader(77)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, id, header.GenerationID)
	return id, revision
}

// TestDrainCancelBeforeUntrackFinalizesParkedGoCalls drives an untrack with
// >900 base rows through CheckoutLifecycle and releaseRepositoryGraph, cancels
// the yielding base drain mid-way, and verifies that surviving Go module
// references stay intact and a restart finishes the purge and finalizes the
// parked Go call into an external-call target.
func TestDrainCancelBeforeUntrackFinalizesParkedGoCalls(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(func() { f.close() })
	ctx := context.Background()

	aRoot := f.gitRepo("a")
	bRoot := f.gitRepo("b")
	writeFile(t, filepath.Join(aRoot, "go.mod"), "module example.org/caller\n")
	writeFile(t, filepath.Join(aRoot, "main.go"), "package caller\nimport library \"example.org/library\"\nfunc Caller() { library.Hello() }\n")
	writeFile(t, filepath.Join(bRoot, "go.mod"), "module example.org/library\n")
	writeFile(t, filepath.Join(bRoot, "lib.go"), "package library\nfunc Hello() {}\n")

	aEntry := config.RepoEntry{Path: aRoot, Name: "a", Workspace: "shared"}
	bEntry := config.RepoEntry{Path: bRoot, Name: "b", Workspace: "shared"}
	_, err := f.lc.Register(ctx, aEntry, TrackSourceCLI)
	require.NoError(t, err)
	bReg, err := f.lc.Register(ctx, bEntry, TrackSourceCLI)
	require.NoError(t, err)
	_, err = f.mi.TrackRepoCtx(ctx, aEntry)
	require.NoError(t, err)
	_, err = f.mi.TrackRepoCtx(ctx, bEntry)
	require.NoError(t, err)
	require.Equal(t, "b/lib.go::Hello", goModuleLifecycleCall(t, f.store).To)

	// Populate enough unreferenced base rows in "b" to trigger the multi-chunk
	// drain inside releaseRepositoryGraph.
	const extraNodes = 1500
	nodes := make([]*graph.Node, 0, extraNodes)
	edges := make([]*graph.Edge, 0, extraNodes)
	for i := 0; i < extraNodes; i++ {
		id := fmt.Sprintf("b/pkg_%04d.go::Extra%04d", i/20, i)
		nodes = append(nodes, &graph.Node{
			ID:         id,
			Name:       fmt.Sprintf("Extra%04d", i),
			RepoPrefix: "b",
			FilePath:   fmt.Sprintf("b/pkg_%04d.go", i/20),
			Language:   "go",
			Kind:       graph.KindFunction,
		})
		if i > 0 {
			edges = append(edges, &graph.Edge{
				From:     nodes[i-1].ID,
				To:       id,
				Kind:     graph.EdgeCalls,
				FilePath: nodes[i-1].FilePath,
				Line:     10 + i,
			})
		}
	}
	require.NoError(t, f.store.AddBatchChecked(nodes, edges))

	// Hold the initial untrack pending with a pinned reader, stop the cleanup
	// runtime, release the reader, and restart so the cleanup journal drives
	// releaseRepositoryGraph on resume with a cancellable context.
	pin := f.lc.ViewLeases().AcquireBaseCorpus("b")
	require.True(t, pin.OwnerPinned())
	out, err := f.lc.Untrack(ctx, bRoot)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending)
	f.lc.StopRepositoryCleanupForTest()
	pin.Release()
	f.restart()

	// Seed with deferral enabled so the cleanup state initializes and its
	// producers drain cleanly, then release the hold without waking the
	// background retry timer so our controlled Resume call exercises
	// releaseRepositoryGraph directly.
	f.lc.EnableDeferredSeedRetirements()
	require.NoError(t, f.lc.Seed(ctx))
	f.lc.repositoryCleanupMu.Lock()
	rt := f.lc.repositoryCleanup
	f.lc.repositoryCleanupMu.Unlock()
	require.NotNil(t, rt)
	rt.mu.Lock()
	st := rt.states[bReg.GraphID]
	rt.mu.Unlock()
	require.NotNil(t, st)
	select {
	case <-st.waitReady:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup producers never drained")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var drainChunks atomic.Int32
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		if prefix == "b" {
			drainChunks.Add(1)
			if phase == "unreferenced_nodes" {
				cancel()
			}
		}
	})
	t.Cleanup(restore)

	// Unhold the graph without waking the background retry timer so this
	// controlled Resume call exercises releaseRepositoryGraph directly.
	f.lc.unholdRepositoryCleanup(bReg.GraphID)
	err = f.lc.rec.Resume(cancelCtx)
	require.ErrorIs(t, err, context.Canceled)
	restore()
	require.GreaterOrEqual(t, drainChunks.Load(), int32(2),
		"releaseRepositoryGraph must invoke the yielding base drain for >900 base rows")

	// Partial drain shrank "b" without touching the consumer's Go call edge or
	// the target node "b/lib.go::Hello", while serving reads keep hiding "b"
	// because the interrupted drain is still retryable.
	serving := f.store.WithWithdrawnFilter()
	assert.Empty(t, serving.GetRepoNodes("b"))
	assert.Nil(t, serving.GetNode("b/lib.go::Hello"))
	remaining := f.store.GetRepoNodes("b")
	require.NotEmpty(t, remaining)
	require.Less(t, len(remaining), extraNodes)
	require.NotNil(t, f.store.GetNode("b/lib.go::Hello"))
	require.Equal(t, "b/lib.go::Hello", goModuleLifecycleCall(t, f.store).To,
		"canceling mid-drain must not alter or park consumer Go calls")

	// Stop and restart like a daemon crash: the untrack journal entry cannot
	// be refused. Enable deferred seed retirements and warm-load the surviving
	// consumer "a" (just as daemon warmup does) before releasing the hold so
	// finalizeParkedGoCalls resolves "a"'s parked call with "a"'s metadata.
	f.lc.StopRepositoryCleanupForTest()
	f.restart()
	f.lc.EnableDeferredSeedRetirements()
	require.NoError(t, f.lc.Seed(ctx))
	_, err = f.mi.ReconcileRepoCtx(ctx, aEntry, f.store.LoadFileMtimes("a"))
	require.NoError(t, err)
	f.lc.ReleaseHeldRepositoryCleanups()
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, graphPresent, gErr := f.catalog.GetDedicatedGraph(ctx, bReg.GraphID)
		require.NoError(t, gErr)
		entries, jErr := f.catalog.ListCleanupEntries(ctx)
		require.NoError(t, jErr)
		if !graphPresent && len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("interrupted untrack did not finish after drain cancel: graph=%v entries=%+v", graphPresent, entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.Empty(t, f.store.GetRepoNodes("b"))
	assert.Equal(t, "external-call::dep::example.org/library", goModuleLifecycleCall(t, f.store).To,
		"parked Go call must be finalized on retry, not left unresolved")
	assert.Empty(t, revisionCallTargets(f.store, "a/main.go::Caller", graph.EdgeCrossRepoCalls))
}

// TestAutomaticCleanupSkipsBaseDrainWhenConfigKept verifies that an automatic
// cleanup whose cause keeps the repository's configuration (reconcile_removal /
// reconcile_availability) does not pre-drain base rows before the atomic purge.
// If that cleanup is interrupted before the purge commits and later refused on
// restart, all base nodes, outgoing edges, and file_mtimes remain whole.
// The contract rows can be rebuilt, so their drain does run.
func TestAutomaticCleanupSkipsBaseDrainWhenConfigKept(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(func() { f.close() })
	ctx := context.Background()

	root := f.gitRepo("auto-kept")
	reg, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "auto-kept"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reg.CatalogErr)

	const extraNodes = 1500
	nodes := make([]*graph.Node, 0, extraNodes)
	edges := make([]*graph.Edge, 0, extraNodes-1)
	for i := 0; i < extraNodes; i++ {
		id := fmt.Sprintf("auto-kept/pkg_%04d.go::Fn%04d", i/20, i)
		nodes = append(nodes, &graph.Node{
			ID:         id,
			Name:       fmt.Sprintf("Fn%04d", i),
			RepoPrefix: "auto-kept",
			FilePath:   fmt.Sprintf("auto-kept/pkg_%04d.go", i/20),
			Language:   "go",
			Kind:       graph.KindFunction,
		})
		if i > 0 {
			edges = append(edges, &graph.Edge{
				From:     nodes[i-1].ID,
				To:       id,
				Kind:     graph.EdgeCalls,
				FilePath: nodes[i-1].FilePath,
				Line:     10 + i,
			})
		}
	}
	require.NoError(t, f.store.AddBatchChecked(nodes, edges))
	require.NoError(t, f.store.BulkSetFileMtimes("auto-kept", map[string]int64{"pkg_0000.go": 42}))
	nodesBefore := len(f.store.GetRepoNodes("auto-kept"))
	require.GreaterOrEqual(t, nodesBefore, extraNodes)
	mtimesBefore := f.store.LoadFileMtimes("auto-kept")
	require.Equal(t, int64(42), mtimesBefore["pkg_0000.go"])
	receipt := graph.ContractBoundaryReceipt{
		RepoPrefix: "auto-kept", FilePath: "auto-kept/pkg_0000.go", Version: contractBoundaryReceiptVersion,
		Fingerprint: "receipt", SourceFingerprint: "source", Payload: []byte("{}"),
	}
	require.NoError(t, f.store.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{receipt}))

	finish, err := (cleanupHooks{l: f.lc}).BeginGraphCleanupAttempt(ctx, reg.GraphID, reconcile.CauseReconcileRemoval)
	require.NoError(t, err)
	defer finish()

	f.lc.repositoryCleanupMu.Lock()
	rt := f.lc.repositoryCleanup
	f.lc.repositoryCleanupMu.Unlock()
	require.NotNil(t, rt)
	rt.mu.Lock()
	st := rt.states[reg.GraphID]
	rt.mu.Unlock()
	require.NotNil(t, st)
	select {
	case <-st.waitReady:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup producers never drained")
	}

	// Refuse the final atomic node delete to simulate an interruption before
	// PurgeRepoWithRestubsContext commits. Because the drain must be skipped
	// for reconcile_removal, no base nodes or outgoing edges may be missing.
	db, err := sql.Open("sqlite", f.store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TRIGGER test_auto_cleanup_abort
		BEFORE DELETE ON nodes WHEN OLD.repo_prefix = 'auto-kept'
		BEGIN SELECT RAISE(ABORT, 'simulated interruption before atomic purge'); END`)
	require.NoError(t, err)

	var drainChunks, contractChunks atomic.Int32
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		switch {
		case prefix != "auto-kept":
		case phase == "contract_rows":
			contractChunks.Add(1)
		default:
			drainChunks.Add(1)
		}
	})
	t.Cleanup(restore)

	err = f.lc.releaseRepositoryGraph(ctx, reg.GraphID)
	require.ErrorContains(t, err, "simulated interruption before atomic purge")
	restore()

	require.Zero(t, drainChunks.Load(),
		"automatic cleanup that keeps configuration must not pre-drain base rows")
	require.Positive(t, contractChunks.Load(), "the contract rows must not wait for the single purge transaction")
	row, _, err := f.store.ContractBoundaryReceiptContext(ctx, "auto-kept", "", receipt.FilePath)
	require.NoError(t, err)
	require.Nil(t, row)
	require.Equal(t, nodesBefore, len(f.store.GetRepoNodes("auto-kept")),
		"all base nodes must remain intact when atomic purge rolls back")
	require.Len(t, f.store.GetOutEdges(nodes[0].ID), 1,
		"outgoing base edges must remain intact when drain is skipped")
	serving := f.store.WithWithdrawnFilter()
	require.Empty(t, serving.GetRepoNodes("auto-kept"),
		"rollback retry must keep repo withdrawn on serving reads instead of flapping visibility")
	require.Empty(t, serving.GetOutEdges(nodes[0].ID),
		"serving handle must keep hiding outgoing edges across rollback retries")
	require.Equal(t, mtimesBefore, f.store.LoadFileMtimes("auto-kept"))
}
