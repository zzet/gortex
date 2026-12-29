package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A source file may contain several modules. Keep the inline path alongside
// the file instead of matching individual fragments of a filesystem path.
type rustCallModule struct {
	file, scope string
}

func (m rustCallModule) key(repo, name string) rustAliasKey {
	file := m.file
	if m.scope != "" {
		file += "::" + m.scope
	}
	return rustAliasKey{repo: repo, file: file, name: name}
}

type rustCallChild struct {
	module    rustCallModule
	decl      *graph.Node
	competing bool
}

// Cache module links (including misses) for just this resolution pass. Exact
// ID reads also work on the narrower store used by an incremental pass.
type rustModuleCalls struct {
	g        graph.Reader
	children map[rustAliasKey]rustCallChild
	// Parallel type lookup reads immutable per-file evidence rather than
	// sharing the mutable caches used by a single-threaded call walk.
	evidence func(file string) *rustMountEvidence
	// typeProviders consults Cargo dependency entries for type paths
	// whose head names a workspace crate, not a declared module.
	typeProviders *rustCargoProviders
	// decls indexes one file's module declarations by scope and name; a nil
	// node marks a name declared more than once in that scope.
	decls map[rustAliasKey]map[rustModuleUseKey]*graph.Node
	// misses records (repo, file, probe) exact-ID misses so absent
	// candidates and absent names probe the store once per pass, not
	// once per lookup. It is distinct from decls: a miss for one name
	// must never hide another name's declarations in the same file.
	misses    map[rustAliasKey]struct{}
	libraries rustLibraryNames
	providers rustCargoProviders
	uses      map[string]rustModuleFileUses
}

func (idx *rustScopeIndex) uniqueFreeFunc(caller *graph.Node, segments []string) string {
	scope, _ := caller.Meta["scope_mod"].(string)
	from := rustCallModule{file: caller.FilePath, scope: scope}
	if !rustCrateKeyword(segments[0]) && len(segments) > 1 {
		// A module declared in the caller's own body shadows every
		// module-scope declaration of the name inside that body.
		if local, ok := idx.moduleCalls.blockLocalModule(caller.RepoPrefix, from, caller, segments[0]); ok {
			return idx.followRustFunction(caller.RepoPrefix, local, segments[1:], 0)
		}
	}
	if !rustCrateKeyword(segments[0]) {
		head := segments[0]
		uses := idx.moduleCalls.fileUses(from.file)
		local := rustModuleUseKey{scope: caller.Name, start: caller.StartLine, name: head}
		if use, ok := uses.named[local]; ok {
			if use.ambiguous {
				return ""
			}
			segments = append(strings.Split(use.source, "::"), segments[1:]...)
		} else if len(uses.prefixes) != 0 {
			local.name = ""
			if qualified, found := idx.importedRustModule(caller.RepoPrefix, from, segments, uses.prefixes[local]); found {
				segments = qualified
			} else if _, named := idx.moduleCalls.use(from, head); !named && idx.moduleCalls.child(caller.RepoPrefix, from, head).decl == nil {
				segments, _ = idx.importedRustModule(caller.RepoPrefix, from, segments, uses.prefixes[rustModuleUseKey{scope: scope}])
			}
			if segments == nil {
				return ""
			}
		}
	}
	return idx.followRustFunction(caller.RepoPrefix, from, segments, 0)
}

// A glob can put the first module in scope. Compare module identities, not
// the functions they contain: a competing module need not define the leaf.
// A nil path with found=true is a conflict, not an invitation to try a crate.
func (idx *rustScopeIndex) importedRustModule(repo string, from rustCallModule, segments []string, prefixes []rustGlobPrefix) ([]string, bool) {
	var chosen rustCallModule
	var path []string
	for _, prefix := range prefixes {
		probe := append(prefix.parts, segments[0])
		module, _ := idx.followRustModules(repo, from, probe, segments[len(segments)-1], 1)
		if module.file == "" {
			continue
		}
		if chosen.file != "" && module != chosen {
			return nil, true
		}
		chosen, path = module, probe
	}
	if chosen.file == "" {
		return segments, false
	}
	return append(path, segments[1:]...), true
}

