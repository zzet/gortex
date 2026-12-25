package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const pythonRelativeImport = "pyrel::"

// pythonStemFiles are the files a relative import's stem can mean, in the order
// resolveRelativeImports tries them.
func pythonStemFiles(stem string) [2]string {
	return [2]string{stem + ".py", stem + "/__init__.py"}
}

// addPythonStemFiles adds the files that e, if it is a relative import, can mean
// to a batch of node IDs.
func addPythonStemFiles(ids map[string]struct{}, e *graph.Edge) {
	if stem, ok := strings.CutPrefix(graph.UnresolvedName(e.To), pythonRelativeImport); ok {
		for _, id := range pythonStemFiles(stem) {
			ids[id] = struct{}{}
		}
	}
}

// resolvePythonRelativeImport lands a relative import on the file of its stem,
// which carries the repository prefix. A miss names the module without it, as
// the module attribution reads its package from the first segment.
func (r *Resolver) resolvePythonRelativeImport(e *graph.Edge, stem string, stats *ResolveStats) {
	for _, id := range pythonStemFiles(stem) {
		if n := r.cachedGetNode(id); n != nil && n.Kind == graph.KindFile {
			e.To = n.ID
			e.Origin = graph.OriginASTResolved
			stats.Resolved++
			return
		}
	}
	e.To = r.pythonRelativeMiss(e, stem)
	stats.External++
}

func (r *Resolver) pythonRelativeMiss(e *graph.Edge, stem string) string {
	if prefix := r.callerRepoPrefix(e); prefix != "" {
		stem = strings.TrimPrefix(stem, prefix+"/")
	}
	return "external::" + stem
}
