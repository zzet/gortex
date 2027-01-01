package indexer

import (
	"cmp"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Python definitions that go or come back while their file stays.
//
// When a class or function goes, the links of other files into it were parked under its bare name.
// That lost the import link and the import path of a call, and the import path is what leads back
// to this definition and not to a namesake (#3036). Now those links wait under their import, like
// in a whole index (pythonImportTarget). When a definition comes, the links that wait for it are
// looked up again, and so are method calls that ended elsewhere meanwhile, at a built-in method or
// at the only other class with such a method (reopenPythonLinks). Their files are not read again,
// except for the few links that do not tell what the source says.

// pythonImportTarget returns the open target that the source gives e, a link through an import to
// node, or "" if it has none. The spelling of a renamed re-export is not known here, but the path
// has it.
func pythonImportTarget(e *graph.Edge, node *graph.Node) string {
	if e == nil || e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeImports || !pythonSourcePath(e.FilePath) {
		return ""
	}
	name := node.Name
	if e.Kind == graph.EdgeImports {
		name = ""
	}
	return openPythonImport(e, name)
}

// openPythonImport returns the open target of a link through an import, by what its source says.
// Without a name, the last one of the path is imported.
func openPythonImport(e *graph.Edge, name string) string {
	path := stringMeta(e.Meta, "py_import_path")
	switch {
	case path == "":
		return ""
	case strings.HasPrefix(path, graph.PyRelativeReexportSource):
		return graph.UnresolvedMarker + "extern::" + path
	case name == "":
		name = path[strings.LastIndexByte(path, '.')+1:]
	}
	return graph.UnresolvedMarker + "extern::" + path + "::" + name
}

// pythonImportTellsName reports whether the import path of e names the definition, and not only its
// module. Then the path leads back to it, and e needs no memory of its target.
func pythonImportTellsName(e *graph.Edge, node *graph.Node) bool {
	path := stringMeta(e.Meta, "py_import_path")
	return pythonSourcePath(e.FilePath) && (strings.HasPrefix(path, graph.PyRelativeReexportSource) || strings.HasSuffix(path, "."+node.Name))
}

// keepPythonTypeUse gives a parked use of a class (`cast(C, x)`, `List[C]`, `class D(C)`, `x: C`)
// the origin that the parser gives it. Without that the package guard takes the use for a guess from
// the name, and refuses a class that a whole index links it to.
func keepPythonTypeUse(e *graph.Edge) {
	switch {
	case !pythonSourcePath(e.FilePath):
	case stringMeta(e.Meta, "ref_context") != "":
		e.Origin = graph.OriginASTResolved
	case e.Kind == graph.EdgeTypedAs:
		e.Origin = graph.OriginASTInferred
	}
}

// openedPythonImports are the targets under which moves have parked links through an import. The
// incoming leg has to look there too, since no name of a file leads to them.
func openedPythonImports(moves []graph.EdgeReindex) []string {
	targets := map[string]struct{}{}
	for _, move := range moves {
		if move.Edge != nil && pythonSourcePath(move.Edge.FilePath) && strings.HasPrefix(graph.UnresolvedName(move.Edge.To), "extern::") {
			targets[move.Edge.To] = struct{}{}
		}
	}
	return sortedStringKeys(targets)
}

// reopenPythonLinks returns the moves that open the links of other files which a save can lead to
// definitions that it adds to a Python file, and the open targets to look up. prior are the file's
// nodes in the store, fresh the new ones, which may still lack the repository prefix. The files
// with a link that does not tell its own source are noted instead, and read again
// (importersOfDefinitions). A save that adds no definition looks up nothing.
func (idx *Indexer) reopenPythonLinks(graphPath string, prior, fresh []*graph.Node) (moves []graph.EdgeReindex, targets []string) {
	// A per-file delta works out its dependents itself (edit_delta_dependents.go).
	if !pythonSourcePath(graphPath) || len(prior) == 0 || idx.inertReparsed != nil || parseSkipped(fresh) {
		return nil, nil
	}
	before, after := pythonDefinitions(prior), pythonDefinitions(fresh)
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
	moved := map[*graph.Edge]struct{}{}
	open := func(e *graph.Edge, target string) {
		if _, dup := moved[e]; dup || e.FilePath == graphPath {
			return
		}
		moved[e] = struct{}{}
		if target == "" {
			if idx.definitionImporters == nil {
				idx.definitionImporters, idx.definitionFiles = map[string]struct{}{}, map[string]struct{}{}
			}
			idx.definitionImporters[e.FilePath] = struct{}{}
			idx.definitionFiles[graphPath] = struct{}{}
			return
		}
		if graph.IsUnresolvedTarget(e.To) {
			targets = append(targets, e.To)
			return
		}
		old := e.To
		graph.StashRestubProvenance(e)
		keepPythonTypeUse(e)
		if stringMeta(e.Meta, "py_import_path") != "" {
			// The import says where the link leads, and it is no call to outside now.
			delete(e.Meta, graph.FormerTargetMeta)
			delete(e.Meta, "external_call")
		}
		e.To, e.CrossRepo, e.ConfidenceLabel = target, false, ""
		moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
	}
	uses := map[string][]*graph.Edge{} // what refers to an added definition, as far as that is known
	if len(names) > 0 {
		lines := attributeLines{idx: idx}
		importers := map[string]map[string]map[string]struct{}{} // the files, by definition and the name they give it
		for _, link := range idx.importsWaitingFor(graphPath, names) {
			if !link.star && (link.target != "" || lines.mayName(link.edge, link.name)) {
				open(link.edge, link.target)
			}
			if importers[link.definition] == nil {
				importers[link.definition] = map[string]map[string]struct{}{}
			}
			if importers[link.definition][link.name] == nil {
				importers[link.definition][link.name] = map[string]struct{}{}
			}
			importers[link.definition][link.name][link.edge.FilePath] = struct{}{}
			uses[link.definition] = append(uses[link.definition], link.edge)
		}
		for definition, byName := range importers {
			for name, files := range byName {
				for _, e := range idx.usesByName(graphPath, name, files) {
					uses[definition] = append(uses[definition], e)
					if name == definition && !graph.IsUnresolvedTarget(e.To) {
						open(e, graph.UnresolvedMarker+name) // it went to a namesake
					}
				}
			}
		}
	}
	for class, added := range methods {
		ids := graph.UnresolvedNameCandidateIDsForName(class, idx.repoPrefix)
		if node := before[pythonDefinition{name: class}]; node != nil {
			ids = []string{node.ID}
		}
		of := uses[class]
		for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
			of = append(of, edges...)
		}
		for _, e := range idx.callsGivenAway(of, graphPath+"::"+class+".", added) {
			// The others are super().method(), which follows the base class.
			if graph.RecordedOnObject(e) {
				open(e, graph.UnresolvedMarker+"*."+symbolName(e.To))
			}
		}
	}
	for _, e := range idx.linksOfNamesakes(graphPath, after, before) {
		target := openPythonImport(e, symbolName(e.To))
		if target == "" {
			target, _ = restubStubForEdge(e, &graph.Node{Name: symbolName(e.To)}, graph.UnresolvedMarker+symbolName(e.To))
		}
		open(e, target)
	}
	slices.Sort(targets)
	return moves, slices.Compact(targets)
}

