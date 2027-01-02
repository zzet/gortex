package resolver

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// bindDataflowCalleeRefs lifts the callee side of dataflow edges
// (arg_of / value_flow) from an `unresolved::` placeholder onto the real node
// the callee denotes.
//
// The main resolver's resolveEdge already binds `calls` edges to these
// callees, but it keys the candidate lookup off the edge's From node's repo —
// and a dataflow edge's From is an `unresolved::` argument placeholder with no
// node, so the lookup is scoped to the empty repo, matches nothing in a
// multi-repo graph, and the callee never lifts. materializeDataflowParams
// (which refines a resolved callee to its param node) then skips the edge
// because its target is still an `unresolved::` stub. The result was ~half of
// all arg_of edges left dangling placeholder→placeholder even when the callee
// was defined in the same file.
//
// This pass closes that gap cheaply and without touching the hot per-edge
// resolver, via three call-site-local / index lookups (O(1) per edge):
//
//   - bare `unresolved::<name>` callee → the sole SAME-FILE function of that
//     name, else the sole SAME-PACKAGE function, else the function the call at
//     the SAME site was bound to: one of several versions that the package has
//     for different builds, or one through a dot import. Never a method, which
//     a bare Go name cannot mean. Matched by FilePath / dir
//     equality, so no repo-prefix logic — identical behaviour in bare and
//     prefixed graphs.
//   - `unresolved::*.<method>` callee → the method the call resolver already
//     bound for a `calls` / `references` edge at the SAME call site (file+line),
//     reusing the receiver-type work resolveMethodCall already did there.
//
// Ordering (see runFileAttributionPassesLocked): after bindBareNameScopeRefs
// (a same-scope local/param wins over a same-file function of the same name)
// and before attributeGoBuiltins (a bare `append`/`len` argument with no
// definition falls through to builtin attribution) and before
// materializeDataflowParams (which then refines a resolved function/method
// callee to its param node).
func (r *Resolver) bindDataflowCalleeRefs() {
	idx := r.buildCalleeIndex()
	for _, k := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences} {
		for e := range graph.EdgesLightSeq(r.graph, k) {
			idx.indexCallSite(e)
		}
	}
	if len(idx.byFile) == 0 && len(idx.bySite) == 0 {
		return
	}
	r.reindexAttributionEdgesBatched(
		[]graph.EdgeKind{graph.EdgeArgOf, graph.EdgeValueFlow},
		func(edge *graph.Edge) string {
			return bindDataflowCalleeEdge(edge, idx)
		},
	)
}

func (r *Resolver) buildCalleeIndex() *calleeIndex {
	idx := newCalleeIndex()
	for node := range graph.CallableBindingNodesSeq(r.graph, graph.KindFunction) {
		if node.Name == "" || node.FilePath == "" {
			continue
		}
		indexName(idx.byFile, node.FilePath, node.Name, node.ID)
		indexName(idx.byDir, filePathDir(node.FilePath), node.Name, node.ID)
	}
	return idx
}

func (r *Resolver) bindDataflowCalleeRefsFromCensus(census *postBareAttributionCensus) {
	if census == nil || census.callee == nil {
		return
	}
	idx := census.callee
	if len(idx.byFile) == 0 && len(idx.bySite) == 0 {
		return
	}
	r.reindexAttributionIdentitiesBatched(
		census.finder,
		census.dataflowCandidates,
		func(edge *graph.Edge) string {
			return bindDataflowCalleeEdge(edge, idx)
		},
	)
}

