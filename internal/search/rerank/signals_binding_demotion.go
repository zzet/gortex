package rerank

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// demoteBinding is the multiplicative factor applied to a binding
// candidate's final rerank score. Parameters, receivers and locals are
// graph nodes named after the identifier they bind, so a bare name query
// matches every one of them exactly: one function named idx brings along
// every `idx` parameter and local in the repository. The additive signals
// cannot separate them from the declaration (a binding even gains
// file-coherence from the other bindings of its file), so the whole score
// is scaled down, as for test files. Only the order changes; a binding
// still ranks wherever nothing but bindings match.
const demoteBinding = 0.5

// bindingDemotion returns demoteBinding for a parameter or local
// candidate and 1.0 otherwise. A query that spells a binding's own ID
// ("Func#param:x") is asking for the binding, so it is not demoted.
func bindingDemotion(query string, c *Candidate) float64 {
	if c == nil || c.Node == nil {
		return 1.0
	}
	switch c.Node.Kind {
	case graph.KindParam, graph.KindLocal:
		if strings.Contains(query, "#") {
			return 1.0
		}
		return demoteBinding
	}
	return 1.0
}
