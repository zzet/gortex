package indexer

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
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
}

func rustMountDeclsByKey(nodes []*graph.Node) (map[string]map[rustMountDecl]struct{}, map[string][]string) {
	tuples := make(map[string]map[rustMountDecl]struct{})
	paths := make(map[string][]string)
	for _, n := range nodes {
		if n == nil || n.Kind != graph.KindPackage || n.Language != "rust" || n.Meta["type_flavor"] != "module" {
			continue
		}
		scope, _ := n.Meta["scope_mod"].(string)
		literal, _ := n.Meta["rust_module_path"].(string)
		visibility, _ := n.Meta["visibility"].(string)
		key := scope + "\x00" + n.Name
		set := tuples[key]
		if set == nil {
			set = make(map[rustMountDecl]struct{})
			tuples[key] = set
		}
		set[rustMountDecl{literal: literal, visibility: visibility, declarationOnly: n.Meta["declaration_only"] == true}] = struct{}{}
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

// rustTypePathThroughModule reports whether a written type path denotes a
// type inside module (scope-qualified): the module segments sit directly
// before the trailing type segment, under any crate/self/super head.
func rustTypePathThroughModule(written, module string) bool {
	segs := strings.Split(written, "::")
	modSegs := strings.Split(module, "::")
	if len(segs) <= len(modSegs) {
		return false
	}
	at := len(segs) - 1 - len(modSegs)
	for i, seg := range modSegs {
		if segs[at+i] != seg {
			return false
		}
	}
	return true
}

// parkRustMountTypeLinks parks the qualified type links in other files
// bound through a changed mount's old or new target files, returning the
// files to re-resolve (the caller's rebindParkedCalls). Discovery is
// bounded to those target files' type nodes and their in-edges. Links
// in the changed file itself are fresh from its re-parse and resolve
// with it, never parked.
func (idx *Indexer) parkRustMountTypeLinks(graphPath string, prior, fresh []*graph.Node, batch *reparsePendingEnrichmentBatch) []string {
	if !strings.HasSuffix(graphPath, ".rs") {
		return nil
	}
	changes := rustMountChangesBetween(prior, fresh)
	if len(changes) == 0 {
		return nil
	}
	byID := make(map[string]*graph.Node)
	var ids []string
	for _, change := range changes {
		for _, p := range change.paths {
			for _, n := range idx.graph.GetFileNodes(p) {
				if n != nil && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) && byID[n.ID] == nil {
					byID[n.ID] = n
					ids = append(ids, n.ID)
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	kinds := []graph.EdgeKind{graph.EdgeTypedAs, graph.EdgeReturns, graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeImplements}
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
			if e.Kind == graph.EdgeImplements && e.Meta["via"] != "derive" {
				continue
			}
			written, _ := e.Meta["rust_type_path"].(string)
			if written == "" {
				continue
			}
			matched := false
			for _, change := range changes {
				if rustTypePathThroughModule(written, change.module) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			parked[e] = struct{}{}
			moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
			e.To = graph.UnresolvedMarker + byID[id].Name
			affected[e.FilePath] = struct{}{}
		}
	}
	if len(moves) == 0 {
		return nil
	}
	batch.recordDropped(idx.applyParkingReindexes(moves))
	files := make([]string, 0, len(affected))
	for f := range affected {
		files = append(files, f)
	}
	slices.Sort(files)
	return files
}
