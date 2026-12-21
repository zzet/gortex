package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

// ReadImpactEdges narrows the anchors, then applies the same far-end and
// recording-site rules as adjacencyByNodeIDs before candidates spend slots.
func (r *baseGraphReader) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	anchors, err := r.GetNodeKindsByIDsContext(ctx, ids)
	if err != nil {
		return graph.ImpactEdgeBatch{Truncated: true}, err
	}
	scoped := make([]string, 0, len(anchors))
	for _, id := range ids {
		if _, ok := anchors[id]; ok {
			scoped = append(scoped, id)
		}
	}
	far := edgeFrom
	if q.Outgoing {
		far = edgeTo
	}
	mask := func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
		ids := make([]string, 0, len(rows))
		for _, edge := range rows {
			ids = append(ids, far(edge))
		}
		nodes, err := graph.GetNodeKindsByIDsContext(ctx, r.base, ids)
		if err != nil {
			return nil, err
		}
		local := rows[:0]
		var paths []string
		var seen map[string]bool
		for _, edge := range rows {
			if node, ok := nodes[far(edge)]; ok && !r.ownsSearchRepo(node.RepoPrefix, node.FilePath) {
				continue
			}
			local = append(local, edge)
			path := edge.FilePath
			if path != "" && !r.pathInScope(path) && !seen[path] {
				if seen == nil {
					seen = make(map[string]bool)
				}
				seen[path] = true
				paths = append(paths, path)
			}
		}
		if len(paths) == 0 {
			return local, ctx.Err()
		}
		// An unprefixed site is local only when the corpus has nodes
		// there and every one belongs to this repository.
		var sites map[string]bool
		switch base := r.base.(type) {
		case impactSiteReader:
			sites, err = base.ImpactSitesInRepoContext(ctx, paths, r.repoPrefix)
			if err != nil {
				return nil, err
			}
		case *graph.Graph:
			sites = make(map[string]bool, len(paths))
			for path, nodes := range base.GetFileNodesByPaths(paths) {
				sites[path] = r.decideSite(nodes)
			}
		default:
			return nil, graph.ErrImpactEdgesUnsupported
		}
		kept := local[:0]
		for _, edge := range local {
			if path := edge.FilePath; path == "" || r.pathInScope(path) || sites[path] {
				kept = append(kept, edge)
			}
		}
		return kept, ctx.Err()
	}
	return graph.ReadImpactEdges(ctx, r.base, scoped, q.WithVisibility(mask))
}

type impactSiteReader interface {
	ImpactSitesInRepoContext(context.Context, []string, string) (map[string]bool, error)
}