// Follow the prefix in its own namespace. A function re-export starts a new
// lookup at the exporter, not at the caller or at the crate root.
func (idx *rustScopeIndex) followRustFunction(repo string, from rustCallModule, parts []string, depth int) string {
	leaf := parts[len(parts)-1]
	at, external := idx.followRustModules(repo, from, parts[:len(parts)-1], leaf, depth)
	if at.file == "" {
		return ""
	}
	var hit *graph.Node
	for _, n := range idx.rustModuleFunctions(repo, at.file, leaf, depth) {
		scope, _ := n.Meta["scope_mod"].(string)
		if n.FilePath != at.file || scope != at.scope || n.Meta["rust_block_function"] == true ||
			(scope == "" && n.Meta["rust_root_function"] != true) {
			continue
		}
		if hit != nil || !idx.moduleCalls.visible(repo, from, at, rustModuleVisibility(n.Meta), external) {
			return ""
		}
		hit = n
	}
	use, named := idx.moduleCalls.use(at, leaf)
	if hit != nil {
		if named {
			return ""
		}
		return hit.ID
	}
	if !named {
		var all bool
		use, all = idx.moduleCalls.use(at, "*")
		if !all {
			return ""
		}
		use.source += "::" + leaf
	}
	if use.ambiguous || !idx.moduleCalls.visible(repo, from, at, use.visibility, external) {
		return ""
	}
	return idx.followRustFunction(repo, at, strings.Split(use.source, "::"), depth+1)
}

// A module alias is looked up where it was declared, but the suffix is
// still accessed by the original caller. The boolean tracks library hops:
// only public items are visible across a crate boundary.
func (idx *rustScopeIndex) followRustModules(repo string, from rustCallModule, parts []string, leaf string, depth int) (rustCallModule, bool) {
	if depth >= rustAliasDepthLimit {
		return rustCallModule{}, false
	}
	at := from
	external := false
	for i, part := range parts {
		switch part {
		case "crate":
			if i != 0 {
				return rustCallModule{}, false
			}
			for at.file != "" && !at.root() {
				at = idx.moduleCalls.parent(repo, at)
			}
			if at.file == "" && depth == 0 {
				return idx.partialRustModule(repo, from.file, parts[1:], leaf), false
			}
		case "self":
			if i != 0 {
				return rustCallModule{}, false
			}
		case "super":
			if i != 0 && parts[i-1] != "super" {
				return rustCallModule{}, false
			}
			at = idx.moduleCalls.parent(repo, at)
		case "", rustAbsoluteImport:
			return rustCallModule{}, false
		default:
			if use, ok := idx.moduleCalls.use(at, part); ok {
				if use.ambiguous || !idx.moduleCalls.visible(repo, from, at, use.visibility, external) {
					return rustCallModule{}, false
				}
				next, imported := idx.followRustModules(repo, at, strings.Split(use.source, "::"), leaf, depth+1)
				if next.file == "" {
					// `mod init; pub use crate::init::init;`: the import is a
					// function, and the module of that name is declared here.
					child := idx.moduleCalls.child(repo, at, part)
					if child.decl == nil || !idx.moduleCalls.visible(repo, from, at, rustModuleVisibility(child.decl.Meta), external) {
						return rustCallModule{}, false
					}
					next = child.module
				}
				at, external = next, external || imported
			} else if child := idx.moduleCalls.child(repo, at, part); child.decl != nil {
				if !idx.moduleCalls.visible(repo, from, at, rustModuleVisibility(child.decl.Meta), external) {
					return rustCallModule{}, false
				}
				at = child.module
			} else if i == 0 {
				at = idx.rustCallLibrary(repo, from.file, part, leaf)
				external = true
			} else {
				return rustCallModule{}, false
			}
		}
		if at.file == "" {
			return rustCallModule{}, false
		}
	}
	return at, external
}

