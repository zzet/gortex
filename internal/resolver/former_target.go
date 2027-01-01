package resolver

import (
	"fmt"
	"hash/fnv"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A reference whose target goes away with a save stays open or goes elsewhere, and what
// it waits under says less than its source: the bare name, without a path or a
// receiver. The save that brings the target back can tell that it is the same one, so
// an open reference goes back to it, whatever the rules for a name would choose.

// TargetMarks notes on the references that a save parks what their targets in one
// file were like, if the save removes their IDs or gives them to another declaration. It is
// the one place that decides which references remember their target: those of all languages.
type TargetMarks struct {
	nodes, fresh []*graph.Node
	marks        map[string]string
	symbols      map[string]string // by mark, the fresh IDs without the file
}

// NewTargetMarks returns the TargetMarks for a file that had these nodes and has the fresh
// ones now. Those may lack the name of their repository.
func NewTargetMarks(nodes, fresh []*graph.Node) *TargetMarks {
	return &TargetMarks{nodes: nodes, fresh: fresh}
}

// Note marks e, which the save has just parked and which had this target.
func (m *TargetMarks) Note(e *graph.Edge, target *graph.Node) {
	graph.MarkRestub(e, m.mark(target), target.FilePath)
}

// Shifted reports whether target is still in its file, but with another ID. The one it had
// may belong to another overload now: lines inserted above can do that.
func (m *TargetMarks) Shifted(target *graph.Node) bool {
	if m.symbols == nil {
		m.symbols = make(map[string]string)
		for id, mark := range declarationMarks(m.fresh) {
			m.symbols[mark] = symbolOf(id)
		}
	}
	symbol, there := m.symbols[m.mark(target)]
	return there && symbol != symbolOf(target.ID)
}

func (m *TargetMarks) mark(target *graph.Node) string {
	if m.marks == nil {
		m.marks = declarationMarks(m.nodes)
	}
	return m.marks[target.ID]
}

// declarationMarks returns a checksum for each declaration among the nodes of a file, by
// its ID: of the ID without the file, kind, module, signature, visibility and parameters
// of it and of all the others with its name. An ID does not say enough, because the first
// of some overloads has the plain ID, whichever it is, and the others have their lines. The
// line is left out, since it changes with every line inserted above, unless nothing else
// tells two apart.
func declarationMarks(nodes []*graph.Node) map[string]string {
	params := make(map[string][]string)
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindParam {
			owner, name, _ := strings.Cut(n.ID, "#param:")
			params[owner] = append(params[owner], fmt.Sprint(name, "\t", n.Meta["type"]))
		}
	}
	declared := make(map[string][]*graph.Node)
	for _, n := range nodes {
		if n != nil && n.Name != "" && n.Kind != graph.KindParam && graph.IsReferenceableSymbol(n.Kind) {
			declared[n.Name] = append(declared[n.Name], n)
		}
	}
	marks := make(map[string]string, len(nodes))
	for _, same := range declared {
		texts := make([]string, len(same))
		for _, id := range []func(string) string{idWithoutLine, func(id string) string { return id }} {
			for i, n := range same {
				slices.Sort(params[n.ID])
				texts[i] = fmt.Sprint(id(symbolOf(n.ID)), "\t", n.Kind, "\t", n.Meta["scope_mod"], "\t", n.Meta["signature"], "\t", n.Meta["visibility"], "\t", params[n.ID])
			}
			all := slices.Sorted(slices.Values(texts))
			for i, n := range same {
				sum := fnv.New64a()
				sum.Write([]byte(texts[i] + "\n" + strings.Join(all, "\n")))
				marks[n.ID] = strconv.FormatUint(sum.Sum64(), 36)
			}
			if len(slices.Compact(all)) == len(same) {
				break
			}
		}
	}
	return marks
}

// symbolOf returns the ID of a declaration without its file.
func symbolOf(id string) string {
	_, symbol, _ := strings.Cut(id, "::")
	return symbol
}

// idWithoutLine returns the ID of a declaration without the line that tells it from
// another one of its name.
func idWithoutLine(id string) string {
	i := strings.LastIndex(id, "_L")
	if i < 0 || strings.Trim(id[i+2:], "0123456789") != "" {
		return id
	}
	return id[:i]
}

