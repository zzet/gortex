package indexer

import (
	"iter"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// A changed module or Cargo alias selects paths through that name. A
// re-export selects type uses of the exported names ("*" for a glob).
type rustMountChange struct {
	module     string
	paths      []string
	exports    map[string]bool
	priorGlobs string // the declaring file already has its new import edges
}

// rustMountDecl is the mount evidence one declaration carries. It is a
// plain comparable tuple: node identity is never evidence of change.
type rustMountDecl struct {
	literal         string
	visibility      string
	declarationOnly bool
	blocked         bool
}

func rustMountDeclsByKey(nodes []*graph.Node) (map[string]map[rustMountDecl]struct{}, map[string][]string) {
	tuples := make(map[string]map[rustMountDecl]struct{})
	paths := make(map[string][]string)
	for _, n := range nodes {
		if n == nil || n.Kind != graph.KindPackage || n.Language != "rust" || n.Meta["type_flavor"] != "module" || n.Meta["rust_block_local"] == true {
			continue
		}
		scope, _ := n.Meta["scope_mod"].(string)
		literal, _ := n.Meta["rust_module_path"].(string)
		visibility, _ := n.Meta["rust_visibility_scope"].(string)
		if visibility == "" {
			visibility, _ = n.Meta["visibility"].(string)
		}
		key := scope + "\x00" + n.Name
		set := tuples[key]
		if set == nil {
			set = make(map[rustMountDecl]struct{})
			tuples[key] = set
		}
		set[rustMountDecl{literal: literal, visibility: visibility, declarationOnly: n.Meta["declaration_only"] == true, blocked: n.Meta["rust_mount_blocked"] == true}] = struct{}{}
		paths[key] = append(paths[key], rustMountTargetCandidates(n, scope)...)
	}
	return tuples, paths
}

// rustMountChangesBetween diffs the module declarations of one file. A
// key whose tuple set differs on either side — retargeted, added
// (absent→mounted), removed, or a collision collapsing to one — is a
// change; lookups cover both sides' target files.
func rustMountChangesBetween(prior, fresh []*graph.Node) []rustMountChange {
	priorTuples, priorPaths := rustMountDeclsByKey(prior)
	freshTuples, freshPaths := rustMountDeclsByKey(fresh)
	if len(priorTuples) == 0 && len(freshTuples) == 0 {
		return nil
	}
	keys := make(map[string]struct{}, len(priorTuples)+len(freshTuples))
	for k := range priorTuples {
		keys[k] = struct{}{}
	}
	for k := range freshTuples {
		keys[k] = struct{}{}
	}
	var changes []rustMountChange
	for key := range keys {
		if maps.Equal(priorTuples[key], freshTuples[key]) {
			continue
		}
		scope, name, _ := strings.Cut(key, "\x00")
		module := name
		if scope != "" {
			module = scope + "::" + name
		}
		paths := appendUniqueSorted(nil, append(slices.Clone(priorPaths[key]), freshPaths[key]...)...)
		changes = append(changes, rustMountChange{module: module, paths: paths})
	}
	slices.SortFunc(changes, func(a, b rustMountChange) int { return strings.Compare(a.module, b.module) })
	return changes
}

// rustMountTargetCandidates resolves a declaration to the file(s) it may
// mount. Both directory readings are offered (the declaring file's
// directory and its own stem); candidates with no nodes in the graph
// simply contribute no in-edges.
func rustMountTargetCandidates(decl *graph.Node, scope string) []string {
	file := decl.FilePath
	dirs := []string{path.Dir(file)}
	if strings.HasSuffix(file, ".rs") {
		dirs = append(dirs, strings.TrimSuffix(file, ".rs"))
	}
	literal, _ := decl.Meta["rust_module_path"].(string)
	var out []string
	seen := make(map[string]struct{})
	for _, dir := range dirs {
		base := dir
		if scope != "" {
			base = path.Join(base, strings.ReplaceAll(scope, "::", "/"))
		}
		var candidates []string
		if literal != "" {
			candidates = []string{path.Join(base, literal)}
		} else {
			stem := path.Join(base, decl.Name)
			candidates = []string{stem + ".rs", path.Join(stem, "mod.rs")}
		}
		for _, c := range candidates {
			if _, ok := seen[c]; !ok {
				seen[c] = struct{}{}
				out = append(out, c)
			}
		}
	}
	return out
}

// While both foo.rs and foo/mod.rs exist, callers can be open with no
// in-edge to either file. When one goes, include the surviving file in
// the resolver frontier so its declarations reach those pending uses.
func (idx *Indexer) rustModuleSurvivors(deleted map[string][]*graph.Node) []string {
	var candidates []string
	for file, nodes := range deleted {
		if len(nodes) == 0 || !strings.HasSuffix(file, ".rs") {
			continue
		}
		if dir, ok := strings.CutSuffix(file, "/mod.rs"); ok {
			candidates = append(candidates, dir+".rs")
		} else {
			candidates = append(candidates, strings.TrimSuffix(file, ".rs")+"/mod.rs")
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	var files []string
	for _, n := range idx.graph.GetNodesByIDs(candidates) {
		if n != nil && n.Kind == graph.KindFile && n.Language == "rust" && n.RepoPrefix == idx.repoPrefix {
			files = append(files, n.FilePath)
		}
	}
	return files
}

// rustPathThroughModule reports whether a written path passes through
// module (scope-qualified): its segments appear contiguously with at
// least one segment (a submodule or the leaf) after them, under any
// crate/self/super head. Descendant calls (`crate::api::handlers::list`
// through a retargeted `api`) match here.
func rustPathThroughModule(written, module string) bool {
	segs := strings.Split(written, "::")
	modSegs := strings.Split(module, "::")
	for i := 0; i+len(modSegs) < len(segs); i++ {
		matched := true
		for j, seg := range modSegs {
			if segs[i+j] != seg {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// rustMountNodes visits each indexed file once, using the same read for
// discovering its children and for collecting candidate declarations. A
// glob can cross Cargo packages at each hop; follow those heads only on
// glob changes, using the exporting file's own dependency names.
func (idx *Indexer) rustMountNodes(declaring string, change rustMountChange) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		glob := change.exports["*"]
		seen := make(map[string]bool)
		queue := slices.Clip(change.paths)
		for len(queue) != 0 {
			file := queue[0]
			queue = queue[1:]
			if file == "" || seen[file] {
				continue
			}
			seen[file] = true
			for _, n := range idx.graph.GetFileNodes(file) {
				if n == nil || n.Language != "rust" {
					continue
				}
				switch n.Kind {
				case graph.KindFile:
					if glob {
						prior := ""
						if file == declaring {
							prior = change.priorGlobs
						}
						queue = idx.appendRustGlobLibraries(queue, file, prior, resolver.RustGlobReexportSignature(n))
					}
				case graph.KindPackage:
					if (change.exports == nil || glob) && n.Meta["type_flavor"] == "module" && n.Meta["rust_block_local"] != true {
						scope, _ := n.Meta["scope_mod"].(string)
						queue = append(queue, rustMountTargetCandidates(n, scope)...)
					}
				case graph.KindType, graph.KindInterface, graph.KindFunction:
					if !yield(n) {
						return
					}
				}
			}
		}
	}
}

func (idx *Indexer) appendRustGlobLibraries(paths []string, file, prior, current string) []string {
	seen := make(map[string]bool)
	for _, sig := range []string{prior, current} {
		for source := range strings.Lines(sig) {
			head, _, _ := strings.Cut(strings.TrimSpace(source), "::")
			if head == "" || head == "crate" || head == "self" || head == "super" || seen[head] {
				continue
			}
			seen[head] = true
			if entry := resolver.RustCargoLibraryForFile(idx.graph, idx.repoPrefix, file, head); entry != "" {
				paths = append(paths, entry)
			}
		}
	}
	return paths
}

// A changed re-export can invalidate an already bound edge even when
// the declaration it targets did not move. Compare just the file stamp
// on ordinary saves. Only look up names that actually changed.
func (idx *Indexer) appendRustExportChanges(changes []rustMountChange, file string, prior, fresh []*graph.Node) []rustMountChange {
	stamp := func(nodes []*graph.Node) *graph.Node {
		for _, n := range nodes {
			if n != nil && n.Kind == graph.KindFile && n.ID == file {
				return n
			}
		}
		return nil
	}
	old, now := stamp(prior), stamp(fresh)
	if old == nil || now == nil || stringMeta(old.Meta, "rust_reexports") == stringMeta(now.Meta, "rust_reexports") {
		return changes
	}
	oldGlob, newGlob := resolver.RustGlobReexportSignature(old), resolver.RustGlobReexportSignature(now)
	if oldGlob != newGlob {
		root := rustCrateRoot(file)
		return append(changes, rustMountChange{
			paths:      []string{file, path.Join(root, "lib.rs"), path.Join(root, "main.rs")},
			exports:    map[string]bool{"*": true},
			priorGlobs: oldGlob,
		})
	}
	before, after := resolver.RustReexportedNames(old), resolver.RustReexportedNames(now)
	names := make(map[string]bool)
	collect := func(a, b map[string]string) {
		for name, sources := range a {
			if b[name] == sources {
				continue
			}
			names[name] = true
			for source := range strings.Lines(sources) {
				source = strings.TrimSpace(source)
				if i := strings.LastIndex(source, "::"); i >= 0 {
					names[source[i+2:]] = true
				}
			}
		}
	}
	collect(before, after)
	collect(after, before)
	if len(names) == 0 {
		return changes
	}
	paths := make(map[string]bool)
	for _, nodes := range nodesNamedInRepo(idx.graph, slices.Collect(maps.Keys(names)), idx.repoPrefix) {
		for _, n := range nodes {
			if n.RepoPrefix == idx.repoPrefix && n.Language == "rust" && namesItsOwner(n) {
				paths[n.FilePath] = true
			}
		}
	}
	return append(changes, rustMountChange{exports: names, paths: slices.Sorted(maps.Keys(paths))})
}

// A disambiguated tuple stub uses the path as written, relative to
// the consumer. Anchor it at the declaring module, not at a #[path]
// destination whose physical directory can be unrelated.
func rustMountStubForms(declaring, module, name string) []string {
	stem := strings.TrimSuffix(strings.TrimPrefix(declaring, rustCrateRoot(declaring)+"/"), ".rs")
	switch path.Base(stem) {
	case "lib", "main", "mod":
		stem = path.Dir(stem)
	}
	if stem != "." && path.Base(declaring) != "Cargo.toml" {
		module = strings.ReplaceAll(stem, "/", "::") + "::" + module
	}
	var forms []string
	for {
		qualified := module + "::" + name
		forms = append(forms, "crate::"+qualified, qualified, "self::"+qualified)
		_, suffix, more := strings.Cut(module, "::")
		if !more {
			return forms
		}
		module = suffix
	}
}

// parkRustMountLinks parks the qualified type links and calls in
// other files bound through a changed mount's old or new target files,
// and returns the files to re-resolve (the caller's rebindParkedCalls):
// bound links by those targets' in-edges, and still-open links a mount
// change just made resolvable by the stub keys their type and function
// names own. Links in the changed file itself are fresh from its
// re-parse and resolve with it, never parked.
func (idx *Indexer) parkRustMountLinks(graphPath string, prior, fresh []*graph.Node, batch *reparsePendingEnrichmentBatch) []string {
	var changes []rustMountChange
	switch {
	case strings.HasSuffix(graphPath, ".rs"):
		changes = rustMountChangesBetween(prior, fresh)
		changes = idx.appendRustExportChanges(changes, graphPath, prior, fresh)
	case path.Base(graphPath) == "Cargo.toml":
		for alias, roots := range resolver.RustChangedLibraries(idx.graph, prior, fresh) {
			changes = append(changes, rustMountChange{module: alias, paths: roots})
		}
	default:
		return nil
	}
	if len(changes) == 0 {
		return nil
	}
	byID := make(map[string]*graph.Node)
	var ids []string
	var stubIDs []string
	stubSeen := make(map[string]struct{})
	addStub := func(id string) {
		if _, ok := stubSeen[id]; !ok {
			stubSeen[id] = struct{}{}
			stubIDs = append(stubIDs, id)
		}
	}
	for _, change := range changes {
		for n := range idx.rustMountNodes(graphPath, change) {
			if change.exports != nil && (n.Kind == graph.KindFunction || !change.exports["*"] && !change.exports[n.Name]) {
				continue
			}
			if byID[n.ID] == nil {
				byID[n.ID] = n
				ids = append(ids, n.ID)
			}
			for _, sid := range graph.UnresolvedNameCandidateIDs(n) {
				addStub(sid)
			}
			if n.Kind == graph.KindFunction {
				continue
			}
			// Same-line references to namesakes park under their full path.
			prefix := n.RepoPrefix
			if prefix == "" {
				prefix = graph.RepoPrefixOfID(n.ID)
			}
			if change.module == "" {
				addStub(graph.UnresolvedMarker + "crate::" + n.Name)
				continue
			}
			for _, form := range rustMountStubForms(graphPath, change.module, n.Name) {
				addStub(graph.UnresolvedMarker + form)
				if prefix != "" {
					addStub(prefix + "::" + graph.UnresolvedMarker + form)
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	kinds := []graph.EdgeKind{graph.EdgeTypedAs, graph.EdgeReturns, graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeCalls}
	aliasesByFile := make(map[string]map[string][]string)
	aliasesOf := func(file string) map[string][]string {
		aliases, ok := aliasesByFile[file]
		if !ok {
			aliases = resolver.RustModuleAliasPaths(idx.graph, file)
			aliasesByFile[file] = aliases
		}
		return aliases
	}
	writtenOf := func(e *graph.Edge) string {
		written, _ := e.Meta["rust_type_path"].(string)
		if written == "" {
			written, _ = e.Meta["rust_path"].(string)
		}
		return written
	}
	// through reports whether e was written through a changed module —
	// directly, through a use alias head, or (bare types) through the
	// named use that brought its leaf name into the file. Export
	// changes select type uses by leaf instead.
	through := func(e *graph.Edge, leaf string) bool {
		written := writtenOf(e)
		for _, change := range changes {
			if change.exports != nil {
				if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences && written == "" && e.Meta["ref_context"] == nil {
					continue
				}
				if change.exports["*"] || change.exports[leaf] {
					return true
				}
				continue
			}
			if written != "" && rustPathThroughModule(written, change.module) {
				return true
			}
		}
		if written == "" {
			if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences && e.Meta["ref_context"] == nil {
				return false
			}
			for _, source := range aliasesOf(e.FilePath)[leaf] {
				for _, change := range changes {
					if change.exports == nil && rustPathThroughModule(source, change.module) {
						return true
					}
				}
			}
			return false
		}
		// `use crate::model as m; m::f()` writes the alias head, which
		// the call walk follows to the same mount.
		head, tail, qualified := strings.Cut(written, "::")
		if !qualified || head == "crate" || head == "self" || head == "super" {
			return false
		}
		for _, source := range aliasesOf(e.FilePath)[head] {
			for _, change := range changes {
				if change.exports == nil && rustPathThroughModule(source+"::"+tail, change.module) {
					return true
				}
			}
		}
		return false
	}
	var moves []graph.EdgeReindex
	parked := make(map[*graph.Edge]struct{})
	affected := make(map[string]struct{})
	for id, edges := range graph.InEdgesByNodeIDsOfKinds(idx.graph, ids, kinds) {
		for _, e := range edges {
			if e == nil || e.FilePath == graphPath || graph.IsUnresolvedTarget(e.To) {
				continue
			}
			if _, dup := parked[e]; dup {
				continue
			}
			if !through(e, byID[id].Name) {
				continue
			}
			parked[e] = struct{}{}
			moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
			if e.Kind == graph.EdgeCalls {
				graph.ClearReplacedTarget(e)
			}
			stub := byID[id].Name
			if e.Meta["rust_full_type_stub"] == true {
				stub = writtenOf(e)
			}
			e.To = graph.UnresolvedMarker + stub
			affected[e.FilePath] = struct{}{}
		}
	}
	// Open links a mount change just made resolvable: no declaration in
	// the target files changed (competing mounts became one, a module was
	// added, a path now names an existing file), so revisit their files
	// by the stub keys their type and function names own.
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(idx.graph, stubIDs, kinds) {
		for _, e := range edges {
			if e == nil || e.FilePath == graphPath || !graph.IsUnresolvedTarget(e.To) ||
				idx.repoPrefix != "" && !strings.HasPrefix(e.FilePath, idx.repoPrefix+"/") {
				continue
			}
			leaf := graph.UnresolvedName(e.To)
			if i := strings.LastIndex(leaf, "::"); i >= 0 {
				leaf = leaf[i+2:]
			}
			if !through(e, leaf) {
				continue
			}
			affected[e.FilePath] = struct{}{}
			if e.Kind == graph.EdgeCalls && graph.LastLink(e).ID != "" {
				graph.ClearReplacedTarget(e)
				moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
			}
		}
	}
	if len(moves) > 0 {
		batch.recordDropped(idx.applyParkingReindexes(moves))
	}
	if len(affected) == 0 {
		return nil
	}
	files := make([]string, 0, len(affected))
	for f := range affected {
		files = append(files, f)
	}
	slices.Sort(files)
	return files
}
