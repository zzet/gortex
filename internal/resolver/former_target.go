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
// file were like, if the save removes their IDs or gives them to another kind of
// declaration. It is the one place that decides which references remember their target:
// those of all languages.
type TargetMarks struct {
	nodes  []*graph.Node
	byName map[string]string
}

// NewTargetMarks returns the TargetMarks for a file that had these nodes.
func NewTargetMarks(nodes []*graph.Node) *TargetMarks {
	return &TargetMarks{nodes: nodes}
}

// Note marks e, which the save has just parked and which had this target.
func (m *TargetMarks) Note(e *graph.Edge, target *graph.Node) {
	if m.byName == nil {
		m.byName = declarationMarks(m.nodes)
	}
	graph.MarkRestub(e, m.byName[target.Name], target.FilePath)
}

// declarationMarks returns a checksum for each name that the nodes of a file
// declare: of the IDs, kinds, modules, signatures and visibilities of its declarations
// and of the types of their parameters. An ID does not say enough, because the first of
// some overloads has the plain ID, whichever it is, and the others have their lines.
func declarationMarks(nodes []*graph.Node) map[string]string {
	lines, names := make(map[string][]string), make(map[string]string, len(nodes))
	for _, n := range nodes {
		if n != nil && n.Name != "" && n.Kind != graph.KindParam && graph.IsReferenceableSymbol(n.Kind) {
			names[n.ID] = n.Name
			lines[n.Name] = append(lines[n.Name], fmt.Sprint(n.ID, "\t", n.Kind, "\t", n.Meta["scope_mod"], "\t", n.Meta["signature"], "\t", n.Meta["visibility"]))
		}
	}
	for _, n := range nodes {
		if n == nil || n.Kind != graph.KindParam {
			continue
		}
		owner, _, _ := strings.Cut(n.ID, "#param:")
		if name := names[owner]; name != "" {
			lines[name] = append(lines[name], fmt.Sprint(n.ID, "\t", n.Meta["type"]))
		}
	}
	marks := make(map[string]string, len(lines))
	for name, of := range lines {
		slices.Sort(of)
		sum := fnv.New64a()
		sum.Write([]byte(strings.Join(of, "\n")))
		marks[name] = strconv.FormatUint(sum.Sum64(), 36)
	}
	return marks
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
		if slices.ContainsFunc(named, func(n *graph.Node) bool {
			return n != nil && n.ID == link.ID && r.declarationMark(n) == link.Mark
		}) {
			graph.RegainTarget(e, link)
			stats.Resolved++
			return true
		}
	}
	return false
}

// declarationMark returns the mark of the name of n in its file, as it is now.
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
	return marks[n.Name]
}

func (r *Resolver) clearTargetMarks() {
	r.targetMarksMu.Lock()
	r.targetMarks, r.rustReexports, r.rustLibraries = nil, nil, nil
	r.targetMarksMu.Unlock()
}

// linkedByMemory reports whether a rule has linked e that uses up what e remembered of
// a target, stashed by this save or from before: linkFormerTarget, or
// followParkedRustCall. An index has judged that link, so it is no guess from the name.
func linkedByMemory(e *graph.Edge, stashed, former bool) bool {
	return (former || stashed && strings.HasSuffix(e.FilePath, ".rs")) &&
		!graph.HasRestubProvenance(e) && len(graph.FormerTargets(e)) == 0
}

// remembersAnotherMethod reports whether a Go call was linked to the method of another
// type in another directory than target until a save took that away: then target is not
// the method that the call means, although it is the only one of the name or its type has
// the same one. It is if the old type is only another name for that one now or embeds it,
// or if it is gone, because it has moved. But where the caller names it with its package,
// it has not: its file may just be half written.
func (r *Resolver) remembersAnotherMethod(e *graph.Edge, target *graph.Node) bool {
	if target == nil || target.Language != "go" {
		return false
	}
	of, dir := nodeReceiverType(target), path.Dir(target.FilePath)
	return slices.ContainsFunc(graph.FormerTargets(e), func(link graph.FormerTarget) bool {
		owner, method := strings.CutSuffix(link.ID, "."+target.Name)
		file, name, found := strings.Cut(owner, "::")
		if !found || !method || path.Dir(file) == dir {
			return false
		}
		if slices.ContainsFunc(r.graph.GetOutEdges(owner), func(up *graph.Edge) bool {
			return up.Kind == graph.EdgeComposes && strings.HasSuffix(up.To, "::"+of)
		}) {
			return false
		}
		if old := r.cachedGetNode(owner); old != nil || name != of {
			return old == nil || name != of || old.Meta["type_flavor"] != "type_alias"
		}
		return edgeReceiverType(e) == name && r.importsFrom(e.FilePath, path.Dir(file)) && !r.importsFrom(e.FilePath, dir)
	})
}

// importsFrom reports whether a file imports something of this directory.
func (r *Resolver) importsFrom(file, dir string) bool {
	return slices.ContainsFunc(r.graph.GetOutEdges(file), func(up *graph.Edge) bool {
		return up.Kind == graph.EdgeImports && (up.To == dir || path.Dir(up.To) == dir)
	})
}
