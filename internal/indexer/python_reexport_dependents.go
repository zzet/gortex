package indexer

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// pythonReexportChange is how a save changed the re-exports of a Python
// package's __init__.py (graph.PyReexportsMeta on its file node), with the
// re-exports it had before. A name counts as changed when its re-export was
// removed or retargeted, or when a function or class of that name the file
// defines was added, removed, or changed in what the resolver reads of it
// (overload stub or not, its lines): the resolver prefers such a definition
// to the re-export. A save that leaves both as they were has none.
func pythonReexportChange(file string, prior, fresh []*graph.Node) (resolver.PythonReexportChange, bool) {
	if path.Base(file) != "__init__.py" {
		return resolver.PythonReexportChange{}, false
	}
	before, after := pythonFileNode(prior, file), pythonFileNode(fresh, file)
	priorReexports := pythonReexportsOf(before)
	if len(priorReexports) == 0 {
		return resolver.PythonReexportChange{}, false // nothing was bound through it
	}
	freshReexports := pythonReexportsOf(after)
	starChanged := priorReexports[graph.PyReexportStar] != freshReexports[graph.PyReexportStar]
	priorDefs, freshDefs := pythonModuleDefinitions(prior, file), pythonModuleDefinitions(fresh, file)
	var names []string
	for name, was := range priorReexports {
		if name == graph.PyReexportStar {
			continue
		}
		// A star import added next to the re-exports, or taken away, can make
		// any of them ambiguous, or no longer.
		if now, ok := freshReexports[name]; starChanged || !ok || now != was ||
			!slices.Equal(priorDefs[name], freshDefs[name]) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return resolver.PythonReexportChange{}, false
	}
	sort.Strings(names)
	init := after
	if init == nil {
		init = before // deleted
	}
	return resolver.PythonReexportChange{Init: init, Prior: priorReexports, Names: names}, true
}

// pythonDeletedReexportChanges are the re-export changes of the __init__.py
// files a mutation deletes, read before they are evicted.
func (idx *Indexer) pythonDeletedReexportChanges(graphPaths []string) []resolver.PythonReexportChange {
	var changes []resolver.PythonReexportChange
	for _, p := range graphPaths {
		if path.Base(p) != "__init__.py" {
			continue
		}
		n := idx.graph.GetNode(p)
		if n == nil || n.Kind != graph.KindFile {
			continue
		}
		if change, ok := pythonReexportChange(p, []*graph.Node{n}, nil); ok {
			changes = append(changes, change)
		}
	}
	return changes
}

func pythonFileNode(nodes []*graph.Node, file string) *graph.Node {
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindFile && n.ID == file {
			return n
		}
	}
	return nil
}

// pythonModuleDefinitions maps each name to the functions and classes of that
// name that file defines, the definitions the resolver matches in a module
// before its re-exports, each as the ID, overload mark and lines it reads.
func pythonModuleDefinitions(nodes []*graph.Node, file string) map[string][]string {
	defs := map[string][]string{}
	for _, n := range nodes {
		if n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindType) && n.FilePath == file {
			overload, _ := n.Meta["py_overload"].(bool)
			defs[n.Name] = append(defs[n.Name], fmt.Sprintf("%s overload=%v lines=%d-%d", n.ID, overload, n.StartLine, n.EndLine))
		}
	}
	for _, ids := range defs {
		sort.Strings(ids)
	}
	return defs
}

func pythonReexportsOf(n *graph.Node) map[string]any {
	if n == nil {
		return nil
	}
	reexports, _ := n.Meta[graph.PyReexportsMeta].(map[string]any)
	return reexports
}

// parkPythonReexportDependents parks the calls and import bindings bound
// through a re-export a save changed or removed, so the catch-up decides them
// again as a fresh index does (#3062). They are found among the references to
// the definitions the changed re-exports led to before the save, by the
// __init__ files they record (graph.PyReexportViaMeta); a reference that names
// the definition's own module is left alone, and so is another repository's
// reference, which that repository and the cross-repo pass decide. A save that
// leaves the re-exports as they were finds no change and reads nothing.
func (idx *Indexer) parkPythonReexportDependents(changes []resolver.PythonReexportChange, batch *reparsePendingEnrichmentBatch) []string {
	if len(changes) == 0 || idx.resolver == nil || idx.graph == nil {
		return nil
	}
	targets := idx.resolver.PythonReexportPriorTargets(changes)
	if len(targets) == 0 {
		return nil
	}
	changed := make(map[string]struct{}, len(changes))
	for _, ch := range changes {
		changed[ch.Init.ID] = struct{}{}
	}
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, t.ID)
	}
	sort.Strings(ids)
	refs := graph.InEdgesByNodeIDsOfKinds(idx.graph, ids, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeImports})
	var moves []graph.EdgeReindex
	var callers []string
	for _, id := range ids {
		for _, e := range refs[id] {
			if !boundThroughChangedReexport(e, changed) || !idx.ownReference(e) {
				continue
			}
			old := e.To
			parkPythonReexportReference(e)
			moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
			callers = append(callers, e.FilePath)
		}
	}
	if len(moves) == 0 {
		return nil
	}
	batch.recordExportsChanged()
	batch.recordDropped(idx.applyParkingReindexes(moves))
	return appendUniqueSorted(nil, callers...)
}

// boundThroughChangedReexport reports whether e was bound through the
// re-exports of one of the changed __init__ files and can be parked as it was
// extracted.
func boundThroughChangedReexport(e *graph.Edge, changed map[string]struct{}) bool {
	if e == nil || stringMeta(e.Meta, graph.PyReexportStubMeta) == "" {
		return false
	}
	for _, id := range strings.Split(stringMeta(e.Meta, graph.PyReexportViaMeta), "\n") {
		if _, ok := changed[id]; ok {
			return true
		}
	}
	return false
}

// ownReference reports whether e is a reference from this repository's files
// that no cross-repo pass decides.
func (idx *Indexer) ownReference(e *graph.Edge) bool {
	if e.CrossRepo {
		return false
	}
	return idx.repoPrefix == "" || strings.HasPrefix(e.FilePath, idx.repoPrefix+"/")
}

// parkPythonReexportReference puts e back on the unresolved target it was
// extracted with, without the provenance of the bind.
func parkPythonReexportReference(e *graph.Edge) {
	stub := stringMeta(e.Meta, graph.PyReexportStubMeta)
	graph.RecordParkedPrevTo(e)
	e.CrossRepo = false
	delete(e.Meta, "resolution")
	delete(e.Meta, graph.PyReexportViaMeta)
	delete(e.Meta, graph.PyReexportStubMeta)
	e.Origin, e.Tier, e.ConfidenceLabel, e.Confidence = "", "", "", 0
	e.To = stub
}
