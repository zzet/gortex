package indexer

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Python definitions that go or come back while their file stays.
//
// When a class or function goes, the links of other files into it are parked under its bare name.
// That loses the import link and the import path of a call, and the import path is what leads back
// to this definition and not to a namesake. A parked method call can also end at a built-in method
// or at the only other class with such a method, and a call that is linked is not looked up again
// (#3036). So the files with such links are read again from source, like the importers of a deleted
// or an added file. They then have what a whole index gives them while the definition is away,
// and that leads to them when it is back.

// noteDefinitionImporters notes the files that have to be read again because a save adds
// definitions to a Python file or takes some away. prior are the file's nodes in the store, fresh
// the new ones, which may still lack the repository prefix. It has to run while the store still
// holds the file as it was. A save that only changes definitions looks up nothing.
func (idx *Indexer) noteDefinitionImporters(graphPath string, prior, fresh []*graph.Node) {
	// A per-file delta works out its dependents itself (edit_delta_dependents.go).
	if !pythonSourcePath(graphPath) || len(prior) == 0 || idx.inertReparsed != nil || parseSkipped(fresh) {
		return
	}
	before, after := pythonDefinitions(prior), pythonDefinitions(fresh)
	importers := map[string]struct{}{}
	note := func(edges map[string][]*graph.Edge) {
		for _, in := range edges {
			for _, e := range in {
				if e != nil && e.FilePath != graphPath && idx.ownPythonFile(e.FilePath) {
					importers[e.FilePath] = struct{}{}
				}
			}
		}
	}

	var gone []string
	for def, node := range before {
		if _, stays := after[def]; stays {
			continue
		}
		// Without its class, a method is parked well enough by its name.
		if _, ownerStays := after[pythonDefinition{name: def.receiver}]; def.receiver == "" || !ownerStays {
			gone = append(gone, node.ID)
		}
	}
	if len(gone) > 0 {
		note(idx.graph.GetInEdgesByNodeIDs(gone))
	}

	var names []string
	methods := map[string][]string{} // the added ones, by class
	for def := range after {
		if _, known := before[def]; known {
			continue
		}
		if def.receiver == "" {
			names = append(names, def.name)
		} else {
			methods[def.receiver] = append(methods[def.receiver], def.name)
		}
	}
	if len(names) > 0 {
		note(idx.importsWaitingFor(graphPath, names))
	}
	for class, added := range methods {
		ids := graph.UnresolvedNameCandidateIDsForName(class, idx.repoPrefix)
		if node := before[pythonDefinition{name: class}]; node != nil {
			ids = []string{node.ID}
		}
		note(map[string][]*graph.Edge{"": idx.callsGivenAway(ids, graphPath+"::"+class+".", added)})
	}

	if len(importers) == 0 {
		return
	}
	if idx.definitionImporters == nil {
		idx.definitionImporters, idx.definitionFiles = map[string]struct{}{}, map[string]struct{}{}
	}
	idx.definitionFiles[graphPath] = struct{}{}
	for file := range importers {
		idx.definitionImporters[file] = struct{}{}
	}
}

func (idx *Indexer) ownPythonFile(graphPath string) bool {
	return pythonSourcePath(graphPath) && strings.HasPrefix(graphPath, idx.prefixPath(""))
}

// pythonDefinition names a class or function of a file, or a method by its class. IDs can't do
// that: some contain a line and change when the definition only moves.
type pythonDefinition struct{ receiver, name string }

func pythonDefinitions(nodes []*graph.Node) map[pythonDefinition]*graph.Node {
	defs := map[pythonDefinition]*graph.Node{}
	for _, n := range nodes {
		if n == nil || n.Name == "" {
			continue
		}
		switch n.Kind {
		case graph.KindType, graph.KindFunction:
			defs[pythonDefinition{name: n.Name}] = n
		case graph.KindMethod:
			defs[pythonDefinition{stringMeta(n.Meta, "receiver"), n.Name}] = n
		}
	}
	return defs
}

