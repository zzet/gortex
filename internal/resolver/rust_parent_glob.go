package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustParentGlobFunction handles a direct child module of a crate root:
// src/child.rs or src/child/mod.rs, with an explicit mod child; and an
// unshadowed super::* import. Do not invent a parent for a loose file,
// a custom #[path], or a module shared by lib.rs and main.rs.
func (r *Resolver) rustParentGlobFunction(e *graph.Edge, candidates []*graph.Node) *graph.Node {
	if e.Kind != graph.EdgeCalls || e.Meta["rust_parent_glob"] != true {
		return nil
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Meta["rust_root_function"] != true {
		return nil
	}
	dir := path.Dir(e.FilePath)
	module := strings.TrimSuffix(path.Base(e.FilePath), ".rs")
	if module == "mod" {
		module, dir = path.Base(dir), path.Dir(dir)
	}
	if path.Base(dir) != "src" || module == "lib" || module == "main" || module == "mod" {
		return nil
	}
	// The child's own definitions take precedence over a glob.
	for _, n := range candidates {
		if n.FilePath == e.FilePath {
			return nil
		}
	}
	parent := ""
	for _, filename := range []string{"lib.rs", "main.rs"} {
		file := path.Join(dir, filename)
		declaration := r.cachedGetNode(file + "::" + module)
		if declaration == nil {
			continue
		}
		if parent != "" || declaration.Language != "rust" || declaration.RepoPrefix != caller.RepoPrefix ||
			declaration.Meta["rust_default_module_file"] != true {
			return nil
		}
		parent = file
	}
	var target *graph.Node
	for _, n := range candidates {
		if n.FilePath != parent || n.Meta["rust_root_function"] != true {
			continue
		}
		if target != nil && target.ID != n.ID {
			return nil
		}
		target = n
	}
	return target
}
