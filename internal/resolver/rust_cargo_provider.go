package resolver

import (
	"path"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// A Cargo dependency is relative to the manifest declaring its path, not
// the consumer's src directory. Inherited paths are relative to the workspace.
func rustValueDependency(get func(string) *graph.Node, pkg *graph.Node, name string, dep map[string]any, foreign bool) *graph.Node {
	root := path.Dir(pkg.FilePath)
	if dep["path"] == "" {
		for dir := root; ; dir = path.Dir(dir) {
			ws := get(path.Join(dir, "Cargo.toml::[workspace]"))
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
	provider := get(path.Join(root, dir, "Cargo.toml::[package]"))
	if provider == nil || provider.ID == pkg.ID || (provider.RepoPrefix != pkg.RepoPrefix) != foreign {
		return nil
	}
	if foreign {
		// A path which climbs out of a checkout is not evidence that an
		// arbitrary repository happens to live beside it. Require an exact
		// package path in the same project or configured workspace.
		sharedProject := pkg.ProjectID != "" && pkg.ProjectID == provider.ProjectID
		sharedWorkspace := pkg.WorkspaceID != "" && pkg.WorkspaceID == provider.WorkspaceID
		if !isCrossRepoHop(pkg.RepoPrefix, provider.RepoPrefix) || !rustValueSameProject(pkg, provider) || !sharedProject && !sharedWorkspace {
			return nil
		}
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

// Only the nearest package is common to a directory. For example,
// src/main.rs can import its own library but src/lib.rs cannot.
type rustCargoProviders struct {
	packages      sync.Map // rustCargoDirectory -> func() *graph.Node
	files         sync.Map // rustValueProviderKey -> func() string
	items         sync.Map // file -> func() map[rustItemKey]*graph.Node
	uses          sync.Map // file -> func() map[string][]rustUseItem
	roots         sync.Map // rustValuePlace -> rustValueRoot
	answers       sync.Map // rustValuePlace -> rustValueAnswer
	mountEvidence sync.Map // rustAliasKey{repo, file} -> func() *rustMountEvidence
	typeRoots     sync.Map // rustAliasKey{repo, file} -> func() string (including a missing crate root)
}

type rustCargoDirectory struct {
	repo, dir string
}

type rustValueProviderKey struct {
	repo, pkg, name   string
	dev, own, foreign bool
}

// Share the entire walk (including absent packages) between sibling files
// and parallel workers. Each directory depends only on its strict parent.
func (c *rustCargoProviders) packageFor(get func(string) *graph.Node, repo, dir string) *graph.Node {
	key := rustCargoDirectory{repo, dir}
	load, ok := c.packages.Load(key)
	if !ok {
		load, _ = c.packages.LoadOrStore(key, sync.OnceValue(func() *graph.Node {
			pkg := get(path.Join(dir, "Cargo.toml::[package]"))
			if pkg != nil {
				if pkg.RepoPrefix != repo {
					return nil
				}
				return pkg
			}
			if parent := path.Dir(dir); dir != repo && dir != parent {
				return c.packageFor(get, repo, parent)
			}
			return nil
		}))
	}
	return load.(func() *graph.Node)()
}

// RustCargoLibraryForFile resolves an external glob's head against the
// exporting file's own Cargo package, just as a fresh type lookup does.
func RustCargoLibraryForFile(g graph.Reader, repo, file, name string) string {
	modules := rustModuleCalls{g: g, typeProviders: &rustCargoProviders{}}
	return modules.libraryEntry(repo, file, name)
}

// A scoped miss is authoritative: a dependency not listed by Cargo must
// not be replaced by a guess based on a sibling directory's name.
func (c *rustCargoProviders) lookup(get func(string) *graph.Node, repo, file, name string) (string, bool) {
	return c.lookupProvider(get, repo, file, name, false)
}

func (c *rustCargoProviders) lookupProvider(get func(string) *graph.Node, repo, file, name string, foreign bool) (string, bool) {
	pkg := c.packageFor(get, repo, path.Dir(file))
	if pkg == nil {
		return "", false
	}
	root := path.Dir(pkg.FilePath)
	rel := strings.TrimPrefix(file, root+"/")
	test := strings.HasPrefix(rel, "tests/") || strings.HasPrefix(rel, "examples/") || strings.HasPrefix(rel, "benches/")
	if !test && !strings.HasPrefix(rel, "src/") && file != rustValueLibrary(pkg) {
		return "", false
	}
	scope := rustValueProviderKey{
		repo: repo, pkg: pkg.ID, name: name, dev: test, foreign: foreign,
		own: (test || rel == "src/main.rs" || strings.HasPrefix(rel, "src/bin/")) && pkg.Meta["cargo_library_name"] == name,
	}
	load, ok := c.files.Load(scope)
	if !ok {
		load, _ = c.files.LoadOrStore(scope, sync.OnceValue(func() string {
			return rustValueProviderFile(get, pkg, scope)
		}))
	}
	return load.(func() string)(), true
}

func rustValueProviderFile(get func(string) *graph.Node, pkg *graph.Node, scope rustValueProviderKey) string {
	var file string
	if scope.own && !scope.foreign {
		file = rustValueLibrary(pkg)
	}
	for _, key := range []string{"cargo_dependencies", "cargo_dev_dependencies"} {
		if !scope.dev && key == "cargo_dev_dependencies" {
			continue
		}
		deps, _ := pkg.Meta[key].(map[string]any)
		for alias, raw := range deps {
			dep, _ := raw.(map[string]any)
			provider := rustValueDependency(get, pkg, alias, dep, scope.foreign)
			if provider == nil {
				continue
			}
			// With package= the dependency key becomes the extern name.
			// Otherwise Cargo uses the provider's [lib] target name.
			if rustDependencyName(provider, alias, dep) != scope.name {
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

func rustDependencyName(provider *graph.Node, alias string, dep map[string]any) string {
	if dep["package"] != nil || provider.Meta["cargo_package_name"] != alias {
		return strings.ReplaceAll(alias, "-", "_")
	}
	lib, _ := provider.Meta["cargo_library_name"].(string)
	return lib
}

// RustChangedLibraries returns the old and new local targets of changed
// Cargo dependencies, keyed by their name in Rust. Read no providers on
// unrelated manifest edits. Workspace paths are relative to the workspace.
func RustChangedLibraries(g graph.Reader, prior, fresh []*graph.Node) map[string][]string {
	table := func(nodes []*graph.Node, name string) *graph.Node {
		for _, n := range nodes {
			if n != nil && n.Kind == graph.KindType && n.Name == name {
				return n
			}
		}
		return nil
	}
	var changed map[string][]string
	collect := func(pkg, other *graph.Node) {
		if pkg == nil {
			return
		}
		for _, key := range []string{"cargo_dependencies", "cargo_dev_dependencies"} {
			deps, _ := pkg.Meta[key].(map[string]any)
			var unchanged map[string]any
			if other != nil {
				unchanged, _ = other.Meta[key].(map[string]any)
			}
			for alias, raw := range deps {
				dep, _ := raw.(map[string]any)
				before, _ := unchanged[alias].(map[string]any)
				if before != nil && before["path"] == dep["path"] && before["package"] == dep["package"] {
					continue
				}
				provider := rustValueDependency(g.GetNode, pkg, alias, dep, false)
				if provider == nil {
					continue
				}
				name, entry := rustDependencyName(provider, alias, dep), rustValueLibrary(provider)
				if name != "" && entry != "" {
					if changed == nil {
						changed = make(map[string][]string)
					}
					changed[name] = append(changed[name], entry)
				}
			}
		}
	}
	for _, name := range []string{"[package]", "[workspace]"} {
		old, now := table(prior, name), table(fresh, name)
		collect(old, now)
		collect(now, old)
	}
	return changed
}
