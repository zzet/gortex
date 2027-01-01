package analysis

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

func TestMergeFileImpactsNearestStructuralEvidence(t *testing.T) {
	a := &ImpactResult{
		ByDepth: map[int][]ImpactEntry{
			1: {{ID: "shared", InferredParameterType: true}, {ID: "inferred", InferredParameterType: true}},
			3: {{ID: "closer"}},
		},
		TestFiles:               []string{"z_test.go"},
		AffectedCommunities:     []string{"core"},
		UnverifiedParameterType: true,
	}
	b := &ImpactResult{
		ByDepth: map[int][]ImpactEntry{
			1: {{ID: "closer"}},
			2: {{ID: "shared", RepoPrefix: "other"}, {ID: "inferred", InferredParameterType: true}},
		},
		Risk: RiskMedium, LowerBound: true, Pending: true, CrossRepoImpact: true,
		TestFiles:           []string{"a_test.go", "z_test.go"},
		AffectedCommunities: []string{"web", "core"},
	}
	for _, parts := range [][]*ImpactResult{{a, b}, {b, a}} {
		merged := MergeFileImpacts(parts)
		require.Equal(t, 3, merged.TotalAffected)
		require.Equal(t, 1, merged.InferredCount)
		require.Equal(t, []ImpactEntry{{ID: "closer"}}, merged.ScoredAtDepth(1))
		require.Equal(t, []ImpactEntry{{ID: "shared", RepoPrefix: "other"}}, merged.ScoredAtDepth(2))
		require.Equal(t, merged.ScoredAtDepth(2), merged.ByRepo["other"])
		require.Equal(t, []string{"a_test.go", "z_test.go"}, merged.TestFiles)
		require.Equal(t, []string{"core", "web"}, merged.AffectedCommunities)
		require.True(t, merged.UnverifiedParameterType)
		require.True(t, merged.Pending)
		require.True(t, merged.LowerBound)
		require.Equal(t, RiskMedium, merged.Risk)
	}
}

func TestMergeFileImpactsCombinesLocalRepositories(t *testing.T) {
	g := graph.New()
	var parts []*ImpactResult
	for _, repo := range []string{"api", "worker"} {
		file := repo + "/target.go"
		seed := file + "::Target"
		caller := repo + "/caller.go::Caller"
		g.AddNode(&graph.Node{ID: seed, Name: "Target", Kind: graph.KindFunction, RepoPrefix: repo, FilePath: file})
		g.AddNode(&graph.Node{ID: caller, Name: "Caller", Kind: graph.KindFunction, RepoPrefix: repo, FilePath: repo + "/caller.go"})
		g.AddEdge(&graph.Edge{From: caller, To: seed, Kind: graph.EdgeCalls})
		part := AnalyzeImpactContext(t.Context(), g, []string{seed}, nil, nil)
		require.False(t, part.CrossRepoImpact)
		require.Equal(t, 1, part.TotalAffected)
		parts = append(parts, part)
	}
	merged := MergeFileImpacts(parts)
	require.True(t, merged.CrossRepoImpact)
	require.Len(t, merged.ByRepo, 2)
	for repo, entries := range merged.ByRepo {
		require.Len(t, entries, 1)
		require.Equal(t, repo+"/caller.go::Caller", entries[0].ID)
	}
	// A seed with no dependents still counts. An inferred signature alone does not.
	local := AnalyzeImpactContext(t.Context(), g, []string{"api/caller.go::Caller"}, nil, nil)
	require.Zero(t, local.TotalAffected)
	require.True(t, MergeFileImpacts([]*ImpactResult{local, parts[1]}).CrossRepoImpact)
	inferred := &ImpactResult{ByDepth: map[int][]ImpactEntry{1: {{ID: "inferred", RepoPrefix: "worker", InferredParameterType: true}}}}
	require.False(t, MergeFileImpacts([]*ImpactResult{local, inferred}).CrossRepoImpact)
}

// Count physical rounds, not wall time: a refactor that falls back to one
// traversal per file must fail even when the fixture fits in cache.
type impactGroupReads struct {
	*graph.Graph
	incoming        [][]string
	kinds, metadata int
}

func (r *impactGroupReads) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if !q.Outgoing {
		r.incoming = append(r.incoming, slices.Clone(ids))
	}
	return r.Graph.ReadImpactEdges(ctx, ids, q)
}

