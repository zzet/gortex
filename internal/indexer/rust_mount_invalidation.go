package indexer

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// rustMountChange is one module whose mount evidence differs between the
// prior and fresh extractions of a changed file. paths are the candidate
// target files from both sides' declarations.
type rustMountChange struct {
	module string
	paths  []string
}

// rustMountDecl is the mount evidence one declaration carries. It is a
// plain comparable tuple: node identity is never evidence of change.
type rustMountDecl struct {
	literal         string
	visibility      string
	declarationOnly bool
	blocked         bool
}

func rustMountDeclsByKey(nodes []*graph.Node) (map[string]map[rustMountDecl]struct{}, map[string][]string) {
	tuples := make(map[string]map[rustMountDecl]struct{})
	paths := make(map[string][]string)
	for _, n := range nodes {
		if n == nil || n.Kind != graph.KindPackage || n.Language != "rust" || n.Meta["type_flavor"] != "module" || n.Meta["rust_block_local"] == true {
			continue
		}
		scope, _ := n.Meta["scope_mod"].(string)
		literal, _ := n.Meta["rust_module_path"].(string)
		visibility, _ := n.Meta["rust_visibility_scope"].(string)
		if visibility == "" {
			visibility, _ = n.Meta["visibility"].(string)
		}
		key := scope + "\x00" + n.Name
		set := tuples[key]
		if set == nil {
			set = make(map[rustMountDecl]struct{})
			tuples[key] = set
		}
		set[rustMountDecl{literal: literal, visibility: visibility, declarationOnly: n.Meta["declaration_only"] == true, blocked: n.Meta["rust_mount_blocked"] == true}] = struct{}{}
		paths[key] = append(paths[key], rustMountTargetCandidates(n, scope)...)
	}
	return tuples, paths
}

// rustMountChangesBetween diffs the module declarations of one file. A
// key whose tuple set differs on either side — retargeted, added
// (absent→mounted), removed, or a collision collapsing to one — is a
// change; lookups cover both sides' target files.
func rustMountChangesBetween(prior, fresh []*graph.Node) []rustMountChange {
	priorTuples, priorPaths := rustMountDeclsByKey(prior)
	freshTuples, freshPaths := rustMountDeclsByKey(fresh)
	if len(priorTuples) == 0 && len(freshTuples) == 0 {
		return nil
	}
	keys := make(map[string]struct{}, len(priorTuples)+len(freshTuples))
	for k := range priorTuples {
		keys[k] = struct{}{}
	}
	for k := range freshTuples {
		keys[k] = struct{}{}
	}
	var changes []rustMountChange
	for key := range keys {
		if maps.Equal(priorTuples[key], freshTuples[key]) {
			continue
		}
		scope, name, _ := strings.Cut(key, "\x00")
		module := name
		if scope != "" {
			module = scope + "::" + name
		}
		paths := appendUniqueSorted(nil, append(slices.Clone(priorPaths[key]), freshPaths[key]...)...)
		changes = append(changes, rustMountChange{module: module, paths: paths})
	}
	slices.SortFunc(changes, func(a, b rustMountChange) int { return strings.Compare(a.module, b.module) })
	return changes
}

// rustMountTargetCandidates resolves a declaration to the file(s) it may
// mount. Both directory readings are offered (the declaring file's
// directory and its own stem); candidates with no nodes in the graph
// simply contribute no in-edges.
func rustMountTargetCandidates(decl *graph.Node, scope string) []string {
	file := decl.FilePath
	dirs := []string{path.Dir(file)}
	if strings.HasSuffix(file, ".rs") {
		dirs = append(dirs, strings.TrimSuffix(file, ".rs"))
	}
	literal, _ := decl.Meta["rust_module_path"].(string)
	var out []string
	seen := make(map[string]struct{})
	for _, dir := range dirs {
		base := dir
		if scope != "" {
			base = path.Join(base, strings.ReplaceAll(scope, "::", "/"))
		}
		var candidates []string
		if literal != "" {
			candidates = []string{path.Join(base, literal)}
		} else {
			stem := path.Join(base, decl.Name)
			candidates = []string{stem + ".rs", path.Join(stem, "mod.rs")}
		}
		for _, c := range candidates {
			if _, ok := seen[c]; !ok {
				seen[c] = struct{}{}
				out = append(out, c)
			}
		}
	}
	return out
}

