package store_sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestWithdrawnRepoDeltaWriterPreservesCrossRepoEdgesDuringWithdrawal proves
// that raw store handles used by write-planning (DeltaWriter) stay unfiltered
// while another repository is withdrawn, so editing a live repo B into a
// derived generation preserves B -> A edges instead of silently dropping them.
func TestWithdrawnRepoDeltaWriterPreservesCrossRepoEdgesDuringWithdrawal(t *testing.T) {
	store := openWithdrawnTestStore(t)

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "repoA/a.go::Target", Name: "Target", Kind: graph.KindFunction, FilePath: "repoA/a.go", RepoPrefix: "repoA", Language: "go"},
		{ID: "repoB/b.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "repoB/b.go", RepoPrefix: "repoB", Language: "go"},
		{ID: "repoB/b.go::Keep", Name: "Keep", Kind: graph.KindFunction, FilePath: "repoB/b.go", RepoPrefix: "repoB", Language: "go"},
	}, []*graph.Edge{
		{From: "repoB/b.go::Caller", To: "repoA/a.go::Target", Kind: graph.EdgeCalls, FilePath: "repoB/b.go", Line: 10, CrossRepo: true},
		{From: "repoB/b.go::Caller", To: "repoB/b.go::Keep", Kind: graph.EdgeCalls, FilePath: "repoB/b.go", Line: 11},
	}))

	// Withdraw repoA while live repoB is edited into a derived generation.
	release := store.WithdrawRepoPrefix("repoA")
	defer release()

	// Serving handles hide repoA and the B->A edge.
	serving := store.WithWithdrawnFilter()
	assert.Nil(t, serving.GetNode("repoA/a.go::Target"))
	assert.Len(t, serving.GetOutEdges("repoB/b.go::Caller"), 1)

	// DeltaWriter uses raw store as base: editing repoB/b.go (adding a new
	// symbol in that file) covers repoB/b.go by reading RecordedEdgesAt(fresh)
	// from base. Because raw store is unfiltered, the derived payload preserves
	// B->A edges alongside B->B edges.
	dw := graph.NewDeltaWriter(store, nil)
	dw.AddNode(&graph.Node{ID: "repoB/b.go::Added", Name: "Added", Kind: graph.KindFunction, FilePath: "repoB/b.go", RepoPrefix: "repoB", Language: "go"})

	payload := dw.Payload(nil)
	var payloadTargets []string
	for _, e := range payload.Edges {
		payloadTargets = append(payloadTargets, e.To)
	}
	assert.Contains(t, payloadTargets, "repoA/a.go::Target", "DeltaWriter base read must stay raw and preserve B->A edges in derived payload")
	assert.Contains(t, payloadTargets, "repoB/b.go::Keep")

	// Also confirm a filtered serving handle WOULD have dropped B->A if passed
	// to DeltaWriter — proving raw-by-construction is what protects write paths.
	filteredDW := graph.NewDeltaWriter(serving, nil)
	filteredDW.AddNode(&graph.Node{ID: "repoB/b.go::Added", Name: "Added", Kind: graph.KindFunction, FilePath: "repoB/b.go", RepoPrefix: "repoB", Language: "go"})
	var filteredTargets []string
	for _, e := range filteredDW.Payload(nil).Edges {
		filteredTargets = append(filteredTargets, e.To)
	}
	assert.NotContains(t, filteredTargets, "repoA/a.go::Target")
}

