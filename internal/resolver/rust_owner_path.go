package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Canonical owner resolution for method selection.
//
// A caller-spelled owner path (`grep::printer::Stats`,
// `crate::flags::HiArgs`, a bare `Foo` in an impl block) is resolved
// to the concrete type declaration it names by walking real module
// proof: Cargo library names from manifests, `pub extern crate ... as
// ...` facade aliases, and file-root re-exports (`pub use` /
// `pub(crate) use`) at each module hop. The result is a crate
// identity plus the declaration's module, confirmed against an actual
// declaration read (census, or an exact scoped name read when a save
// snapshot carries none).
//
// Fail-closed rules:
//   - a bare name confirms only against a declaration in the caller's
//     own module, or against the qualified path an import expands to;
//     "the only type of that name in the crate" is never proof on its
//     own (a sibling file may import a foreign homonym);
//   - a local submodule named like an external crate shadows the
//     extern prelude for paths written in its parent module;
//   - cross-crate hops require proven `pub` re-exports and a
//     non-private/non-internal method;
//   - a candidate whose own file resolves the owner name elsewhere
//     (foreign import, trait impl for a foreign type) is rejected,
//     and trait-impl candidates must positively resolve to the same
//     declaration from their own file;
//   - ambiguous aliases, duplicate declarations, and unproven
//     libraries all fail, leaving the previous selection logic to
//     decide instead.
//
// Library names are resolved lazily (see libraryCrate): no manifest
// enumeration happens for passes that never spell an external path.

// A path that leads through more places than this proves nothing.
const rustOwnerPathPlaces = 512

type rustCrateModule struct {
	crate  string
	module string
}

type rustModuleExportKey struct {
	repo   string
	crate  string
	module string
	name   string
}

type rustModuleExport struct {
	private   bool // a glob that only the module and those below it see
	source    string
	extern    bool // source is an extern crate name, not a use path
	public    bool // package-wide visibility proven at the source edge
	ambiguous bool
}

type rustOwnerLibraryKey struct {
	repo string
	name string
}

type rustCanonicalOwner struct {
	crate        string
	callerCrate  string
	module       string // declaration module within crate
	name         string
	declFile     string
	declID       string
	declsInCrate int
	crossed      bool // the spelled path left the caller's crate
}

// crateModuleOf identifies the crate and module a node belongs to.
// Files under a `src/` tree key by the Cargo package directory (with
// binary targets kept separate from the library); files outside
// `src/` key by their declared standalone root (see declaredModule),
// so a binary crate laid out as `main.rs` + `flags/hiargs.rs` is one
// crate even though no `/src/` segment exists.
func (idx *rustScopeIndex) crateModuleOf(n *graph.Node) rustCrateModule {
	inline, _ := n.Meta["scope_mod"].(string)
	key := n.RepoPrefix + "\x00" + n.FilePath + "\x00" + inline
	if idx.crateModules != nil {
		if cm, ok := idx.crateModules[key]; ok {
			return cm
		}
	}
	cm := idx.computeCrateModule(n)
	if idx.crateModules == nil {
		idx.crateModules = make(map[string]rustCrateModule)
	}
	idx.crateModules[key] = cm
	return cm
}

func (idx *rustScopeIndex) computeCrateModule(n *graph.Node) rustCrateModule {
	file := strings.ReplaceAll(n.FilePath, "\\", "/")
	if strings.Contains(file, "/src/") || strings.HasPrefix(file, "src/") {
		root, module := rustFactoryModule(n)
		if rustNamedTypeInBinary(root, n.FilePath) {
			return rustCrateModule{crate: "bin:" + file, module: module}
		}
		return rustCrateModule{crate: "src:" + root, module: module}
	}
	if idx.store != nil {
		if root, module := idx.declaredModule(n); root != "" {
			return rustCrateModule{crate: "file:" + root, module: module}
		}
	}
	// No declared root and no src/ tree: the file's own name is not
	// proof of a module tree (sibling flat files may be unrelated
	// roots), so only an inline scope_mod is module evidence here.
	inline, _ := n.Meta["scope_mod"].(string)
	return rustCrateModule{crate: "dir:" + rustCrateRootDir(file), module: inline}
}

func (idx *rustScopeIndex) fileCrateModule(repo, file string) rustCrateModule {
	return idx.crateModuleOf(&graph.Node{RepoPrefix: repo, FilePath: file})
}

