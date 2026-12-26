package resolver

import (
	"path"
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

type rustLibraryDirKey struct {
	repo string
	dir  string
}

type rustCanonicalOwner struct {
	crate        string
	callerCrate  string
	module       string // declaration module within crate
	name         string
	declFile     string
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

// manifestDirForFile returns the directory holding the Cargo.toml
// that defines the crate owning file, by path shape and declared
// root only (no manifest read).
func (idx *rustScopeIndex) manifestDirForFile(repo, file string) string {
	norm := strings.ReplaceAll(file, "\\", "/")
	if i := strings.LastIndex(norm, "/src/"); i >= 0 {
		return norm[:i]
	}
	if strings.HasPrefix(norm, "src/") {
		return ""
	}
	if idx.store != nil {
		if root, _ := idx.declaredModule(&graph.Node{RepoPrefix: repo, FilePath: file}); root != "" {
			return path.Dir(strings.ReplaceAll(root, "\\", "/"))
		}
	}
	return path.Dir(norm)
}

func (idx *rustScopeIndex) recordLibraryDir(repo, file string, cm rustCrateModule) {
	if file == "" || cm.crate == "" {
		return
	}
	if idx.libraryDirs == nil {
		idx.libraryDirs = make(map[rustLibraryDirKey]string)
	}
	key := rustLibraryDirKey{repo: repo, dir: idx.manifestDirForFile(repo, file)}
	if current, exists := idx.libraryDirs[key]; exists && current != cm.crate {
		idx.libraryDirs[key] = "" // conflicting identities: skip this root
		return
	}
	idx.libraryDirs[key] = cm.crate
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
	crate := ""
	ambiguous := false
	// Point reads first: a seeded snapshot's name index need not
	// carry TOML nodes, but GetNode forwards to the backing store.
	// Candidate roots come from the alias/decl census already paid
	// for this pass, so no manifest enumeration happens here.
	if idx.libraries == nil {
		idx.libraries = make(rustLibraryNames)
	}
	for dirKey, found := range idx.libraryDirs {
		if dirKey.repo != repo || found == "" {
			continue
		}
		manifest := "Cargo.toml"
		if dirKey.dir != "" {
			manifest = dirKey.dir + "/Cargo.toml"
		}
		lib, _ := idx.libraries.lookup(idx.store.GetNode, graph.NodePlacement{RepoPrefix: repo, FilePath: manifest})
		if rustOwnerLibraryName(lib) != name {
			continue
		}
		if crate != "" && crate != found {
			ambiguous = true
			break
		}
		crate = found
	}
	if ambiguous {
		idx.crateByLibrary[key] = ""
		return "", false
	}
	if crate != "" {
		idx.crateByLibrary[key] = crate
		return crate, true
	}
	manifests := idx.repoManifests(repo)
	manifestNodes := idx.store.GetNodesByIDs(manifests)
	for _, file := range manifests {
		n := manifestNodes[file]
		if n == nil || n.Kind != graph.KindFile || n.RepoPrefix != repo {
			continue
		}
		lib, _ := n.Meta["cargo_library_name"].(string)
		if rustOwnerLibraryName(lib) != name {
			continue
		}
		dir := path.Dir(file)
		if dir == "." {
			dir = ""
		}
		found := idx.libraryRootCrate(repo, dir)
		if found == "" {
			continue
		}
		if crate != "" && crate != found {
			crate = "" // ambiguous library name: fail closed
			break
		}
		crate = found
	}
	idx.crateByLibrary[key] = crate
	return crate, crate != ""
}

// repoManifests lists a repository's Cargo manifest paths, read once
// per pass by exact name (the rejectLibraryGlobs key set) and cached;
// passes that never spell an external library never pay for it.
func (idx *rustScopeIndex) repoManifests(repo string) []string {
	if idx.manifestPaths != nil {
		if paths, ok := idx.manifestPaths[repo]; ok {
			return paths
		}
	} else {
		idx.manifestPaths = make(map[string][]string)
	}
	var manifests []string
	seen := make(map[string]struct{})
	for _, key := range []string{"Cargo.toml", "[package]", "[lib]", "package.name", "lib.name"} {
		for _, n := range idx.store.FindNodesByNameInRepo(key, repo) {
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
	idx.manifestPaths[repo] = manifests
	return manifests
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
		if n == nil || n.Kind != graph.KindType || n.Language != "rust" || n.RepoPrefix != repo {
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
// shadowing. Only file-root re-exports participate:
// exported/publicUses/externs are all built from root edges, so an
// inline-module `pub use` can neither prove nor poison a module path.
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
			cm := idx.crateModuleOf(n)
			registerModule(cm)
			idx.recordLibraryDir(n.RepoPrefix, n.FilePath, cm)
		}
	}
	for _, methods := range idx.methodsByOwner {
		for _, n := range methods {
			cm := idx.crateModuleOf(n)
			registerModule(cm)
			idx.recordLibraryDir(n.RepoPrefix, n.FilePath, cm)
		}
	}

	addExport := func(repo, file, name string, entry rustAliasEntry, public, extern bool) {
		if file == "" || name == "" || entry.source == "" {
			return
		}
		cm := idx.fileCrateModule(repo, file)
		idx.recordLibraryDir(repo, file, cm)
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
		// Genuine `pub use` at a file root first so a later pub(crate)
		// entry for the same name merges instead of replacing it.
		for key, entry := range aliases.publicUses {
			addExport(key.repo, key.file, key.name, entry, true, false)
		}
		for key, entry := range aliases.exported {
			addExport(key.repo, entry.file, key.name, entry, false, false)
		}
		for key, entry := range aliases.externs {
			addExport(key.repo, key.file, key.name, entry, entry.public, true)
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
			idx.recordLibraryDir(key.repo, key.file, cm)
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
}

// exportingModule finds the unique module whose re-export of owner
// has exactly this source spelling. ownerPath collapses alias chains
// to their final source (e.g. `moved::Arg` from arg.rs's re-export),
// losing the exporting module; this recovers it so the relative
// source can be resolved against the right module.
func (idx *rustScopeIndex) exportingModule(repo, crate, path, owner string) (string, bool) {
	want := normalizeRustUsePath(path)
	base := ""
	found := false
	for key, exp := range idx.moduleExports {
		if key.repo != repo || key.crate != crate || key.name != owner || exp.ambiguous || exp.extern {
			continue
		}
		if normalizeRustUsePath(exp.source) != want {
			continue
		}
		if found && base != key.module {
			return "", false
		}
		base, found = key.module, true
	}
	return base, found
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
		if !found {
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
		crateKey, module, crossed, queue = nextCrate, nextModule, nextCrossed, queue[1:]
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
		name: name, declFile: match.FilePath, declsInCrate: declsInCrate,
		crossed: crossed,
	}, true
}

// canonOwnerMatches reports whether method node n is an impl method
// of the canonically resolved type. The candidate's own file must
// not resolve the owner name to a different declaration: a foreign
// import alias there, or a trait impl block for a foreign homonym,
// rejects the candidate even when the names and crates line up.
// Trait-impl candidates must positively resolve to this declaration
// from their own file. Inherent candidates in the declaration's
// crate qualify when the declaration is the crate's only one of that
// name (orphan rule); with several, the impl must sit in the
// declaration's module or file.
func (idx *rustScopeIndex) canonOwnerMatches(c rustCanonicalOwner, n *graph.Node) bool {
	base := rustBaseTypeName(nodeReceiverType(n))
	if base != c.name {
		return false
	}
	cm := idx.crateModuleOf(n)
	if cm.crate != c.crate {
		return false
	}
	vis, _ := n.Meta["visibility"].(string)
	if vis == "private" && cm.crate != c.callerCrate {
		return false
	}
	if vis == "internal" && c.crossed && cm.crate != c.callerCrate {
		return false
	}
	traitImpl, _ := n.Meta["rust_impl_trait"].(string)
	hasTrait := traitImpl != ""
	if path, aliased, ok := idx.ownerPath(n, base); hasTrait || aliased {
		if !ok {
			return false
		}
		other, confirmed := idx.canonicalOwner(n, path, base, aliased)
		if !confirmed || other.crate != c.crate || other.module != c.module || other.name != c.name {
			return false
		}
	}
	if c.declsInCrate <= 1 {
		return true
	}
	return cm.module == c.module || n.FilePath == c.declFile
}