func TestWithdrawnRepoUnscopedLeaksThrowerAndScopedDeadCode(t *testing.T) {
	store := openWithdrawnTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		// Throwers + errors + error_msg strings
		{ID: "app/err.go::AppThrower", Name: "AppThrower", Kind: graph.KindFunction, FilePath: "app/err.go", RepoPrefix: "app", Language: "go", StartLine: 1, EndLine: 25},
		{ID: "app/err.go::AppErr", Name: "AppErr", Kind: graph.KindType, FilePath: "app/err.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/err.go::AppMsg", Name: "app error msg", Kind: graph.KindString, FilePath: "app/err.go", RepoPrefix: "app", Language: "go", Meta: map[string]any{"context": "error_msg"}},
		{ID: "live/err.go::LiveThrower", Name: "LiveThrower", Kind: graph.KindFunction, FilePath: "live/err.go", RepoPrefix: "live", Language: "go", StartLine: 1, EndLine: 25},
		{ID: "live/err.go::LiveErr", Name: "LiveErr", Kind: graph.KindType, FilePath: "live/err.go", RepoPrefix: "live", Language: "go"},
		{ID: "live/err.go::LiveMsg", Name: "live error msg", Kind: graph.KindString, FilePath: "live/err.go", RepoPrefix: "live", Language: "go", Meta: map[string]any{"context": "error_msg"}},

		// Interfaces / types / methods / config keys
		{ID: "app/iface.go::AppIface", Name: "AppIface", Kind: graph.KindInterface, FilePath: "app/iface.go", RepoPrefix: "app", Language: "go", Meta: map[string]any{"methods": []string{"Do"}}},
		{ID: "app/iface.go::AppImpl", Name: "AppImpl", Kind: graph.KindType, FilePath: "app/iface.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/iface.go::AppImpl.Do", Name: "Do", Kind: graph.KindMethod, FilePath: "app/iface.go", RepoPrefix: "app", Language: "go", StartLine: 10, EndLine: 20},
		{ID: "live/iface.go::LiveIface", Name: "LiveIface", Kind: graph.KindInterface, FilePath: "live/iface.go", RepoPrefix: "live", Language: "go", Meta: map[string]any{"methods": []string{"Do"}}},
		{ID: "live/iface.go::LiveImpl", Name: "LiveImpl", Kind: graph.KindType, FilePath: "live/iface.go", RepoPrefix: "live", Language: "go"},
		{ID: "live/iface.go::LiveImpl.Do", Name: "Do", Kind: graph.KindMethod, FilePath: "live/iface.go", RepoPrefix: "live", Language: "go", StartLine: 10, EndLine: 20},
		{ID: "app/cfg.go::AppKey", Name: "APP_KEY", Kind: graph.KindConfigKey, FilePath: "app/cfg.go", RepoPrefix: "app", Language: "go"},
		{ID: "live/cfg.go::LiveKey", Name: "LIVE_KEY", Kind: graph.KindConfigKey, FilePath: "live/cfg.go", RepoPrefix: "live", Language: "go"},
	}, []*graph.Edge{
		// Throws + emits
		{From: "app/err.go::AppThrower", To: "app/err.go::AppErr", Kind: graph.EdgeThrows, FilePath: "app/err.go", Line: 5},
		{From: "app/err.go::AppThrower", To: "app/err.go::AppMsg", Kind: graph.EdgeEmits, FilePath: "app/err.go", Line: 5},
		{From: "live/err.go::LiveThrower", To: "live/err.go::LiveErr", Kind: graph.EdgeThrows, FilePath: "live/err.go", Line: 5},
		{From: "live/err.go::LiveThrower", To: "app/err.go::AppErr", Kind: graph.EdgeThrows, FilePath: "live/err.go", Line: 6, CrossRepo: true},
		{From: "live/err.go::LiveThrower", To: "live/err.go::LiveMsg", Kind: graph.EdgeEmits, FilePath: "live/err.go", Line: 5},
		{From: "live/err.go::LiveThrower", To: "app/err.go::AppMsg", Kind: graph.EdgeEmits, FilePath: "live/err.go", Line: 6, CrossRepo: true},

		// Implements + member_of + config reads
		{From: "app/iface.go::AppImpl", To: "app/iface.go::AppIface", Kind: graph.EdgeImplements, FilePath: "app/iface.go", Line: 1},
		{From: "live/iface.go::LiveImpl", To: "app/iface.go::AppIface", Kind: graph.EdgeImplements, FilePath: "live/iface.go", Line: 2, CrossRepo: true},
		{From: "live/iface.go::LiveImpl", To: "live/iface.go::LiveIface", Kind: graph.EdgeImplements, FilePath: "live/iface.go", Line: 3},
		{From: "app/iface.go::AppImpl.Do", To: "app/iface.go::AppImpl", Kind: graph.EdgeMemberOf, FilePath: "app/iface.go", Line: 10},
		{From: "live/iface.go::LiveImpl.Do", To: "live/iface.go::LiveImpl", Kind: graph.EdgeMemberOf, FilePath: "live/iface.go", Line: 10},
		{From: "app/err.go::AppThrower", To: "app/cfg.go::AppKey", Kind: graph.EdgeReadsConfig, FilePath: "app/err.go", Line: 7},
		{From: "live/err.go::LiveThrower", To: "app/cfg.go::AppKey", Kind: graph.EdgeReadsConfig, FilePath: "live/err.go", Line: 7, CrossRepo: true},
		{From: "live/err.go::LiveThrower", To: "live/cfg.go::LiveKey", Kind: graph.EdgeReadsConfig, FilePath: "live/err.go", Line: 8},
	}))

	require.NoError(t, store.SetRepoIndexState(graph.RepoIndexState{RepoPrefix: "app", IndexedSHA: "aaa"}))
	require.NoError(t, store.SetRepoIndexState(graph.RepoIndexState{RepoPrefix: "live", IndexedSHA: "bbb"}))

	release := store.WithdrawRepoPrefix("app")
	defer release()

	serving := store.WithWithdrawnFilter()

	// 1. ThrowerErrorSurface excludes withdrawn throwers, targets, and emitted messages.
	rows := serving.ThrowerErrorSurface("")
	require.Len(t, rows, 1)
	assert.Equal(t, "live/err.go::LiveThrower", rows[0].ThrowerID)
	assert.Equal(t, []string{"live/err.go::LiveErr"}, rows[0].ErrorTargets)
	assert.Equal(t, []string{"live error msg"}, rows[0].ErrorMsgs)

	// 2. NodesByKindInScope (nil prefixes AND explicit prefixes) & NodesByKindInRepos.
	var unscopedFuncs []string
	for n := range serving.NodesByKindInScope(graph.KindFunction, nil, graph.NodeScope{}) {
		unscopedFuncs = append(unscopedFuncs, n.ID)
	}
	assert.Equal(t, []string{"live/err.go::LiveThrower"}, unscopedFuncs)

	var explicitScopeFuncs []string
	for n := range serving.NodesByKindInScope(graph.KindFunction, []string{"app", "live"}, graph.NodeScope{}) {
		explicitScopeFuncs = append(explicitScopeFuncs, n.ID)
	}
	assert.Equal(t, []string{"live/err.go::LiveThrower"}, explicitScopeFuncs)

	var withdrawnOnlyScope []string
	for n := range serving.NodesByKindInScope(graph.KindFunction, []string{"app"}, graph.NodeScope{}) {
		withdrawnOnlyScope = append(withdrawnOnlyScope, n.ID)
	}
	assert.Empty(t, withdrawnOnlyScope)

	var inReposFuncs []string
	for n := range serving.NodesByKindInRepos(graph.KindFunction, []string{"app", "live"}) {
		inReposFuncs = append(inReposFuncs, n.ID)
	}
	assert.Equal(t, []string{"live/err.go::LiveThrower"}, inReposFuncs)

	// 3. IfaceImplementsRows & ifaceImplementsRowsInReposFiltered.
	impls := serving.IfaceImplementsRows()
	require.Len(t, impls, 1)
	assert.Equal(t, "live/iface.go::LiveImpl", impls[0].TypeID)
	assert.Equal(t, "live/iface.go::LiveIface", impls[0].IfaceID)

	scopedImpls, err := serving.ifaceImplementsRowsInReposFiltered(ctx, nil, graph.OutlineEdgeFilter{})
	require.NoError(t, err)
	require.Len(t, scopedImpls, 1)
	assert.Equal(t, "live/iface.go::LiveImpl", scopedImpls[0].TypeID)

	scopedExplicitImpls, err := serving.ifaceImplementsRowsInReposFiltered(ctx, []string{"app", "live"}, graph.OutlineEdgeFilter{})
	require.NoError(t, err)
	require.Len(t, scopedExplicitImpls, 1)
	assert.Equal(t, "live/iface.go::LiveIface", scopedExplicitImpls[0].IfaceID)

	// 4. MemberMethodsByType & StructuralParentEdges & ExtractCandidates.
	methods := serving.MemberMethodsByType()
	assert.NotContains(t, methods, "app/iface.go::AppImpl")
	assert.Contains(t, methods, "live/iface.go::LiveImpl")

	parents := serving.StructuralParentEdges()
	require.Len(t, parents, 1)
	assert.Equal(t, "live/iface.go::LiveImpl", parents[0].FromID)
	assert.Equal(t, "live/iface.go::LiveIface", parents[0].ToID)

	extracts := serving.ExtractCandidates([]graph.EdgeKind{graph.EdgeCalls}, 5, 0, 0, "")
	for _, ex := range extracts {
		assert.NotContains(t, ex.NodeID, "app/")
	}

	// 5. GetRepoIndexState hides withdrawn repo on serving handle, visible on raw.
	_, ok, err := serving.GetRepoIndexState("app")
	require.NoError(t, err)
	assert.False(t, ok)
	st, ok, err := serving.GetRepoIndexState("live")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "bbb", st.IndexedSHA)
	_, rawOK, err := store.GetRepoIndexState("app")
	require.NoError(t, err)
	assert.True(t, rawOK)

	// 6. ScanRepoCapabilityEdges excludes withdrawn sources and targets (both unscoped and explicit).
	var capTargets []string
	serving.ScanRepoCapabilityEdges(nil, 100, func(page []graph.RepoCapabilityEdge) bool {
		for _, r := range page {
			capTargets = append(capTargets, r.Identity.From+"->"+r.Identity.To)
		}
		return true
	})
	assert.Equal(t, []string{"live/err.go::LiveThrower->live/cfg.go::LiveKey"}, capTargets)

	capTargets = nil
	serving.ScanRepoCapabilityEdges([]string{"app", "live"}, 100, func(page []graph.RepoCapabilityEdge) bool {
		for _, r := range page {
			capTargets = append(capTargets, r.Identity.From+"->"+r.Identity.To)
		}
		return true
	})
	assert.Equal(t, []string{"live/err.go::LiveThrower->live/cfg.go::LiveKey"}, capTargets)
}