func rustOwnerLibraryName(name string) string {
	return strings.ReplaceAll(strings.TrimSpace(name), "-", "_")
}

// libraryCrate resolves a Cargo library name to a crate identity for
// this pass, cached (including ambiguous/unknown negatives). The
// manifest index is read by exact name in the caller's repository
// only on first demand for that library; the crate identity is then
// taken from the crate's actual root file, so no directory guessing
// is involved.
func (idx *rustScopeIndex) libraryCrate(repo, name string) (string, bool) {
	name = rustOwnerLibraryName(name)
	if name == "" || idx.store == nil {
		return "", false
	}
	key := rustOwnerLibraryKey{repo: repo, name: name}
	if idx.crateByLibrary == nil {
		idx.crateByLibrary = make(map[rustOwnerLibraryKey]string)
	} else if crate, seen := idx.crateByLibrary[key]; seen {
		return crate, crate != ""
	}
	manifest, ok := idx.manifestLibraryIndex(repo)[name]
	if !ok || manifest == "" {
		idx.crateByLibrary[key] = ""
		return "", false
	}
	dir := path.Dir(manifest)
	if dir == "." {
		dir = ""
	}
	crate := idx.libraryRootCrate(repo, dir)
	idx.crateByLibrary[key] = crate
	return crate, crate != ""
}

// Load Cargo names once per repository, on demand. A duplicate name
// still competes with a glob, but cannot select a unique library.
func (idx *rustScopeIndex) manifestLibraryIndex(repo string) map[string]string {
	if index, ok := idx.manifestLibs[repo]; ok {
		return index
	}
	if idx.manifestLibs == nil {
		idx.manifestLibs = make(map[string]map[string]string)
	}
	g := idx.store
	var manifests []string
	seen := make(map[string]struct{})
	for _, key := range []string{"Cargo.toml", "[package]", "[lib]", "package.name", "lib.name"} {
		for _, n := range g.FindNodesByNameInRepo(key, repo) {
			if n == nil || n.Language != "toml" {
				continue
			}
			file := strings.ReplaceAll(n.FilePath, "\\", "/")
			if file != "Cargo.toml" && !strings.HasSuffix(file, "/Cargo.toml") {
				continue
			}
			if _, dup := seen[file]; dup {
				continue
			}
			seen[file] = struct{}{}
			manifests = append(manifests, file)
		}
	}
	index := make(map[string]string)
	for ids := range slices.Chunk(manifests, resolvePendingPageRows) {
		for _, file := range g.GetNodesByIDs(ids) {
			if file.RepoPrefix != repo || file.Kind != graph.KindFile {
				continue
			}
			lib, _ := file.Meta["cargo_library_name"].(string)
			if lib == "" {
				lib, _ = file.Meta["cargo_member_library"].(string)
			}
			lib = rustOwnerLibraryName(lib)
			if lib == "" {
				continue
			}
			path := strings.ReplaceAll(file.FilePath, "\\", "/")
			if current, ok := index[lib]; ok && current != path {
				index[lib] = ""
				continue
			}
			index[lib] = path
		}
	}
	idx.manifestLibs[repo] = index
	return index
}

// libraryRootCrate returns the crate identity for the package rooted
// at dir, derived from its conventional root file when present.
func (idx *rustScopeIndex) libraryRootCrate(repo, dir string) string {
	for _, rel := range []string{"src/lib.rs", "lib.rs", "src/main.rs", "main.rs"} {
		file := rel
		if dir != "" {
			file = dir + "/" + rel
		}
		if n := idx.store.GetNode(file); n != nil && n.RepoPrefix == repo {
			return idx.crateModuleOf(n).crate
		}
	}
	if dir == "" {
		return "src:"
	}
	return "src:" + dir
}

// ownerDecls returns every type declaration carrying name in repo:
// from the pass census when present, otherwise from one cached exact
// scoped name read (a save snapshot seeded by called names carries
// no KindType census, so the census alone would prove nothing).
func (idx *rustScopeIndex) ownerDecls(repo, name string) []*graph.Node {
	key := rustOwnerKey{repo: repo, owner: name}
	if idx.declTried != nil && idx.declTried[key] {
		return idx.ownerTypes[key]
	}
	if idx.declTried == nil {
		idx.declTried = make(map[rustOwnerKey]bool)
	}
	if idx.ownerTypes == nil {
		idx.ownerTypes = make(map[rustOwnerKey][]*graph.Node)
	}
	idx.declTried[key] = true
	if len(idx.ownerTypes[key]) > 0 {
		return idx.ownerTypes[key]
	}
	if idx.store == nil {
		return nil
	}
	for _, n := range idx.store.FindNodesByNameInRepo(name, repo) {
		if n == nil || (n.Kind != graph.KindType && n.Kind != graph.KindInterface) || n.Language != "rust" || n.RepoPrefix != repo {
			continue
		}
		if rustBaseTypeName(n.Name) == name {
			idx.ownerTypes[key] = append(idx.ownerTypes[key], n)
		}
	}
	return idx.ownerTypes[key]
}