// bindDataflowCalleeRefsForFile is the single-file scope of
// bindDataflowCalleeRefs, used on the incremental (fsnotify / edit_file)
// re-index path. It builds the same indexes restricted to the file's own
// nodes/edges (same-file), the package's functions via directory buckets (same-
// package), and the file's own call sites — producing exactly the binds the
// whole-graph sweep would for the file, keeping incremental == full-index
// convergence, without scanning every function in the graph.
func (r *Resolver) bindDataflowCalleeRefsForFile(filePath string) {
	idx := newCalleeIndex()
	for _, n := range r.incrementalFileNodes(filePath) {
		if n != nil && n.Kind == graph.KindFunction && n.Name != "" && n.FilePath != "" {
			indexName(idx.byFile, n.FilePath, n.Name, n.ID)
		}
	}
	fileEdges := append(r.fileOutEdges(filePath), r.incrementalDetached[filePath]...)
	// Same-package functions: the package's files are the ones r.dirIndex[dir]
	// lists. Only a bare-name dataflow edge the file itself cannot bind
	// consults them, and only under the names such edges carry, so the lookup
	// is one batched name read filtered to the package's files rather than a
	// read of every node of every file in the package (hundreds of files for a
	// large package, on every save).
	dir := filePathDir(filePath)
	if names := dataflowPackageCalleeNames(fileEdges, idx); len(names) > 0 && r.ensurePendingDirIndex() && len(r.dirIndex[dir]) > 0 {
		packageFiles := make(map[string]struct{}, len(r.dirIndex[dir]))
		repos := make(map[string]struct{}, 1)
		for _, fileNode := range r.dirIndex[dir] {
			if fileNode.FilePath != "" {
				packageFiles[fileNode.FilePath] = struct{}{}
				repos[fileNode.RepoPrefix] = struct{}{}
			}
		}
		// The package's files are one repository's: read the names there
		// rather than in every tracked repository.
		var found map[string][]*graph.Node
		finder, scoped := r.graph.(graph.RepoNamesNodeFinder)
		if scoped && len(repos) == 1 {
			for repo := range repos {
				found = finder.FindNodesByNamesInRepo(names, repo)
			}
		} else {
			found = r.graph.FindNodesByNames(names)
		}
		for _, name := range names {
			for _, n := range found[name] {
				if n == nil || n.Kind != graph.KindFunction || n.Name != name || n.FilePath == "" {
					continue
				}
				if _, inPackage := packageFiles[n.FilePath]; inPackage {
					indexName(idx.byDir, dir, n.Name, n.ID)
				}
			}
		}
	}
	for _, e := range fileEdges {
		if e != nil && (e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences) {
			idx.indexCallSite(e)
		}
	}
	collector := newAttributionReindexCollector(r)
	for _, edge := range fileEdges {
		if edge == nil || (edge.Kind != graph.EdgeArgOf && edge.Kind != graph.EdgeValueFlow) {
			continue
		}
		collector.add(edge, bindDataflowCalleeEdge(edge, idx))
	}
	collector.flush()
}

