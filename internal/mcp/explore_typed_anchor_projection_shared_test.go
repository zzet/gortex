package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

type exploreTypedAnchorAdjacencyRequest struct {
	ids   []string
	kinds []graph.EdgeKind
	limit int
}

type exploreTypedAnchorTestReader struct {
	nodes map[string]*graph.Node
	in    map[string][]*graph.Edge
	out   map[string][]*graph.Edge
	delay time.Duration

	nodeBatches        int
	legacyInBatches    int
	legacyOutBatches   int
	nodeRequests       [][]string
	incomingRequests   []exploreTypedAnchorAdjacencyRequest
	outgoingRequests   []exploreTypedAnchorAdjacencyRequest
	nodeProjection     func(context.Context, []string) (map[string]*graph.Node, error)
	incomingProjection func(context.Context, []string, []graph.EdgeKind, int) (graph.BoundedEdgeIdentityProjection, error)
	outgoingProjection func(context.Context, []string, []graph.EdgeKind, int) (graph.BoundedEdgeIdentityProjection, error)
}

func newExploreTypedAnchorTestReader(nodes ...*graph.Node) *exploreTypedAnchorTestReader {
	reader := &exploreTypedAnchorTestReader{
		nodes: make(map[string]*graph.Node, len(nodes)),
		in:    make(map[string][]*graph.Edge),
		out:   make(map[string][]*graph.Edge),
	}
	for _, node := range nodes {
		reader.nodes[node.ID] = node
	}
	return reader
}

func (r *exploreTypedAnchorTestReader) addEdge(from, to string, kind graph.EdgeKind) {
	edge := &graph.Edge{From: from, To: to, Kind: kind}
	r.out[from] = append(r.out[from], edge)
	r.in[to] = append(r.in[to], edge)
}

func (r *exploreTypedAnchorTestReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	nodes, _ := r.GetNodesByIDsContext(context.Background(), ids)
	return nodes
}

func (r *exploreTypedAnchorTestReader) GetNodesByIDsContext(
	ctx context.Context,
	ids []string,
) (map[string]*graph.Node, error) {
	r.nodeBatches++
	r.nodeRequests = append(r.nodeRequests, append([]string(nil), ids...))
	time.Sleep(r.delay)
	if r.nodeProjection != nil {
		return r.nodeProjection(ctx, ids)
	}
	result := make(map[string]*graph.Node, len(ids))
	for _, id := range ids {
		if node := r.nodes[id]; node != nil {
			result[id] = node
		}
	}
	return result, nil
}

func (r *exploreTypedAnchorTestReader) GetInEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	r.legacyInBatches++
	panic("typed-anchor projection used legacy incoming adjacency")
}

func (r *exploreTypedAnchorTestReader) GetOutEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	r.legacyOutBatches++
	panic("typed-anchor projection used legacy outgoing adjacency")
}

func (r *exploreTypedAnchorTestReader) FindIncomingEdgeIdentitiesBounded(
	ctx context.Context,
	ids []string,
	kinds []graph.EdgeKind,
	limit int,
) (graph.BoundedEdgeIdentityProjection, error) {
	r.incomingRequests = append(r.incomingRequests, exploreTypedAnchorAdjacencyRequest{
		ids: append([]string(nil), ids...), kinds: append([]graph.EdgeKind(nil), kinds...), limit: limit,
	})
	time.Sleep(r.delay)
	if r.incomingProjection != nil {
		return r.incomingProjection(ctx, ids, kinds, limit)
	}
	return exploreTypedAnchorTestEdgeProjection(ctx, ids, kinds, limit, r.in)
}

func (r *exploreTypedAnchorTestReader) FindOutgoingEdgeIdentitiesBounded(
	ctx context.Context,
	ids []string,
	kinds []graph.EdgeKind,
	limit int,
) (graph.BoundedEdgeIdentityProjection, error) {
	r.outgoingRequests = append(r.outgoingRequests, exploreTypedAnchorAdjacencyRequest{
		ids: append([]string(nil), ids...), kinds: append([]graph.EdgeKind(nil), kinds...), limit: limit,
	})
	time.Sleep(r.delay)
	if r.outgoingProjection != nil {
		return r.outgoingProjection(ctx, ids, kinds, limit)
	}
	return exploreTypedAnchorTestEdgeProjection(ctx, ids, kinds, limit, r.out)
}

func exploreTypedAnchorTestEdgeProjection(
	ctx context.Context,
	ids []string,
	kinds []graph.EdgeKind,
	limit int,
	edgesByID map[string][]*graph.Edge,
) (graph.BoundedEdgeIdentityProjection, error) {
	projection := graph.BoundedEdgeIdentityProjection{
		ByEndpoint: make(map[string][]graph.EdgeIdentity),
		Truncated:  make(map[string]bool),
	}
	allowed := make(map[graph.EdgeKind]struct{}, len(kinds))
	for _, kind := range kinds {
		allowed[kind] = struct{}{}
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return graph.BoundedEdgeIdentityProjection{}, err
		}
		seen := make(map[graph.EdgeIdentity]struct{})
		identities := make([]graph.EdgeIdentity, 0, limit)
		for _, edge := range edgesByID[id] {
			if edge == nil {
				continue
			}
			if _, ok := allowed[edge.Kind]; !ok {
				continue
			}
			identity := graph.EdgeIdentity{
				From: edge.From, To: edge.To, Kind: edge.Kind,
				FilePath: edge.FilePath, Line: edge.Line,
			}
			if _, duplicate := seen[identity]; duplicate {
				continue
			}
			seen[identity] = struct{}{}
			if len(identities) == limit {
				projection.Truncated[id] = true
				identities = nil
				break
			}
			identities = append(identities, identity)
		}
		if len(identities) > 0 {
			projection.ByEndpoint[id] = identities
		}
	}
	return projection, nil
}