func TestWithdrawnRepoAnalysisGenerationReadsExcludeWithdrawn(t *testing.T) {
	store := openWithdrawnTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/main.go::Hub", Name: "Hub", Kind: graph.KindFunction, FilePath: "app/main.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/only.go::AppOnly", Name: "AppOnly", Kind: graph.KindFunction, FilePath: "app/only.go", RepoPrefix: "app", Language: "go"},
		{ID: "live/main.go::Svc", Name: "Svc", Kind: graph.KindFunction, FilePath: "live/main.go", RepoPrefix: "live", Language: "go"},
	}, nil))

	rev := store.AnalysisMutationRevision()
	genID, accepted, err := store.BeginAnalysisGeneration(rev, graph.AnalysisGenerationHeader{
		FormatVersion:  77,
		NodeCount:      3,
		CommunityCount: 2,
		ProcessCount:   2,
		PageRankMax:    0.9,
		AuthorityMax:   0.9,
		HubMax:         0.9,
		Modularity:     0.5,
	})
	require.NoError(t, err)
	require.True(t, accepted)

	// comm-mixed has both app (which is the hub!) and live; comm-app has only app.
	_, err = store.AppendAnalysisCommunities(rev, genID, []graph.AnalysisCommunitySummary{
		{ID: "comm-app", Label: "App", Hub: "app/only.go::AppOnly", Size: 1, Files: []string{"app/only.go"}},
		{ID: "comm-mixed", Label: "Mixed", Hub: "app/main.go::Hub", Size: 2, Files: []string{"app/main.go", "live/main.go"}},
	})
	require.NoError(t, err)
	_, err = store.AppendAnalysisNodes(rev, genID, []graph.AnalysisNodeMetric{
		{NodeID: "app/main.go::Hub", CommunityID: "comm-mixed", PageRank: 0.9, Authority: 0.9, Hub: 0.9},
		{NodeID: "app/only.go::AppOnly", CommunityID: "comm-app", PageRank: 0.8, Authority: 0.8, Hub: 0.8},
		{NodeID: "live/main.go::Svc", CommunityID: "comm-mixed", PageRank: 0.4, Authority: 0.4, Hub: 0.4},
	})
	require.NoError(t, err)
	_, err = store.AppendAnalysisProcesses(rev, genID, []graph.AnalysisProcessSummary{
		{ID: "proc-app", Name: "AppFlow", EntryPoint: "app/main.go::Hub", StepCount: 1, Score: 1.0, Files: []string{"app/main.go"}},
		{ID: "proc-mixed", Name: "LiveFlow", EntryPoint: "live/main.go::Svc", StepCount: 2, Score: 0.8, Files: []string{"live/main.go", "app/main.go"}},
	}, []graph.AnalysisProcessStep{
		{ProcessID: "proc-app", NodeID: "app/main.go::Hub", Ordinal: 0, Depth: 0},
		{ProcessID: "proc-mixed", NodeID: "live/main.go::Svc", Ordinal: 0, Depth: 0},
		{ProcessID: "proc-mixed", NodeID: "app/main.go::Hub", Ordinal: 1, Depth: 1},
	})
	require.NoError(t, err)
	_, err = store.PutAnalysisBlob(rev, genID, graph.AnalysisBlob{Component: graph.AnalysisBlobAdjacency, Payload: []byte("csr-data")})
	require.NoError(t, err)
	_, err = store.PutAnalysisBlob(rev, genID, graph.AnalysisBlob{Component: graph.AnalysisBlobLeiden, Payload: []byte("leiden-data")})
	require.NoError(t, err)
	for comp, cnt := range map[graph.AnalysisComponent]int{
		graph.AnalysisComponentNodes:       3,
		graph.AnalysisComponentCommunities: 2,
		graph.AnalysisComponentProcesses:   2,
		graph.AnalysisComponentConcepts:    0,
		graph.AnalysisComponentAdjacency:   1,
		graph.AnalysisComponentLeiden:      1,
	} {
		_, err = store.SealAnalysisComponent(rev, genID, comp, cnt)
		require.NoError(t, err)
	}
	ok, err := store.ActivateAnalysisGeneration(rev, genID)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.SaveAnalysisHotspots(ctx, rev, genID, []byte("hotspots-blob")))

	release := store.WithdrawRepoPrefix("app")
	defer release()

	serving := store.WithWithdrawnFilter()

	// ScopedAnalysisCommunitySummaries excludes comm-app and clears withdrawn c.hub on comm-mixed.
	scopedComms, _, err := serving.ScopedAnalysisCommunitySummaries(genID, graph.NodeScope{}, 10, "")
	require.NoError(t, err)
	require.Len(t, scopedComms, 1)
	assert.Equal(t, "comm-mixed", scopedComms[0].ID)
	assert.Empty(t, scopedComms[0].Hub, "withdrawn hub ID must be cleared in ScopedAnalysisCommunitySummaries")

	// ListAnalysisCommunitySummaries excludes comm-app, clears withdrawn hub, and filters withdrawn files.
	listComms, _, err := serving.ListAnalysisCommunitySummaries(genID, 10, "")
	require.NoError(t, err)
	require.Len(t, listComms, 1)
	assert.Equal(t, "comm-mixed", listComms[0].ID)
	assert.Empty(t, listComms[0].Hub)
	assert.Equal(t, []string{"live/main.go"}, listComms[0].Files)

	// AnalysisNodeMetrics / TryAnalysisNodeMetrics / List / Top exclude withdrawn nodes.
	metrics, err := serving.AnalysisNodeMetrics(genID, []string{"app/main.go::Hub", "live/main.go::Svc"})
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	assert.Equal(t, "live/main.go::Svc", metrics[0].NodeID)

	tryMetrics, err := serving.TryAnalysisNodeMetrics(genID, []string{"app/main.go::Hub", "live/main.go::Svc"})
	require.NoError(t, err)
	require.Len(t, tryMetrics, 1)
	assert.Equal(t, "live/main.go::Svc", tryMetrics[0].NodeID)

	listedNodes, _, err := serving.ListAnalysisNodeMetrics(genID, 10, "")
	require.NoError(t, err)
	require.Len(t, listedNodes, 1)
	assert.Equal(t, "live/main.go::Svc", listedNodes[0].NodeID)

	topNodes, _, err := serving.TopAnalysisNodeMetrics(genID, graph.AnalysisMetricPageRank, 1, nil)
	require.NoError(t, err)
	require.Len(t, topNodes, 1)
	assert.Equal(t, "live/main.go::Svc", topNodes[0].NodeID)

	tryTop, _, err := serving.TryTopAnalysisNodeMetrics(genID, graph.AnalysisMetricPageRank, 1, nil)
	require.NoError(t, err)
	require.Len(t, tryTop, 1)
	assert.Equal(t, "live/main.go::Svc", tryTop[0].NodeID)

	// Community members exclude withdrawn nodes.
	members, _, err := serving.AnalysisCommunityMembers(genID, "comm-mixed", 10, "")
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal(t, "live/main.go::Svc", members[0].NodeID)

	// Processes, steps, processes-for-nodes, memberships exclude withdrawn entries & files.
	procs, _, err := serving.ListAnalysisProcessSummaries(genID, 10, "")
	require.NoError(t, err)
	require.Len(t, procs, 1)
	assert.Equal(t, "proc-mixed", procs[0].ID)
	assert.Equal(t, []string{"live/main.go"}, procs[0].Files)

	steps, _, err := serving.AnalysisProcessSteps(genID, "proc-mixed", 10, -1)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, "live/main.go::Svc", steps[0].NodeID)

	procForNodes, err := serving.AnalysisProcessesForNodes(genID, []string{"app/main.go::Hub", "live/main.go::Svc"})
	require.NoError(t, err)
	require.Len(t, procForNodes, 1)
	assert.Equal(t, "live/main.go::Svc", procForNodes[0].NodeID)

	memberships, err := serving.AnalysisMembershipsContext(ctx, genID, []string{"app/main.go::Hub", "live/main.go::Svc"})
	require.NoError(t, err)
	require.Len(t, memberships, 1)
	assert.Equal(t, "live/main.go::Svc", memberships[0].NodeID)

	// Hotspots and opaque CSR/Leiden blobs treat withdrawn state as a cache miss
	// and never overwrite the durable blob while withdrawn.
	hotBlob, err := serving.LoadAnalysisHotspots(ctx, genID)
	require.NoError(t, err)
	assert.Nil(t, hotBlob)
	require.NoError(t, serving.SaveAnalysisHotspots(ctx, rev, genID, []byte("overwritten")))

	adjBlob, found, err := serving.LoadAnalysisBlob(genID, graph.AnalysisBlobAdjacency)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, adjBlob)

	// Once released, the original durable hotspots and blobs remain intact.
	release()
	restoredHot, err := serving.LoadAnalysisHotspots(ctx, genID)
	require.NoError(t, err)
	assert.Equal(t, []byte("hotspots-blob"), restoredHot)
	restoredAdj, found, err := serving.LoadAnalysisBlob(genID, graph.AnalysisBlobAdjacency)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, []byte("csr-data"), restoredAdj)
}