// buildRustOwnerPathIndexes precomputes the module-export table from
// the alias index and the local-module set used for extern-prelude
// shadowing. Every re-export counts for the module that has it, be it a
// file or an inline module.
func (idx *rustScopeIndex) buildRustOwnerPathIndexes(g graph.Store) {
	idx.moduleExports = make(map[rustModuleExportKey]rustModuleExport)
	idx.moduleGlobs = make(map[rustModuleExportKey][]rustModuleExport)
	idx.localModules = make(map[rustCrateModule]struct{})

	registerModule := func(cm rustCrateModule) {
		for m := cm.module; ; m = rustParentModule(m) {
			idx.localModules[rustCrateModule{crate: cm.crate, module: m}] = struct{}{}
			if m == "" {
				return
			}
		}
	}
	for _, decls := range idx.ownerTypes {
		for _, n := range decls {
			registerModule(idx.crateModuleOf(n))
		}
	}
	for _, methods := range idx.methodsByOwner {
		for _, n := range methods {
			registerModule(idx.crateModuleOf(n))
		}
	}

	addExport := func(scope rustImportScope, name string, entry rustAliasEntry, extern bool) {
		repo, public := scope.repo, entry.public
		if scope.file == "" || name == "" || entry.source == "" {
			return
		}
		cm := idx.fileCrateModule(repo, scope.file)
		cm.module = joinRustUsePath(cm.module, scope.inline)
		key := rustModuleExportKey{repo: repo, crate: cm.crate, module: cm.module, name: name}
		current, exists := idx.moduleExports[key]
		if exists && (current.ambiguous || entry.ambiguous || current.extern != extern || current.source != entry.source) {
			current.ambiguous = true
			idx.moduleExports[key] = current
			return
		}
		idx.moduleExports[key] = rustModuleExport{
			source: entry.source, extern: extern,
			public: public || (exists && current.public),
		}
	}

	if aliases := idx.typeAliases; aliases != nil {
		for key, entry := range aliases.moduleUses {
			addExport(key.rustImportScope, key.name, entry, false)
		}
		for key, entry := range aliases.externs {
			addExport(rustImportScope{repo: key.repo, file: key.file}, key.name, entry, true)
		}
		for key, entries := range aliases.globExports {
			// Register the globs at the declaring file's module (plus
			// its inline scope); the walk goes through them when no
			// exact export matches.
			node := &graph.Node{RepoPrefix: key.repo, FilePath: key.file}
			if key.inline != "" {
				node.Meta = map[string]any{"scope_mod": key.inline}
			}
			cm := idx.crateModuleOf(node)
			module := rustModuleExportKey{repo: key.repo, crate: cm.crate, module: cm.module}
			for _, entry := range entries {
				idx.moduleGlobs[module] = append(idx.moduleGlobs[module], rustModuleExport{source: entry.source, public: entry.public, private: entry.private})
			}
		}
	}
	// Index exports by (repo, crate, name, normalized source) once
	// the table is final, so exportingModule is a single lookup
	// instead of a table scan per call. Ambiguous and extern
	// entries never enter the index.
	idx.exportBySource = make(map[rustExportSourceKey]rustExportSource, len(idx.moduleExports))
	for key, exp := range idx.moduleExports {
		if exp.ambiguous || exp.extern {
			continue
		}
		k := rustExportSourceKey{repo: key.repo, crate: key.crate, name: key.name, source: normalizeRustUsePath(exp.source)}
		if current, ok := idx.exportBySource[k]; ok {
			if current.ambiguous || current.module != key.module {
				idx.exportBySource[k] = rustExportSource{ambiguous: true}
			}
			continue
		}
		idx.exportBySource[k] = rustExportSource{module: key.module}
	}
}

type rustExportSourceKey struct {
	repo, crate, name, source string
}

type rustExportSource struct {
	module    string
	ambiguous bool
}

