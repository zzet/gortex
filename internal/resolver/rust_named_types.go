package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Read the original file-root use spelling, not a resolver-rewritten destination.
func rustNamedTypeUseEvidence(edge *graph.Edge) string {
	if edge.Meta["rust_use_non_root"] == true {
		return ""
	}
	raw, _ := edge.Meta["rust_source_use_path"].(string)
	raw = strings.TrimSpace(raw)
	compact := strings.Join(strings.Fields(raw), "")
	if strings.HasPrefix(compact, "::") || strings.Contains(compact, "{::") || strings.Contains(compact, ",::") {
		return "!external::" + raw
	}
	return raw
}

// rustNamedTypeInScope uses the declared module and explicit import or library
// re-export paths. It never falls back to a repository-wide basename.
func rustNamedTypeInScope(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, raw string) *graph.Node {
	crate, module := rustTraitCrateAndModule(caller.FilePath)
	if rustNamedTypeInBinary(crate, caller.FilePath) {
		return nil
	}
	testRoot, integration := rustNamedTypeIntegrationRoot(caller.FilePath)
	if integration {
		crate, module = testRoot, ""
	}
	if aliases != nil {
		head, tail, qualified := strings.Cut(raw, "::")
		if binding, ok := aliases.local[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: head}]; ok {
			if binding.ambiguous {
				return nil
			}
			raw = binding.source
			if qualified {
				raw += "::" + tail
			}
			// Relative use paths are crate paths in normal Rust modules.
			module = ""
		}
	}
	if integration {
		manifest := g.GetNode(path.Join(crate, "Cargo.toml"))
		if manifest == nil || manifest.RepoPrefix != caller.RepoPrefix {
			return nil
		}
		library, _ := manifest.Meta["cargo_library_name"].(string)
		remainder, found := strings.CutPrefix(raw, library+"::")
		if library == "" || !found {
			return nil
		}
		raw = remainder
		if aliases != nil && !strings.Contains(raw, "::") {
			if exported, ok := aliases.exported[rustExportAliasKey{repo: caller.RepoPrefix, crate: crate, name: raw}]; ok {
				if exported.ambiguous || exported.file != path.Join(crate, "src/lib.rs") {
					return nil
				}
				raw = exported.source
			}
		}
	}
	if strings.HasPrefix(raw, "crate::") {
		raw = strings.TrimPrefix(raw, "crate::")
		module = ""
	}
	raw = strings.TrimPrefix(raw, "self::")
	if module != "" {
		raw = module + "::" + raw
	}
	name := rustUseBindingName(raw)
	var owner *graph.Node
	for _, n := range g.FindNodesByNameInRepo(name, caller.RepoPrefix) {
		if n == nil || n.Kind != graph.KindType || n.Language != "rust" {
			continue
		}
		nodeCrate, nodeModule := rustTraitCrateAndModule(n.FilePath)
		if nodeCrate != crate || rustNamedTypeInBinary(nodeCrate, n.FilePath) {
			continue
		}
		exact := name
		if nodeModule != "" {
			exact = nodeModule + "::" + name
		}
		if raw != exact {
			continue
		}
		if owner != nil && owner.ID != n.ID {
			return nil
		}
		owner = n
	}
	return owner
}

// A package's conventional binaries are separate crate roots. The library
// proof cannot tell which modules a binary declares, so do not use their paths
// as library modules or resolve their crate-relative types against the library.
func rustNamedTypeInBinary(crate, file string) bool {
	src := path.Join(crate, "src") + "/"
	file = strings.Trim(strings.ReplaceAll(file, "\\", "/"), "/")
	rel, ok := strings.CutPrefix(file, src)
	return ok && (rel == "main.rs" || strings.HasPrefix(rel, "bin/"))
}

func rustNamedTypeIntegrationRoot(file string) (string, bool) {
	if strings.Contains(file, "/src/") || strings.HasPrefix(file, "src/") {
		return "", false
	}
	if i := strings.LastIndex(file, "/tests/"); i >= 0 {
		return file[:i], true
	}
	return "", strings.HasPrefix(file, "tests/")
}
