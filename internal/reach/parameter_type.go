package reach

import (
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
	// Older graphs retain the original simple annotations in these languages.
	// Go's stored Request, in contrast, could have been *http.Request.
	switch param.Language {
	case "typescript", "tsx", "python", "java":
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
	if owner.FilePath != target.FilePath || owner.RepoPrefix != target.RepoPrefix {
		return typeUncertain
	}
	if value, present := param.Meta[graph.MetaParamTypeRefs]; present {
		refs, _ := value.(map[string]any)
		local, ok := refs[target.Name].(bool)
		if !ok {
			return typeUncertain
		}
		if !local || owner.HasTypeParam(target.Name) {
			return typeExcluded
		}
		return typeVerified
	}
	if param.Language != "java" && raw == target.Name {
		return typeVerified
	}
	return typeUncertain
}