func (r *impactGroupReads) GetNodesByIDsContext(_ context.Context, ids []string) (map[string]*graph.Node, error) {
	r.metadata++
	return r.Graph.GetNodesByIDs(ids), nil
}

func (r *impactGroupReads) GetNodeKindsByIDsContext(ctx context.Context, ids []string) (map[string]graph.NodeKindRow, error) {
	r.kinds++
	return graph.GetNodeKindsByIDsContext(ctx, r.Graph, ids)
}

func TestAnalyzeFileImpactsSharedRoundsMatchIndependentWalks(t *testing.T) {
	g := graph.New()
	node := func(id string) {
		g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: id + ".go"})
	}
	call := func(from, to string) {
		g.AddEdge(&graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Confidence: 1})
	}
	for _, id := range []string{"common", "parent", "end_test"} {
		node(id)
	}
	call("parent", "common")
	call("end_test", "parent")
	groups := make([][]string, 15)
	for i := range groups {
		for j := range 2 {
			id := fmt.Sprintf("file%d::F%d", i, j)
			node(id)
			call("common", id)
			groups[i] = append(groups[i], id)
		}
	}
	// Selected files call each other and form a cycle. The two walks
	// must not share a visited set, suppress one another or double count.
	call(groups[1][0], groups[0][0])
	call(groups[0][0], groups[1][0])
	g.AddEdge(&graph.Edge{From: groups[0][0], To: "common", Kind: graph.EdgeImplements})
	for _, published := range []bool{false, true} {
		if published {
			reach.BuildIndex(g)
		}
		r := &impactGroupReads{Graph: g}
		parts := AnalyzeFileImpacts(t.Context(), r, groups, nil, nil)
		if published {
			require.Empty(t, r.incoming)
		} else {
			// 15 independent direct allowances. At depth two the cycle
			// makes two extra frontiers; the implementation edge leaves
			// two distinct sets of callers at depth three.
			require.Len(t, r.incoming, 15+3+2)
			require.Len(t, r.incoming[0], 2)
			require.Equal(t, 4, r.kinds, "seed scope plus one kind read per depth")
		}
		require.Equal(t, 2, r.metadata, "one seed read and one caller read")
		for i, ids := range groups {
			want := AnalyzeImpactContext(t.Context(), g, ids, nil, nil)
			require.Equal(t, want, parts[i], "published=%v group=%d", published, i)
		}
		require.NotEmpty(t, parts[0].Boundaries)
		require.Empty(t, parts[1].Boundaries)
		require.Contains(t, parts[2].TestFiles, "end_test.go")
	}
}

func TestAnalyzeFileImpactsBusySeedDoesNotStarveOtherFiles(t *testing.T) {
	g := graph.New()
	groups := [][]string{{"busy"}, {"quiet"}}
	for _, id := range []string{"busy", "quiet", "consumer"} {
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction})
	}
	g.AddEdge(&graph.Edge{From: "consumer", To: "quiet", Kind: graph.EdgeCalls})
	for i := range maxImpactEntriesPerTier + 20 {
		id := fmt.Sprintf("caller%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction})
		g.AddEdge(&graph.Edge{From: id, To: "busy", Kind: graph.EdgeCalls})
	}
	parts := AnalyzeFileImpacts(t.Context(), g, groups, nil, nil)
	require.True(t, parts[0].Truncated)
	require.False(t, parts[1].Truncated)
	require.Equal(t, 1, parts[1].TotalAffected)
	for i, ids := range groups {
		require.Equal(t, AnalyzeImpactContext(t.Context(), g, ids, nil, nil), parts[i])
	}
}

func TestAnalyzeFileImpactsReaderParity(t *testing.T) {
	groups := [][]string{{"auth.go::ValidateToken", "auth.go::ParseClaims"}, {"db.go::QueryUser"}, {"handler.go::HandleLogin"}}
	for _, path := range []string{"live", "filtered", "sqlite", "published", "lazy"} {
		t.Run(path, func(t *testing.T) {
			reader := impactTestReader(t, path, buildTestGraph(), slices.Concat(groups...))
			parts := AnalyzeFileImpacts(t.Context(), reader, groups, nil, nil)
			if path == "filtered" || path == "live" {
				require.Nil(t, parts, "streaming and custom views use the original walk")
				return
			}
			require.Len(t, parts, len(groups))
			for i, ids := range groups {
				want := AnalyzeImpactContext(t.Context(), reader, ids, nil, nil)
				require.Equal(t, want, parts[i], "group=%d", i)
			}
		})
	}
}