// A partial index can have src/text.rs and src/caller.rs but no crate root.
// Without the root's declarations require both an exact crate-relative path
// and an unambiguous in-crate function. Never bypass an indexed module tree.
func (idx *rustScopeIndex) partialRustModule(repo, caller string, parts []string, leaf string) rustCallModule {
	dir := rustCrateRootDir(caller)
	if len(parts) == 0 || path.Base(dir) != "src" || rustNamedTypeInBinary(rustCrateOf(caller), caller) {
		return rustCallModule{}
	}
	var match *graph.Node
	for _, n := range idx.freeFuncsByName[rustNameKey{repo: repo, name: leaf}] {
		if rustCrateRootDir(n.FilePath) != dir || rustNamedTypeInBinary(rustCrateOf(n.FilePath), n.FilePath) {
			continue
		}
		if match != nil {
			return rustCallModule{}
		}
		match = n
	}
	if match == nil || match.Meta["rust_root_function"] != true {
		return rustCallModule{}
	}
	_, module := rustTraitCrateAndModule(match.FilePath)
	if module != strings.Join(parts, "::") {
		return rustCallModule{}
	}
	roots := idx.moduleCalls.g.GetNodesByIDs([]string{path.Join(dir, "lib.rs"), path.Join(dir, "main.rs")})
	if len(roots) != 0 {
		return rustCallModule{}
	}
	return rustCallModule{file: match.FilePath}
}

// Incremental indexes are seeded by the spelling at the call site. A renamed
// re-export can lead to a different name. Fetch only its declaring file when
// that name isn't in the seed, and retain every declaration for ambiguity.
func (idx *rustScopeIndex) rustModuleFunctions(repo, file, name string, depth int) []*graph.Node {
	key := rustNameKey{repo: repo, name: name}
	funcs := idx.freeFuncsByName[key]
	if depth == 0 || len(funcs) != 0 {
		return funcs
	}
	for _, n := range idx.moduleCalls.g.GetFileNodes(file) {
		if n.Name == name && n.Kind == graph.KindFunction && n.Language == "rust" && n.RepoPrefix == repo {
			funcs = append(funcs, n)
		}
	}
	return funcs
}

// A module name belongs to one inline scope, or one function when start is
// set. Use the same identity as rustUseInScope, not an overlapping line range.
type rustModuleUseKey struct {
	scope, name string
	start       int
}

type rustModuleUse struct {
	source, visibility string
	ambiguous          bool
}

type rustModuleFileUses struct {
	named    map[rustModuleUseKey]rustModuleUse
	prefixes map[rustModuleUseKey][]rustGlobPrefix
}

// Keep visibility on each glob: one private glob must not inherit the
// visibility of a public glob in the same scope.
type rustGlobPrefix struct {
	parts      []string
	source     string
	visibility string
}

func (c *rustModuleCalls) use(at rustCallModule, name string) (rustModuleUse, bool) {
	key := rustModuleUseKey{scope: at.scope, name: name}
	if c.evidence != nil {
		u, ok := c.evidence(at.file).uses[key]
		return u, ok
	}
	u, ok := c.fileUses(at.file).named[key]
	return u, ok
}

// RustModuleAliasPaths returns possible module heads a save should
// revisit. The actual call walk still decides which uses are in scope.
func RustModuleAliasPaths(g graph.Reader, file string) map[string][]string {
	calls := rustModuleCalls{g: g}
	var paths map[string][]string
	for k, use := range calls.fileUses(file).named {
		if k.name == "*" || use.ambiguous || use.source == "" {
			continue
		}
		if paths == nil {
			paths = make(map[string][]string)
		}
		paths[k.name] = append(paths[k.name], use.source)
	}
	return paths
}

