package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

type exploreImplementationAdjacencyRequest struct {
	ids   []string
	kinds []graph.EdgeKind
	limit int
}

type exploreImplementationFaultReader struct {
	graph.Reader
	outgoing func(context.Context, []string, []graph.EdgeKind, int) (graph.BoundedEdgeIdentityProjection, error)
	incoming func(context.Context, []string, []graph.EdgeKind, int) (graph.BoundedEdgeIdentityProjection, error)
	nodes    func(context.Context, []string) (map[string]*graph.Node, error)

	outgoingRequests []exploreImplementationAdjacencyRequest
	incomingRequests []exploreImplementationAdjacencyRequest
	nodeRequests     [][]string
}

func (r *exploreImplementationFaultReader) GetOutEdges(string) []*graph.Edge {
	panic("legacy GetOutEdges must not be called")
}

func (r *exploreImplementationFaultReader) GetInEdges(string) []*graph.Edge {
	panic("legacy GetInEdges must not be called")
}

func (r *exploreImplementationFaultReader) FindOutgoingEdgeIdentitiesBounded(
	ctx context.Context,
	ids []string,
	kinds []graph.EdgeKind,
	limit int,
) (graph.BoundedEdgeIdentityProjection, error) {
	r.outgoingRequests = append(r.outgoingRequests, exploreImplementationAdjacencyRequest{
		ids: append([]string(nil), ids...), kinds: append([]graph.EdgeKind(nil), kinds...), limit: limit,
	})
	if r.outgoing != nil {
		return r.outgoing(ctx, ids, kinds, limit)
	}
	return r.Reader.(graph.BoundedOutgoingEdgeIdentityReader).FindOutgoingEdgeIdentitiesBounded(ctx, ids, kinds, limit)
}

func (r *exploreImplementationFaultReader) FindIncomingEdgeIdentitiesBounded(
	ctx context.Context,
	ids []string,
	kinds []graph.EdgeKind,
	limit int,
) (graph.BoundedEdgeIdentityProjection, error) {
	r.incomingRequests = append(r.incomingRequests, exploreImplementationAdjacencyRequest{
		ids: append([]string(nil), ids...), kinds: append([]graph.EdgeKind(nil), kinds...), limit: limit,
	})
	if r.incoming != nil {
		return r.incoming(ctx, ids, kinds, limit)
	}
	return r.Reader.(graph.BoundedIncomingEdgeIdentityReader).FindIncomingEdgeIdentitiesBounded(ctx, ids, kinds, limit)
}

func (r *exploreImplementationFaultReader) GetNodesByIDsContext(
	ctx context.Context,
	ids []string,
) (map[string]*graph.Node, error) {
	r.nodeRequests = append(r.nodeRequests, append([]string(nil), ids...))
	if r.nodes != nil {
		return r.nodes(ctx, append([]string(nil), ids...))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.GetNodesByIDs(ids), nil
}

func exploreImplementationTestServer(reader graph.Reader) *Server {
	return &Server{engine: query.NewEngine(graph.New()).WithReader(reader)}
}
