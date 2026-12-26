package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A Cargo dependency is relative to the manifest declaring its path, not
// the consumer's src directory. Inherited paths are relative to the workspace.
func rustValueDependency(get func(string) *graph.Node, pkg *graph.Node, name string, dep map[string]any) *graph.Node {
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

func rustCargoScope(get func(string) *graph.Node, repo, file, name string) (*graph.Node, rustValueProviderKey) {
	var pkg *graph.Node
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		pkg = get(path.Join(dir, "Cargo.toml::[package]"))
		if pkg != nil {
			break
		}
		if dir == repo || dir == path.Dir(dir) {
			return nil, rustValueProviderKey{}
		}
	}
	if pkg.RepoPrefix != repo {
		return nil, rustValueProviderKey{}
	}
	root := path.Dir(pkg.FilePath)
	rel := strings.TrimPrefix(file, root+"/")
	test := strings.HasPrefix(rel, "tests/") || strings.HasPrefix(rel, "examples/") || strings.HasPrefix(rel, "benches/")
	if !test && !strings.HasPrefix(rel, "src/") && file != rustValueLibrary(pkg) {
		return nil, rustValueProviderKey{}
	}
	return pkg, rustValueProviderKey{
		pkg: pkg.ID, name: name, dev: test,
		own: (test || rel == "src/main.rs" || strings.HasPrefix(rel, "src/bin/")) && pkg.Meta["cargo_library_name"] == name,
	}
}

func rustValueProviderFile(get func(string) *graph.Node, pkg *graph.Node, scope rustValueProviderKey) string {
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
			provider := rustValueDependency(get, pkg, alias, dep)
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
