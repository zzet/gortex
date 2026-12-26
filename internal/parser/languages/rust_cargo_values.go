package languages

import (
	"github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/graph"
)

// Keep Cargo's local dependency proof on the TOML tables. The module and
// workspace passes can replace the manifest file node with a synthetic one.
func stampRustCargoTables(src []byte, nodes []*graph.Node) {
	var manifest struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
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
