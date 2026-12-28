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

const rustOwnerPathDepthLimit = 32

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
		for key, entry := range aliases.globExports {
			// Register the glob at the declaring file's module (plus
			// its inline scope) under the "*" name; the walk below
			// rewrites through it when no exact export matches.
			node := &graph.Node{RepoPrefix: key.repo, FilePath: key.file}
			if key.inline != "" {
				node.Meta = map[string]any{"scope_mod": key.inline}
			}
			cm := idx.crateModuleOf(node)
			mkey := rustModuleExportKey{repo: key.repo, crate: cm.crate, module: cm.module, name: "*"}
			current, exists := idx.moduleExports[mkey]
			if exists && (current.ambiguous || entry.ambiguous || current.extern || current.source != entry.source) {
				current.ambiguous = true
				idx.moduleExports[mkey] = current
				continue
			}
			idx.moduleExports[mkey] = rustModuleExport{
				source: entry.source,
				public: entry.public || (exists && current.public),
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

// declaredIn reports whether a module of the crate declares name itself, as
// a type (the last segment of a path) or as a submodule. Such a name comes
// before the ones that a glob brings in.
func (idx *rustScopeIndex) declaredIn(repo, crate, module, name string, last bool) bool {
	if !last {
		_, local := idx.localModules[rustCrateModule{crate: crate, module: joinRustUsePath(module, name)}]
		return local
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
	segments := splitRustModulePath(strings.ReplaceAll(path, "/", "::"))
	if len(segments) == 0 || segments[len(segments)-1] != owner {
		return rustCanonicalOwner{}, false
	}
	repo := caller.RepoPrefix
	callerCM := idx.crateModuleOf(caller)
	crateKey, module := callerCM.crate, callerCM.module
	crossed := false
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
				return rustCanonicalOwner{}, false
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
				module, queue = segments[0], segments[1:]
			}
			break
		}
		// A submodule of the caller's own module shadows the extern
		// prelude for paths spelled in that module.
		local := joinRustUsePath(module, segments[0])
		if _, isLocal := idx.localModules[rustCrateModule{crate: crateKey, module: local}]; isLocal {
			module, queue = local, segments[1:]
		} else if target, ok := idx.libraryCrate(repo, segments[0]); ok {
			crateKey, module, crossed, queue = target, "", true, segments[1:]
		} else {
			// Module-relative path written inside the caller's module.
			module, queue = local, segments[1:]
		}
	}

	seen := make(map[string]struct{})
	for depth := 0; len(queue) > 0; depth++ {
		if depth >= rustOwnerPathDepthLimit {
			return rustCanonicalOwner{}, false
		}
		state := crateKey + "\x00" + module + "\x00" + strings.Join(queue, "::")
		if _, dup := seen[state]; dup {
			return rustCanonicalOwner{}, false
		}
		seen[state] = struct{}{}
		seg := queue[0]
		exp, found := idx.moduleExports[rustModuleExportKey{repo: repo, crate: crateKey, module: module, name: seg}]
		declared := !found && idx.declaredIn(repo, crateKey, module, seg, len(queue) == 1)
		if !found && !declared && !crossed && rustModuleContains(module, callerCM.module) {
			exp, found = idx.moduleImport(rustModuleExportKey{repo: repo, crate: crateKey, module: module, name: seg})
		}
		if !found && !declared {
			// A re-exported glob at this module (`pub use crate::other::*`
			// in builder.rs) makes the prefix's names reachable here:
			// rewrite the module prefix and retry the same segment.
			if glob, ok := idx.moduleExports[rustModuleExportKey{repo: repo, crate: crateKey, module: module, name: "*"}]; ok {
				if glob.ambiguous || crossed && !glob.public {
					return rustCanonicalOwner{}, false
				}
				next, nextCrate, nextCrossed, ok := idx.resolveExportPrefix(repo, crateKey, module, crossed, glob.source)
				if !ok {
					return rustCanonicalOwner{}, false
				}
				crateKey, module, crossed = nextCrate, next, nextCrossed
				continue
			}
		}
		if !found {
			module, queue = joinRustUsePath(module, seg), queue[1:]
			continue
		}
		if exp.ambiguous || crossed && !exp.public {
			return rustCanonicalOwner{}, false
		}
		if exp.extern {
			target, ok := idx.libraryCrate(repo, exp.source)
			if !ok {
				return rustCanonicalOwner{}, false
			}
			crateKey, module, crossed, queue = target, "", true, queue[1:]
			continue
		}
		nextModule, nextCrate, nextCrossed, ok := idx.resolveExportPrefix(repo, crateKey, module, crossed, exp.source)
		if !ok {
			return rustCanonicalOwner{}, false
		}
		// The source can name a re-export again (`pub use builder::Arg` of a
		// crate whose lib.rs has `pub use arg::Arg`), so walk it from the root.
		crateKey, module, crossed, queue = nextCrate, "", nextCrossed, append(splitRustModulePath(nextModule), queue[1:]...)
	}
	if module == "" {
		return rustCanonicalOwner{}, false
	}
	name := rustUseBindingName(module)
	declModule := ""
	if i := strings.LastIndex(module, "::"); i >= 0 {
		declModule = module[:i]
	}
	// Confirm against an actual declaration in the landed crate and
	// module. A second declaration at the same crate+module+name is
	// ambiguity, and fails closed.
	declsInCrate := 0
	var match *graph.Node
	for _, decl := range idx.ownerDecls(repo, name) {
		cm := idx.crateModuleOf(decl)
		if cm.crate != crateKey {
			continue
		}
		declsInCrate++
		if cm.module == declModule {
			if match != nil && match.ID != decl.ID {
				return rustCanonicalOwner{}, false
			}
			match = decl
		}
	}
	if match == nil {
		return rustCanonicalOwner{}, false
	}
	if crossed {
		if vis, _ := match.Meta["visibility"].(string); vis == "private" || vis == "internal" {
			return rustCanonicalOwner{}, false
		}
	}
	return rustCanonicalOwner{
		crate: crateKey, callerCrate: callerCM.crate, module: declModule,
		name: name, declFile: match.FilePath, declID: match.ID, declsInCrate: declsInCrate,
		crossed: crossed,
	}, true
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
