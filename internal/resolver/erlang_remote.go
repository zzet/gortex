package resolver

import (
	"path"
	"strings"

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
// m.erl, as Erlang requires a module to have the name of its file. The module is
// chosen first: without exactly one such file the call stays open, whatever
// functions the files have. m is then a library, or a variable, or two
// applications have an m. A file that calls its own module means itself.
func (r *Resolver) resolveErlangRemoteCall(e *graph.Edge, stats *ResolveStats) {
	repo := r.callerRepoPrefix(e)
	module := erlangModule(e)
	file := erlangModuleFile(module, e.FilePath, r.cachedFindNodesByNameInRepoForEdge(module, repo, e))
	if file != "" {
		name := identifierFromTarget(graph.UnresolvedName(e.To))
		for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, repo, e) {
			if n.Kind == graph.KindFunction && n.FilePath == file {
				e.To, e.Origin, e.Confidence = n.ID, graph.OriginASTResolved, 0.95
				stats.Resolved++
				return
			}
		}
	}
	stats.Unresolved++
}

// erlangModuleFile returns the file of module among the nodes that have its
// name, or "" when there is none or more than one. Every source file has such a
// node: the module itself, or a function of the same name that took its ID.
func erlangModuleFile(module, caller string, named []*graph.Node) string {
	found := ""
	for _, n := range named {
		if path.Base(n.FilePath) != module+".erl" {
			continue
		}
		if n.FilePath == caller {
			return caller
		}
		if found != "" && found != n.FilePath {
			return ""
		}
		found = n.FilePath
	}
	return found
}

// rebindErlangModulesLocked decides the calls of a module again after a save of
// one of its files. Adding or removing a file changes which file the name
// means, for every function of the module, so no lookup by function name finds
// all of those calls. Caller holds r.mu.
func (r *Resolver) rebindErlangModulesLocked(filePaths []string, stats *ResolveStats) {
	modules := make(map[string]bool)
	for _, p := range filePaths {
		if module, source := strings.CutSuffix(path.Base(p), ".erl"); source {
			modules[module] = true
		}
	}
	var batch []graph.EdgeReindex
	for module := range modules {
		named := make(map[string][]*graph.Node) // by repository
		for _, n := range r.graph.FindNodesByName(module) {
			if n.Language == "erlang" && path.Base(n.FilePath) == module+".erl" {
				named[n.RepoPrefix] = append(named[n.RepoPrefix], n)
			}
		}
		for repo, files := range named {
			batch = append(batch, r.erlangModuleMoves(module, repo, files)...)
		}
	}
	if len(batch) == 0 {
		return
	}
	if !stats.applyReindexesWithWindow(r.graph, batch, r.passReindexMaxWait) {
		stats.WriteRefused = true
		r.notePassWriteRefused()
		return
	}
	stats.boundKnown = false
	if stats.ReboundFiles == nil {
		stats.ReboundFiles = make(map[string]struct{})
	}
	for _, move := range batch {
		stats.ReboundFiles[move.Edge.FilePath] = struct{}{}
	}
}

// erlangModuleMoves moves the calls of one module in one repository to where its
// files, named by nodes, put them now.
func (r *Resolver) erlangModuleMoves(module, repo string, named []*graph.Node) []graph.EdgeReindex {
	functions := make(map[string]map[string]string) // file, then name, to ID
	names := make(map[string]string)                // target of a call to name
	for _, n := range named {
		if functions[n.FilePath] != nil {
			continue
		}
		functions[n.FilePath] = make(map[string]string)
		for _, f := range r.graph.GetFileNodes(n.FilePath) {
			if f.Kind != graph.KindFunction {
				continue
			}
			functions[n.FilePath][f.Name] = f.ID
			names[graph.ErlangRemoteStub(module, f.Name)] = f.Name
			if repo != "" {
				names[repo+"::"+graph.ErlangRemoteStub(module, f.Name)] = f.Name
			}
		}
	}
	// With one file, its linked calls are where they belong.
	if len(functions) > 1 {
		for _, byName := range functions {
			for name, id := range byName {
				names[id] = name
			}
		}
	}
	ids := make([]string, 0, len(names))
	for id := range names {
		ids = append(ids, id)
	}
	var moves []graph.EdgeReindex
	for id, edges := range r.graph.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if erlangModule(e) != module || r.callerRepoPrefix(e) != repo {
				continue
			}
			oldTo, name := e.To, names[id]
			if target := functions[erlangModuleFile(module, e.FilePath, named)][name]; target != "" {
				e.To, e.Origin, e.Confidence = target, graph.OriginASTResolved, 0.95
			} else if !graph.IsUnresolvedTarget(e.To) {
				e.To, e.Origin, e.Confidence = graph.ErlangRemoteStub(module, name), "", 0
				e.Tier, e.ConfidenceLabel = "", ""
			}
			if e.To != oldTo {
				moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: oldTo})
			}
		}
	}
	return moves
}
