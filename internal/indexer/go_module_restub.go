package indexer

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func goModuleRestubTarget(e *graph.Edge, fallback string) string {
	if spec, ok := e.Meta["go_import"].(string); ok && spec != "" && e.CrossRepo && strings.HasSuffix(e.FilePath, ".go") {
		return graph.UnresolvedMarker + "extern::" + spec
	}
	return fallback
}

// crossRepoGoInEdgeReader narrows the incoming read to cross-repository edges
// from .go sites, a superset of what goModuleRestubTarget can park. Without it
// every incoming edge of every provider symbol is read, the provider's own
// callers included, and planning scales with the repository's internal edges.
type crossRepoGoInEdgeReader interface {
	GetCrossRepoGoInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge
}

// Park only module-bound incoming references from surviving callers before a
// whole provider replacement/removal. Eviction otherwise deletes these edges.
func restubGoModuleRepoIncoming(g graph.Store, repo string) []graph.EdgeIdentity {
	if repo == "" || len(graph.ReadRepoFilePaths(g, repo, "", []string{"go"}, nil)) == 0 {
		return nil // persisted Go files survive missing manifests and offline checkouts
	}
	readIncoming := g.GetInEdgesByNodeIDs
	if narrow, ok := g.(crossRepoGoInEdgeReader); ok {
		readIncoming = narrow.GetCrossRepoGoInEdgesByNodeIDs
	}
	var parked []graph.EdgeIdentity
	var ids []string
	flush := func() {
		var batch []graph.EdgeReindex
		for _, incoming := range readIncoming(ids) {
			for _, e := range incoming {
				if !graph.IsResolvableRefEdge(e.Kind) || graph.RepoPrefixOfID(e.From) == repo {
					continue
				}
				stub := goModuleRestubTarget(e, "")
				if stub == "" {
					continue
				}
				oldTo := e.To
				graph.StashRestubProvenance(e)
				e.To = stub
				e.CrossRepo, e.ConfidenceLabel = false, ""
				batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
				parked = append(parked, graph.EdgeIdentityFor(e))
			}
		}
		g.ReindexEdges(batch)
		recordParkedReferences(g, batch)
		ids = ids[:0]
	}
	for n := range graph.RepoNodeIdentitiesSeq(g, []string{repo}, graph.KindFunction, graph.KindType, graph.KindInterface) {
		ids = append(ids, n.ID)
		if len(ids) == 512 {
			flush()
		}
	}
	if len(ids) > 0 {
		flush()
	}
	return parked
}
