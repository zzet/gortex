package reach

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

type parameterTypeVerdict uint8

const (
	typeUncertain parameterTypeVerdict = iota
	typeVerified
	typeExcluded
)

// localParameterType checks an inferred edge, not its name-based resolution.
// Missing evidence is inconclusive; only positive disproof can be discarded.
func localParameterType(param, owner, target *graph.Node) parameterTypeVerdict {
	if param == nil || owner == nil || target == nil || target.Name == "" ||
		(target.Kind != graph.KindType && target.Kind != graph.KindInterface) ||
		param.FilePath == "" || param.FilePath != owner.FilePath || param.RepoPrefix != owner.RepoPrefix {
		return typeUncertain
	}
	raw, _ := param.Meta["type"].(string)
	if raw == "" {
		return typeUncertain
	}
	sameFile := owner.FilePath == target.FilePath && owner.RepoPrefix == target.RepoPrefix
	// A shadowing generic rules out even a cross-file homonym. A direct
	// qualified import only rules out this file's own declaration. Embedded
	// TypeScript may disprove a binding without ever verifying one.
	value, present := param.Meta[graph.MetaParamTypeRefs]
	refs, _ := value.(map[string]any)
	if local, ok := refs[target.Name].(bool); ok && !local {
		if sameFile || !strings.HasSuffix(raw, "."+target.Name) {
			return typeExcluded
		}
		return typeUncertain
	}
	switch param.Language {
	case "go":
		if raw != target.Name {
			return typeUncertain
		}
		if imp, ok := param.Meta[graph.MetaParamTypeImport].(string); ok {
			if imp == "" {
				return typeUncertain
			}
			if sameFile {
				return typeExcluded
			}
			// An import cannot refer to this package, but a generator or
			// external test can import the package in its own directory.
			pkg, _ := param.Meta[graph.MetaGoPackage].(string)
			if pkg != "" && target.Meta[graph.MetaGoPackage] == pkg && target.Language == "go" &&
				target.FilePath != "" && owner.RepoPrefix == target.RepoPrefix &&
				path.Dir(owner.FilePath) == path.Dir(target.FilePath) {
				return typeExcluded
			}
			return typeUncertain
		}
		if owner.HasTypeParam(raw) {
			return typeExcluded
		}
		// The normalized name alone is never evidence of a local binding.
		return typeUncertain
	case "csharp":
		if names, _ := owner.Meta["method_type_params"].(string); raw == target.Name && names != "" {
			for name := range strings.SplitSeq(names, ",") {
				if name == raw {
					return typeExcluded
				}
			}
		}
		return typeUncertain
	case "java":
		// A nested class can legitimately be referenced as Outer.User;
		// disprove a qualifier only for a known top-level declaration.
		if target.Meta[graph.MetaFileScopeType] == true {
			if qualifier, ok := strings.CutSuffix(raw, "."+target.Name); ok && qualifier != "" &&
				!strings.ContainsAny(qualifier, " \t\r\n") && qualifier != target.Meta["scope_pkg"] {
				return typeExcluded
			}
		}
	case "typescript", "tsx", "python":
	case "rust":
		if ref, ok := strings.CutPrefix(raw, "&"); ok {
			raw = strings.TrimPrefix(strings.TrimSpace(ref), "mut ")
		}
		ownerMod, _ := owner.Meta["scope_mod"].(string)
		targetMod, _ := target.Meta["scope_mod"].(string)
		if ownerMod != targetMod {
			return typeUncertain
		}
	default:
		return typeUncertain
	}
	if raw == target.Name && owner.HasTypeParam(target.Name) {
		return typeExcluded
	}
	if !sameFile {
		return typeUncertain
	}
	if present {
		if refs[target.Name] != true {
			return typeUncertain
		}
		if owner.HasTypeParam(target.Name) {
			return typeExcluded
		}
		return typeVerified
	}
	// Older TypeScript, Python and Rust graphs retain simple annotations.
	if param.Language != "java" && raw == target.Name {
		return typeVerified
	}
	return typeUncertain
}