// exportingModule finds the unique module whose re-export of owner
// has exactly this source spelling, in one index lookup. ownerPath
// collapses alias chains to their final source (e.g. `moved::Arg`
// from arg.rs's re-export), losing the exporting module; this
// recovers it so the relative source can be resolved against the
// right module. Two modules exporting the same spelling are marked
// ambiguous at build time and fail closed; duplicate entries for
// the same module are idempotent, and the empty root module is a
// valid hit.
func (idx *rustScopeIndex) exportingModule(repo, crate, path, owner string) (string, bool) {
	hit, ok := idx.exportBySource[rustExportSourceKey{repo: repo, crate: crate, name: owner, source: normalizeRustUsePath(path)}]
	if !ok || hit.ambiguous {
		return "", false
	}
	return hit.module, true
}

func rustParentModule(module string) string {
	if i := strings.LastIndex(module, "::"); i >= 0 {
		return module[:i]
	}
	return ""
}

// resolveExportPrefix resolves a re-export source (or glob prefix)
// spelled relative to the exporting module at (crateKey, module) to
// the absolute module path it names in the target crate.
func (idx *rustScopeIndex) resolveExportPrefix(repo, crateKey, module string, crossed bool, source string) (string, string, bool, bool) {
	segs := splitRustModulePath(strings.ReplaceAll(source, "/", "::"))
	if len(segs) == 0 {
		return "", "", false, false
	}
	switch segs[0] {
	case "crate":
		return strings.Join(segs[1:], "::"), crateKey, crossed, true
	case "self":
		return joinRustUsePath(module, strings.Join(segs[1:], "::")), crateKey, crossed, true
	case "super":
		base := module
		rest := segs
		for len(rest) > 0 && rest[0] == "super" {
			if base == "" {
				return "", "", false, false
			}
			base, rest = rustParentModule(base), rest[1:]
		}
		return joinRustUsePath(base, strings.Join(rest, "::")), crateKey, crossed, true
	default:
		if target, ok := idx.libraryCrate(repo, segs[0]); ok {
			return strings.Join(segs[1:], "::"), target, true, true
		}
		return joinRustUsePath(module, strings.Join(segs, "::")), crateKey, crossed, true
	}
}

// moduleImport returns what a module imports under a name. A private import
// serves the module itself and the modules below it (`use super::Arg`).
func (idx *rustScopeIndex) moduleImport(key rustModuleExportKey) (rustModuleExport, bool) {
	if idx.moduleImports == nil {
		idx.moduleImports = make(map[rustModuleExportKey]rustModuleExport)
		add := func(scope rustImportScope, name string, use rustAliasEntry) {
			cm := idx.fileCrateModule(scope.repo, scope.file)
			key := rustModuleExportKey{repo: scope.repo, crate: cm.crate, module: joinRustUsePath(cm.module, scope.inline), name: name}
			current, twice := idx.moduleImports[key]
			idx.moduleImports[key] = rustModuleExport{source: use.source, ambiguous: use.ambiguous || twice && current.source != use.source}
		}
		if aliases := idx.typeAliases; aliases != nil {
			for key, use := range aliases.rootUses {
				add(rustImportScope{repo: key.repo, file: key.file}, key.name, use)
			}
			for key, use := range aliases.inlineUses {
				add(key.rustImportScope, key.name, use)
			}
		}
	}
	use, found := idx.moduleImports[key]
	return use, found
}

// rustModuleContains reports whether inner is the module outer or below it.
func rustModuleContains(outer, inner string) bool {
	return outer == "" || inner == outer || strings.HasPrefix(inner, outer+"::")
}

// hasModule reports whether a crate has a module. A save has read only the
// declarations that it needs, and a module may hold nothing but re-exports.
func (idx *rustScopeIndex) hasModule(repo, crate, module string) bool {
	if _, ok := idx.localModules[rustCrateModule{crate: crate, module: module}]; ok || idx.store == nil || module == "" {
		return ok
	}
	key := rustOwnerKey{repo: repo, owner: crate + "\x00" + module}
	found, seen := idx.otherModules[key]
	if seen {
		return found
	}
	if root, ok := strings.CutPrefix(crate, "src:"); ok {
		stem := path.Join(root, "src", strings.ReplaceAll(module, "::", "/"))
		found = idx.store.GetNode(stem+".rs") != nil || idx.store.GetNode(stem+"/mod.rs") != nil
	}
	if !found {
		at := rustCrateModule{crate: crate, module: rustParentModule(module)}
		found = slices.Contains(idx.modulesNamed(repo, rustUseBindingName(module)), at)
	}
	if idx.otherModules == nil {
		idx.otherModules = make(map[rustOwnerKey]bool)
	}
	idx.otherModules[key] = found
	return found
}