// The caller's scoped seed need not include imports in intermediate modules.
// Read them once per visited file, preserving visibility at each re-export.
func (c *rustModuleCalls) fileUses(file string) rustModuleFileUses {
	if uses, ok := c.uses[file]; ok {
		return uses
	}
	var uses rustModuleFileUses
	for _, edge := range c.g.GetOutEdges(file) {
		if edge.Kind != graph.EdgeImports {
			continue
		}
		raw, _ := edge.Meta["rust_source_use_path"].(string)
		if raw == "" {
			continue
		}
		var key rustModuleUseKey
		if edge.Meta["rust_use_non_root"] == true {
			key.scope, _ = edge.Meta["rust_use_scope_name"].(string)
			switch edge.Meta["rust_use_scope_kind"] {
			case "fn":
				key.start, _ = metaIntValue(edge.Meta["rust_use_scope_start"])
				if key.start == 0 {
					continue
				}
			case "mod":
			default:
				continue
			}
		}
		absolute := strings.HasPrefix(raw, "::") || rustAbsoluteUseGroupItem.MatchString(raw)
		for _, binding := range expandRustUseTree("", normalizeRustUsePath(raw)) {
			if binding.local == "*" {
				binding.source = strings.TrimSuffix(binding.source, "::*")
				if !absolute {
					if uses.prefixes == nil {
						uses.prefixes = make(map[rustModuleUseKey][]rustGlobPrefix)
					}
					key.name = ""
					uses.prefixes[key] = append(uses.prefixes[key], rustGlobPrefix{strings.Split(binding.source, "::"), binding.source, rustModuleVisibility(edge.Meta)})
				}
				if edge.Meta["reexport"] != true {
					continue
				}
			}
			key.name = binding.local
			use := rustModuleUse{source: binding.source, visibility: rustModuleVisibility(edge.Meta), ambiguous: absolute}
			if prior, ok := uses.named[key]; ok && prior != use {
				use.ambiguous = true
			}
			if uses.named == nil {
				uses.named = make(map[rustModuleUseKey]rustModuleUse)
			}
			uses.named[key] = use
		}
	}
	if c.uses == nil {
		c.uses = make(map[string]rustModuleFileUses)
	}
	c.uses[file] = uses
	return uses
}

// Cargo test, example and binary targets at the top level of their directory
// are crate roots even when the file is not named lib.rs or main.rs.
func (m rustCallModule) root() bool {
	if m.scope != "" {
		return false
	}
	base, dir := path.Base(m.file), path.Dir(m.file)
	if base == "lib.rs" || base == "main.rs" {
		return true
	}
	if strings.HasSuffix("/"+dir, "/src/bin") {
		return true
	}
	switch path.Base(dir) {
	case "tests", "benches", "examples":
		return !strings.Contains("/"+m.file, "/src/")
	}
	return false
}

func (m rustCallModule) dir() string {
	// The physical file determines the base, even inside an inline module.
	m.scope = ""
	if m.root() || path.Base(m.file) == "mod.rs" {
		return path.Dir(m.file)
	}
	return strings.TrimSuffix(m.file, ".rs")
}

// moduleDecl returns the declaration of name in at's scope from the file's
// index, built once per file: the extractor disambiguates repeated names
// with a line suffix, so an exact-ID read alone would always find the first
// declaration. A nil node with declared=true marks a name declared more
// than once in the scope without a single guaranteed denotation (e.g. one
// `mod imp;` per cfg_if branch, each with its own #[path]): which file the
// name denotes depends on the build. File-backed declarations denoting
// the same known file are decidable whichever branch the build took; the
// narrowest of their visibilities is retained for the access check.
func (c *rustModuleCalls) moduleDecl(repo string, at rustCallModule, name string) (decl *graph.Node, declared bool) {
	decls := c.declIndex(repo, at.file, name)
	if decls == nil {
		return nil, false
	}
	decl, declared = decls[rustModuleUseKey{scope: at.scope, name: name}]
	return decl, declared
}

// blockLocalModule returns the module declared inside caller's own body
// under name, when exactly one such declaration is indexed for that body.
func (c *rustModuleCalls) blockLocalModule(repo string, at rustCallModule, caller *graph.Node, name string) (rustCallModule, bool) {
	decls := c.declIndex(repo, at.file, name)
	if decls == nil {
		return rustCallModule{}, false
	}
	decl, declared := decls[rustModuleUseKey{scope: at.scope, name: name, start: caller.StartLine}]
	if !declared || decl == nil {
		return rustCallModule{}, false
	}
	return rustCallModule{file: at.file, scope: joinRustUsePath(at.scope, name)}, true
}