func TestWithdrawnRepoMultiPrefixSQLVariableHeadroom(t *testing.T) {
	store := openWithdrawnTestStore(t)

	// Seed 240 live edges + withdrawn edges across 3 departing repos so a
	// fallback variable limit (999) requires batching across >1 statement.
	const totalLive = 240
	var nodes []*graph.Node
	var edges []*graph.Edge
	var lookup []graph.EdgeIdentity

	nodes = append(nodes, &graph.Node{ID: "live/src.go::Src", Name: "Src", Kind: graph.KindFunction, FilePath: "live/src.go", RepoPrefix: "live", Language: "go"})
	for i := 0; i < totalLive; i++ {
		dst := fmt.Sprintf("live/dst_%03d.go::Fn%03d", i, i)
		nodes = append(nodes, &graph.Node{ID: dst, Name: fmt.Sprintf("Fn%03d", i), Kind: graph.KindFunction, FilePath: fmt.Sprintf("live/dst_%03d.go", i), RepoPrefix: "live", Language: "go"})
		e := &graph.Edge{From: "live/src.go::Src", To: dst, Kind: graph.EdgeCalls, FilePath: "live/src.go", Line: i + 1}
		edges = append(edges, e)
		lookup = append(lookup, graph.EdgeIdentityFor(e))
	}
	for _, repo := range []string{"dep1", "dep2", "dep3"} {
		dst := repo + "/a.go::Gone"
		nodes = append(nodes, &graph.Node{ID: dst, Name: "Gone", Kind: graph.KindFunction, FilePath: repo + "/a.go", RepoPrefix: repo, Language: "go"})
		e := &graph.Edge{From: "live/src.go::Src", To: dst, Kind: graph.EdgeCalls, FilePath: "live/src.go", Line: 900, CrossRepo: true}
		edges = append(edges, e)
		lookup = append(lookup, graph.EdgeIdentityFor(e))
	}
	require.NoError(t, store.AddBatchChecked(nodes, edges))

	for _, withdrawn := range [][]string{{"dep1", "dep2"}, {"dep1", "dep2", "dep3"}} {
		t.Run(fmt.Sprintf("%d_withdrawn_prefixes", len(withdrawn)), func(t *testing.T) {
			store.writeMu.Lock()
			store.batchVariableLimit = sqliteFallbackVariableLimit // 999
			limitBefore := store.batchVariableLimit
			store.writeMu.Unlock()

			var releases []func()
			for _, p := range withdrawn {
				releases = append(releases, store.WithdrawRepoPrefix(p))
			}
			defer func() {
				for _, rel := range releases {
					rel()
				}
			}()

			serving := store.WithWithdrawnFilter()
			found, stats := serving.findEdgesByIdentities(lookup)

			// Total bound SQL variables per statement:
			//   stats.MaxKeys*5 (VALUES rows) + 1 (view_gen) + 10*len(withdrawn) (edgeKeyNotWithdrawnSQL)
			maxVars := stats.MaxKeys*exactEdgeIdentityParamsPerRow + 1 + 10*len(withdrawn)
			assert.LessOrEqual(t, maxVars, limitBefore, "must stay within SQLite variable limit without spilling past headroom")
			assert.Zero(t, stats.Retries, "must not need variable-limit retry")
			assert.Equal(t, limitBefore, store.edgeIdentityVariableLimit(), "must not shrink cached batchVariableLimit")
			wantFound := totalLive + (3 - len(withdrawn))
			assert.Len(t, found, wantFound)
			for id := range found {
				for _, p := range withdrawn {
					assert.False(t, strings.HasPrefix(id.To, p+"/"))
				}
			}
		})
	}
}

