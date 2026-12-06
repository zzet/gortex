package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustNamedTypeInScope uses the declared module and explicit import or library
// re-export paths. It never falls back to a repository-wide basename.
func rustNamedTypeInScope(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, raw string) *graph.Node {
	crate, module := rustTraitCrateAndModule(caller.FilePath)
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
	if strings.HasPrefix(raw, "self::") {
		raw = strings.TrimPrefix(raw, "self::")
	}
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
		if nodeCrate != crate {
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

func rustNamedTypeIntegrationRoot(file string) (string, bool) {
	if strings.Contains(file, "/src/") || strings.HasPrefix(file, "src/") {
		return "", false
	}
	if i := strings.LastIndex(file, "/tests/"); i >= 0 {
		return file[:i], true
	}
	return "", strings.HasPrefix(file, "tests/")
}
