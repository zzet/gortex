package resolver

import (
	"path"
	"slices"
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
	module rustCallModule
	decl   *graph.Node
}

// Cache module links (including misses) for just this resolution pass. Exact
// ID reads also work on the narrower store used by an incremental pass.
type rustModuleCalls struct {
	g         graph.Reader
	children  map[rustAliasKey]rustCallChild
	libraries rustLibraryNames
	providers rustCargoProviders
}

func (idx *rustScopeIndex) uniqueFreeFunc(caller *graph.Node, segments []string) string {
	scope, _ := caller.Meta["scope_mod"].(string)
	from := rustCallModule{file: caller.FilePath, scope: scope}
	return idx.followRustFunction(caller.RepoPrefix, from, segments, 0)
}

// Follow the prefix in its own namespace. A function re-export starts a new
// lookup at the exporter, not at the caller or at the crate root.
func (idx *rustScopeIndex) followRustFunction(repo string, from rustCallModule, parts []string, depth int) string {
	leaf := parts[len(parts)-1]
	at, external := idx.followRustModules(repo, from, parts[:len(parts)-1], leaf, depth, true)
	if at.file == "" {
		return ""
	}
	var hit *graph.Node
	for _, n := range idx.freeFuncsByName[rustNameKey{repo: repo, name: leaf}] {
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
	use, named := idx.rustCallImport(repo, at, leaf)
	if hit != nil {
		if named {
			return ""
		}
		return hit.ID
	}
	if !named {
		var all bool
		use, all = idx.rustCallImport(repo, at, "*")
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
func (idx *rustScopeIndex) followRustModules(repo string, from rustCallModule, parts []string, leaf string, depth int, allowGlob bool) (rustCallModule, bool) {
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
			if use, ok := idx.rustCallImport(repo, at, part); ok {
				if use.ambiguous || !idx.moduleCalls.visible(repo, from, at, use.visibility, external) {
					return rustCallModule{}, false
				}
				var imported bool
				at, imported = idx.followRustModules(repo, at, strings.Split(use.source, "::"), leaf, depth+1, allowGlob)
				external = external || imported
			} else if child := idx.rustCallChild(repo, at, part, leaf, allowGlob && i == 0); child.decl != nil {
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

// Only the first segment can use a parent glob. Explicit imports were
// handled by the caller, and a declaration here shadows every glob.
func (idx *rustScopeIndex) rustCallChild(repo string, at rustCallModule, part, leaf string, first bool) rustCallChild {
	child := idx.moduleCalls.child(repo, at, part)
	if !first || child.decl != nil || at.scope == "" || idx.typeAliases == nil {
		return child
	}
	globs := idx.typeAliases.moduleGlobs[at.key(repo, "")]
	if !slices.Contains(globs, "super") {
		return child
	}
	child = idx.moduleCalls.child(repo, idx.moduleCalls.parent(repo, at), part)
	if child.decl == nil {
		return child
	}
	for _, prefix := range globs {
		if prefix == "super" {
			continue
		}
		// Check the imported module, not whether it has the same function.
		// The glob's own path cannot recursively use this glob fallback.
		parts := strings.Split(prefix+"::"+part, "::")
		other, _ := idx.followRustModules(repo, at, parts, leaf, 0, false)
		if other.file != "" && other != child.module {
			// Keep the declaration to block a last-ditch library guess.
			child.module = rustCallModule{}
			break
		}
	}
	return child
}

func (idx *rustScopeIndex) rustCallImport(repo string, at rustCallModule, name string) (rustAliasEntry, bool) {
	if idx.typeAliases == nil {
		return rustAliasEntry{}, false
	}
	use, ok := idx.typeAliases.rootUses[at.key(repo, name)]
	return use, ok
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
	if m.root() || path.Base(m.file) == "mod.rs" {
		return path.Dir(m.file)
	}
	return strings.TrimSuffix(m.file, ".rs")
}

func (c *rustModuleCalls) child(repo string, at rustCallModule, name string) rustCallChild {
	key := at.key(repo, name)
	if child, ok := c.children[key]; ok {
		return child
	}
	if c.children == nil {
		c.children = make(map[rustAliasKey]rustCallChild)
	}
	decl := c.g.GetNode(at.file + "::" + name)
	if decl != nil && (at.scope != "" || decl.Meta["scope_mod"] != nil) {
		// The extractor disambiguates repeated names with a line suffix.
		// Search only this file, not every `mod tests` in the workspace.
		decl = nil
		for _, n := range c.g.GetFileNodes(at.file) {
			if n.Kind != graph.KindPackage || n.Name != name {
				continue
			}
			if scope, _ := n.Meta["scope_mod"].(string); scope != at.scope {
				continue
			}
			if decl != nil {
				decl = nil
				break
			}
			decl = n
		}
	}
	var child rustCallChild
	if decl != nil && decl.Kind == graph.KindPackage && decl.Language == "rust" && decl.RepoPrefix == repo {
		child.decl = decl
		switch {
		case decl.Meta["declaration_only"] != true:
			child.module = rustCallModule{file: at.file, scope: joinRustUsePath(at.scope, name)}
		case decl.Meta["rust_module_path"] != nil:
			literal, _ := decl.Meta["rust_module_path"].(string)
			if literal == "" || path.IsAbs(literal) || strings.ContainsAny(literal, ":\\") || decl.Meta["rust_mount_blocked"] == true {
				break
			}
			dir := path.Dir(at.file)
			if at.scope != "" {
				dir = path.Join(at.dir(), strings.ReplaceAll(at.scope, "::", "/"))
			}
			if file := c.g.GetNode(path.Join(dir, literal)); file != nil && file.Kind == graph.KindFile && file.Language == "rust" && file.RepoPrefix == repo {
				child.module.file = file.FilePath
			}
		case decl.Meta["rust_default_module_file"] == true:
			stem := path.Join(at.dir(), name)
			files := c.g.GetNodesByIDs([]string{stem + ".rs", stem + "/mod.rs"})
			if len(files) == 1 {
				for _, file := range files {
					if file.Kind == graph.KindFile && file.RepoPrefix == repo {
						child.module.file = file.FilePath
					}
				}
			}
		}
	}
	c.children[key] = child
	return child
}

func (c *rustModuleCalls) parent(repo string, at rustCallModule) rustCallModule {
	if at.scope != "" {
		if i := strings.LastIndex(at.scope, "::"); i >= 0 {
			at.scope = at.scope[:i]
		} else {
			at.scope = ""
		}
		return at
	}
	if at.root() {
		return rustCallModule{}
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
		if c.child(repo, candidate, name).module != at {
			continue
		}
		if parent.file != "" {
			return rustCallModule{}
		}
		parent = candidate
	}
	return parent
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
	if name == "std" || name == "core" || name == "alloc" {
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