// TestWithdrawnRepoStringsReplaceSplicesInjectPredicate guards every
// strings.Replace-spliced withdrawal query against silent no-ops if a query
// template is reformatted in the future.
func TestWithdrawnRepoStringsReplaceSplicesInjectPredicate(t *testing.T) {
	w := &withdrawnRepoSet{
		set:  map[string]struct{}{"app": {}},
		list: []string{"app"},
	}
	edgePred, _ := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
	eEdgePred, _ := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
	edgesEdgePred, _ := w.edgeKeyNotWithdrawnSQL("edges.from_key", "edges.to_key")
	fromPred, _ := w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
	toPred, _ := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
	nodeNotIn, _ := w.notInSQL("n.repo_prefix")
	bareNotIn, _ := w.notInSQL("repo_prefix")
	ftsNotIn, _ := w.notInSQL("symbol_fts_rowid.repo_prefix")

	cases := []struct {
		name   string
		base   string
		needle string
		inject string
	}{
		{
			name:   "boundedIncomingAdjacencySQL",
			base:   boundedIncomingAdjacencySQL(2),
			needle: "\nLIMIT ?",
			inject: " AND " + edgePred + "\nLIMIT ?",
		},
		{
			name:   "boundedOutgoingAdjacencySQL",
			base:   boundedOutgoingAdjacencySQL(2),
			needle: "\nLIMIT ?",
			inject: " AND " + edgePred + "\nLIMIT ?",
		},
		{
			name:   "boundedOutgoingSiteAdjacencySQL",
			base:   boundedOutgoingSiteAdjacencySQL(2),
			needle: "\nLIMIT ?",
			inject: " AND " + edgePred + "\nLIMIT ?",
		},
		{
			name:   "boundedEdgeExistenceQuery",
			base:   boundedEdgeExistenceQuery(2),
			needle: "\n    LIMIT 1",
			inject: "\n      AND " + edgesEdgePred + "\n    LIMIT 1",
		},
		{
			name:   "exactEdgeIdentityQuery",
			base:   exactEdgeIdentityQuery(2),
			needle: "\nORDER BY e.id",
			inject: "\n  AND " + eEdgePred + "\nORDER BY e.id",
		},
		{
			name:   "edgeCandidatesEndpointQuery",
			base:   edgeCandidatesEndpointQuery(2),
			needle: "ORDER BY ",
			inject: "AND " + eEdgePred + "\n\t       ORDER BY ",
		},
		{
			name:   "edgeCandidatesExactSiteQuery",
			base:   edgeCandidatesExactSiteQuery(2),
			needle: "ORDER BY ",
			inject: "AND " + eEdgePred + "\n\t       ORDER BY ",
		},
		{
			name:   "edgeCandidatesAnySiteQuery",
			base:   edgeCandidatesAnySiteQuery(2),
			needle: "ORDER BY ",
			inject: "AND " + eEdgePred + "\n\t       ORDER BY ",
		},
		{
			name: "nameCandidateSQL",
			base: func() string {
				q, _ := nameCandidateSQL(0, "Run", graph.NameSearchFilter{})
				return q
			}(),
			needle: " ORDER BY id",
			inject: " AND " + bareNotIn + " ORDER BY id",
		},
		{
			name:   "nodesByKindsPageSQL",
			base:   nodesByKindsPageSQL(2),
			needle: " ORDER BY id LIMIT ?",
			inject: " AND " + bareNotIn + " ORDER BY id LIMIT ?",
		},
		{
			name:   "edgeKindPageSQL",
			base:   edgeKindPageSQL(lookupEdgeCols),
			needle: " ORDER BY id LIMIT ?",
			inject: " AND " + edgePred + " ORDER BY id LIMIT ?",
		},
		{
			name:   "fileImportersSQL",
			base:   fileImportersSQL,
			needle: "\n\t\tORDER BY nf.file_path",
			inject: " AND " + nodeNotIn + "\n\t\tORDER BY nf.file_path",
		},
		{
			name:   "externalCallPageSQL_byTarget",
			base:   externalCallPageSQL(true),
			needle: " ORDER BY ",
			inject: " AND " + eEdgePred + " ORDER BY ",
		},
		{
			name:   "externalCallPageSQL_byKind",
			base:   externalCallPageSQL(false),
			needle: " ORDER BY ",
			inject: " AND " + eEdgePred + " ORDER BY ",
		},
		{
			name: "deadCodeNodeScopeVerdictPageSQLInWorkspace_from",
			base: func() string {
				q, _ := deadCodeNodeScopeVerdictPageSQLInWorkspace(1, false, false, false, nil, graph.OutlineEdgeFilter{})
				return q
			}(),
			needle: ") FROM nodes AS n",
			inject: " AND " + fromPred + ") FROM nodes AS n",
		},
		{
			name: "deadCodeNodeScopeVerdictPageSQLInWorkspace_node",
			base: func() string {
				q, _ := deadCodeNodeScopeVerdictPageSQLInWorkspace(1, false, false, false, nil, graph.OutlineEdgeFilter{})
				return q
			}(),
			needle: " AND n.id > ?",
			inject: " AND " + nodeNotIn + " AND n.id > ?",
		},
		{
			name:   "deadCodeVerdictPageSQL_0_from",
			base:   deadCodeVerdictPageSQL(0),
			needle: deadCodeNotOwnBindingSQL + ")",
			inject: deadCodeNotOwnBindingSQL + " AND " + fromPred + ")",
		},
		{
			name:   "deadCodeVerdictPageSQL_2_node",
			base:   deadCodeVerdictPageSQL(2),
			needle: " ORDER BY n.id LIMIT ?",
			inject: " AND " + nodeNotIn + " ORDER BY n.id LIMIT ?",
		},
		{
			name:   "memberMethodsByTypeSQL",
			base:   memberMethodsByTypeSQL,
			needle: "\nORDER BY e.id",
			inject: "\n  AND " + nodeNotIn + " AND " + toPred + "\nORDER BY e.id",
		},
		{
			name:   "capabilityProjectionPageQuery_all",
			base:   capabilityProjectionPageQuery(0, true),
			needle: "\nORDER BY e.id\nLIMIT ?",
			inject: "\n  AND " + nodeNotIn + "\n  AND " + toPred + "\nORDER BY e.id\nLIMIT ?",
		},
		{
			name:   "capabilityProjectionPageQuery_scoped",
			base:   capabilityProjectionPageQuery(0, false),
			needle: "\nORDER BY e.id\nLIMIT ?",
			inject: "\n  AND " + nodeNotIn + "\n  AND " + toPred + "\nORDER BY e.id\nLIMIT ?",
		},
		{
			name:   "symbolFTSViewBatchQuery",
			base:   symbolFTSViewBatchQuery(2, 0),
			needle: " ORDER BY ",
			inject: " AND (symbol_fts_rowid.view_gen != 0 OR " + ftsNotIn + ") ORDER BY ",
		},
		{
			name:   "buildBFSQuery_forward",
			base:   buildBFSQuery(graph.DirectionForward, 1, 2, true),
			needle: " AND e.view_gen = ?\n",
			inject: " AND e.view_gen = ? AND " + nodeNotIn + "\n",
		},
		{
			name:   "buildBFSQuery_backward",
			base:   buildBFSQuery(graph.DirectionBackward, 1, 2, false),
			needle: " AND e.view_gen = ?\n",
			inject: " AND e.view_gen = ? AND " + nodeNotIn + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spliced := spliceWithdrawnSQL(tc.base, tc.needle, tc.inject)
			require.NotEqual(t, tc.base, spliced, "withdrawal splice needle %q did not match %s", tc.needle, tc.name)
			assert.Contains(t, spliced, tc.inject, "spliced query %s must contain withdrawal predicate", tc.name)
			assert.Contains(t, spliced, "repo_prefix", "spliced query %s must reference repo_prefix", tc.name)
		})
	}

	// Verify spliceWithdrawnSQL panics loudly if a future SQL edit breaks,
	// duplicates, or empties an anchor.
	assert.PanicsWithValue(t, `store_sqlite: missing withdrawn-repo SQL anchor "MISSING_ANCHOR" in query: SELECT 1`, func() {
		_ = spliceWithdrawnSQL("SELECT 1", "MISSING_ANCHOR", "REPLACEMENT")
	})
	assert.PanicsWithValue(t, `store_sqlite: duplicate withdrawn-repo SQL anchor "ORDER BY" in query: SELECT 1 ORDER BY a UNION SELECT 2 ORDER BY b`, func() {
		_ = spliceWithdrawnSQL("SELECT 1 ORDER BY a UNION SELECT 2 ORDER BY b", "ORDER BY", "AND x ORDER BY")
	})
	assert.PanicsWithValue(t, `store_sqlite: empty withdrawn-repo SQL anchor in query: SELECT 1`, func() {
		_ = spliceWithdrawnSQL("SELECT 1", "", "REPLACEMENT")
	})

	// Verify empty prefix withdrawal is an intentional no-op.
	store := openWithdrawnTestStore(t)
	epBefore := store.WithdrawnRepoEpoch()
	rel := store.WithdrawRepoPrefix("")
	assert.Equal(t, epBefore, store.WithdrawnRepoEpoch())
	assert.Empty(t, store.WithdrawnRepoPrefixes())
	rel()
	assert.Equal(t, epBefore, store.WithdrawnRepoEpoch())
}