func (c *rustModuleCalls) declIndex(repo, file, probe string) map[rustModuleUseKey]*graph.Node {
	fileKey := rustAliasKey{repo: repo, file: file}
	decls := c.decls[fileKey]
	if decls != nil {
		return decls
	}
	missKey := rustAliasKey{repo: repo, file: file, name: probe}
	if _, miss := c.misses[missKey]; miss {
		return nil
	}
	// The exact ID is the first declaration of the name in the file,
	// in whatever scope: a miss means no such module, with no scan.
	if c.g.GetNode(file+"::"+probe) == nil {
		if c.misses == nil {
			c.misses = make(map[rustAliasKey]struct{})
		}
		c.misses[missKey] = struct{}{}
		return nil
	}
	decls = c.fileModuleDecls(repo, file, c.g.GetFileNodes(file))
	if c.decls == nil {
		c.decls = make(map[rustAliasKey]map[rustModuleUseKey]*graph.Node)
	}
	c.decls[fileKey] = decls
	return decls
}

func (c *rustModuleCalls) fileModuleDecls(repo, file string, nodes []*graph.Node) map[rustModuleUseKey]*graph.Node {
	decls := make(map[rustModuleUseKey]*graph.Node)
	for _, n := range nodes {
		if n.Kind != graph.KindPackage || n.Language != "rust" || n.RepoPrefix != repo {
			continue
		}
		scope, _ := n.Meta["scope_mod"].(string)
		key := rustModuleUseKey{scope: scope, name: n.Name}
		if n.Meta["rust_block_local"] == true {
			// Block-local declarations key by their enclosing function's
			// start line, so they never compete with module-scope ones
			// (start 0). Unstamped declarations index nowhere.
			start, _ := metaIntValue(n.Meta["rust_block_fn_start"])
			if start == 0 {
				continue
			}
			key.start = start
		}
		prior, ok := decls[key]
		if !ok {
			decls[key] = n
			continue
		}
		if prior == nil || prior.ID == n.ID {
			continue
		}
		// Different cfg branches may agree on one file. Inline bodies
		// and unknown destinations cannot establish that agreement.
		// Agreeing declarations keep the narrowest visibility, so no
		// branch's access is looser than the build may actually allow.
		at := rustCallModule{file: file, scope: scope}
		module := c.declModule(repo, at, n.Name, prior)
		if prior.Meta["declaration_only"] != true || n.Meta["declaration_only"] != true ||
			module.file == "" || module != c.declModule(repo, at, n.Name, n) {
			decls[key] = nil
		} else if rustNarrowerVisibility(n.Meta, prior.Meta) {
			decls[key] = n
		}
	}
	return decls
}

// declModule resolves one declaration to the module it denotes in at's
// scope: an inline body in this file, or the file its #[path] or default
// location names. The empty module means the file is not known here
// (mount-blocked redirect, missing file, ...).
func (c *rustModuleCalls) declModule(repo string, at rustCallModule, name string, decl *graph.Node) rustCallModule {
	switch {
	case decl.Meta["rust_mount_blocked"] == true:
		return rustCallModule{}
	case decl.Meta["declaration_only"] != true:
		return rustCallModule{file: at.file, scope: joinRustUsePath(at.scope, name)}
	case decl.Meta["rust_module_path"] != nil:
		literal, _ := decl.Meta["rust_module_path"].(string)
		if literal == "" || path.IsAbs(literal) || strings.ContainsAny(literal, ":\\") {
			return rustCallModule{}
		}
		dir := path.Dir(at.file)
		if at.scope != "" {
			dir = path.Join(at.dir(), strings.ReplaceAll(at.scope, "::", "/"))
		}
		if file := c.g.GetNode(path.Join(dir, literal)); file != nil && file.Kind == graph.KindFile && file.Language == "rust" && file.RepoPrefix == repo {
			return rustCallModule{file: file.FilePath}
		}
		return rustCallModule{}
	case decl.Meta["rust_default_module_file"] == true || decl.Meta["rust_branch_default_file"] == true:
		stem := path.Join(at.dir(), name)
		files := c.g.GetNodesByIDs([]string{stem + ".rs", stem + "/mod.rs"})
		if len(files) != 1 {
			return rustCallModule{}
		}
		for _, file := range files {
			if file.Kind == graph.KindFile && file.RepoPrefix == repo {
				return rustCallModule{file: file.FilePath}
			}
		}
	}
	return rustCallModule{}
}

