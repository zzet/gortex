package indexer

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// parkRepoIncoming parks the links other repositories keep into repo before
// all of its rows are replaced or removed. The eviction deletes every edge
// that ends in the repository, and nothing reads the files that recorded
// these again. It returns the parked Go module references.
//
// Tracked npm bindings have their own parking (restubTrackedNpmRepoIncoming),
// and an edge that already sits on a stub is no longer an incoming one here.
func parkRepoIncoming(g graph.Store, repo string) []graph.EdgeIdentity {
	if repo == "" {
		return nil
	}
	var parkedGo []graph.EdgeIdentity
	var ids []string
	flush := func() {
		var sites []graph.EdgeSite
		var links []graph.EdgeIdentity
		for _, incoming := range graph.InEdgeIdentitiesByNodeIDs(g, ids) {
			for _, link := range incoming {
				if graph.RepoPrefixOfID(link.From) == repo {
					continue
				}
				if _, derived := graph.BaseKindForCrossRepo(link.Kind); derived {
					continue // follows its base edge
				}
				links = append(links, link)
				sites = append(sites, graph.EdgeSite{From: link.From, Line: link.Line, Kind: link.Kind})
			}
		}
		ids = ids[:0]
		if len(links) == 0 {
			return
		}
		candidates := g.GetEdgeCandidates(nil, sites)
		batch := make([]graph.EdgeReindex, 0, len(links))
		for _, link := range links {
			for _, e := range candidates.Site(link.From, link.Line, link.Kind) {
				if graph.EdgeIdentityFor(e) != link {
					continue
				}
				if stub := goModuleRestubTarget(e, ""); stub != "" && graph.IsResolvableRefEdge(e.Kind) {
					// The module pass decides these again from the import.
					graph.StashRestubProvenance(e)
					e.To, e.CrossRepo, e.ConfidenceLabel = stub, false, ""
					parkedGo = append(parkedGo, graph.EdgeIdentityFor(e))
				} else {
					graph.ParkReplacedTarget(e, unresolvedByName(g, e))
				}
				batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: link.To})
				break
			}
		}
		g.ReindexEdges(batch)
		recordParkedReferences(g, batch)
	}
	for n := range graph.RepoNodeIdentitiesSeq(g, []string{repo}, graph.NodeKinds()...) {
		ids = append(ids, n.ID)
		if len(ids) == 512 {
			flush()
		}
	}
	if len(ids) > 0 {
		flush()
	}
	return parkedGo
}

// unresolvedByName spells the unresolved target of a link by the name of what
// it points at, or returns "" for a link that is not looked up by name. A Go
// import names a package, so any file of the directory answers it.
func unresolvedByName(g graph.Store, e *graph.Edge) string {
	if e.Kind == graph.EdgeImports && strings.HasSuffix(e.FilePath, ".go") && strings.HasSuffix(e.To, ".go") {
		return graph.UnresolvedMarker + graph.ImportStubNamePrefix + path.Dir(e.To)
	}
	if !graph.IsResolvableRefEdge(e.Kind) && e.Kind != graph.EdgeSpawns {
		return ""
	}
	node := g.GetNode(e.To)
	if node == nil || node.Name == "" {
		return ""
	}
	stub, _ := restubStubForEdge(e, node.Name, graph.UnresolvedMarker+node.Name)
	return stub
}