// TestSymbolFTSCorpusStampAgreesAfterWithdrawalEnds verifies that
// symbolFTSCorpusStamp checks whether any non-allowed prefix is currently
// withdrawn rather than checking withdrawnEpoch != 0, so after the first
// untrack completes, filtered and raw stamps agree again.
func TestSymbolFTSCorpusStampAgreesAfterWithdrawalEnds(t *testing.T) {
	store := openWithdrawnTestStore(t)
	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::B", Name: "B", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, nil))
	require.NoError(t, store.BulkUpsertSymbolFTS("alpha", []graph.SymbolFTSItem{{NodeID: "alpha/a.go::A", Tokens: "A alpha"}}))
	require.NoError(t, store.BulkUpsertSymbolFTS("beta", []graph.SymbolFTSItem{{NodeID: "beta/b.go::B", Tokens: "B beta"}}))

	serving := store.WithWithdrawnFilter()
	rawBefore := store.symbolFTSCorpusStamp()
	assert.Equal(t, rawBefore, serving.symbolFTSCorpusStamp(), "at 0 withdrawn, raw and filtered stamps must agree")

	release := store.WithdrawRepoPrefix("alpha")
	// While alpha is actively withdrawn: filtered stamp differs from raw,
	// while AllowingWithdrawn("alpha") agrees with raw.
	assert.NotEqual(t, store.symbolFTSCorpusStamp(), serving.symbolFTSCorpusStamp(),
		"while alpha is withdrawn, filtered base stamp must differ from raw stamp")
	assert.Equal(t, store.symbolFTSCorpusStamp(), serving.AllowingWithdrawn("alpha").symbolFTSCorpusStamp(),
		"AllowingWithdrawn covering all withdrawn prefixes must agree with raw stamp")
	release()

	// After the first untrack finishes (epoch > 0, 0 currently withdrawn),
	// filtered and raw stamps must agree again.
	require.Greater(t, store.WithdrawnRepoEpoch(), uint64(0))
	assert.Equal(t, store.symbolFTSCorpusStamp(), serving.symbolFTSCorpusStamp(),
		"after withdrawal ends (epoch > 0, 0 withdrawn), filtered and raw corpus stamps must agree again")
}