func (c *rustModuleCalls) child(repo string, at rustCallModule, name string) rustCallChild {
	if c.evidence != nil {
		return c.evidence(at.file).children[rustModuleUseKey{scope: at.scope, name: name}]
	}
	key := at.key(repo, name)
	if child, ok := c.children[key]; ok {
		return child
	}
	if c.children == nil {
		c.children = make(map[rustAliasKey]rustCallChild)
	}
	decl, declared := c.moduleDecl(repo, at, name)
	var child rustCallChild
	switch {
	case declared && decl == nil:
		// Declared more than once in this scope: which file the name
		// denotes depends on the build. Keep a declaration with no
		// module (as for a mount-blocked redirect) so callers fail
		// closed here instead of falling back to a crate or glob of
		// the same name; the empty module is never followed to a file.
		child.competing = true
		child.decl = c.g.GetNode(at.file + "::" + name)
	case declared:
		child.decl = decl
		child.module = c.declModule(repo, at, name, decl)
	}
	c.children[key] = child
	return child
}

func (c *rustModuleCalls) parent(repo string, at rustCallModule) rustCallModule {
	parent, _ := c.parentStatus(repo, at)
	return parent
}

// parentStatus additionally reports whether placement failed because
// competing parents claim at (settled) rather than because no parent
// is known (unplaced). A candidate parent proves placement either by
// its conventionally named child or — for #[path] mounts whose file
// name differs from the module name — by any declaration in it whose
// resolved module is at.
func (c *rustModuleCalls) parentStatus(repo string, at rustCallModule) (rustCallModule, bool) {
	if at.scope != "" {
		if i := strings.LastIndex(at.scope, "::"); i >= 0 {
			at.scope = at.scope[:i]
		} else {
			at.scope = ""
		}
		return at, false
	}
	if at.root() {
		return rustCallModule{}, false
	}
	dir, name := path.Split(at.dir())
	dir = path.Clean(dir)
	parents := []string{dir + ".rs", path.Join(dir, "mod.rs")}
	if path.Base(dir) == "src" || dir == "." {
		parents = []string{path.Join(dir, "lib.rs"), path.Join(dir, "main.rs")}
	}
	var parent rustCallModule
	for _, file := range parents {
		candidate := rustCallModule{file: file}
		child := c.child(repo, candidate, name)
		placed := child.module == at || child.competing && c.mountsModule(repo, candidate, name, at)
		if !placed && c.evidence != nil {
			for _, child := range c.evidence(file).children {
				if child.module == at {
					placed = true
					break
				}
			}
		}
		if !placed {
			continue
		}
		if parent.file != "" {
			return rustCallModule{}, true
		}
		parent = candidate
	}
	return parent, false
}

// mountsModule reports whether any competing declaration of name in at
// mounts target. Placement through a branch's own file is not in doubt
// when only one candidate parent mounts it, even though the name itself
// stays competing for outward walks: child() still fails closed there,
// so no looser binding is possible through the preserved parent.
func (c *rustModuleCalls) mountsModule(repo string, at rustCallModule, name string, target rustCallModule) bool {
	for _, n := range c.g.GetFileNodes(at.file) {
		if n.Kind != graph.KindPackage || n.Name != name || n.Language != "rust" || n.RepoPrefix != repo || n.Meta["rust_block_local"] == true {
			continue
		}
		if scope, _ := n.Meta["scope_mod"].(string); scope != at.scope {
			continue
		}
		if c.declModule(repo, at, name, n) == target {
			return true
		}
	}
	return false
}

