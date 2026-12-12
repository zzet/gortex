package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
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
	assert.NotNil(t, historical.GetNode(historicalProvider))
	assert.Equal(t, mtimesBefore, store.LoadFileMtimes("b"))
	assert.ElementsMatch(t, goBefore, store.GetOutEdges(goCaller), "rollback must preserve exact resolved Go edges and parallels")
	assert.ElementsMatch(t, npmBefore, store.GetOutEdges(npmCaller), "rollback must preserve exact resolved npm calls and parallels")
	assert.ElementsMatch(t, importsBefore, store.GetOutEdges(npmFile), "rollback must preserve exact npm import evidence")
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

// TestDrainCancelBeforeUntrackFinalizesParkedGoCalls verifies that cancelling
// the yielding base drain mid-way leaves surviving Go module references intact
// so the subsequent retry runs the atomic restub + purge cut and finalizes the
// parked Go calls into external-call targets rather than leaving them parked.
func TestDrainCancelBeforeUntrackFinalizesParkedGoCalls(t *testing.T) {
	mi, g, repos := goModuleLifecycleFixture(t, "sqlite")
	store := g.(*store_sqlite.Store)
	for _, entry := range repos[:2] {
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}
	require.Equal(t, "b/lib.go::Hello", goModuleLifecycleCall(t, store).To)

	// Populate enough unreferenced base rows in "b" to trigger the multi-chunk drain.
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
	require.NoError(t, store.AddBatchChecked(nodes, edges))

	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		if prefix == "b" && phase == "unreferenced_nodes" {
			cancel()
		}
	})
	t.Cleanup(restore)

	err := store.DrainUnreferencedBaseRepoRowsContext(cancelCtx, "b")
	require.ErrorIs(t, err, context.Canceled)
	restore()

	// Partial drain shrank "b" without touching the consumer's Go call edge or
	// the target node "b/lib.go::Hello".
	remaining := store.GetRepoNodes("b")
	require.NotEmpty(t, remaining)
	require.Less(t, len(remaining), extraNodes)
	require.NotNil(t, store.GetNode("b/lib.go::Hello"))
	require.Equal(t, "b/lib.go::Hello", goModuleLifecycleCall(t, store).To,
		"canceling mid-drain must not alter or park consumer Go calls")

	// Retry drains the remaining unreferenced rows and runs the atomic untrack
	// cut, finalizing the parked Go call to external-call::dep::...
	require.NoError(t, store.DrainUnreferencedBaseRepoRowsContext(t.Context(), "b"))
	_, _, err = mi.UntrackRepoChecked(t.Context(), "b")
	require.NoError(t, err)
	assert.Empty(t, store.GetRepoNodes("b"))
	assert.Equal(t, "external-call::dep::example.org/library", goModuleLifecycleCall(t, store).To,
		"parked Go call must be finalized on retry, not left unresolved")
	assert.Empty(t, revisionCallTargets(store, "a/main.go::Caller", graph.EdgeCrossRepoCalls))
}