// linkFormerTarget links e to a target that went away with an earlier save, if that is
// back and is still the same. The link gets the origin it had, also a weaker one than a
// rule would give it now: a guess is still a guess.
func (r *Resolver) linkFormerTarget(e *graph.Edge, stats *ResolveStats) bool {
	former := graph.FormerTargets(e)
	if len(former) == 0 {
		return false
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil {
		return false
	}
	named := r.cachedFindNodesByNameInRepoForEdge(selectorCallName(e.To), caller.RepoPrefix, e)
	for _, link := range former {
		id := idWithoutLine(link.ID)
		i := slices.IndexFunc(named, func(n *graph.Node) bool {
			return n != nil && (n.ID == link.ID || link.Mark != "" && idWithoutLine(n.ID) == id) && r.declarationMark(n) == link.Mark
		})
		if i >= 0 {
			link.ID = named[i].ID // with another line in it, maybe
			graph.RegainTarget(e, link)
			stats.Resolved++
			return true
		}
	}
	return false
}

// declarationMark returns the mark of n, as its file is now.
func (r *Resolver) declarationMark(n *graph.Node) string {
	r.targetMarksMu.Lock()
	defer r.targetMarksMu.Unlock()
	marks, read := r.targetMarks[n.FilePath]
	if !read {
		if r.targetMarks == nil {
			r.targetMarks = make(map[string]map[string]string)
		}
		marks = declarationMarks(r.graph.GetFileNodes(n.FilePath))
		r.targetMarks[n.FilePath] = marks
	}
	return marks[n.ID]
}

func (r *Resolver) clearTargetMarks() {
	r.targetMarksMu.Lock()
	r.targetMarks, r.rustReexports, r.rustLibraries, r.swiftPackages = nil, nil, nil, nil
	r.targetMarksMu.Unlock()
}

// linkedByMemory reports whether a rule has linked e that uses up what e remembered of
// a target, stashed by this save or from before: linkFormerTarget, or
// followParkedRustCall. An index has judged that link, so it is no guess from the name.
func linkedByMemory(e *graph.Edge, stashed, former bool) bool {
	return (former || stashed && strings.HasSuffix(e.FilePath, ".rs")) &&
		!graph.HasRestubProvenance(e) && len(graph.FormerTargets(e)) == 0
}

// remembersAnotherMethod reports whether a Go or C# call was linked to the method of another
// type in another directory than target until a save took that away: then target is not
// the method that the call means, although it is the only one of the name or its type has
// the same one. It is if the old type is only another name for that one now, embeds it or
// inherits from it, or if it is gone, because it has moved. But where the caller names it
// with its package, it has not: its file may just be half written.
func (r *Resolver) remembersAnotherMethod(e *graph.Edge, target *graph.Node) bool {
	if target == nil || target.Language != "go" && target.Language != "csharp" {
		return false
	}
	of, dir := nodeReceiverType(target), path.Dir(target.FilePath)
	return slices.ContainsFunc(graph.FormerTargets(e), func(link graph.FormerTarget) bool {
		owner, method := strings.CutSuffix(idWithoutLine(link.ID), "."+target.Name)
		file, name, found := strings.Cut(owner, "::")
		if !found || !method || path.Dir(file) == dir {
			return false
		}
		if slices.ContainsFunc(r.graph.GetOutEdges(owner), func(up *graph.Edge) bool {
			return up.Kind == graph.EdgeComposes && strings.HasSuffix(up.To, "::"+of)
		}) || r.inheritedMethod(e, name, []*graph.Node{target}) != nil {
			return false
		}
		if old := r.cachedGetNode(owner); old != nil || name != of {
			return old == nil || name != of || old.Meta["type_flavor"] != "type_alias"
		}
		return edgeReceiverType(e) == name && r.importsFrom(e.FilePath, path.Dir(file)) && !r.importsFrom(e.FilePath, dir)
	})
}

// pythonCallOfAnotherClass reports whether a method call in Python was linked to the method of
// another class than target until a save took that away. Then the call is known to mean that one.
// That target is the only method left with the name makes it no better: a whole index leaves such a
// call open. A class that has only moved to another file keeps its name.
func pythonCallOfAnotherClass(e *graph.Edge, target *graph.Node) bool {
	return target.Kind == graph.KindMethod && target.Language == "python" &&
		slices.ContainsFunc(graph.FormerTargets(e), func(link graph.FormerTarget) bool {
			return idWithoutLine(symbolOf(link.ID)) != idWithoutLine(symbolOf(target.ID))
		})
}

// importsFrom reports whether a file imports something of this directory.
func (r *Resolver) importsFrom(file, dir string) bool {
	return slices.ContainsFunc(r.graph.GetOutEdges(file), func(up *graph.Edge) bool {
		return up.Kind == graph.EdgeImports && (up.To == dir || path.Dir(up.To) == dir)
	})
}