// linksOfNamesakes returns the links into other definitions of an added name that may lead to the
// added one now. One remembers that it did before (graph.LastLink): it went to the namesake while
// this definition was away. The other kind is a method call that was linked only because one method
// of its name was left, which the added one puts an end to. That link has no origin. Neither needs
// an import or the name of the class near the call: the value can come from a helper or an attribute.
func (idx *Indexer) linksOfNamesakes(graphPath string, after, before map[pythonDefinition]*graph.Node) (links []*graph.Edge) {
	added := map[string]struct{}{}
	for def := range after {
		if _, known := before[def]; !known {
			added[def.name] = struct{}{}
		}
	}
	if len(added) == 0 {
		return nil
	}
	var ids []string
	for _, nodes := range nodesNamedInRepo(idx.graph, sortedStringKeys(added), idx.repoPrefix) {
		for _, n := range nodes {
			if n != nil && n.FilePath != graphPath && n.RepoPrefix == idx.repoPrefix && pythonSourcePath(n.FilePath) {
				ids = append(ids, n.ID)
			}
		}
	}
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e == nil || !idx.ownPythonFile(e.FilePath) || !graph.IsResolvableRefEdge(e.Kind) {
				continue
			}
			last, alone := graph.LastLink(e).ID, e.Kind == graph.EdgeCalls && e.Origin == "" && graph.RecordedOnObject(e)
			if alone || strings.HasPrefix(last, graphPath+"::") && !sameMember(last, e.To) {
				links = append(links, e)
			}
		}
	}
	return links
}

// sameMember reports whether two IDs are of one member of one class (`Rect.area`), in two files: the
// class has moved, and its old file gets no calls back by declaring it again.
func sameMember(a, b string) bool {
	_, inA, _ := strings.Cut(a, "::")
	_, inB, _ := strings.Cut(b, "::")
	return inA == inB && strings.Contains(inA, ".")
}

// symbolName is the last name in the ID of a definition.
func symbolName(id string) string { return id[strings.LastIndexAny(id, ".:")+1:] }

