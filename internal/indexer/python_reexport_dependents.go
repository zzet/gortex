package indexer

import (
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// pythonReexportChange is how a save changed the re-exports of a Python
// package's __init__.py (graph.PyReexportsMeta on its file node), with the
// re-exports it had before. A name counts as changed when its re-export was
// added, removed or retargeted, or when a function or class of that name the
// file defines was added or removed, or became or stopped being an overload
// stub: the resolver prefers such a definition to the re-export. The names
// the file re-exported before are parked (Names), the ones it re-exports now
// wake the references parked for them (Added); a new or restored file has
// only the latter. A save that leaves both as they were has none.
func pythonReexportChange(file string, prior, fresh []*graph.Node) (resolver.PythonReexportChange, bool) {
	if path.Base(file) != "__init__.py" {
		return resolver.PythonReexportChange{}, false
	}
	before, after := pythonFileNode(prior, file), pythonFileNode(fresh, file)
	priorReexports, freshReexports := pythonReexportsOf(before), pythonReexportsOf(after)
	// A star import added next to the re-exports, or taken away, can make
	// any of them ambiguous, or no longer.
	starChanged := priorReexports[graph.PyReexportStar] != freshReexports[graph.PyReexportStar]
	priorDefs, freshDefs := pythonModuleDefinitions(prior, file), pythonModuleDefinitions(fresh, file)
	changed := func(name string) bool {
		was, had := priorReexports[name]
		now, has := freshReexports[name]
		return starChanged || had != has || now != was || !slices.Equal(priorDefs[name], freshDefs[name])
	}
	var names, added []string
	for name := range priorReexports {
		if name != graph.PyReexportStar && changed(name) {
			names = append(names, name)
		}
	}
	for name := range freshReexports {
		if name != graph.PyReexportStar && changed(name) {
			added = append(added, name)
		}
	}
	// A name defined anew can be one a reference waits for, parked when its
	// re-export was removed.
	for name, defs := range freshDefs {
		if _, reexported := freshReexports[name]; !reexported && !slices.Equal(priorDefs[name], defs) {
			added = append(added, name)
		}
	}
	if len(names) == 0 && len(added) == 0 {
		return resolver.PythonReexportChange{}, false
	}
	sort.Strings(names)
	sort.Strings(added)
	init := after
	if init == nil {
		init = before // deleted
	}
	return resolver.PythonReexportChange{Init: init, Prior: priorReexports, Names: names, Added: added}, true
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
// before its re-exports, each as its ID and overload mark.
func pythonModuleDefinitions(nodes []*graph.Node, file string) map[string][]string {
	defs := map[string][]string{}
	for _, n := range nodes {
		if n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindType) && n.FilePath == file {
			overload, _ := n.Meta["py_overload"].(bool)
			defs[n.Name] = append(defs[n.Name], fmt.Sprintf("%s overload=%v", n.ID, overload))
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
// reference, which that repository's own save decides. A save that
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
	parked := make(map[string]struct{})
	for _, id := range ids {
		for _, e := range refs[id] {
			if !boundThroughChangedReexport(e, changed) || !idx.ownReference(e) {
				continue
			}
			old := e.To
			parkPythonReexportReference(e)
			moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
			callers = append(callers, e.FilePath)
			parked[reuseIdentifier(graph.UnresolvedName(e.To))] = struct{}{}
		}
	}
	if len(moves) == 0 {
		return nil
	}
	// A deletion parks before the batch's own files are read, so a caller
	// saved in it sees these references open: they are no carry-over.
	batch.recordPythonReexportNames(parked)
	idx.notePythonReexportReaders(callers, parked)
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

// ownReference reports whether e is a reference from this repository's files.
// One the resolver bound to another repository's definition (CrossRepo) is
// still this repository's to park.
func (idx *Indexer) ownReference(e *graph.Edge) bool {
	return idx.ownGraphPath(e.FilePath)
}

// parkPythonReexportReference puts e back on the unresolved target it was
// extracted with, without the provenance of the bind. It keeps the re-export
// stamps, by which a later save that puts the re-export back wakes it
// (wakePythonReexportDependents).
func parkPythonReexportReference(e *graph.Edge) {
	stub := stringMeta(e.Meta, graph.PyReexportStubMeta)
	graph.RecordParkedPrevTo(e)
	e.CrossRepo = false
	delete(e.Meta, "resolution")
	delete(e.Meta, "external_call")
	e.Origin, e.Tier, e.ConfidenceLabel, e.Confidence = "", "", "", 0
	e.To = stub
}

// wakePythonReexportDependents returns the files of the references parked for
// a re-export a save puts back or changes (#3062): the calls and import
// bindings that wait for one of the names (graph.PyReexportWaits) and carry
// the __init__ in graph.PyReexportViaMeta. One the catch-up left on an
// external terminal is parked on its placeholder again, so that the catch-up
// of this save binds it as a fresh index does. It also returns the names
// such a reference can spell, the packages above included (`get` for `from
// .sub import fetch as get`), and keeps them for the batch's deferred
// catch-up (pythonReexportAdded): an open reference to one in the batch's
// own files is no carry-over. A save that re-exports nothing new reads
// nothing.
func (idx *Indexer) wakePythonReexportDependents(changes []resolver.PythonReexportChange, batch *reparsePendingEnrichmentBatch) ([]string, map[string]struct{}) {
	if idx.graph == nil {
		return nil, nil
	}
	var moves []graph.EdgeReindex
	var callers, readers []string
	var names map[string]struct{}
	var reexporters map[string][]pythonReexporter
	for _, ch := range changes {
		if ch.Init == nil || len(ch.Added) == 0 {
			continue
		}
		if reexporters == nil {
			reexporters = idx.pythonReexportersByName() // one read for every change
		}
		ids, named, spelled := idx.pythonReexportPlaceholders(ch.Init, ch.Added, reexporters)
		if names == nil {
			names = make(map[string]struct{}, len(spelled))
		}
		for _, name := range spelled {
			names[name] = struct{}{}
		}
		changed := map[string]struct{}{ch.Init.ID: {}}
		spellsName := make(map[string]bool, len(named))
		for _, id := range named {
			spellsName[id] = true
		}
		refs := graph.InEdgesByNodeIDsOfKinds(idx.graph, ids, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeImports})
		for _, id := range ids {
			for _, e := range refs[id] {
				if !graph.PyReexportWaits(e.To) || !idx.ownReference(e) {
					continue
				}
				if !boundThroughChangedReexport(e, changed) {
					// One that never bound through it, such as a name of a
					// line whose edge another reference kept, or one added
					// while it was missing: read again, its file decides it.
					if spellsName[id] && stringMeta(e.Meta, graph.PyReexportStubMeta) == "" {
						readers = append(readers, e.FilePath)
					}
					continue
				}
				if !graph.IsUnresolvedTarget(e.To) {
					old := e.To
					parkPythonReexportReference(e)
					moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
				}
				callers = append(callers, e.FilePath)
			}
		}
	}
	idx.notePythonReexportReaders(append(callers, readers...), names)
	if len(moves) > 0 {
		batch.recordExportsChanged()
		batch.recordDropped(idx.applyParkingReindexes(moves))
	}
	batch.recordPythonReexportNames(names)
	return appendUniqueSorted(nil, callers...), names
}

// recordPythonReexportNames keeps names for the batch's deferred catch-up
// (pythonReexportAdded).
func (b *reparsePendingEnrichmentBatch) recordPythonReexportNames(names map[string]struct{}) {
	if b == nil || len(names) == 0 {
		return
	}
	if b.pythonReexportAdded == nil {
		b.pythonReexportAdded = make(map[string]struct{}, len(names))
	}
	maps.Copy(b.pythonReexportAdded, names)
}

// pythonReexportPlaceholders returns the placeholders a reference waiting on
// one of names in init's package can sit on. A caller spells it after the
// package it imports from (graph extern placeholders: `pkg.sub`, `pkg.sub.name`
// for `from pkg.sub import name`, or `./pkg/sub` for a relative import), and
// that package can be another one re-exporting the name from init's, above it
// or not (`from pkg.sub import fetch` in other/__init__.py), so the packages
// that do are followed, as far as the resolver follows re-exports. spelled
// lists the names found on the way.
func (idx *Indexer) pythonReexportPlaceholders(init *graph.Node, names []string, reexporters map[string][]pythonReexporter) (ids, named, spelled []string) {
	type exported struct{ dir, name string }
	dir := idx.repoRelativeDir(init.FilePath)
	work := make([]exported, 0, len(names))
	for _, name := range names {
		work = append(work, exported{dir, name})
	}
	seen := make(map[exported]bool)
	for depth := 0; len(work) > 0 && depth < pythonReexportMaxDepth; depth++ {
		var next []exported
		for _, w := range work {
			if seen[w] {
				continue
			}
			seen[w] = true
			spelled = append(spelled, w.name)
			all, own := idx.pythonPackagePlaceholders(w.dir, w.name)
			ids, named = append(ids, all...), append(named, own...)
			for _, r := range reexporters[w.name] {
				if r.dir != w.dir && pythonReexportSourceIs(r.source, w.dir) {
					next = append(next, exported{r.dir, r.as})
				}
			}
		}
		work = next
	}
	return appendUniqueSorted(nil, ids...), appendUniqueSorted(nil, named...), appendUniqueSorted(nil, spelled...)
}

// pythonReexporter is one re-export of an __init__.py: the package dir that
// re-exports, the name it re-exports as, and the source it re-exports from.
type pythonReexporter struct{ dir, as, source string }

// pythonReexportersByName indexes the re-exports of the repository's
// __init__.py files by the name they re-export from their source, in one
// read of the file nodes that carry graph.PyReexportsMeta.
func (idx *Indexer) pythonReexportersByName() map[string][]pythonReexporter {
	out := make(map[string][]pythonReexporter)
	for _, n := range graph.ReadRepoNodesByKindsWithMetaKey(idx.graph, idx.repoPrefix, "", []graph.NodeKind{graph.KindFile}, graph.PyReexportsMeta) {
		if path.Base(n.FilePath) != "__init__.py" {
			continue
		}
		dir := idx.repoRelativeDir(n.FilePath)
		for as, v := range pythonReexportsOf(n) {
			source, orig, _ := strings.Cut(stringValue(v), "#")
			if as != graph.PyReexportStar && orig != "" {
				out[orig] = append(out[orig], pythonReexporter{dir: dir, as: as, source: source})
			}
		}
	}
	return out
}

func (idx *Indexer) repoRelativeDir(file string) string {
	dir := path.Dir(file)
	if idx.repoPrefix != "" {
		dir = strings.TrimPrefix(dir, idx.repoPrefix+"/")
	}
	return dir
}

// pythonReexportMaxDepth is how many packages up the placeholders are
// followed, the resolver's bound on a re-export chain.
const pythonReexportMaxDepth = 8

// pythonPackagePlaceholders lists where a reference to name imported from
// the package at dir can wait, under every dotted tail of its path (a src/
// layout imports `pkg.sub` from `src/pkg/sub`): its extern placeholder, the
// external terminal the resolver falls back to, and the per-package
// external-call node that terminal becomes.
//
// named are those of them that spell the name with the package
// (`external-call::dep::pkg.sub.fetch`), which a reference to another
// package's name cannot wait on; the rest (`external-call::stdlib::pkg` for
// `pkg.fetch()`) are shared by every name of the package.
func (idx *Indexer) pythonPackagePlaceholders(dir, name string) (ids, named []string) {
	named = []string{graph.UnresolvedMarker + "extern::./" + dir + "::" + name}
	parts := strings.Split(dir, "/")
	for i := range parts {
		module := strings.Join(parts[i:], ".")
		ids = append(ids, graph.UnresolvedMarker+"extern::"+module+"::"+name)
		for _, eco := range []string{"dep", "stdlib"} {
			ids = append(ids, eco+"::"+module+"::"+name, "external-call::"+eco+"::"+module)
		}
		full := module + "." + name
		named = append(named, graph.UnresolvedMarker+"extern::"+full+"::"+name)
		for _, eco := range []string{"dep", "stdlib"} {
			named = append(named, eco+"::"+full+"::"+name, "external-call::"+eco+"::"+full)
		}
	}
	ids = append(ids, named...)
	if idx.repoPrefix != "" {
		for _, id := range ids[:len(ids):len(ids)] {
			ids = append(ids, idx.repoPrefix+"::"+id)
		}
		for _, id := range named[:len(named):len(named)] {
			named = append(named, idx.repoPrefix+"::"+id)
		}
	}
	return ids, named
}

// pythonReexportSourceIs reports whether a re-export source
// (graph.PyReexportsMeta: `./<dir>` relative, or a dotted module) names the
// package at dir.
func pythonReexportSourceIs(src, dir string) bool {
	if stem, ok := strings.CutPrefix(src, graph.PyRelativeReexportSource); ok {
		return stem == dir
	}
	p := strings.ReplaceAll(src, ".", "/")
	return p != "" && (dir == p || strings.HasSuffix(dir, "/"+p))
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

// notePythonReexportReaders keeps the files of the references a save parked
// or woke, to be read again from source before the batch ends. The graph
// keeps one edge for the references of a function that land on one
// definition on one line (`fetch(x) + load(y)` with fetch re-exporting load,
// or two names re-exporting it), and the stamps of only one of them, so
// moving that edge cannot stand for the others. Read again, the file has
// every reference back and decides its links as a fresh index does.
func (idx *Indexer) notePythonReexportReaders(files []string, names map[string]struct{}) {
	noted := false
	for _, file := range files {
		if file == "" || !idx.ownGraphPath(file) { // another repository's save decides its own
			continue
		}
		if idx.pythonReexportReaders == nil {
			idx.pythonReexportReaders = make(map[string]struct{})
		}
		idx.pythonReexportReaders[file] = struct{}{}
		noted = true
	}
	if !noted || len(names) == 0 {
		return
	}
	if idx.pythonReexportRereadNames == nil {
		idx.pythonReexportRereadNames = make(map[string]struct{}, len(names))
	}
	maps.Copy(idx.pythonReexportRereadNames, names)
}

func (idx *Indexer) ownGraphPath(file string) bool {
	return idx.repoPrefix == "" || strings.HasPrefix(file, idx.repoPrefix+"/")
}

// An explicit eviction (EvictFile) reads no file again, so it doesn't park:
// moving an edge that stands for more than one reference would lose the
// others, and nothing would read their file back. Its references stay as
// they are until a save decides them, as before.

// readersOfPythonReexports returns the absolute paths of the files
// notePythonReexportReaders kept that are still on disk, and has them read
// again whatever their fingerprints say, like the batch's own importers of a
// deleted file (savedImporters): they keep their reuse, except for the names
// the saves parked or woke (pythonReexportRereadNamesFor).
func (idx *Indexer) readersOfPythonReexports() []string {
	kept := idx.pythonReexportReaders
	idx.pythonReexportReaders = nil
	if len(kept) == 0 {
		return nil
	}
	prefix := ""
	if idx.repoPrefix != "" {
		prefix = idx.repoPrefix + "/"
	}
	readers := make(map[string]struct{}, len(kept))
	for file := range kept {
		abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(strings.TrimPrefix(file, prefix))))
		if idx.importerOnDisk(abs) {
			readers[abs] = struct{}{}
		}
	}
	if len(readers) == 0 {
		return nil
	}
	if idx.pythonReexportRereads == nil {
		idx.pythonReexportRereads = make(map[string]struct{}, len(readers))
	}
	maps.Copy(idx.pythonReexportRereads, readers)
	required := maps.Clone(readers)
	maps.Copy(required, idx.passMustRead)
	idx.passMustRead = required
	return slices.Sorted(maps.Keys(readers))
}

// pythonReexportRereadNamesFor returns, for a reader read again in this pass,
// the names whose earlier links and open references it must not keep: the
// names the saves parked or woke, and every name the file's fresh references
// spell on a line with one of them. One edge stood for the references of a
// line that land on one definition, so its earlier binding may belong to
// another of them, and its open row may hide one that is no carry-over. The
// line's references are then resolved together, as in a fresh index. Its
// other links stay. Nil for any other file.
func (idx *Indexer) pythonReexportRereadNamesFor(absPath string, fresh []*graph.Edge) map[string]struct{} {
	if _, reread := idx.pythonReexportRereads[filepath.Clean(absPath)]; !reread || len(idx.pythonReexportRereadNames) == 0 {
		return nil
	}
	type site struct {
		from string
		line int
	}
	refName := func(e *graph.Edge) string {
		if e == nil || (e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeImports) || !graph.IsUnresolvedTarget(e.To) {
			return ""
		}
		return reuseIdentifier(graph.UnresolvedName(e.To))
	}
	lines := make(map[site]struct{})
	for _, e := range fresh {
		if _, named := idx.pythonReexportRereadNames[refName(e)]; named {
			lines[site{e.From, e.Line}] = struct{}{}
		}
	}
	names := maps.Clone(idx.pythonReexportRereadNames)
	for _, e := range fresh {
		if _, shared := lines[site{e.From, e.Line}]; shared {
			if name := refName(e); name != "" {
				names[name] = struct{}{}
			}
		}
	}
	return names
}

// dropReuseOfNames drops the earlier links of these names from reuse.
func dropReuseOfNames(reuse map[reuseKey]*reuseVal, names map[string]struct{}) {
	for key := range reuse {
		if _, ok := names[key.name]; ok {
			poisonReuse(reuse, key)
		}
	}
}

// savedNotReread reports whether absPath is read as a file the batch saved,
// not read again for another file's sake: the importer of an added file
// (forcedReparse) and the reader of a changed re-export
// (pythonReexportRereads) are not the body an overtaken attempt read.
func (idx *Indexer) savedNotReread(absPath string) bool {
	if _, forced := idx.forcedReparse[absPath]; forced {
		return false
	}
	_, reread := idx.pythonReexportRereads[filepath.Clean(absPath)]
	return !reread
}

// endPythonReexportRereads forgets the pass's readers and names.
func (idx *Indexer) endPythonReexportRereads() {
	idx.pythonReexportReaders, idx.pythonReexportRereads, idx.pythonReexportRereadNames = nil, nil, nil
}
