package indexer

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/goarity"
	"github.com/zzet/gortex/internal/graph"
)

// goVersionReferrers is introducedNameReferrers for the versions of a Go
// function: a package can declare one per operating system or build tag. A save
// that adds a version can take the calls of another one, which its build
// constraint now leaves to the new one. It returns the calls bound to the other
// versions, and the arguments passed with them, in the same form and under the
// same cap. A call that the Go type check has confirmed stays.
func (idx *Indexer) goVersionReferrers(added []declarationKey, batchFiles, taken map[string]struct{}, maxFiles int) (kept, cut []introducedName) {
	var names []string
	for _, d := range added {
		if d.kind == graph.KindFunction && d.language == "go" && !slices.Contains(names, d.name) {
			names = append(names, d.name)
		}
	}
	if len(names) == 0 || idx.graph == nil {
		return nil, nil
	}
	slices.Sort(names)
	nodes := graph.FindNodesByNamesInRepoLanguages(idx.graph, names, idx.repoPrefix, []string{"go"})
	used := make(map[string]struct{})
	for _, name := range names {
		group := introducedName{name: name, targets: goVersionsBeside(nodes[name], batchFiles)}
		if len(group.targets) == 0 {
			continue
		}
		group.edges = idx.goVersionUses(group.targets, batchFiles)
		fresh := 0
		for _, e := range group.edges {
			if slices.Contains(group.files, e.FilePath) {
				continue
			}
			group.files = append(group.files, e.FilePath)
			_, already := taken[e.FilePath]
			if _, counted := used[e.FilePath]; !already && !counted {
				fresh++
			}
		}
		if len(group.edges) == 0 {
			continue
		}
		slices.Sort(group.files)
		if maxFiles > 0 && len(used)+fresh > maxFiles {
			group.edges = nil
			cut = append(cut, group)
			continue
		}
		for _, f := range group.files {
			if _, already := taken[f]; !already {
				used[f] = struct{}{}
			}
		}
		kept = append(kept, group)
	}
	return kept, cut
}

// goVersionsBeside returns the functions among nodes that are in the folder of a
// saved one, in a file that the save does not read, by ID. One of the two files
// must have a build constraint: without any, two functions of a name are no
// versions of one.
func goVersionsBeside(nodes []*graph.Node, batchFiles map[string]struct{}) map[string]*graph.Node {
	constrained := func(n *graph.Node) bool {
		return n.Meta[graph.MetaGoBuild] != nil || goarity.NameLimitsBuild(path.Base(n.FilePath))
	}
	targets := make(map[string]*graph.Node)
	for _, saved := range nodes {
		if saved == nil || saved.Kind != graph.KindFunction {
			continue
		}
		if _, inBatch := batchFiles[saved.FilePath]; !inBatch {
			continue
		}
		for _, n := range nodes {
			if n == nil || n.Kind != graph.KindFunction || path.Dir(n.FilePath) != path.Dir(saved.FilePath) {
				continue
			}
			if _, inBatch := batchFiles[n.FilePath]; !inBatch && (constrained(n) || constrained(saved)) {
				targets[n.ID] = n
			}
		}
	}
	return targets
}

// goVersionUses returns the calls and other references that files outside the
// batch have bound to the targets, without the confirmed ones, and the arguments
// that the same lines pass to a target or to a parameter of it. It adds those
// parameters to the targets.
func (idx *Indexer) goVersionUses(targets map[string]*graph.Node, batchFiles map[string]struct{}) []*graph.Edge {
	ids := slices.Sorted(maps.Keys(targets))
	files := make([]string, 0, len(ids))
	for _, id := range ids {
		files = append(files, targets[id].FilePath)
	}
	ends := slices.Clone(ids)
	for _, nodes := range idx.graph.GetFileNodesByPaths(files) {
		for _, n := range nodes {
			if n == nil || n.Kind != graph.KindParam {
				continue
			}
			if owner, _, _ := strings.Cut(n.ID, "#param:"); targets[owner] != nil {
				targets[n.ID] = targets[owner]
				ends = append(ends, n.ID)
			}
		}
	}
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeSpawns, graph.EdgeArgOf}
	incoming := graph.InEdgesByNodeIDsOfKinds(idx.graph, ends, kinds)
	decided := make(map[goVersionSite]bool)
	var uses, arguments []*graph.Edge
	for _, id := range ends {
		for _, e := range incoming[id] {
			if e == nil || e.To != id || e.FilePath == "" || e.CrossRepo {
				continue
			}
			if _, own := builderRelPath(idx.repoPrefix, e.FilePath); !own {
				continue
			}
			if _, inBatch := batchFiles[e.FilePath]; inBatch {
				continue
			}
			at := goVersionSite{dataflowSourceSite{e.FilePath, e.Line}, targets[id].ID}
			switch {
			case e.Kind == graph.EdgeArgOf:
				arguments = append(arguments, e)
			case !confirmedLink(e) && !typedLink(e):
				decided[at] = true
				uses = append(uses, e)
			}
		}
	}
	for _, e := range arguments {
		if decided[goVersionSite{dataflowSourceSite{e.FilePath, e.Line}, targets[e.To].ID}] {
			uses = append(uses, e)
		}
	}
	slices.SortFunc(uses, func(a, b *graph.Edge) int { return strings.Compare(edgeOrderKey(a), edgeOrderKey(b)) })
	return uses
}

// goVersionResults are the calls that a save decides again, by the function they
// are bound to and their line: what takes the result of such a call follows it.
type goVersionResults map[goVersionSite]*graph.Edge

type goVersionSite struct {
	dataflowSourceSite
	function string
}

func (idx *Indexer) goVersionResults(versions []introducedName) goVersionResults {
	calls := make(goVersionResults)
	for _, group := range versions {
		for _, e := range group.edges {
			if e.Kind == graph.EdgeCalls {
				call := *e
				calls[goVersionSite{dataflowSourceSite{e.FilePath, e.Line}, e.To}] = &call
			}
		}
	}
	return calls
}

// follow takes the results of the calls off the functions that these were bound
// to, after the calls themselves. As a parse leaves them, a variable gets its
// value from the calling function and any other use from the name of the callee.
func (calls goVersionResults) follow(g graph.Store, markerBatch *reparsePendingEnrichmentBatch) {
	if len(calls) == 0 {
		return
	}
	var functions []string
	for site := range calls {
		functions = append(functions, site.function)
	}
	functions = appendUniqueSorted(nil, functions...)
	var moves []graph.EdgeReindex
	for function, edges := range g.GetOutEdgesByNodeIDs(functions) {
		for _, e := range edges {
			if e == nil {
				continue
			}
			call := calls[goVersionSite{dataflowSourceSite{e.FilePath, e.Line}, function}]
			if call == nil {
				continue
			}
			moved := *e
			switch {
			case e.Kind == graph.EdgeReturnsTo:
				moved.From = call.From
			case graph.PlaceholderSourceKind(e.Kind):
				moved.From = graph.UnresolvedMarker + function[strings.LastIndex(function, "::")+2:]
				if prefix := graph.RepoPrefixOfID(call.From); prefix != "" {
					moved.From = prefix + "/" + moved.From
				}
			default:
				continue
			}
			moves = append(moves, graph.EdgeReindex{
				Edge: &moved, OldFrom: e.From, OldTo: e.To,
				RefreshIdentity: true, OldFilePath: e.FilePath, OldLine: e.Line,
			})
		}
	}
	markerBatch.recordDropped(graph.ApplyEdgeReindexes(g, moves))
}