// isMissing reports whether a module where a path got lost certainly lacks the type
// of a method found elsewhere: its file hides no names (rust_hidden_names), and the
// module has no glob. A crate without its root file has no names. Of a binary, and of
// a module that is not a file in the usual place, nothing is known.
func (idx *rustScopeIndex) isMissing(repo string, at rustCrateModule, method *graph.Node) bool {
	root, ok := strings.CutPrefix(at.crate, "src:")
	if !ok || idx.store == nil || len(idx.moduleGlobs[rustModuleExportKey{repo: repo, crate: at.crate, module: at.module}]) != 0 {
		return false
	}
	stem := strings.ReplaceAll(at.module, "::", "/")
	names := []string{stem + ".rs", stem + "/mod.rs"}
	if at.module == "" {
		names = []string{"lib.rs"}
	}
	for _, name := range names {
		if file := idx.store.GetNode(path.Join(root, "src", name)); file != nil {
			return file.FilePath != method.FilePath && file.Meta["rust_hidden_names"] != true
		}
	}
	return at.module == "" && idx.store.GetNode(path.Join(root, "src", "main.rs")) == nil
}

// modulesNamed returns where the repository declares modules of a name.
func (idx *rustScopeIndex) modulesNamed(repo, name string) []rustCrateModule {
	key := rustNameKey{repo: repo, name: name}
	places, seen := idx.moduleNames[key]
	if seen {
		return places
	}
	for _, n := range idx.store.FindNodesByNameInRepo(name, repo) {
		if n.Kind == graph.KindPackage && n.Language == "rust" {
			places = append(places, idx.crateModuleOf(n))
		}
	}
	if idx.moduleNames == nil {
		idx.moduleNames = make(map[rustNameKey][]rustCrateModule)
	}
	idx.moduleNames[key] = places
	return places
}

// declaredIn reports whether a module of the crate declares name itself, as
// a type (the last segment of a path) or as a submodule. Such a name comes
// before the ones that a glob brings in.
func (idx *rustScopeIndex) declaredIn(repo, crate, module, name string, last bool) bool {
	if !last {
		return idx.hasModule(repo, crate, joinRustUsePath(module, name))
	}
	return slices.ContainsFunc(idx.ownerDecls(repo, name), func(n *graph.Node) bool {
		return idx.crateModuleOf(n) == rustCrateModule{crate: crate, module: module}
	})
}

// canonicalOwner resolves an owner path to the type declaration it
// names, following facade extern aliases and module re-exports.
// imported paths come from ownerPath's alias expansion: their head
// is crate-root-relative or an exporting module's relative source,
// never caller-module-relative. Spelled paths use the caller's own
// module namespace. It reports false whenever any hop lacks proof;
// the caller then keeps the previous selection logic.
func (idx *rustScopeIndex) canonicalOwner(caller *graph.Node, path, owner string, imported bool) (rustCanonicalOwner, bool) {
	if idx == nil || caller == nil || owner == "" {
		return rustCanonicalOwner{}, false
	}
	hit := idx.ownerAnswer(caller, path, owner, imported).owner
	if hit == nil {
		return rustCanonicalOwner{}, false
	}
	return *hit, true
}

// rustOwnerAnswer is where a path leads: to a declaration, or into a module
// of this repository that is not known to have the name. A macro can declare
// it there (`cfg_rt! { pub use builder::Builder; }`).
type rustOwnerAnswer struct {
	owner       *rustCanonicalOwner
	lost        rustCrateModule
	here        bool // the path stays in this repository
	outsideGlob bool // but a glob on it brings in names of another library
	kept        bool // a crate on it has the name for itself only
}

func (idx *rustScopeIndex) ownerAnswer(caller *graph.Node, path, owner string, imported bool) rustOwnerAnswer {
	key := rustOwnerQuery{repo: caller.RepoPrefix, from: idx.crateModuleOf(caller), path: path, owner: owner, imported: imported}
	answer, seen := idx.canonical[key]
	if !seen {
		answer = idx.walkOwnerPath(caller, path, owner, imported)
		if idx.canonical == nil {
			idx.canonical = make(map[rustOwnerQuery]rustOwnerAnswer)
		}
		idx.canonical[key] = answer
	}
	return answer
}