// importsWaitingFor returns the links that wait for one of the names in a module, by their import:
// from the module itself, or from a package whose __init__.py passes the name on.
func (idx *Indexer) importsWaitingFor(graphPath string, names []string) map[string][]*graph.Edge {
	type export struct{ module, name string } // module is the graph path of its file
	var next []export
	for _, name := range names {
		next = append(next, export{graphPath, name})
	}
	seen := map[export]struct{}{}
	waiting := map[string][]*graph.Edge{}
	for len(next) > 0 {
		var ids []string
		exports := map[string][]export{} // by what waits for them
		for _, exp := range next {
			if _, dup := seen[exp]; dup {
				continue
			}
			seen[exp] = struct{}{}
			for _, id := range append(idx.pythonImportPlaceholders(exp.module, exp.name), exp.module) {
				if exports[id] == nil {
					ids = append(ids, id)
				}
				exports[id] = append(exports[id], exp)
			}
		}
		next = nil
		packages := map[string][]export{} // the __init__.py files, with what they import
		for id, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
			for _, e := range edges {
				if e == nil || !idx.ownPythonFile(e.FilePath) {
					continue
				}
				if path.Base(e.FilePath) == "__init__.py" && e.Kind == graph.EdgeImports {
					packages[e.FilePath] = append(packages[e.FilePath], exports[id]...)
				}
				// An import of the module as a whole waits for nothing.
				if id != exports[id][0].module {
					waiting[id] = append(waiting[id], e)
				}
			}
		}
		if len(packages) == 0 {
			break
		}
		for file, node := range idx.graph.GetNodesByIDs(slices.Sorted(maps.Keys(packages))) {
			if node == nil {
				continue
			}
			passed, _ := node.Meta[graph.PyReexportsMeta].(map[string]any)
			for as, source := range passed {
				source, _ := source.(string)
				_, name, _ := strings.Cut(source, "#")
				for _, exp := range packages[file] {
					switch {
					case as == graph.PyReexportStar:
						next = append(next, export{file, exp.name})
					case name == exp.name:
						next = append(next, export{file, as})
					}
				}
			}
		}
	}
	return waiting
}

// pythonImportPlaceholders are the targets of the links that name a definition of a module by
// their import while it is missing: of `from a.b import f` and its calls, of `a.b.f()`, and of both
// by a relative import. An import can name the module by every end of its path.
func (idx *Indexer) pythonImportPlaceholders(module, name string) []string {
	stem := strings.TrimPrefix(pythonModuleStem(module), idx.prefixPath(""))
	open := []string{graph.PyRelativeReexportSource + stem + "::" + name}
	var ids []string
	parts := strings.Split(stem, "/")
	for i := range parts {
		dotted := strings.Join(parts[i:], ".")
		open = append(open, dotted+"."+name+"::"+name, dotted+"::"+name)
		for _, outside := range []string{"dep::", "stdlib::"} {
			ids = append(ids, "external-call::"+outside+dotted+"."+name, "external-call::"+outside+dotted)
		}
	}
	for _, target := range open {
		ids = append(ids, graph.UnresolvedMarker+"extern::"+target)
		if idx.repoPrefix != "" {
			ids = append(ids, idx.repoPrefix+"::"+graph.UnresolvedMarker+"extern::"+target)
		}
	}
	return ids
}

// pythonModuleStem is the path of a module without the extension, or the folder of a package.
func pythonModuleStem(file string) string {
	stem := strings.TrimSuffix(file, path.Ext(file))
	if folder, ok := strings.CutSuffix(stem, "/__init__"); ok {
		return folder
	}
	return stem
}

// callsGivenAway returns the calls of a method with one of the names that end at another class or
// at a built-in type, out of the functions that refer to a class (by one of ids) and the methods of
// its subclasses. own is the start of the IDs of its own methods. Open calls are left out: the
// resolver looks those up after every save.
func (idx *Indexer) callsGivenAway(ids []string, own string, names []string) []*graph.Edge {
	users := map[string]struct{}{}
	var subclasses []string
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e == nil || !idx.ownPythonFile(e.FilePath) {
				continue
			}
			// A parameter refers to the class in place of its function.
			function, _, _ := strings.Cut(e.From, "#")
			users[function] = struct{}{}
			if e.Kind == graph.EdgeExtends {
				subclasses = append(subclasses, e.From)
			}
		}
	}
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(subclasses) {
		for _, e := range edges {
			if e != nil && e.Kind == graph.EdgeMemberOf {
				users[e.From] = struct{}{}
			}
		}
	}
	var calls []*graph.Edge
	for _, edges := range graph.OutEdgesForNodes(idx.graph, sortedStringKeys(users)) {
		for _, e := range edges {
			if e == nil || e.Kind != graph.EdgeCalls || graph.IsUnresolvedTarget(e.To) || strings.HasPrefix(e.To, own) {
				continue
			}
			if slices.Contains(names, e.To[strings.LastIndexAny(e.To, ".:")+1:]) {
				calls = append(calls, e)
			}
		}
	}
	return calls
}

// importersOfDefinitions returns the absolute paths of the files that noteDefinitionImporters
// noted, and has them read again whatever their fingerprints say.
func (idx *Indexer) importersOfDefinitions() []string {
	noted, files := idx.definitionImporters, idx.definitionFiles
	idx.definitionImporters, idx.definitionFiles = nil, nil
	importers := map[string]struct{}{}
	for file := range noted {
		abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(strings.TrimPrefix(file, idx.prefixPath("")))))
		if idx.importerOnDisk(abs) {
			importers[abs] = struct{}{}
		}
	}
	if len(importers) == 0 {
		return nil
	}
	idx.markAddedImporters(importers, files)
	return idx.forceImporterReads(importers)
}
