package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Embedding Reader hides optional capabilities to exercise the original
// outline implementation as an independent oracle for the golden results.
type legacyOutlineReader struct{ graph.Reader }

type outlineCountingReader struct {
	*store_sqlite.Store
	allNodes, allNodesLight, allEdges, aggregates int
	lookedUp                                      []string
	lookupBatches                                 [][]string
	communityQueries                              int
	source                                        *outlineCountingReader
}

func (r *outlineCountingReader) AllNodes() []*graph.Node {
	r.counters().allNodes++
	return r.Store.AllNodes()
}
func (r *outlineCountingReader) AllNodesLight() []*graph.Node {
	r.counters().allNodesLight++
	return r.Store.AllNodesLight()
}
func (r *outlineCountingReader) AllEdges() []*graph.Edge {
	r.counters().allEdges++
	return r.Store.AllEdges()
}
func (r *outlineCountingReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	r.counters().lookedUp = append(r.counters().lookedUp, ids...)
	r.counters().lookupBatches = append(r.counters().lookupBatches, append([]string(nil), ids...))
	return r.Store.GetNodesByIDs(ids)
}
func (r *outlineCountingReader) OutlineNodeIDsInScope(scope graph.NodeScope, ids []string) ([]string, error) {
	r.counters().lookedUp = append(r.counters().lookedUp, ids...)
	r.counters().lookupBatches = append(r.counters().lookupBatches, append([]string(nil), ids...))
	return r.Store.OutlineNodeIDsInScope(scope, ids)
}

func (r *outlineCountingReader) ScopedOutlineCounts(scope graph.NodeScope) (graph.OutlineCounts, error) {
	r.counters().aggregates++
	return r.Store.ScopedOutlineCounts(scope)
}

func (r *outlineCountingReader) ScopedOutlineCountsFiltered(scope graph.NodeScope, filter graph.OutlineEdgeFilter) (graph.OutlineCounts, error) {
	r.counters().aggregates++
	return r.Store.ScopedOutlineCountsFiltered(scope, filter)
}

func (r *outlineCountingReader) ScopedAnalysisCommunitySummaries(id int64, scope graph.NodeScope, limit int, cursor string) ([]graph.AnalysisCommunitySummary, string, error) {
	r.counters().communityQueries++
	return r.Store.ScopedAnalysisCommunitySummaries(id, scope, limit, cursor)
}

func (r *outlineCountingReader) counters() *outlineCountingReader {
	if r.source != nil {
		return r.source
	}
	return r
}

func (r *outlineCountingReader) BindReadContext(ctx context.Context) graph.Reader {
	return &outlineCountingReader{Store: r.WithReadContext(ctx), source: r.counters()}
}

func outlineFixture(t *testing.T) (*Server, *store_sqlite.Store) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "outline.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	nodes := []*graph.Node{
		{ID: "a-main", Name: "main", Kind: graph.KindFunction, RepoPrefix: "a", WorkspaceID: "ws", ProjectID: "p", Language: "go", FilePath: "a/main.go"},
		{ID: "a-lib", Name: "Library", Kind: graph.KindFunction, RepoPrefix: "a", WorkspaceID: "ws", ProjectID: "p", Language: "go", FilePath: "a/lib.go"},
		{ID: "b-main", Name: "main", Kind: graph.KindFunction, RepoPrefix: "b", WorkspaceID: "ws", ProjectID: "q", Language: "rust", FilePath: "b/main.rs"},
		{ID: "outside-main", Name: "main", Kind: graph.KindFunction, RepoPrefix: "c", WorkspaceID: "other", ProjectID: "p", Language: "python", FilePath: "c/main.py"},
		{ID: "legacy-main", Name: "main", Kind: graph.KindFunction, RepoPrefix: "legacy", Language: "go", FilePath: "legacy/main.go"},
		{ID: "unowned-main", Name: "main", Kind: graph.KindFunction, WorkspaceID: "ws", ProjectID: "p", Language: "go", FilePath: "source.go"},
		{ID: "global-main", Name: "main", Kind: graph.KindFunction, Language: "go", FilePath: "external::go:fmt"},
		{ID: "global-call", Name: "Call", Kind: graph.KindFunction, ProjectID: "ignored", FilePath: "external-call::symbol"},
	}
	edges := []*graph.Edge{
		{From: "a-main", To: "a-lib", Kind: graph.EdgeImports},
		{From: "b-main", To: "a-lib", Kind: graph.EdgeImports},
		{From: "outside-main", To: "a-lib", Kind: graph.EdgeImports},
		{From: "legacy-main", To: "a-lib", Kind: graph.EdgeImports},
		{From: "a-main", To: "global-main", Kind: graph.EdgeCalls},
		{From: "b-main", To: "global-main", Kind: graph.EdgeImports},
		{From: "outside-main", To: "global-main", Kind: graph.EdgeImports},
		{From: "a-main", To: "unowned-main", Kind: graph.EdgeImports},
		{From: "a-main", To: "b-main", Kind: graph.EdgeCalls},
		{From: "a-main", To: "global-call", Kind: graph.EdgeCalls},
	}
	store.AddBatch(nodes, edges)
	s := &Server{graph: store, session: newSessionState(), sessions: newSessionMap(), logger: zap.NewNop()}
	installCommunitiesForTest(s, &analysis.CommunityResult{Modularity: .75, Communities: []analysis.Community{
		{ID: "a", Label: "A", Size: 3, Cohesion: .5, Members: []string{"missing", "a-lib"}},
		{ID: "b", Label: "B", Size: 2, Cohesion: .6, Members: []string{"b-main"}},
		{ID: "global", Label: "Global", Size: 1, Cohesion: .7, Members: []string{"global-main"}},
		{ID: "stale", Label: "Stale", Size: 0, Members: []string{"missing"}},
	}})
	for _, id := range []string{"outside-main", "a-lib", "b-main", "global-main", "unowned-main", "legacy-main"} {
		n := store.GetNode(id)
		s.hotspots = append(s.hotspots, analysis.HotspotEntry{ID: id, Name: n.Name, Kind: string(n.Kind), FilePath: n.FilePath, FanIn: 2, FanOut: 1, ComplexityScore: 3})
	}
	s.hotspotsReady = true
	return s, store
}

func outlineBoundContext(s *Server, id, workspace string, repos map[string]bool) context.Context {
	ctx := WithSessionID(context.Background(), id)
	ss := s.sessionFor(ctx)
	ss.scopeResolved = true
	ss.scopeBound = true
	ss.scopeWorkspaceID = workspace
	ss.scopeRepoAllow = repos
	return ctx
}

func outlineJSON(t *testing.T, s *Server, ctx context.Context, reader graph.Reader) []byte {
	t.Helper()
	if reader != nil {
		ctx = withRequestView(ctx, &requestView{reader: reader})
	}
	result, err := s.handleGetRepoOutline(ctx, makeReq("get_repo_outline", map[string]any{"format": "json"}))
	require.NoError(t, err)
	require.False(t, result.IsError)
	return []byte(toolResultText(result))
}