// dataflowPackageCalleeNames is the sorted set of names a same-package
// lookup can serve: the bare names of the arg_of /
// value_flow edges with no same-file candidate, which are the only names
// bindDataflowCalleeEdge looks up in the same-package index.
func dataflowPackageCalleeNames(edges []*graph.Edge, idx *calleeIndex) []string {
	seen := make(map[string]struct{})
	var names []string
	for _, e := range edges {
		if e == nil || (e.Kind != graph.EdgeArgOf && e.Kind != graph.EdgeValueFlow) || !dataflowCalleeTargetShape(e.To) {
			continue
		}
		name := graph.UnresolvedName(e.To)
		if strings.HasPrefix(name, "*.") || len(idx.byFile[e.FilePath][name]) > 0 {
			continue
		}
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// calleeIndex holds the per-pass lookup tables bindDataflowCallee* uses.
type calleeIndex struct {
	byFile map[string]map[string][]string // file -> name -> function ids
	byDir  map[string]map[string][]string // dir  -> name -> function ids
	bySite map[string][]string            // "<file>\x00<line>" -> resolved callee ids
}

func newCalleeIndex() *calleeIndex {
	return &calleeIndex{
		byFile: map[string]map[string][]string{},
		byDir:  map[string]map[string][]string{},
		bySite: map[string][]string{},
	}
}

// indexCallSite records a resolved calls/references edge under its call site so
// a `*.method` dataflow callee at the same site can reuse its bound target.
func (idx *calleeIndex) indexCallSite(e *graph.Edge) {
	if e == nil || e.Line <= 0 || e.FilePath == "" || graph.IsUnresolvedTarget(e.To) {
		return
	}
	k := siteKey(e.FilePath, e.Line)
	idx.bySite[k] = append(idx.bySite[k], e.To)
}

func siteKey(file string, line int) string {
	return file + "\x00" + strconv.Itoa(line)
}

func indexName(m map[string]map[string][]string, key, name, id string) {
	names := m[key]
	if names == nil {
		names = map[string][]string{}
		m[key] = names
	}
	names[name] = append(names[name], id)
}

// bindDataflowCalleeEdge rewrites e.To from an `unresolved::` callee placeholder
// to the real node it denotes, using idx. Returns the old To value when a
// rewrite happened (for the batched reindex) or "" when the edge was left alone
// (not an unresolved target, no unambiguous match, or a shape another pass owns).
func bindDataflowCalleeEdge(e *graph.Edge, idx *calleeIndex) string {
	if e == nil || !dataflowCalleeTargetShape(e.To) {
		return ""
	}
	name := graph.UnresolvedName(e.To)
	var chosen string
	switch {
	case strings.HasPrefix(name, "*."):
		// Method-call callee: reuse the target the call resolver bound for a
		// calls/references edge at the same call site.
		method := name[2:]
		if method == "" || strings.ContainsAny(method, ".*:#") || e.Meta[graph.MetaArgSharedLine] == true {
			return ""
		}
		chosen = idx.methodAtSite(e, method)
	case name == "" || strings.ContainsAny(name, ".*:#"):
		// Qualified (a::b), extern, or per-binding (#...) shape — owned by
		// other passes.
		return ""
	default:
		// Bare identifier: same-file first, then same-package function.
		if ids := idx.byFile[e.FilePath][name]; len(ids) == 1 {
			chosen = ids[0]
		} else if len(ids) == 0 {
			if ids := idx.byDir[filePathDir(e.FilePath)][name]; len(ids) == 1 {
				chosen = ids[0]
			} else if len(ids) > 1 || isExportedGoName(name) {
				// Of several versions in the package, one per operating system
				// for example, the call has the one that is meant.
				chosen = uniqueSiteCallee(idx.bySite[siteKey(e.FilePath, e.Line)], "::"+name)
			}
		}
	}
	if chosen == "" || chosen == e.To {
		return ""
	}
	oldTo := e.To
	e.To = chosen
	return oldTo
}

// methodAtSite returns the method that the calls at the site of e lead to.
func (idx *calleeIndex) methodAtSite(e *graph.Edge, method string) string {
	return uniqueSiteCallee(idx.bySite[siteKey(e.FilePath, e.Line)], "."+method, "::"+method)
}

// rebindSharedLineArgument sends an argument of a line with several calls back
// to the method it was passed to, if a call there still reaches it. Like
// bindDataflowCalleeEdge it returns the old target, or "".
func rebindSharedLineArgument(e *graph.Edge, was string, idx *calleeIndex) string {
	method, ok := strings.CutPrefix(graph.UnresolvedName(e.To), "*.")
	if !ok || was == "" || e.Meta[graph.MetaArgSharedLine] != true {
		return ""
	}
	callee := idx.methodAtSite(e, method)
	if function, _, _ := strings.Cut(was, "#"); callee == "" || callee != function {
		return ""
	}
	open := e.To
	e.To = callee
	return open
}

// isMethodArgument reports an open argument of a method call.
func isMethodArgument(e *graph.Edge) bool {
	return e.Kind == graph.EdgeArgOf && strings.HasPrefix(graph.UnresolvedName(e.To), "*.")
}

// dataflowCalleeTargetShape is the edge-only admission predicate shared by
// the light census and the authoritative binder. It deliberately excludes
// every shape bindDataflowCalleeEdge would reject before consulting an index,
// so retaining an identity can over-collect only on graph evidence, never on
// syntax; the exact-refetched edge still runs through the full binder.
func dataflowCalleeTargetShape(to string) bool {
	if !graph.IsUnresolvedTarget(to) {
		return false
	}
	name := graph.UnresolvedName(to)
	if strings.HasPrefix(name, "*.") {
		method := name[2:]
		return method != "" && !strings.ContainsAny(method, ".*:#")
	}
	return name != "" && !strings.ContainsAny(name, ".*:#")
}

// uniqueSiteCallee returns the sole resolved callee at a call site whose id
// ends in one of the given names, or "" when there is no match or more than
// one.
func uniqueSiteCallee(callees []string, names ...string) string {
	var chosen string
	for _, id := range callees {
		if slices.ContainsFunc(names, func(name string) bool { return strings.HasSuffix(id, name) }) {
			if chosen != "" && chosen != id {
				return ""
			}
			chosen = id
		}
	}
	return chosen
}
