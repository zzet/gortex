package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A Cargo dependency is relative to the manifest declaring its path, not
// the consumer's src directory. Inherited paths are relative to the workspace.
func (r *Resolver) rustValueDependency(pkg *graph.Node, name string, dep map[string]any) *graph.Node {
	root := path.Dir(pkg.FilePath)
	if dep["path"] == "" {
		for dir := root; ; dir = path.Dir(dir) {
			ws := r.requireGetNode(path.Join(dir, "Cargo.toml::[workspace]"))
			if ws != nil && ws.RepoPrefix == pkg.RepoPrefix {
				deps, _ := ws.Meta["cargo_dependencies"].(map[string]any)
				dep, _ = deps[name].(map[string]any)
				root = dir
				break
			}
			if dir == pkg.RepoPrefix || dir == path.Dir(dir) {
				return nil
			}
		}
	}
	dir, _ := dep["path"].(string)
	if dir == "" || path.IsAbs(dir) {
		return nil
	}
	provider := r.requireGetNode(path.Join(root, dir, "Cargo.toml::[package]"))
	if provider == nil || provider.RepoPrefix != pkg.RepoPrefix || provider.ID == pkg.ID {
		return nil
	}
	want, _ := dep["package"].(string)
	if want == "" {
		want = name
	}
	if provider.Meta["cargo_package_name"] != want {
		return nil
	}
	return provider
}

func rustValueLibrary(pkg *graph.Node) string {
	lib, _ := pkg.Meta["cargo_library_path"].(string)
	if lib == "" {
		lib = "src/lib.rs"
	}
	if path.IsAbs(lib) || strings.HasPrefix(path.Clean(lib), "../") {
		return ""
	}
	return path.Join(path.Dir(pkg.FilePath), lib)
}

// Test targets can see dev-dependencies; tests and binaries can also
// import the package's own library. Neither applies to the library itself.
type rustValueProviderKey struct {
	pkg, name string
	dev, own  bool
}

func (r *Resolver) rustValueProvider(caller *graph.Node, name string) string {
	var pkg *graph.Node
	for dir := path.Dir(caller.FilePath); ; dir = path.Dir(dir) {
		pkg = r.requireGetNode(path.Join(dir, "Cargo.toml::[package]"))
		if pkg != nil {
			break
		}
		if dir == caller.RepoPrefix || dir == path.Dir(dir) {
			return ""
		}
	}
	if pkg.RepoPrefix != caller.RepoPrefix {
		return ""
	}
	root := path.Dir(pkg.FilePath)
	rel := strings.TrimPrefix(caller.FilePath, root+"/")
	test := strings.HasPrefix(rel, "tests/") || strings.HasPrefix(rel, "examples/") || strings.HasPrefix(rel, "benches/")
	if !test && !strings.HasPrefix(rel, "src/") && caller.FilePath != rustValueLibrary(pkg) {
		return ""
	}
	scope := rustValueProviderKey{
		pkg: pkg.ID, name: name, dev: test,
		own: (test || rel == "src/main.rs" || strings.HasPrefix(rel, "src/bin/")) && pkg.Meta["cargo_library_name"] == name,
	}
	r.importFilesMu.RLock()
	file, ok := r.rustValueProviders[scope]
	r.importFilesMu.RUnlock()
	if ok {
		return file
	}
	// Dependency walks use requireGetNode, which takes the same lock.
	file = r.rustValueProviderFile(pkg, scope)
	r.importFilesMu.Lock()
	if r.rustValueProviders == nil {
		r.rustValueProviders = make(map[rustValueProviderKey]string)
	}
	r.rustValueProviders[scope] = file
	r.importFilesMu.Unlock()
	return file
}

func (r *Resolver) rustValueProviderFile(pkg *graph.Node, scope rustValueProviderKey) string {
	var file string
	if scope.own {
		file = rustValueLibrary(pkg)
	}
	for _, key := range []string{"cargo_dependencies", "cargo_dev_dependencies"} {
		if !scope.dev && key == "cargo_dev_dependencies" {
			continue
		}
		deps, _ := pkg.Meta[key].(map[string]any)
		for alias, raw := range deps {
			dep, _ := raw.(map[string]any)
			provider := r.rustValueDependency(pkg, alias, dep)
			if provider == nil {
				continue
			}
			// With package= the dependency key becomes the extern name.
			// Otherwise Cargo uses the provider's [lib] target name.
			lib, _ := provider.Meta["cargo_library_name"].(string)
			if dep["package"] != nil || provider.Meta["cargo_package_name"] != alias {
				lib = strings.ReplaceAll(alias, "-", "_")
			}
			if lib != scope.name {
				continue
			}
			target := rustValueLibrary(provider)
			if file != "" && file != target {
				return ""
			}
			file = target
		}
	}
	return file
}