func removeExploreTypedAnchorTestEdge(edges []*graph.Edge, from, to string, kind graph.EdgeKind) []*graph.Edge {
	kept := edges[:0]
	for _, edge := range edges {
		if edge.From == from && edge.To == to && edge.Kind == kind {
			continue
		}
		kept = append(kept, edge)
	}
	return kept
}

type exploreTypedAnchorFixture struct {
	task       string
	reader     *exploreTypedAnchorTestReader
	candidates []*rerank.Candidate
	protected  map[int]string
	field      *graph.Node
	consumer   *graph.Node
	member     *graph.Node
	wrongType  *graph.Node
}

func exploreTypedAnchorNode(id, name, path, language string, kind graph.NodeKind) *graph.Node {
	return &graph.Node{
		ID: id, Name: name, QualName: name, Kind: kind,
		FilePath: path, Language: language,
		WorkspaceID: "workspace", ProjectID: "project", RepoPrefix: "repo",
	}
}

func newExploreTypedAnchorFixture(language, task, fieldName, fieldType, consumerName, memberName string, typedAs bool) exploreTypedAnchorFixture {
	owner := exploreTypedAnchorNode(language+"-owner", "ResponseSink", "sink."+language, language, graph.KindType)
	field := exploreTypedAnchorNode(language+"-field", fieldName, "sink."+language, language, graph.KindField)
	field.Meta = map[string]any{"field_type": fieldType}
	consumer := exploreTypedAnchorNode(language+"-consumer", consumerName, "sink."+language, language, graph.KindMethod)
	targetType := exploreTypedAnchorNode(language+"-target-type", fieldType, "codec."+language, language, graph.KindType)
	member := exploreTypedAnchorNode(language+"-member", memberName, "codec."+language, language, graph.KindMethod)
	wrongType := exploreTypedAnchorNode(language+"-wrong-type", "OutputBuffer", "buffer."+language, language, graph.KindType)
	wrongMember := exploreTypedAnchorNode(language+"-wrong-member", memberName, "buffer."+language, language, graph.KindMethod)
	wrongConsumer := exploreTypedAnchorNode(language+"-wrong-consumer", memberName, "sink."+language, language, graph.KindMethod)
	anchorDistractor := exploreTypedAnchorNode(language+"-anchor-distractor", memberName+"_bytes", "config."+language, language, graph.KindFunction)
	noiseB := exploreTypedAnchorNode(language+"-noise-b", "print_output", "print."+language, language, graph.KindFunction)
	noiseC := exploreTypedAnchorNode(language+"-noise-c", "parse_output", "parse."+language, language, graph.KindFunction)
	noiseD := exploreTypedAnchorNode(language+"-noise-d", "write_output", "write."+language, language, graph.KindFunction)

	reader := newExploreTypedAnchorTestReader(
		owner, field, consumer, targetType, member, wrongType, wrongMember, wrongConsumer,
		anchorDistractor, noiseB, noiseC, noiseD,
	)
	reader.addEdge(field.ID, owner.ID, graph.EdgeMemberOf)
	reader.addEdge(consumer.ID, owner.ID, graph.EdgeMemberOf)
	reader.addEdge(wrongConsumer.ID, owner.ID, graph.EdgeMemberOf)
	reader.addEdge(consumer.ID, field.ID, graph.EdgeReads)
	reader.addEdge(consumer.ID, member.ID, graph.EdgeCalls)
	reader.addEdge(member.ID, targetType.ID, graph.EdgeMemberOf)
	reader.addEdge(wrongConsumer.ID, wrongMember.ID, graph.EdgeCalls)
	reader.addEdge(wrongMember.ID, wrongType.ID, graph.EdgeMemberOf)
	if typedAs {
		reader.addEdge(field.ID, targetType.ID, graph.EdgeTypedAs)
	}

	candidates := []*rerank.Candidate{
		{Node: anchorDistractor, Score: 10},
		{Node: noiseB, Score: 9},
		{Node: field, Score: 8},
		{Node: noiseC, Score: 7},
		{Node: noiseD, Score: 6},
	}
	protected := make(map[int]string)
	for index, anchor := range exploreSyntacticAnchors(task) {
		if exploreSyntacticAnchorMatchesNode(anchor, anchorDistractor) {
			protected[index] = anchorDistractor.ID
			break
		}
	}
	return exploreTypedAnchorFixture{
		task: task, reader: reader, candidates: candidates, protected: protected,
		field: field, consumer: consumer, member: member, wrongType: wrongType,
	}
}

func exploreTypedAnchorTestScope() query.QueryOptions {
	return query.QueryOptions{
		WorkspaceID: "workspace", ProjectID: "project",
		RepoAllow: map[string]bool{"repo": true},
	}
}

func exploreTypedAnchorCandidateByID(candidates []*rerank.Candidate, id string) *rerank.Candidate {
	for _, candidate := range candidates {
		if candidate != nil && candidate.Node != nil && candidate.Node.ID == id {
			return candidate
		}
	}
	return nil
}
