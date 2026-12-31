package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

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

// goReceiverImport returns the import path of the package that the receiver of a
// Go call is from: that of the parameter's type, or of the constructor that made it.
func goReceiverImport(e *graph.Edge) string {
	if declared, _ := e.Meta["receiver_import"].(string); declared != "" {
		return declared
	}
	made, _ := e.Meta["receiver_ctor_import"].(string)
	return made
}

// goStdlibReceiver reports whether the receiver of a Go call is from the standard
// library. A type of the repository that has the same name is another one then:
// neither `t *time.Timer` nor `time.NewTimer()` is a Timer of ours.
func goStdlibReceiver(e *graph.Edge) bool {
	return isGoStdlibImport(goReceiverImport(e))
}

// goOutsideRepo reports whether importPath is of the standard library and none of
// the candidates is in that package, as one can be in the sources of Go itself.
func (r *Resolver) goOutsideRepo(e *graph.Edge, importPath string, candidates []*graph.Node) bool {
	if !isGoStdlibImport(importPath) {
		return false
	}
	repo := r.callerRepoPrefix(e)
	return !slices.ContainsFunc(candidates, func(c *graph.Node) bool {
		return goFolderHolds(r.dirFor(c.FilePath), repo, r.goModules[repo], importPath)
	})
}

// goParamImport returns the import path of the type that e links a Go parameter to.
func (r *Resolver) goParamImport(e *graph.Edge) string {
	if e.Kind != graph.EdgeTypedAs || !strings.HasSuffix(e.FilePath, ".go") {
		return ""
	}
	param := r.cachedGetNode(e.From)
	if param == nil {
		return ""
	}
	importPath, _ := param.Meta[graph.MetaParamTypeImport].(string)
	return importPath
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