// TestSymbolSearchCoreKeyKeepsRawKeyForDerivedGenerations verifies that
// derived-generation handles (viewGen > 0) keep the raw core key even while a
// base-corpus withdrawal is active, avoiding a cold un-evicted FTSRanker per
// view search, while filtered base-generation handles return nil during an
// active withdrawal instead of allocating a second leaked ranker key.
func TestSymbolSearchCoreKeyKeepsRawKeyForDerivedGenerations(t *testing.T) {
	store := openWithdrawnTestStore(t)
	serving := store.WithWithdrawnFilter()
	derivedRaw := store.AtGeneration(1)
	derivedServing := serving.AtGeneration(1)

	rawKey := store.SymbolSearchCoreKey()
	require.NotNil(t, rawKey)
	assert.Equal(t, rawKey, serving.SymbolSearchCoreKey())
	assert.Equal(t, rawKey, derivedRaw.SymbolSearchCoreKey())
	assert.Equal(t, rawKey, derivedServing.SymbolSearchCoreKey())

	release := store.WithdrawRepoPrefix("alpha")
	// Derived generations are never withdrawal-filtered; they must keep rawKey.
	assert.Equal(t, rawKey, derivedRaw.SymbolSearchCoreKey())
	assert.Equal(t, rawKey, derivedServing.SymbolSearchCoreKey(),
		"derived-generation filtered handles must keep the raw core key during active withdrawals")
	assert.Equal(t, rawKey, derivedServing.AllowingWithdrawn("alpha").SymbolSearchCoreKey(),
		"derived-generation allowing handles must keep the raw core key during active withdrawals")
	// Filtered base handle returns nil during active withdrawal so no second
	// un-evicted FTSRanker is allocated in the global ftsRankers map.
	assert.Nil(t, serving.SymbolSearchCoreKey(),
		"filtered base handle must return nil during active withdrawal rather than allocating an un-evicted ranker key")
	assert.Equal(t, rawKey, store.SymbolSearchCoreKey(),
		"raw unfiltered handle must keep rawKey during active withdrawal")
	release()

	// Once nothing is withdrawn, filtered base handle shares rawKey again.
	assert.Equal(t, rawKey, serving.SymbolSearchCoreKey(),
		"filtered base handle must share rawKey again once withdrawal ends")
}

// TestReadImpactEdgesAndImpactSitesFilterWithdrawnRepos verifies that the
// impact_edges.go SQL readers exclude withdrawn repositories on filtered
// serving handles (without consuming LIMIT slots) while raw and
// AllowingWithdrawn handles still observe them.
func TestReadImpactEdgesAndImpactSitesFilterWithdrawnRepos(t *testing.T) {
	store := openWithdrawnTestStore(t)
	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "alpha/a.go::Target", Name: "Target", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
		{ID: "beta/b.go::Target", Name: "Target", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, []*graph.Edge{
		{From: "alpha/a.go::Caller", To: "beta/b.go::Target", Kind: graph.EdgeCalls, FilePath: "alpha/a.go", Line: 10, CrossRepo: true},
		{From: "beta/b.go::Caller", To: "beta/b.go::Target", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 20},
		{From: "beta/b.go::Caller", To: "alpha/a.go::Target", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 30, CrossRepo: true},
	}))

	serving := store.WithWithdrawnFilter()
	release := store.WithdrawRepoPrefix("alpha")
	defer release()

	// Incoming edges to beta/b.go::Target with Limit=1: alpha's edge must NOT
	// leak or consume the LIMIT slot, so beta/b.go::Caller is still returned.
	inBatch, err := serving.ReadImpactEdges(t.Context(), []string{"beta/b.go::Target"}, graph.ImpactEdgeQuery{
		Outgoing:  false,
		Limit:     1,
		ScanLimit: 10,
	})
	require.NoError(t, err)
	require.Len(t, inBatch.Rows["beta/b.go::Target"], 1)
	assert.Equal(t, "beta/b.go::Caller", inBatch.Rows["beta/b.go::Target"][0].From)

	// Resumable multi-page ReadImpactEdges (exercises afterID != 0 UNION ALL path):
	// add a second non-matching edge kind before EdgeCalls so the first page
	// rejects it and resumes with afterID != 0.
	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "beta/b.go::Caller2", Name: "Caller2", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, []*graph.Edge{
		{From: "beta/b.go::Caller2", To: "beta/b.go::Target", Kind: graph.EdgeImports, FilePath: "beta/b.go", Line: 1},
		{From: "alpha/a.go::Caller", To: "beta/b.go::Target", Kind: graph.EdgeReferences, FilePath: "alpha/a.go", Line: 11, CrossRepo: true},
		{From: "beta/b.go::Caller2", To: "beta/b.go::Target", Kind: graph.EdgeReferences, FilePath: "beta/b.go", Line: 21},
	}))
	resumableBatch, err := serving.ReadImpactEdges(t.Context(), []string{"beta/b.go::Target"}, graph.ImpactEdgeQuery{
		Outgoing:  false,
		Limit:     2,
		ScanLimit: 20,
		Accept:    func(k graph.EdgeKind) bool { return k == graph.EdgeReferences || k == graph.EdgeCalls },
	})
	require.NoError(t, err)
	for _, e := range resumableBatch.Rows["beta/b.go::Target"] {
		assert.NotEqual(t, "alpha/a.go::Caller", e.From, "resumable ReadImpactEdges must never leak withdrawn alpha")
	}
	assert.Len(t, resumableBatch.Rows["beta/b.go::Target"], 2)

	// Outgoing edges from beta/b.go::Caller must exclude the edge into withdrawn alpha.
	outBatch, err := serving.ReadImpactEdges(t.Context(), []string{"beta/b.go::Caller"}, graph.ImpactEdgeQuery{
		Outgoing:  true,
		Limit:     10,
		ScanLimit: 10,
	})
	require.NoError(t, err)
	require.Len(t, outBatch.Rows["beta/b.go::Caller"], 1)
	assert.Equal(t, "beta/b.go::Target", outBatch.Rows["beta/b.go::Caller"][0].To)

	// AllowingWithdrawn("alpha") sees all 5 incoming edges (3 beta + 2 alpha),
	// while filtered serving without allowance sees only the 3 beta edges.
	filteredAllBatch, err := serving.ReadImpactEdges(t.Context(), []string{"beta/b.go::Target"}, graph.ImpactEdgeQuery{
		Outgoing:  false,
		Limit:     10,
		ScanLimit: 10,
	})
	require.NoError(t, err)
	assert.Len(t, filteredAllBatch.Rows["beta/b.go::Target"], 3)

	allowedBatch, err := serving.AllowingWithdrawn("alpha").ReadImpactEdges(t.Context(), []string{"beta/b.go::Target"}, graph.ImpactEdgeQuery{
		Outgoing:  false,
		Limit:     10,
		ScanLimit: 10,
	})
	require.NoError(t, err)
	assert.Len(t, allowedBatch.Rows["beta/b.go::Target"], 5)

	// ImpactSitesInRepoContext must not report withdrawn alpha sites on filtered handle,
	// while AllowingWithdrawn("alpha") and beta still answer true.
	alphaSites, err := serving.ImpactSitesInRepoContext(t.Context(), []string{"alpha/a.go"}, "alpha")
	require.NoError(t, err)
	assert.Empty(t, alphaSites)

	betaSites, err := serving.ImpactSitesInRepoContext(t.Context(), []string{"beta/b.go"}, "beta")
	require.NoError(t, err)
	assert.True(t, betaSites["beta/b.go"])

	allowedSites, err := serving.AllowingWithdrawn("alpha").ImpactSitesInRepoContext(t.Context(), []string{"alpha/a.go"}, "alpha")
	require.NoError(t, err)
	assert.True(t, allowedSites["alpha/a.go"])
}

