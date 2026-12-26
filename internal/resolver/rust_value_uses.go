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
	var file string
	if (test || rel == "src/main.rs" || strings.HasPrefix(rel, "src/bin/")) && pkg.Meta["cargo_library_name"] == name {
		file = rustValueLibrary(pkg)
	}
	for _, key := range []string{"cargo_dependencies", "cargo_dev_dependencies"} {
		if !test && key == "cargo_dev_dependencies" {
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
			if lib != name {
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

func (l rustValueLookup) lookup(file, scope, item string, public bool) *graph.Node {
	if file == "" {
		return nil
	}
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
				l.kind == graph.EdgeReferences && n.Kind == graph.KindConstant {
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
		if n.Meta["rust_default_module_file"] != true {
			return nil
		}
		dir := path.Dir(file)
		switch path.Base(file) {
		case "lib.rs", "main.rs", "mod.rs":
		default:
			dir = strings.TrimSuffix(file, ".rs")
		}
		stem := path.Join(dir, name)
		a, b := l.get(stem+".rs"), l.get(stem+"/mod.rs")
		if (a == nil) == (b == nil) {
			return nil
		}
		if a == nil {
			a = b
		}
		file, scope = a.FilePath, ""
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
		root, module := rustTraitCrateAndModule(caller.FilePath)
		file := path.Join(root, "src/lib.rs")
		if rustNamedTypeInBinary(root, caller.FilePath) || r.requireGetNode(file) == nil {
			file = caller.FilePath
		}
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
	l := rustValueLookup{get: cr.requireGetNode, out: cr.graph.GetOutEdges, byName: cr.cachedFindNodesByName, repo: lib.repo, kind: e.Kind}
	target := l.lookup(path.Join(lib.root, "src/lib.rs"), "", item, true)
	if target == nil || !rustValueSameProject(caller, target) || !cr.crossWorkspaceEligible(cr.callerWorkspaceID(e), candidateWorkspaceID(target), "") {
		return nil
	}
	return target
}