// rustOwnerQuery is all that an answer of canonicalOwner depends on.
type rustOwnerQuery struct {
	repo        string
	from        rustCrateModule
	path, owner string
	imported    bool
}

func (idx *rustScopeIndex) walkOwnerPath(caller *graph.Node, path, owner string, imported bool) rustOwnerAnswer {
	segments := splitRustModulePath(strings.ReplaceAll(path, "/", "::"))
	if len(segments) == 0 || segments[len(segments)-1] != owner {
		return rustOwnerAnswer{}
	}
	repo := caller.RepoPrefix
	callerCM := idx.crateModuleOf(caller)
	crateKey, module := callerCM.crate, callerCM.module
	crossed, outside := false, false
	queue := segments

	switch {
	case len(segments) == 1:
		// Bare name in caller scope; an import, if any, was already
		// expanded by ownerPath. Confirmation below requires the
		// declaration to live in this module.
	case segments[0] == "crate":
		module, queue = "", segments[1:]
	case segments[0] == "self":
		queue = segments[1:]
	case segments[0] == "super":
		queue = segments
		for len(queue) > 0 && queue[0] == "super" {
			if module == "" {
				return rustOwnerAnswer{}
			}
			module, queue = rustParentModule(module), queue[1:]
		}
	default:
		if imported {
			if target, ok := idx.libraryCrate(repo, segments[0]); ok {
				crateKey, module, crossed, queue = target, "", true, segments[1:]
			} else if base, ok := idx.exportingModule(repo, crateKey, path, owner); ok {
				// ownerPath collapsed a re-export chain to its final
				// source, spelled relative to the exporting module.
				module, queue = joinRustUsePath(base, path), nil
			} else {
				// Crate-root-relative source (`stats::Stats`).
				outside = !idx.hasModule(repo, crateKey, segments[0])
				module, queue = segments[0], segments[1:]
			}
			break
		}
		// A submodule of the caller's own module shadows the extern
		// prelude for paths spelled in that module.
		local := joinRustUsePath(module, segments[0])
		if idx.hasModule(repo, crateKey, local) {
			module, queue = local, segments[1:]
		} else if target, ok := idx.libraryCrate(repo, segments[0]); ok {
			crateKey, module, crossed, queue = target, "", true, segments[1:]
		} else {
			// Module-relative path written inside the caller's module.
			outside = true
			module, queue = local, segments[1:]
		}
	}

	walk := rustOwnerWalk{idx: idx, repo: repo, from: callerCM, seen: make(map[string]bool)}
	hit := walk.follow(crateKey, module, crossed, queue)
	if walk.ambiguous || walk.unread {
		return rustOwnerAnswer{}
	}
	walk.owner, walk.here = hit, walk.here && !outside && !walk.kept
	return walk.rustOwnerAnswer
}

// rustOwnerWalk follows one path through the re-exports of the modules it
// names. Each place is visited once.
type rustOwnerWalk struct {
	idx       *rustScopeIndex
	repo      string
	from      rustCrateModule // of the caller
	seen      map[string]bool
	open      map[string]bool // globs that the walk is in, with the name it wants
	ambiguous bool            // two declarations answer to the path
	unread    bool            // so may a library whose source is not known
	rustOwnerAnswer
}