// TestRound4ImpactReadsDoNotBlockOnWriteMuWhileWithdrawn verifies that
// ReadImpactEdges and ImpactSitesInRepoContext do not acquire s.writeMu when a
// repository withdrawal is active, so reads never stall behind an active purge
// holding the write lock.
func TestRound4ImpactReadsDoNotBlockOnWriteMuWhileWithdrawn(t *testing.T) {
	store := openWithdrawnTestStore(t)
	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
		{ID: "beta/b.go::Target", Name: "Target", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, []*graph.Edge{
		{From: "alpha/a.go::Caller", To: "beta/b.go::Target", Kind: graph.EdgeCalls, FilePath: "alpha/a.go", Line: 10, CrossRepo: true},
		{From: "beta/b.go::Caller", To: "beta/b.go::Target", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 20},
	}))

	release := store.WithdrawRepoPrefix("alpha")
	defer release()
	serving := store.WithWithdrawnFilter()

	// Hold writeMu for the duration of the impact reads (simulating an in-flight purge).
	store.writeMu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			store.writeMu.Unlock()
		}
	}
	defer unlock()

	done := make(chan error, 1)
	go func() {
		batch, err := serving.ReadImpactEdges(t.Context(), []string{"beta/b.go::Target"}, graph.ImpactEdgeQuery{
			Outgoing:  false,
			Limit:     10,
			ScanLimit: 10,
		})
		if err != nil {
			done <- err
			return
		}
		if len(batch.Rows["beta/b.go::Target"]) != 1 {
			done <- fmt.Errorf("expected 1 visible impact edge, got %d", len(batch.Rows["beta/b.go::Target"]))
			return
		}
		sites, err := serving.ImpactSitesInRepoContext(t.Context(), []string{"beta/b.go"}, "beta")
		if err != nil {
			done <- err
			return
		}
		if !sites["beta/b.go"] {
			done <- fmt.Errorf("expected beta/b.go site to be visible")
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		unlock()
		<-done
		t.Fatal("ReadImpactEdges / ImpactSitesInRepoContext blocked on writeMu while a repository was withdrawn")
	}
}

// TestWithdrawnCancellableScansAndAnalysisPagesGap verifies the merged
// origin/main paths:
//  1. AllNodesLight and AllEdges honor WithCancellableScans while withdrawn
//     repo filtering is active (returning early on a cancelled context without
//     panicking) and still exclude withdrawn rows on a live context.
//  2. BindAnalysisPages().EdgesLightSeq preserves withdrawn edge exclusion when
//     edgesLightGapEnd skips row-ID gaps across scan windows.
func TestWithdrawnCancellableScansAndAnalysisPagesGap(t *testing.T) {
	store := openWithdrawnTestStore(t)
	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::A1", Name: "A1", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "alpha/a.go::A2", Name: "A2", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::B1", Name: "B1", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
		{ID: "beta/b.go::B2", Name: "B2", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
		{ID: "beta/b.go::B3", Name: "B3", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, []*graph.Edge{
		{From: "alpha/a.go::A1", To: "alpha/a.go::A2", Kind: graph.EdgeCalls, FilePath: "alpha/a.go", Line: 1},
		{From: "beta/b.go::B1", To: "beta/b.go::B2", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 2},
		{From: "beta/b.go::B1", To: "alpha/a.go::A2", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 3, CrossRepo: true},
	}))

	// Create a row-ID gap larger than edgeRowIDScanWindow so edgesLightSeqPages
	// exercises edgesLightGapEnd across windows.
	for _, sym := range []string{"beta/b.go::B2", "beta/b.go::B3"} {
		_, err := store.writerDB.Exec(`INSERT OR IGNORE INTO symbol_ids(text) VALUES(?)`, sym)
		require.NoError(t, err)
	}
	_, err := store.writerDB.Exec(`INSERT OR IGNORE INTO edge_paths(text) VALUES(?)`, "beta/b.go")
	require.NoError(t, err)
	_, err = store.writerDB.Exec(
		`INSERT INTO edges(id, from_key, to_key, kind, file_key, line, view_gen)
		 VALUES(?, (SELECT key FROM symbol_ids WHERE text = ?), (SELECT key FROM symbol_ids WHERE text = ?), ?, (SELECT key FROM edge_paths WHERE text = ?), ?, ?)`,
		int64(edgeRowIDScanWindow*3+7), "beta/b.go::B2", "beta/b.go::B3", string(graph.EdgeCalls), "beta/b.go", 4, baseViewGeneration,
	)
	require.NoError(t, err)

	release := store.WithdrawRepoPrefix("alpha")
	defer release()
	serving := store.WithWithdrawnFilter()

	// Live filtered AllNodesLight / AllEdges exclude withdrawn alpha.
	liveNodes := serving.AllNodesLight()
	require.Len(t, liveNodes, 3)
	for _, n := range liveNodes {
		assert.Equal(t, "beta", n.RepoPrefix)
	}
	liveEdges := serving.AllEdges()
	require.Len(t, liveEdges, 2)
	for _, e := range liveEdges {
		assert.NotContains(t, e.From, "alpha/")
		assert.NotContains(t, e.To, "alpha/")
	}

	// Cancelled cancellable-scan context stops AllNodesLight and AllEdges early.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	bound := serving.WithReadContext(graph.WithCancellableScans(cancelled))
	assert.Empty(t, bound.AllNodesLight())
	assert.Empty(t, bound.AllEdges())

	// Analysis-paged EdgesLightSeq skips the row-ID gap and still filters alpha.
	paged, ok := serving.BindAnalysisPages().(graph.LightEdgeSequencer)
	require.True(t, ok)
	var seen []string
	for e := range paged.EdgesLightSeq(graph.EdgeCalls) {
		seen = append(seen, e.From+"->"+e.To)
	}
	assert.ElementsMatch(t, []string{
		"beta/b.go::B1->beta/b.go::B2",
		"beta/b.go::B2->beta/b.go::B3",
	}, seen)
}
