package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// receiverTypeOf returns the name of the type that a call's receiver has, or ""
// if it isn't known. stdlib says that the standard library made the receiver, so
// that no type of the repository is meant (goStdlibReceiver).
func (r *Resolver) receiverTypeOf(e *graph.Edge) (name string, stdlib bool) {
	if constructed := r.goConstructedType(e); constructed != "" {
		return constructed, false
	}
	return edgeReceiverType(e), goStdlibReceiver(e)
}

// goConstructedType returns the type that the constructor behind a Go call's
// receiver returns. The extractor can only guess it from the name, and
// `NewCrossRepo()` may return a *CrossRepoResolver. It returns "" when the
// constructor isn't in the repository, or when several that match disagree.
func (r *Resolver) goConstructedType(e *graph.Edge) string {
	ctor, _ := e.Meta["receiver_ctor"].(string)
	if ctor == "" {
		return ""
	}
	name := ctor[strings.LastIndex(ctor, ".")+1:]
	callerDir := r.dirFor(e.FilePath)
	constructed := ""
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e) {
		if n.Kind != graph.KindFunction {
			continue
		}
		dir := r.dirFor(n.FilePath)
		visible := dir == callerDir
		if name != ctor && !visible {
			_, visible = r.reachableDirsByFile[e.FilePath][dir]
		}
		if !visible {
			continue
		}
		result := r.goFirstResultType(n.ID)
		if result == "" || (constructed != "" && constructed != result) {
			return ""
		}
		constructed = result
	}
	return constructed
}

// goStdlibReceiver reports whether a constructor of the standard library made the
// receiver of a Go call. A type of the repository that has the guessed name is
// another one then: `time.NewTimer()` returns no Timer of ours.
func goStdlibReceiver(e *graph.Edge) bool {
	importPath, _ := e.Meta["receiver_ctor_import"].(string)
	return isGoStdlibImport(importPath)
}

// goFirstResultType returns the name of the first type that a Go function returns.
func (r *Resolver) goFirstResultType(functionID string) string {
	for _, edge := range r.graph.GetOutEdges(functionID) {
		if edge == nil || edge.Kind != graph.EdgeReturns {
			continue
		}
		if position, ok := metaIntValue(edge.Meta["position"]); !ok || position != 0 {
			continue
		}
		if name := graph.UnresolvedName(edge.To); name != "" {
			return name[strings.LastIndex(name, ".")+1:]
		}
		if n := r.cachedGetNode(edge.To); n != nil {
			return n.Name
		}
	}
	return ""
}