func (w *rustOwnerWalk) follow(crate, module string, crossed bool, queue []string) *rustCanonicalOwner {
	idx := w.idx
	for len(queue) > 0 {
		state := crate + "\x00" + module + "\x00" + strings.Join(queue, "::")
		if w.seen[state] || len(w.seen) >= rustOwnerPathPlaces {
			return nil
		}
		w.seen[state] = true
		seg := queue[0]
		key := rustModuleExportKey{repo: w.repo, crate: crate, module: module, name: seg}
		exp, found := idx.moduleExports[key]
		declared := !found && idx.declaredIn(w.repo, crate, module, seg, len(queue) == 1)
		if !found && !declared && !crossed && rustModuleContains(module, w.from.module) {
			exp, found = idx.moduleImport(key)
		}
		if !found && !declared && crossed {
			if _, own := idx.moduleImport(key); own {
				w.kept = true
				return nil
			}
		}
		if !found && !declared {
			// The globs of this module (`pub use shapes::*`) make the names of
			// other modules reachable here. Rust allows only one of them to
			// have the name, so one that has it is proof beside a glob on a
			// library that nothing is known about.
			key.name = ""
			var hit *rustCanonicalOwner
			for _, glob := range idx.moduleGlobs[key] {
				if crossed && !glob.public || glob.private && !rustModuleContains(module, w.from.module) {
					continue
				}
				// To find the first name of a glob's own path, that glob is no
				// help: it would ask for the same name again.
				open := crate + "\x00" + module + "\x00" + glob.source + "\x00" + seg
				if w.open[open] {
					continue
				}
				if w.open == nil {
					w.open = make(map[string]bool)
				}
				w.open[open] = true
				got := w.throughGlob(crate, module, crossed, glob.source, queue)
				delete(w.open, open)
				if w.ambiguous || got != nil && hit != nil && got.declID != hit.declID {
					w.ambiguous = true
					return nil
				}
				if got != nil {
					hit = got
				}
			}
			if hit != nil {
				return hit
			}
		}
		if !found {
			module, queue = joinRustUsePath(module, seg), queue[1:]
			continue
		}
		if exp.ambiguous {
			w.ambiguous = true
			return nil
		}
		if crossed && !exp.public {
			w.kept = true
			return nil
		}
		if exp.extern {
			target, ok := idx.libraryCrate(w.repo, exp.source)
			if !ok {
				return nil
			}
			crate, module, crossed, queue = target, "", true, queue[1:]
			continue
		}
		nextModule, nextCrate, nextCrossed, ok := idx.resolveExportPrefix(w.repo, crate, module, crossed, exp.source)
		if !ok || idx.sourceOutside(w.repo, crate, module, exp.source) {
			w.here = false
			return nil
		}
		// The source can name a re-export again (`pub use builder::Arg` of a
		// crate whose lib.rs has `pub use arg::Arg`), so walk it from the root.
		crate, module, crossed, queue = nextCrate, "", nextCrossed, append(splitRustModulePath(nextModule), queue[1:]...)
	}
	hit := w.declaration(crate, module, crossed)
	w.lost = rustCrateModule{crate: crate, module: rustParentModule(module)}
	w.here = hit == nil && (w.lost.module == "" || idx.hasModule(w.repo, crate, w.lost.module))
	return hit
}

// throughGlob follows the rest of a path into the module that a glob names. A
// name that is no library starts in the glob's own module, where an import or
// another glob can give it (`use super::*; use shapes::*;`).
func (w *rustOwnerWalk) throughGlob(crate, module string, crossed bool, source string, queue []string) *rustCanonicalOwner {
	segments := splitRustModulePath(strings.ReplaceAll(source, "/", "::"))
	if len(segments) == 0 {
		return nil
	}
	if _, library := w.idx.libraryCrate(w.repo, segments[0]); !library && !rustCrateKeyword(segments[0]) {
		if segments[0] == queue[0] {
			return nil // the glob can't give the first name of its own path
		}
		if w.idx.headOutside(w.repo, crate, module, segments[0]) && !w.idx.moduleAbove(w.repo, crate, module, segments[0]) {
			w.outsideGlob = true
			return nil
		}
		return w.follow(crate, module, crossed, append(slices.Clone(segments), queue...))
	}
	next, nextCrate, nextCrossed, ok := w.idx.resolveExportPrefix(w.repo, crate, module, crossed, source)
	if !ok {
		return nil
	}
	if next == "" && nextCrate != crate && !w.idx.knownCrate(nextCrate) {
		w.unread = true
	}
	return w.follow(nextCrate, next, nextCrossed, queue)
}

// moduleAbove reports whether a module above this one has a module of the name.
func (idx *rustScopeIndex) moduleAbove(repo, crate, module, name string) bool {
	for module != "" {
		module = rustParentModule(module)
		if idx.hasModule(repo, crate, joinRustUsePath(module, name)) {
			return true
		}
	}
	return false
}

// knownCrate reports whether any declaration of the crate has been read. Of
// some libraries only the manifest is known.
func (idx *rustScopeIndex) knownCrate(crate string) bool {
	if _, ok := idx.localModules[rustCrateModule{crate: crate}]; ok {
		return true
	}
	root, ok := strings.CutPrefix(crate, "src:")
	return ok && idx.store != nil && idx.store.GetNode(path.Join(root, "src", "lib.rs")) != nil
}

