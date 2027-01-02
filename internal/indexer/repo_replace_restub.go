package indexer

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// parkRepoIncoming parks the links other repositories keep into repo before
// all of its rows are replaced or removed. The eviction deletes every edge
// that ends in the repository, and nothing reads the files that recorded
// these again. It returns the parked Go module references. After an error the
// eviction must not run, because it would delete links that are not parked.
//
// A data-flow edge that starts in the repository and is recorded elsewhere is the
// value of such a link. It waits on the placeholder of the link at its site, as the
// extractor writes it, and moves with the link.
//
// Tracked npm bindings have their own parking (restubTrackedNpmRepoIncoming),
// and an edge that already sits on a stub is no longer an incoming one here.
func parkRepoIncoming(target graph.Store, repo string) ([]graph.EdgeIdentity, error) {
	if repo == "" {
		return nil, nil
	}
	// The plain Store reads cannot report a failure; the checked ones can.
	g := target
	checked, planned := target.(*repositoryUntrackRestubs)
	if !planned {
		if store, ok := target.(repositoryPayloadSQLite); ok {
			checked = &repositoryUntrackRestubs{sqlite: store, ctx: context.Background(), target: target}
			g = checked
		}
	}
	flowKinds := [...]graph.EdgeKind{graph.EdgeArgOf, graph.EdgeValueFlow}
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
				if graph.IsResolvableRefEdge(link.Kind) {
					for _, kind := range flowKinds {
						sites = append(sites, graph.EdgeSite{From: link.To, Line: link.Line, Kind: kind})
					}
				}
			}
		}
		ids = ids[:0]
		if len(links) == 0 {
			return
		}
		candidates := g.GetEdgeCandidates(nil, sites)
		linked := make([]string, 0, len(links))
		for _, link := range links {
			linked = append(linked, link.To)
		}
		slices.Sort(linked)
		nodes := g.GetNodesByIDs(slices.Compact(linked))
		batch := make([]graph.EdgeReindex, 0, len(links))
		byModule := make(map[*graph.Edge]bool)
		moved := make(map[graph.EdgeIdentity]bool)
		for _, link := range links {
			for _, e := range candidates.Site(link.From, link.Line, link.Kind) {
				if graph.EdgeIdentityFor(e) != link {
					continue
				}
				node := nodes[e.To]
				park := func(e *graph.Edge) { byModule[e] = parkOffReplacedRepo(e, node) }
				park(e)
				batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: link.To, Restate: park})
				if !graph.IsResolvableRefEdge(link.Kind) {
					break
				}
				for _, kind := range flowKinds {
					for _, flow := range candidates.Site(link.To, link.Line, kind) {
						if id := graph.EdgeIdentityFor(flow); flow.FilePath == e.FilePath && !moved[id] {
							moved[id] = true
							batch = append(batch, parkFlowFrom(flow, e, repo))
						}
					}
				}
				break
			}
		}
		g.ReindexEdges(batch)
		for _, parked := range batch {
			if byModule[parked.Edge] {
				parkedGo = append(parkedGo, graph.EdgeIdentityFor(parked.Edge))
			}
		}
		if checked == nil || checked.err == nil {
			recordParkedReferences(target, batch)
		}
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
	if checked != nil {
		return parkedGo, checked.err
	}
	return parkedGo, nil
}

// parkOffReplacedRepo parks a link on node, its target in a repository being
// replaced, and reports whether the Go module pass decides it again.
func parkOffReplacedRepo(e *graph.Edge, node *graph.Node) bool {
	if stub := goModuleRestubTarget(e, ""); stub != "" && graph.IsResolvableRefEdge(e.Kind) {
		// The module pass decides these again from the import.
		graph.StashRestubProvenance(e)
		e.To, e.CrossRepo, e.ConfidenceLabel = stub, false, ""
		return true
	}
	graph.ParkReplacedTarget(e, unresolvedByName(e, node))
	return false
}

// parkLinksIntoCleared parks the links a file took over from its stored rows
// when their target's repository was cleared after those rows were read.
func parkLinksIntoCleared(edges []*graph.Edge, view incrementalPriorView, cleared func(repo string) bool) {
	for _, e := range edges {
		if e == nil || graph.IsUnresolvedTarget(e.To) {
			continue
		}
		if repo := graph.RepoPrefixOfID(e.To); repo != "" && cleared(repo) {
			parkOffReplacedRepo(e, view.nodesByID[e.To])
		}
	}
}

// parkFlowFrom moves flow, which starts at the target that link had, to the
// placeholder that link is parked on. An argument can also end in repo.
func parkFlowFrom(flow, link *graph.Edge, repo string) graph.EdgeReindex {
	park := func(e *graph.Edge) {
		e.From = graph.PlaceholderSource(link)
		if graph.RepoPrefixOfID(e.To) == repo {
			graph.ParkReplacedTarget(e, "")
		}
	}
	parked := *flow
	parked.Meta = maps.Clone(flow.Meta)
	park(&parked)
	return graph.EdgeReindex{
		Edge: &parked, OldFrom: flow.From, OldTo: flow.To, OldFilePath: flow.FilePath, OldLine: flow.Line,
		RefreshIdentity: true, Restate: park,
	}
}

// unresolvedByName spells the unresolved target of a link by the name of what
// node, its target, or returns "" for a link that is not looked up by name. A Go
// import names a package, so any file of the directory answers it.
func unresolvedByName(e *graph.Edge, node *graph.Node) string {
	if e.Kind == graph.EdgeImports && strings.HasSuffix(e.FilePath, ".go") && strings.HasSuffix(e.To, ".go") {
		return graph.UnresolvedMarker + graph.ImportStubNamePrefix + path.Dir(e.To)
	}
	if !graph.IsResolvableRefEdge(e.Kind) && e.Kind != graph.EdgeSpawns {
		return ""
	}
	if node == nil || node.Name == "" {
		return ""
	}
	stub, _ := restubStubForEdge(e, node, graph.UnresolvedMarker+node.Name)
	return stub
}
