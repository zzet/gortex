package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustNamedTypeInScope uses the declared module and explicit import or library
// re-export paths. It never falls back to a repository-wide basename.
func rustNamedTypeInScope(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, raw string) *graph.Node {
	return rustNamedTypeInScopeKinds(g, aliases, caller, raw, g.FindNodesByNameInRepo, graph.KindType)
}

// rustNamedTypeInScopeKinds is rustNamedTypeInScope over an explicit
// candidate finder and node kinds. Existing callers keep the
// KindType-only restriction above; the qualified type-use pass
// (rust_type_paths.go) passes the resolver's cached finder — so a
// pass over many edges queries each name once — and admits traits,
// which type positions also name.
func rustNamedTypeInScopeKinds(g graph.Store, aliases *rustTypeAliasIndex, caller *graph.Node, raw string, find func(name, repo string) []*graph.Node, kinds ...graph.NodeKind) *graph.Node {
	crate, module := rustFactoryModule(caller)
	if rustNamedTypeInBinary(crate, caller.FilePath) {
		return nil
	}
	testRoot, integration := rustIntegrationTestRoot(caller.FilePath)
	if integration {
		crate, module = testRoot, ""
	}
	// File-level aliases are not inherited by an inline module.
	if aliases != nil && caller.Meta["scope_mod"] == nil {
		head, tail, qualified := strings.Cut(raw, "::")
		if binding, ok := aliases.local[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: head}]; ok {
			if binding.ambiguous {
				return nil
			}
			raw = binding.source
			if qualified {
				raw += "::" + tail
			}
			// Only explicit local qualifiers prove an import in a child module.
			// A bare head can instead name an external crate. Keep the child
			// module for self::; crate:: is normalised below.
			if module != "" && !strings.HasPrefix(raw, "self::") && !strings.HasPrefix(raw, "crate::") && !strings.HasPrefix(raw, "super::") {
				return nil
			}
		}
	}
	if strings.HasPrefix(raw, rustAbsoluteImport+"::") {
		return nil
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
	for strings.HasPrefix(raw, "super::") {
		if module == "" {
			return nil
		}
		raw = strings.TrimPrefix(raw, "super::")
		if i := strings.LastIndex(module, "::"); i >= 0 {
			module = module[:i]
		} else {
			module = ""
		}
	}
	if module != "" {
		raw = module + "::" + raw
	}
	name := rustUseBindingName(raw)
	var owner *graph.Node
	for _, n := range find(name, caller.RepoPrefix) {
		if n == nil || n.Language != "rust" || !slices.Contains(kinds, n.Kind) {
			continue
		}
		nodeCrate, nodeModule := rustFactoryModule(n)
		if nodeCrate != crate || rustNamedTypeInBinary(nodeCrate, n.FilePath) {
			continue
		}
		// nodeModule already joins the file-derived module and the inline
		// scope (rustFactoryModule): foo.rs's `mod other` is foo::other,
		// never plain other:: or foo:: on its own.
		if nodeModule != "" {
			if raw != nodeModule+"::"+name {
				continue
			}
		} else if raw != name {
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

func rustIntegrationTestRoot(file string) (string, bool) {
	if strings.Contains(file, "/src/") || strings.HasPrefix(file, "src/") {
		return "", false
	}
	if i := strings.LastIndex(file, "/tests/"); i >= 0 {
		return file[:i], true
	}
	return "", strings.HasPrefix(file, "tests/")
}