// sourceOutside reports whether a re-export's source starts at a library that
// this repository does not have.
func (idx *rustScopeIndex) sourceOutside(repo, crate, module, source string) bool {
	head, _, qualified := strings.Cut(strings.ReplaceAll(source, "/", "::"), "::")
	return qualified && !rustCrateKeyword(head) && idx.headOutside(repo, crate, module, head)
}

// headOutside reports whether a module knows no module, library or import of
// the name.
func (idx *rustScopeIndex) headOutside(repo, crate, module, head string) bool {
	if idx.hasModule(repo, crate, joinRustUsePath(module, head)) {
		return false
	}
	if _, library := idx.libraryCrate(repo, head); library {
		return false
	}
	key := rustModuleExportKey{repo: repo, crate: crate, module: module, name: head}
	_, exported := idx.moduleExports[key]
	_, imported := idx.moduleImport(key)
	return !exported && !imported
}

// declaration confirms a walked path against an actual declaration in that
// crate and module. A second one at the same place is ambiguous.
func (w *rustOwnerWalk) declaration(crate, module string, crossed bool) *rustCanonicalOwner {
	if module == "" {
		return nil
	}
	name, declModule := rustUseBindingName(module), rustParentModule(module)
	declsInCrate := 0
	var match *graph.Node
	for _, decl := range w.idx.ownerDecls(w.repo, name) {
		cm := w.idx.crateModuleOf(decl)
		if cm.crate != crate {
			continue
		}
		declsInCrate++
		if cm.module == declModule {
			if match != nil && match.ID != decl.ID {
				w.ambiguous = true
				return nil
			}
			match = decl
		}
	}
	if match == nil {
		return nil
	}
	if crossed {
		if vis, _ := match.Meta["visibility"].(string); vis == "private" || vis == "internal" {
			return nil
		}
	}
	return &rustCanonicalOwner{
		crate: crate, callerCrate: w.from.crate, module: declModule,
		name: name, declFile: match.FilePath, declID: match.ID, declsInCrate: declsInCrate,
		crossed: crossed,
	}
}

// canonOwnerMatches reports whether method node n is an impl method
// of the canonically resolved type. The candidate's own file must
// not resolve the owner name to a different declaration: a foreign
// import alias there, or a trait impl block for a foreign homonym,
// rejects the candidate even when the names and crates line up.
// Trait-impl candidates must positively resolve to this declaration
// from their own file. Candidates whose own file positively resolves
// the owner name to this declaration qualify directly (split impls);
// otherwise inherent candidates qualify when the declaration is the
// crate's only one of that name (orphan rule), or the impl sits in
// the declaration's module or file.
func (idx *rustScopeIndex) canonOwnerMatches(c rustCanonicalOwner, n *graph.Node) bool {
	base := rustBaseTypeName(nodeReceiverType(n))
	if base != c.name {
		return false
	}
	cm := idx.crateModuleOf(n)
	traitImpl, _ := n.Meta["rust_impl_trait"].(string)
	hasTrait := traitImpl != ""
	// Only the type's own crate has inherent impls. An own trait can be
	// implemented for a type of another crate (`impl FromTermwiz for Style`).
	if cm.crate != c.crate && !hasTrait {
		return false
	}
	vis, _ := n.Meta["visibility"].(string)
	if vis == "private" && cm.crate != c.callerCrate {
		return false
	}
	if vis == "internal" && c.crossed && cm.crate != c.callerCrate {
		return false
	}
	// A crate-wide re-export is not proof that an impl in a sibling
	// module names this declaration. A split impl can prove it with
	// a use in its own scope, even beside other types of the name.
	if !hasTrait && n.FilePath == c.declFile && cm.module == c.module {
		return true
	}
	if path, aliased, ok := idx.ownerPath(n, base); hasTrait || aliased {
		if !ok {
			return false
		}
		other, confirmed := idx.canonicalOwner(n, path, base, aliased)
		if !confirmed || other.crate != c.crate || other.module != c.module || other.name != c.name {
			return false
		}
		if aliased && idx.typeAliases != nil {
			scope := rustNodeImportScope(n)
			use, found := idx.typeAliases.inlineUses[rustScopedOwner{scope, base}]
			if scope.inline == "" {
				use, found = idx.typeAliases.rootUses[rustAliasKey{repo: n.RepoPrefix, file: n.FilePath, name: base}]
			}
			if found && !use.ambiguous {
				return true
			}
		}
	}
	if c.declsInCrate <= 1 || cm.crate != c.crate {
		return true
	}
	return cm.module == c.module || n.FilePath == c.declFile
}
