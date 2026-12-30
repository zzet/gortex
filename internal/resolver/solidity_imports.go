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
	if n := r.requireGetNode(targetID); n != nil && n.Kind == graph.KindFile {
		return n.ID
	}
	return ""
}

// resolveSolidityExternalImport resolves a stored `external::<path>` import
// edge target from a `.sol` file to its in-repo file node ID when that file
// now exists in the graph (e.g. upgraded stores or files added after an
// importer was first indexed).
func (r *Resolver) resolveSolidityExternalImport(from, to string) string {
	if !strings.HasSuffix(from, ".sol") {
		return ""
	}
	ext, ok := strings.CutPrefix(to, "external::")
	if !ok {
		return ""
	}
	repo := ""
	if n := r.requireGetNode(from); n != nil {
		repo = n.RepoPrefix
	}
	return r.resolveSolidityImport(from, repo, ext)
}

func (r *Resolver) resolveSolidityImportTarget(fromFile, repo, target string) string {
	if target == "" {
		return ""
	}
	if strings.HasSuffix(fromFile, ".sol") {
		if raw := graph.UnresolvedName(target); strings.HasPrefix(raw, "import::") {
			target = r.resolveSolidityImport(fromFile, repo, strings.TrimPrefix(raw, "import::"))
		} else if ext, ok := strings.CutPrefix(target, "external::"); ok {
			target = r.resolveSolidityImport(fromFile, repo, ext)
		}
	}
	if target == "" || importClosureSkipsTarget(target) {
		return ""
	}
	return target
}

// solidityImportHops computes and caches the shortest import hop distance from
// callerFile to every transitively imported file once per caller `.sol` file
// per resolver pass.
func (r *Resolver) solidityImportHops(callerFile, repo string) map[string]int {
	imports := r.callerEvidence(callerFile)
	imports.solHopsOnce.Do(func() {
		visited := map[string]struct{}{callerFile: {}}
		frontier := []string{callerFile}
		var hops map[string]int
		for depth := 1; len(frontier) > 0; depth++ {
			var next []string
			for _, cur := range frontier {
				for _, imp := range r.callerOutEdges(cur) {
					if imp == nil || imp.Kind != graph.EdgeImports {
						continue
					}
					target := r.resolveSolidityImportTarget(cur, repo, imp.To)
					if target == "" {
						continue
					}
					if _, seen := visited[target]; seen {
						continue
					}
					visited[target] = struct{}{}
					if hops == nil {
						hops = make(map[string]int)
					}
					hops[target] = depth
					if strings.HasSuffix(target, ".sol") {
						next = append(next, target)
					}
				}
			}
			frontier = next
		}
		imports.solHops = hops
	})
	return imports.solHops
}

// solidityImportedCallee resolves a bare Solidity call or modifier use to a
// callable declared in a file imported directly or transitively by e.FilePath.
// Nearest import hop wins; distinct declarations at the same hop stay unresolved.
func (r *Resolver) solidityImportedCallee(e *graph.Edge, candidates []*graph.Node) *graph.Node {
	if e == nil || !strings.HasSuffix(e.FilePath, ".sol") || len(candidates) == 0 {
		return nil
	}
	hops := r.solidityImportHops(e.FilePath, r.callerRepoPrefix(e))
	if len(hops) == 0 {
		return nil
	}
	var pick *graph.Node
	bestHop := 0
	ambiguous := false
	for _, c := range candidates {
		if (c.Kind != graph.KindFunction && c.Kind != graph.KindMethod) || c.FilePath == "" {
			continue
		}
		d, ok := hops[c.FilePath]
		if !ok {
			continue
		}
		if pick == nil || d < bestHop {
			pick = c
			bestHop = d
			ambiguous = false
		} else if d == bestHop && c.ID != pick.ID {
			ambiguous = true
		}
	}
	if ambiguous {
		return nil
	}
	return pick
}
