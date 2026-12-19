package mcp

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type exploreSourceLiteralCountingStore struct {
	graph.Store
	allNodesCalls         int
	outEdgeBatchCalls     int
	outSiteBatchCalls     int
	outEndpointBatchCalls int
	nodeLookupBatches     int
	lastSites             []graph.EdgeSourceSite
	lastSiteKinds         []graph.EdgeKind
	lastSiteLimit         int
	lastEndpointIDs       []string
	lastEndpointKinds     []graph.EdgeKind
	lastEndpointLimit     int
	lastNodeIDs           []string
	siteLookup            func(context.Context, []graph.EdgeSourceSite, []graph.EdgeKind, int) (graph.BoundedSiteEdgeIdentityProjection, error)
	endpointLookup        func(context.Context, []string, []graph.EdgeKind, int) (graph.BoundedEdgeIdentityProjection, error)
	nodeLookup            func(context.Context, []string) (map[string]*graph.Node, error)
}

func (s *exploreSourceLiteralCountingStore) AllNodes() []*graph.Node {
	s.allNodesCalls++
	return s.Store.AllNodes()
}

func (s *exploreSourceLiteralCountingStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.outEdgeBatchCalls++
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

func (s *exploreSourceLiteralCountingStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.nodeLookupBatches++
	s.lastNodeIDs = append([]string(nil), ids...)
	return s.Store.GetNodesByIDs(ids)
}

func (s *exploreSourceLiteralCountingStore) GetNodesByIDsContext(
	ctx context.Context,
	ids []string,
) (map[string]*graph.Node, error) {
	s.nodeLookupBatches++
	s.lastNodeIDs = append([]string(nil), ids...)
	if s.nodeLookup != nil {
		return s.nodeLookup(ctx, ids)
	}
	return s.Store.(exploreContextNodesReader).GetNodesByIDsContext(ctx, ids)
}

func (s *exploreSourceLiteralCountingStore) FindOutgoingSiteEdgeIdentitiesBounded(
	ctx context.Context,
	sites []graph.EdgeSourceSite,
	kinds []graph.EdgeKind,
	limit int,
) (graph.BoundedSiteEdgeIdentityProjection, error) {
	s.outSiteBatchCalls++
	s.lastSites = append([]graph.EdgeSourceSite(nil), sites...)
	s.lastSiteKinds = append([]graph.EdgeKind(nil), kinds...)
	s.lastSiteLimit = limit
	if s.siteLookup != nil {
		return s.siteLookup(ctx, sites, kinds, limit)
	}
	return s.Store.(graph.BoundedOutgoingSiteEdgeIdentityReader).
		FindOutgoingSiteEdgeIdentitiesBounded(ctx, sites, kinds, limit)
}

func (s *exploreSourceLiteralCountingStore) FindOutgoingEdgeIdentitiesBounded(
	ctx context.Context,
	ids []string,
	kinds []graph.EdgeKind,
	limit int,
) (graph.BoundedEdgeIdentityProjection, error) {
	s.outEndpointBatchCalls++
	s.lastEndpointIDs = append([]string(nil), ids...)
	s.lastEndpointKinds = append([]graph.EdgeKind(nil), kinds...)
	s.lastEndpointLimit = limit
	if s.endpointLookup != nil {
		return s.endpointLookup(ctx, ids, kinds, limit)
	}
	return s.Store.(graph.BoundedOutgoingEdgeIdentityReader).
		FindOutgoingEdgeIdentitiesBounded(ctx, ids, kinds, limit)
}

func (s *exploreSourceLiteralCountingStore) FindFileNodesBounded(
	ctx context.Context,
	path string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	return s.Store.(graph.BoundedFileNodeReader).FindFileNodesBounded(ctx, path, scope, limit)
}

func newExploreSourceLiteralServer(t testing.TB, nodes []*graph.Node) *Server {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.AddBatch(nodes, nil)
	return &Server{graph: store}
}

// pinExploreSourceLiteralRecallBudget takes the bounded source-literal recall
// off the wall clock. In production the recall gets a 75ms slice per anchor
// and reports a deadline when it runs out, which is the right trade for a
// best-effort fallback. Mapping a two-file fixture costs single-digit
// milliseconds, but a loaded CI runner can deschedule it past that slice, and
// a test asserting which owners were mapped then fails against a recall that
// behaved correctly. Tests that assert what the recall finds pin a slice they
// cannot miss; the ones that assert what it does when the slice runs out —
// TestGatherExploreSourceLiteralRecallBoundsMappingByRequestDeadline — keep
// the production default.
func pinExploreSourceLiteralRecallBudget(s *Server) *Server {
	s.sourceLiteralRecallBudgetOverride = 30 * time.Second
	return s
}

func newExploreSourceLiteralGraphServer(
	t testing.TB,
	nodes []*graph.Node,
	edges []*graph.Edge,
) (*Server, *exploreSourceLiteralCountingStore) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.AddBatch(nodes, edges)
	counting := &exploreSourceLiteralCountingStore{Store: store}
	return &Server{graph: counting}, counting
}

func sourceLiteralNode(id, name, path string, kind graph.NodeKind, start, end int) *graph.Node {
	return &graph.Node{
		ID: id, Name: name, QualName: id, Kind: kind,
		FilePath: path, RepoPrefix: "demo", Language: "csharp",
		StartLine: start, EndLine: end,
	}
}

func requireSourceLiteralHitIdentity(t testing.TB, hits []exploreSourceLiteralHit, expected ...exploreSourceLiteralHit) {
	t.Helper()
	require.Len(t, hits, len(expected))
	for index := range expected {
		require.Equal(t, expected[index].nodeID, hits[index].nodeID)
		require.Equal(t, expected[index].rank, hits[index].rank)
		require.Equal(t, expected[index].anchor, hits[index].anchor)
		require.Equal(t, expected[index].ambiguous, hits[index].ambiguous)
		require.Equal(t, expected[index].callee, hits[index].callee)
		require.NotEmpty(t, hits[index].matchPath)
		require.Positive(t, hits[index].matchLine)
		require.NotEmpty(t, hits[index].literal)
	}
}