// rustValueLookup walks declarations starting from a proven file. Candidate
// lookup by name alone loses module identity, even within a single crate.
type rustValueLookup struct {
	get    func(string) *graph.Node
	byName func(string) []*graph.Node
	out    func(string) []*graph.Edge
	repo   string
	kind   graph.EdgeKind
}

func (l rustValueLookup) member(file, scope, name string) *graph.Node {
	var found *graph.Node
	for _, n := range l.byName(name) {
		if n.FilePath != file || n.RepoPrefix != l.repo || n.Language != "rust" || n.Meta["receiver"] != nil {
			continue
		}
		module, _ := n.Meta["scope_mod"].(string)
		if module != scope || n.Meta["rust_block_local"] == true {
			continue
		}
		if n.Kind != graph.KindPackage && n.Kind != graph.KindType && n.Kind != graph.KindConstant {
			continue
		}
		if found != nil && found.ID != n.ID {
			return nil
		}
		found = n
	}
	return found
}

// Public re-exports may name an item inside a private implementation module.
// A private use or pub(crate) use does not grant that access.
func (l rustValueLookup) exportedPath(file, item string) (string, bool) {
	var source string
	for _, e := range l.out(file) {
		if e.Kind != graph.EdgeImports || e.Meta["rust_public_use"] != true {
			continue
		}
		raw := rustVariantImportEvidence(e)
		if !strings.Contains(raw, item) || strings.Contains(raw, "/") {
			continue
		}
		for _, binding := range parseRustUseBindings(raw) {
			if binding.local != item {
				continue
			}
			if source != "" && source != binding.source {
				return "", false
			}
			source = binding.source
		}
	}
	if source == "" {
		return item, false
	}
	return strings.TrimPrefix(strings.TrimPrefix(source, "crate::"), "self::"), true
}

// A crate root, including a custom [lib] path, owns modules beside it.
// A non-root foo.rs owns them under foo/ just like foo/mod.rs does.
func (l rustValueLookup) moduleFile(n *graph.Node, root bool) string {
	if n == nil || n.Meta["rust_default_module_file"] != true {
		return ""
	}
	dir := path.Dir(n.FilePath)
	if !root && path.Base(n.FilePath) != "mod.rs" {
		dir = strings.TrimSuffix(n.FilePath, ".rs")
	}
	stem := path.Join(dir, n.Name)
	a, b := l.get(stem+".rs"), l.get(stem+"/mod.rs")
	if (a == nil) == (b == nil) {
		return ""
	}
	if a == nil {
		a = b
	}
	return a.FilePath
}

// A source module can belong to main.rs, lib.rs, or both. Follow the
// declarations back to the caller rather than guessing by sibling filename.
func (l rustValueLookup) crateRoot(caller string) (string, string) {
	crate, module := rustTraitCrateAndModule(caller)
	src := path.Join(crate, "src")
	if module == "" || !strings.HasPrefix(caller, src+"/") || rustNamedTypeInBinary(crate, caller) {
		return caller, ""
	}
	var root string
	hasRoot := false
	for _, base := range []string{"lib.rs", "main.rs"} {
		entry := path.Join(src, base)
		if l.get(entry) == nil {
			continue
		}
		hasRoot = true
		file := entry
		for name := range strings.SplitSeq(module, "::") {
			file = l.moduleFile(l.member(file, "", name), file == entry)
			if file == "" {
				break
			}
		}
		if file == caller {
			if root != "" {
				return "", ""
			}
			root = entry
		}
	}
	if !hasRoot {
		return caller, ""
	}
	return root, module
}