// rustPathThroughModule reports whether a written path passes through
// module (scope-qualified): its segments appear contiguously with at
// least one segment (a submodule or the leaf) after them, under any
// crate/self/super head. Descendant calls (`crate::api::handlers::list`
// through a retargeted `api`) match here.
func rustPathThroughModule(written, module string) bool {
	segs := strings.Split(written, "::")
	modSegs := strings.Split(module, "::")
	for i := 0; i+len(modSegs) < len(segs); i++ {
		matched := true
		for j, seg := range modSegs {
			if segs[i+j] != seg {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// rustMountDescendantFiles walks the module declarations actually
// present in the graph from roots to every descendant mount file.
// Reachability is bounded by the visited set; no directory scan occurs.
func rustMountDescendantFiles(g graph.Reader, roots []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(roots))
	queue := append([]string(nil), roots...)
	for len(queue) > 0 {
		file := queue[0]
		queue = queue[1:]
		if file == "" {
			continue
		}
		if _, ok := seen[file]; ok {
			continue
		}
		seen[file] = struct{}{}
		out = append(out, file)
		for _, n := range g.GetFileNodes(file) {
			if n == nil || n.Kind != graph.KindPackage || n.Language != "rust" || n.Meta["type_flavor"] != "module" || n.Meta["rust_block_local"] == true {
				continue
			}
			scope, _ := n.Meta["scope_mod"].(string)
			for _, cand := range rustMountTargetCandidates(n, scope) {
				if _, dup := seen[cand]; dup {
					continue
				}
				if g.GetNode(cand) != nil {
					queue = append(queue, cand)
				}
			}
		}
	}
	return out
}

// parkRustMountLinks parks the qualified type links and calls in
// other files bound through a changed mount's old or new target files,
// and returns the files to re-resolve (the caller's rebindParkedCalls):
// bound links by those targets' in-edges, and still-open links a mount
// change just made resolvable by the stub keys their type and function
// names own. Links in the changed file itself are fresh from its
// re-parse and resolve with it, never parked.
func (idx *Indexer) parkRustMountLinks(graphPath string, prior, fresh []*graph.Node, batch *reparsePendingEnrichmentBatch) []string {
	if !strings.HasSuffix(graphPath, ".rs") {
		return nil
	}
	changes := rustMountChangesBetween(prior, fresh)
	if len(changes) == 0 {
		return nil
	}
	byID := make(map[string]*graph.Node)
	var ids []string
	var stubIDs []string
	stubSeen := make(map[string]struct{})
	addStub := func(id string) {
		if _, ok := stubSeen[id]; !ok {
			stubSeen[id] = struct{}{}
			stubIDs = append(stubIDs, id)
		}
	}
	for _, change := range changes {
		for _, p := range rustMountDescendantFiles(idx.graph, change.paths) {
			for _, n := range idx.graph.GetFileNodes(p) {
				if n == nil || byID[n.ID] != nil {
					continue
				}
				if n.Kind != graph.KindType && n.Kind != graph.KindInterface && n.Kind != graph.KindFunction {
					continue
				}
				byID[n.ID] = n
				ids = append(ids, n.ID)
				for _, sid := range graph.UnresolvedNameCandidateIDs(n) {
					addStub(sid)
				}
				if n.Kind == graph.KindFunction {
					continue
				}
				// Same-line references to namesakes park under their full path.
				prefix := n.RepoPrefix
				if prefix == "" {
					prefix = graph.RepoPrefixOfID(n.ID)
				}
				for _, form := range []string{"crate::" + change.module + "::" + n.Name, change.module + "::" + n.Name} {
					addStub(graph.UnresolvedMarker + form)
					if prefix != "" {
						addStub(prefix + "::" + graph.UnresolvedMarker + form)
					}
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	kinds := []graph.EdgeKind{graph.EdgeTypedAs, graph.EdgeReturns, graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeCalls}
	aliasesByFile := make(map[string]map[string][]string)
	through := func(e *graph.Edge) bool {
		written, _ := e.Meta["rust_type_path"].(string)
		if written == "" {
			written, _ = e.Meta["rust_path"].(string)
		}
		if written == "" {
			return false
		}
		for _, change := range changes {
			if rustPathThroughModule(written, change.module) {
				return true
			}
		}
		// `use crate::model as m; m::f()` writes the alias head, which
		// the call walk follows to the same mount.
		head, tail, qualified := strings.Cut(written, "::")
		if !qualified || head == "crate" || head == "self" || head == "super" {
			return false
		}
		aliases, ok := aliasesByFile[e.FilePath]
		if !ok {
			aliases = resolver.RustModuleAliasPaths(idx.graph, e.FilePath)
			aliasesByFile[e.FilePath] = aliases
		}
		for _, source := range aliases[head] {
			for _, change := range changes {
				if rustPathThroughModule(source+"::"+tail, change.module) {
					return true
				}
			}
		}
		return false
	}
	var moves []graph.EdgeReindex
	parked := make(map[*graph.Edge]struct{})
	affected := make(map[string]struct{})
	for id, edges := range graph.InEdgesByNodeIDsOfKinds(idx.graph, ids, kinds) {
		for _, e := range edges {
			if e == nil || e.FilePath == graphPath || graph.IsUnresolvedTarget(e.To) {
				continue
			}
			if _, dup := parked[e]; dup {
				continue
			}
			if !through(e) {
				continue
			}
			parked[e] = struct{}{}
			moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
			if e.Kind == graph.EdgeCalls {
				// A remembered former target must not win over the
				// path the mount now denotes when the call is revisited.
				graph.ClearReplacedTarget(e)
			}
			e.To = graph.UnresolvedMarker + byID[id].Name
			affected[e.FilePath] = struct{}{}
		}
	}
	// Open links a mount change just made resolvable: no declaration in
	// the target files changed (competing mounts became one, a module was
	// added, a path now names an existing file), so revisit their files
	// by the stub keys their type and function names own.
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(idx.graph, stubIDs, kinds) {
		for _, e := range edges {
			if e == nil || e.FilePath == graphPath || !graph.IsUnresolvedTarget(e.To) ||
				idx.repoPrefix != "" && !strings.HasPrefix(e.FilePath, idx.repoPrefix+"/") {
				continue
			}
			if !through(e) {
				continue
			}
			affected[e.FilePath] = struct{}{}
			if e.Kind == graph.EdgeCalls && graph.LastLink(e).ID != "" {
				graph.ClearReplacedTarget(e)
				moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
			}
		}
	}
	if len(moves) > 0 {
		batch.recordDropped(idx.applyParkingReindexes(moves))
	}
	if len(affected) == 0 {
		return nil
	}
	files := make([]string, 0, len(affected))
	for f := range affected {
		files = append(files, f)
	}
	slices.Sort(files)
	return files
}
