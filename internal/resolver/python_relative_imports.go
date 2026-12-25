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
	if prefix := r.callerRepoPrefix(e); prefix != "" {
		stem = strings.TrimPrefix(stem, prefix+"/")
	}
	e.To = "external::" + stem
	stats.External++
}
