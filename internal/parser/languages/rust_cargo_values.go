package languages

import (
	"path"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/graph"
)

// Keep Cargo's local dependency proof on the TOML tables. The module and
// workspace passes can replace the manifest file node with a synthetic one.
func stampRustCargoTables(src []byte, nodes []*graph.Node) {
	var manifest struct {
		Package struct {
			Name         string `toml:"name"`
			AutoExamples *bool  `toml:"autoexamples"`
		} `toml:"package"`
		Example []struct {
			Name string `toml:"name"`
			Path string `toml:"path"`
		} `toml:"example"`
		Lib struct {
			Path string `toml:"path"`
		} `toml:"lib"`
		Dependencies map[string]any `toml:"dependencies"`
		Dev          map[string]any `toml:"dev-dependencies"`
		Workspace    struct {
			Dependencies map[string]any `toml:"dependencies"`
		} `toml:"workspace"`
	}
	if err := toml.Unmarshal(src, &manifest); err != nil {
		return
	}
	for _, n := range nodes {
		if n.Kind != graph.KindType {
			continue
		}
		switch n.Name {
		case "[package]":
			n.Meta = map[string]any{
				"cargo_package_name": manifest.Package.Name,
				"cargo_library_name": nodes[0].Meta["cargo_library_name"],
			}
			// Example target evidence for the resolver's Cargo target
			// identity: auto-discovery state and declared [[example]]
			// roots, from this same parse.
			auto := manifest.Package.AutoExamples == nil || *manifest.Package.AutoExamples
			paths := cargoExamplePaths(manifest.Example)
			if !auto || len(paths) > 0 {
				n.Meta["cargo_autoexamples"] = auto
				if len(paths) > 0 {
					n.Meta["cargo_example_paths"] = paths
				}
			}
			if manifest.Lib.Path != "" {
				n.Meta["cargo_library_path"] = manifest.Lib.Path
			}
			storeRustPathDeps(n.Meta, "cargo_dependencies", manifest.Dependencies)
			storeRustPathDeps(n.Meta, "cargo_dev_dependencies", manifest.Dev)
		case "[workspace]":
			n.Meta = make(map[string]any)
			storeRustPathDeps(n.Meta, "cargo_dependencies", manifest.Workspace.Dependencies)
		}
	}
}

// cargoExamplePaths lists declared [[example]] roots relative to the
// manifest. A name without a path names the conventional roots; either may
// be the file. Absolute paths and paths escaping the package are dropped.
func cargoExamplePaths(examples []struct {
	Name string `toml:"name"`
	Path string `toml:"path"`
}) []string {
	var paths []string
	for _, ex := range examples {
		if ex.Path != "" {
			p := path.Clean(strings.ReplaceAll(strings.TrimSpace(ex.Path), "\\", "/"))
			if p == "." || strings.HasPrefix(p, "/") || p == ".." || strings.HasPrefix(p, "../") {
				continue // cannot name a target of this package
			}
			paths = append(paths, p)
			continue
		}
		if ex.Name != "" {
			paths = append(paths, "examples/"+ex.Name+".rs", "examples/"+ex.Name+"/main.rs")
		}
	}
	sort.Strings(paths)
	return paths
}

// A registry version (even one matching a local package) is not evidence
// that Cargo selected that checkout. Retain only path and inheritance facts.
func storeRustPathDeps(meta map[string]any, key string, deps map[string]any) {
	var paths map[string]any
	for name, raw := range deps {
		dep, _ := raw.(map[string]any)
		dir, _ := dep["path"].(string)
		if dir == "" && dep["workspace"] != true {
			continue
		}
		if paths == nil {
			paths = make(map[string]any)
		}
		item := map[string]any{"path": dir}
		if pkg, ok := dep["package"].(string); ok {
			item["package"] = pkg
		}
		paths[name] = item
	}
	if paths != nil {
		meta[key] = paths
	}
}
