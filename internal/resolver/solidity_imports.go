package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func isSolidityImport(e *graph.Edge) bool {
	return e != nil && strings.HasSuffix(e.FilePath, ".sol")
}

// resolveSolidityImport resolves a Solidity relative (`./`, `../`) or
// repository-root `.sol` import path to its in-repo file node ID.
func (r *Resolver) resolveSolidityImport(from, repo, spec string) string {
	spec = strings.ReplaceAll(strings.TrimSpace(spec), "\\", "/")
	if spec == "" || path.IsAbs(spec) || (len(spec) > 1 && spec[1] == ':') {
		return ""
	}
	prefix := ""
	if repo != "" {
		prefix = repo + "/"
	}
	var candidate string
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
		file := strings.TrimPrefix(from, prefix)
		candidate = path.Join(path.Dir(file), spec)
	} else if strings.HasSuffix(spec, ".sol") {
		candidate = path.Clean(spec)
	} else {
		return ""
	}
	if candidate == "" || candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") {
		return ""
	}
	targetID := prefix + candidate
	if n := r.cachedGetNode(targetID); n != nil && n.Kind == graph.KindFile {
		return n.ID
	}
	return ""
}

// solidityImportedCallee resolves a bare Solidity call or modifier use to a
// callable declared in a file imported directly or transitively by e.FilePath.
// Nearest import hop wins; distinct declarations at the same hop stay unresolved.
func (r *Resolver) solidityImportedCallee(e *graph.Edge, candidates []*graph.Node) *graph.Node {
	if e == nil || !strings.HasSuffix(e.FilePath, ".sol") || len(candidates) == 0 {
		return nil
	}
	byFile := make(map[string][]*graph.Node, len(candidates))
	for _, c := range candidates {
		if (c.Kind == graph.KindFunction || c.Kind == graph.KindMethod) && c.FilePath != "" {
			byFile[c.FilePath] = append(byFile[c.FilePath], c)
		}
	}
	if len(byFile) == 0 {
		return nil
	}
	repo := r.callerRepoPrefix(e)
	visited := map[string]struct{}{e.FilePath: {}}
	frontier := []string{e.FilePath}
	for len(frontier) > 0 {
		var next []string
		var pick *graph.Node
		ambiguous := false
		for _, cur := range frontier {
			for _, imp := range r.callerOutEdges(cur) {
				if imp == nil || imp.Kind != graph.EdgeImports {
					continue
				}
				target := imp.To
				if raw := graph.UnresolvedName(target); strings.HasPrefix(raw, "import::") {
					target = r.resolveSolidityImport(cur, repo, strings.TrimPrefix(raw, "import::"))
				}
				if target == "" || importClosureSkipsTarget(target) {
					continue
				}
				if _, seen := visited[target]; seen {
					continue
				}
				visited[target] = struct{}{}
				if hits := byFile[target]; len(hits) > 0 {
					if len(hits) > 1 || (pick != nil && pick.ID != hits[0].ID) {
						ambiguous = true
					} else {
						pick = hits[0]
					}
				}
				if strings.HasSuffix(target, ".sol") {
					next = append(next, target)
				}
			}
		}
		if ambiguous {
			return nil
		}
		if pick != nil {
			return pick
		}
		frontier = next
	}
	return nil
}