// noteOpenedImports keeps the targets for the catch-up, and the files of the links that moves have
// parked under them: if the catch-up is refused, the next one resolves these files.
func (b *reparsePendingEnrichmentBatch) noteOpenedImports(targets []string, moves []graph.EdgeReindex) {
	if b == nil || len(targets) == 0 {
		return
	}
	b.openedImports = appendUniqueSorted(b.openedImports, targets...)
	files := map[string]struct{}{}
	for _, move := range moves {
		if move.Edge != nil && slices.Contains(targets, move.Edge.To) {
			files[move.Edge.FilePath] = struct{}{}
		}
	}
	b.openedImportFiles = appendUniqueSorted(b.openedImportFiles, sortedStringKeys(files)...)
}

// settleOpenedImports finishes the links that were parked under these targets and have been looked
// up since: a call into a module that lacks the name ends at the node of its package, and the
// reference facts follow. The pass over the files that a change affects does that too, but it has a
// limit. So this takes only what is left, which is found by its target.
func (idx *Indexer) settleOpenedImports(targets []string) {
	if len(targets) == 0 {
		return
	}
	var ids []string
	for _, target := range targets {
		outside := strings.TrimPrefix(graph.UnresolvedName(target), "extern::")
		ids = append(ids, "dep::"+outside, "stdlib::"+outside)
		if idx.repoPrefix != "" {
			ids = append(ids, idx.repoPrefix+"::stdlib::"+outside)
		}
	}
	files := map[string]struct{}{}
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e != nil && idx.ownPythonFile(e.FilePath) {
				files[e.FilePath] = struct{}{}
			}
		}
	}
	if left := sortedStringKeys(files); len(left) > 0 {
		idx.synthesizeAffectedExternalCalls(left)
		idx.persistRefFactsForFiles(left)
	}
}

// reopenPythonLinksOfStages adds to the moves of a batch those of reopenPythonLinks, and notes the
// open targets to look up. A link that the batch moves already, or whose file it reads, is left out.
func (idx *Indexer) reopenPythonLinksOfStages(stages []*incrementalBatchStage, moves []graph.EdgeReindex, markerBatch *reparsePendingEnrichmentBatch) []graph.EdgeReindex {
	type link struct {
		from, to, file string
		kind           graph.EdgeKind
		line           int
	}
	linkOf := func(e *graph.Edge, to string) link { return link{e.From, to, e.FilePath, e.Kind, e.Line} }
	reparsed := reparsedPaths(stages)
	var carrier *incrementalBatchStage
	var known map[link]struct{}
	for _, stage := range stages {
		if stage.result == nil || !pythonSourcePath(stage.graphPath) {
			continue
		}
		if carrier = stage; known == nil {
			known = make(map[link]struct{}, len(moves))
			for _, move := range moves {
				known[linkOf(move.Edge, move.OldTo)] = struct{}{}
			}
		}
		opened, targets := idx.reopenPythonLinks(stage.graphPath, stage.priorNodes, extractionNodes(stage.result))
		for _, move := range opened {
			key := linkOf(move.Edge, move.OldTo)
			_, dup := known[key]
			if _, read := reparsed[move.Edge.FilePath]; !dup && !read {
				known[key] = struct{}{}
				moves = append(moves, move)
			}
		}
		stage.openedImports = targets
	}
	if carrier == nil {
		return moves
	}
	for file := range reparsed {
		delete(idx.definitionImporters, file) // read now, with the definitions in place
	}
	carrier.openedImports = append(carrier.openedImports, openedPythonImports(moves)...)
	markerBatch.noteOpenedImports(carrier.openedImports, moves)
	return moves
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
		// A decorator has a node in the results of every file that uses it, and belongs to none.
		if n == nil || n.Name == "" || !strings.HasPrefix(n.ID, n.FilePath+"::") {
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

// waitingImport is a link that waits for a definition by its import, and the open target of its
// source, or "" if the link does not tell that.
type waitingImport struct {
	edge             *graph.Edge
	target           string
	definition, name string // in its module, and in the file that imports it
	star             bool   // by a star import or one of the module, which leads no call to it
}

// attributeLines reads the lines of links that do not tell what their source says.
type attributeLines struct {
	idx   *Indexer
	files map[string][]string
}

// mayName reports whether the source of e can be a use of name as an attribute of a module. A call
// to another name that the module lacks (`app.gone()`) looks the same in the graph, and such calls
// can be many. In doubt, as with an expression over several lines, it is one.
func (l *attributeLines) mayName(e *graph.Edge, name string) bool {
	lines, read := l.files[e.FilePath]
	if !read {
		if text, err := os.ReadFile(l.idx.absOfGraphFile(e.FilePath)); err == nil {
			lines = strings.Split(string(text), "\n")
		}
		if l.files == nil {
			l.files = map[string][]string{}
		}
		l.files[e.FilePath] = lines
	}
	if e.Line < 1 || e.Line > len(lines) {
		return true
	}
	line := lines[e.Line-1]
	return !strings.Contains(line, ".") || strings.Contains(line, "."+name)
}

// absOfGraphFile is the place of a file of the graph on disk.
func (idx *Indexer) absOfGraphFile(file string) string {
	return filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(strings.TrimPrefix(file, idx.prefixPath("")))))
}