func (l rustValueLookup) lookup(file, scope, item string, public bool) *graph.Node {
	if file == "" {
		return nil
	}
	root := public || path.Base(file) == "lib.rs" || path.Base(file) == "main.rs"
	reexport := false
	if scope == "" && !strings.Contains(item, "::") {
		item, reexport = l.exportedPath(file, item)
	}
	for item != "" {
		name, rest, more := strings.Cut(item, "::")
		n := l.member(file, scope, name)
		if n == nil || public && (!more || !reexport) && n.Meta["visibility"] != "public" {
			return nil
		}
		if !more {
			if l.kind == graph.EdgeInstantiates && n.Kind == graph.KindType && n.Meta["type_flavor"] == "struct" ||
				l.kind == graph.EdgeReferences && (n.Kind == graph.KindConstant || n.Kind == graph.KindType && n.Meta["rust_unit_struct"] == true) {
				return n
			}
			return nil
		}
		if n.Kind == graph.KindType && l.kind == graph.EdgeReferences && !strings.Contains(rest, "::") {
			member := l.get(n.ID + "." + rest)
			if member != nil && member.Kind == graph.KindConstant && (!public || member.Meta["visibility"] == "public") {
				return member
			}
			return nil
		}
		if n.Kind != graph.KindPackage {
			return nil
		}
		item = rest
		if n.Meta["declaration_only"] != true {
			scope = joinRustUsePath(scope, name)
			continue
		}
		file = l.moduleFile(n, root)
		if file == "" {
			return nil
		}
		scope, root = "", false
	}
	return nil
}

func (r *Resolver) rustValueTarget(e *graph.Edge, raw string) *graph.Node {
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return nil
	}
	l := rustValueLookup{
		get: r.requireGetNode, out: r.callerOutEdges, repo: caller.RepoPrefix, kind: e.Kind,
		byName: func(name string) []*graph.Node {
			return r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e)
		},
	}
	scope, _ := caller.Meta["scope_mod"].(string)
	head, item, qualified := strings.Cut(strings.TrimPrefix(raw, "::"), "::")
	if !qualified || head == "self" {
		return l.lookup(caller.FilePath, scope, strings.TrimPrefix(raw, "self::"), false)
	}
	if head == "crate" || head == "super" {
		file, module := l.crateRoot(caller.FilePath)
		if head == "super" {
			parts := splitRustModulePath(joinRustUsePath(module, scope))
			for strings.HasPrefix(raw, "super::") {
				if len(parts) == 0 {
					return nil
				}
				parts = parts[:len(parts)-1]
				raw = strings.TrimPrefix(raw, "super::")
			}
			item = joinRustUsePath(strings.Join(parts, "::"), raw)
		}
		return l.lookup(file, "", item, false)
	}
	target := l.lookup(r.rustValueProvider(caller, head), "", item, true)
	if target == nil || !r.externWorkspaceEligible(e, target, head) || !rustValueSameProject(caller, target) {
		return nil
	}
	return target
}

// Binding replaces the unresolved spelling with a declaration ID. Keep
// qualifications which would otherwise be lost if the target is parked.
func bindRustValue(e *graph.Edge, path string, target *graph.Node) {
	if path != target.Name {
		e.Meta["rust_value_path"] = path
	}
	e.To = target.ID
}

func rustValueSameProject(caller, target *graph.Node) bool {
	return caller.ProjectID == "" || target.ProjectID == "" || caller.ProjectID == target.ProjectID
}

func (cr *CrossRepoResolver) rustCrossRepoValue(e *graph.Edge, raw string) *graph.Node {
	file := cr.rustImportsByFile[cr.callerFileID(e)]
	if file == nil {
		return nil
	}
	head, item, _ := strings.Cut(strings.TrimPrefix(raw, "::"), "::")
	lib := file.libraries[head]
	if item == "" || !isCrossRepoHop(cr.callerRepoPrefix(e), lib.repo) || !cr.reachabilityChecker(e)(lib.repo) {
		return nil
	}
	caller := cr.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return nil
	}
	var entry string
	if pkg := cr.requireGetNode(path.Join(lib.root, "Cargo.toml::[package]")); pkg == nil {
		entry = path.Join(lib.root, "src/lib.rs")
	} else if pkg.RepoPrefix == lib.repo && pkg.Meta["cargo_library_name"] == head {
		entry = rustValueLibrary(pkg)
	}
	l := rustValueLookup{get: cr.requireGetNode, out: cr.cachedOutEdges, byName: cr.cachedFindNodesByName, repo: lib.repo, kind: e.Kind}
	target := l.lookup(entry, "", item, true)
	if target == nil || !rustValueSameProject(caller, target) || !cr.crossWorkspaceEligible(cr.callerWorkspaceID(e), candidateWorkspaceID(target), "") {
		return nil
	}
	return target
}