type maskedImpactStore struct{ *hidingImpactReader }

func (r maskedImpactStore) ImpactReachStore() graph.Store { return r.store }

// A fast lookup on a masked store must not read its published base records.
func TestAnalyzeFileImpactsSelectedStore(t *testing.T) {
	g := buildTestGraph()
	reach.BuildIndex(g)
	reader := maskedImpactStore{&hidingImpactReader{Reader: g, store: g, hidden: "handler.go::HandleLogin"}}
	groups := [][]string{{"auth.go::ValidateToken"}, {"db.go::QueryUser"}}
	parts := AnalyzeFileImpacts(t.Context(), reader, groups, nil, nil)
	require.Len(t, parts, len(groups))
	require.Equal(t, 1, parts[0].TotalAffected)
	require.Zero(t, parts[1].TotalAffected)
	for i, ids := range groups {
		want := AnalyzeImpactContext(t.Context(), reader, ids, nil, nil)
		require.Equal(t, want.ByDepth, parts[i].ByDepth)
	}
}

type cancelOnBoundaries struct {
	*graph.Graph
	cancel context.CancelFunc
}

func (r cancelOnBoundaries) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if q.Outgoing && q.Accept(graph.EdgeImplements) {
		r.cancel()
	}
	return graph.ReadImpactEdges(ctx, r.Graph, ids, q)
}

func TestAnalyzeFileImpactsKeepsHydratedEvidenceOnLateCut(t *testing.T) {
	g := newFanInChain(10)
	g.AddNode(&graph.Node{ID: "other", Kind: graph.KindFunction})
	g.AddNode(&graph.Node{ID: "sink_test.go::TestSink", Kind: graph.KindFunction, FilePath: "sink_test.go"})
	g.AddEdge(&graph.Edge{From: "sink_test.go::TestSink", To: "sink", Kind: graph.EdgeCalls})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	parts := AnalyzeFileImpacts(ctx, cancelOnBoundaries{g, cancel}, [][]string{{"sink"}, {"other"}}, nil, nil)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Len(t, parts, 2)
	require.True(t, parts[0].Truncated)
	require.True(t, parts[1].Truncated)
	require.Equal(t, RiskCritical, parts[0].Risk)
	require.Equal(t, 11, parts[0].TotalAffected)
	require.Contains(t, parts[0].TestFiles, "sink_test.go")
}

func TestAnalyzeFileImpactsBusyUnionSpendsOneScanAllowance(t *testing.T) {
	g := newFanInChain(5100)
	g.AddNode(&graph.Node{ID: "other", Kind: graph.KindFunction})
	for i := range 5100 {
		g.AddEdge(&graph.Edge{From: fmt.Sprintf("caller-%d", i), To: "other", Kind: graph.EdgeCalls})
	}
	r := &measuredImpactGraph{Graph: g}
	parts := AnalyzeFileImpacts(t.Context(), r, [][]string{{"sink"}, {"other"}}, nil, nil)
	require.Len(t, parts, 2)
	require.LessOrEqual(t, r.scanned, 10_000, "a failed union must not replay the full per-file budgets")
	for _, p := range parts {
		require.True(t, p.Truncated)
		require.Equal(t, RiskCritical, p.Risk)
		require.Len(t, p.ByDepth[1], maxImpactEntriesPerTier)
	}
}

func TestAnalyzeFileImpactsRejectedEdgesDoNotConsumeAnotherFilesBudget(t *testing.T) {
	g := graph.New()
	for _, id := range []string{"busy", "quiet"} {
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction})
	}
	for i := range 2510 {
		id := fmt.Sprintf("edge%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction})
		kind := graph.EdgeMemberOf
		if i >= 2500 {
			kind = graph.EdgeCalls
		}
		g.AddEdge(&graph.Edge{From: id, To: "busy", Kind: kind, Confidence: 1})
	}
	parts := AnalyzeFileImpacts(t.Context(), g, [][]string{{"busy"}, {"quiet"}}, nil, nil)
	require.Equal(t, 10, parts[0].TotalAffected)
	require.Equal(t, RiskCritical, parts[0].Risk)
	require.False(t, parts[0].Truncated)
	require.Equal(t, AnalyzeImpactContext(t.Context(), g, []string{"busy"}, nil, nil), parts[0])
}