// importsWaitingFor returns the links that wait for one of the names in a module, by their import:
// from the module itself, or from a package whose __init__.py passes the name on.
func (idx *Indexer) importsWaitingFor(graphPath string, names []string) (waiting []waitingImport) {
	// module is the graph path of its file, definition the name in graphPath.
	type export struct {
		module, name, definition string
		star                     bool
	}
	var next []export
	for _, name := range names {
		next = append(next, export{graphPath, name, name, false})
	}
	targetOf := func(e *graph.Edge, exports []export) string {
		if graph.IsUnresolvedTarget(e.To) {
			return e.To
		}
		path := stringMeta(e.Meta, "py_import_path")
		last := path[strings.LastIndexByte(path, '.')+1:]
		// Of the links whose path names only the module, pythonImportTellsName has kept the memory.
		former := graph.LastLink(e).ID
		for _, exp := range exports {
			// The package node of a call has lost the name that the call gives.
			if last == exp.name || former == graphPath+"::"+exp.definition {
				return openPythonImport(e, exp.name)
			}
		}
		return ""
	}
	seen := map[export]struct{}{}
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
				if e == nil || e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeImports || !idx.ownPythonFile(e.FilePath) {
					continue
				}
				if path.Base(e.FilePath) == "__init__.py" && e.Kind == graph.EdgeImports {
					packages[e.FilePath] = append(packages[e.FilePath], exports[id]...)
				}
				// An import of the module as a whole waits for nothing, but the file may name the
				// definition: a relative import (`from .a import f`) has no link of its own for the name.
				if id == exports[id][0].module {
					for _, exp := range exports[id] {
						waiting = append(waiting, waitingImport{e, "", exp.definition, exp.name, true})
					}
				} else {
					target := targetOf(e, exports[id])
					for _, exp := range exports[id] {
						waiting = append(waiting, waitingImport{e, target, exp.definition, cmp.Or(stringMeta(e.Meta, "import_alias"), exp.name), exp.star})
					}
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
						next = append(next, export{file, exp.name, exp.definition, true})
					case name == exp.name:
						next = append(next, export{file, as, exp.definition, exp.star})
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

// usesByName returns the uses of a name in files that import it, other than calls: those that are
// open, and those that went to another definition of the name while the imported one was away.
func (idx *Indexer) usesByName(graphPath, name string, files map[string]struct{}) (uses []*graph.Edge) {
	ids := graph.UnresolvedNameCandidateIDsForName(name, idx.repoPrefix)
	for _, n := range nodesNamedInRepo(idx.graph, []string{name}, idx.repoPrefix)[name] {
		if n != nil && n.FilePath != graphPath && (n.Kind == graph.KindType || n.Kind == graph.KindFunction) {
			ids = append(ids, n.ID)
		}
	}
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e == nil || e.Kind == graph.EdgeCalls || !graph.IsResolvableRefEdge(e.Kind) {
				continue
			}
			if _, imports := files[e.FilePath]; imports && !strings.HasPrefix(e.To, e.FilePath+"::") {
				uses = append(uses, e)
			}
		}
	}
	return uses
}

// callsGivenAway returns the calls of a method with one of the names that end at another class or
// at a built-in type, out of the functions that refer to its class (by uses) and the methods of
// the subclasses. own is the start of the IDs of its own methods. Open calls are left out: the
// resolver looks those up after every save.
func (idx *Indexer) callsGivenAway(uses []*graph.Edge, own string, names []string) []*graph.Edge {
	users := map[string]struct{}{}
	var subclasses []string
	for _, e := range uses {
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
			if slices.Contains(names, symbolName(e.To)) {
				calls = append(calls, e)
			}
		}
	}
	return calls
}

// importersOfDefinitions returns the absolute paths of the files that reopenPythonLinks
// noted, and has them read again whatever their fingerprints say.
func (idx *Indexer) importersOfDefinitions() []string {
	noted, files := idx.definitionImporters, idx.definitionFiles
	idx.definitionImporters, idx.definitionFiles = nil, nil
	importers := map[string]struct{}{}
	for file := range noted {
		abs := idx.absOfGraphFile(file)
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
