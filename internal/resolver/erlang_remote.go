package resolver

import (
	"path"

	"github.com/zzet/gortex/internal/graph"
)

// erlangModule returns the module in front of an Erlang call: lists for
// lists:map(F, L), and "" for a local call and for other languages.
func erlangModule(e *graph.Edge) string {
	if e.Kind != graph.EdgeCalls {
		return ""
	}
	return scopeMetaString(e.Meta, "erlang_module")
}

// resolveErlangRemoteCall links a call like m:f() to the function f of the file
// m.erl, as Erlang requires a module to have the name of its file. Without one
// such file the call stays open: m is a library, or a variable, or two
// applications have an m. Another function called f is never a guess for it.
func (r *Resolver) resolveErlangRemoteCall(e *graph.Edge, stats *ResolveStats) {
	named := r.cachedFindNodesByNameInRepoForEdge(selectorCallName(e.To), r.callerRepoPrefix(e), e)
	target := erlangFunctionOf(erlangModule(e), named)
	if target == nil {
		stats.Unresolved++
		return
	}
	e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.95
	stats.Resolved++
}

func erlangFunctionOf(module string, named []*graph.Node) *graph.Node {
	var found *graph.Node
	for _, n := range named {
		if n.Kind != graph.KindFunction || path.Base(n.FilePath) != module+".erl" {
			continue
		}
		if found != nil {
			return nil
		}
		found = n
	}
	return found
}