// rustVisibilityRank orders visibilities narrowest first: the module's
// own scope, then enclosing scopes (more supers reach farther), then the
// crate (deeper crate:: paths narrower), then public.
func rustVisibilityRank(v string) (int, int) {
	switch {
	case v == "self":
		return 0, 0
	case v == "super" || strings.HasPrefix(v, "super::"):
		return 1, strings.Count(v, "::")
	case strings.HasPrefix(v, "crate::"):
		return 2, -strings.Count(v, "::")
	case v == "crate":
		return 3, 0
	case v == "pub":
		return 4, 0
	default:
		return 2, -strings.Count(v, "::")
	}
}

func rustNarrowerVisibility(a, b map[string]any) bool {
	ac, ad := rustVisibilityRank(rustModuleVisibility(a))
	bc, bd := rustVisibilityRank(rustModuleVisibility(b))
	return ac < bc || ac == bc && ad < bd
}

func rustModuleVisibility(meta map[string]any) string {
	if scope, _ := meta["rust_visibility_scope"].(string); scope != "" {
		return scope
	}
	if meta["reexport"] == true || meta["visibility"] == "public" {
		return "pub"
	}
	if meta["visibility"] == "internal" {
		return "crate"
	}
	return "self"
}

func (c *rustModuleCalls) visible(repo string, from, owner rustCallModule, visibility string, external bool) bool {
	switch {
	case external:
		return visibility == "pub"
	case visibility == "pub" || visibility == "crate":
		return true
	case strings.HasPrefix(visibility, "crate::"):
		_, module := rustTraitCrateAndModule(from.file)
		module = joinRustUsePath(module, from.scope)
		within := strings.TrimPrefix(visibility, "crate::")
		return module == within || strings.HasPrefix(module, within+"::")
	case visibility != "self":
		for _, part := range strings.Split(visibility, "::") {
			if part != "super" || owner.file == "" {
				return false
			}
			owner = c.parent(repo, owner)
		}
	}
	for from.file != "" {
		if from == owner {
			return true
		}
		from = c.parent(repo, from)
	}
	return false
}

// Cargo can expose another library of this repository by name. When no
// manifest is indexed, accept only the exact Cargo spelling of a sibling
// crate directory. Never use a matching function as the library identity.
func (idx *rustScopeIndex) rustCallLibrary(repo, caller, name, leaf string) rustCallModule {
	if rustStandardCrate(name) {
		return rustCallModule{}
	}
	c := &idx.moduleCalls
	// Cargo renames and inherited paths take precedence over a guessed
	// directory name. Cache misses as well as proven paths for this pass.
	if file, scoped := c.providers.lookup(c.g.GetNode, repo, caller, name); scoped {
		return rustCallModule{file: file}
	}
	if c.libraries == nil {
		c.libraries = make(rustLibraryNames)
	}
	own := rustCrateOf(caller)
	var library rustCallModule
	for _, n := range idx.freeFuncsByName[rustNameKey{repo: repo, name: leaf}] {
		filePath := n.FilePath
		if strings.HasPrefix(filePath, "src/") {
			// An unprefixed root crate has no directory before src/. A
			// sibling integration test can still name its indexed library.
			filePath = "Cargo.toml"
		}
		lib, place := c.libraries.lookup(c.g.GetNode, graph.NodePlacement{RepoPrefix: repo, FilePath: filePath})
		if place.root == "" || place.root == own && !rustNamedTypeInBinary(own, caller) {
			continue
		}
		if lib == "" && own != "" && path.Dir(own) == path.Dir(place.root) {
			lib = strings.ReplaceAll(path.Base(place.root), "-", "_")
		}
		if lib != name {
			continue
		}
		file := path.Join(place.root, "src/lib.rs")
		if library.file != "" && file != library.file {
			return rustCallModule{}
		}
		library.file = file
	}
	return library
}
