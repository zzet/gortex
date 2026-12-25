package resolver

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A pass that has too many waiting references looks only at those that outlive that. A
// file with a much used type often has so many: most wait for the names of its methods,
// which other types have too. The name of a type mostly belongs to one type, so its uses
// can be told apart. Without a look at them, all of them would stay open when the file
// comes back or the type moves to a new one.

// newType is a type that a save has newly declared, with the keys under which the
// references wait that name it. A call on a value waits under another key.
type newType struct {
	name, repo string
	keys       []string
}

// newTypesOf returns the types that the files of a pass declare now and, as before says,
// did not declare until the save. If before has nothing about a file, it returns none.
func newTypesOf(paths []string, nodesByFile map[string][]*graph.Node, before map[string]DeclarationSurface) []newType {
	var types []newType
	for _, path := range paths {
		surface, known := before[path]
		if !known {
			continue
		}
		for _, n := range nodesByFile[path] {
			if !declaresType(n) {
				continue
			}
			keys := slices.DeleteFunc(graph.UnresolvedNameCandidateIDs(n), func(key string) bool {
				_, declared := surface[key]
				return declared || strings.Contains(key, graph.UnresolvedMarker+"*.")
			})
			if len(keys) > 0 {
				types = append(types, newType{name: n.Name, repo: n.RepoPrefix, keys: keys})
			}
		}
	}
	return types
}

// declaresType reports whether n is a type that a file declares. The node that stands for
// an annotation in all the files that use it, such as @property, is none.
func declaresType(n *graph.Node) bool {
	return n != nil && n.Name != "" && isTypeNodeKind(n.Kind) && n.Meta["synthetic"] != true
}

// addUsesOfNewTypes adds to admitted the references of rows that name one of types, the
// rarest name first. The limit of a pass holds for them alone; over are the types beyond
// it. If the repository has another type of the name, the references stay open, because
// they do not say which one they mean.
func addUsesOfNewTypes(g graph.Store, admitted, rows map[string][]*graph.Edge, types []newType) (over []string) {
	uses := func(t newType) (n int) {
		for _, key := range t.keys {
			n += len(rows[key])
		}
		return n
	}
	types = slices.DeleteFunc(slices.Clone(types), func(t newType) bool { return uses(t) == 0 })
	slices.SortFunc(types, func(a, b newType) int {
		return cmp.Or(uses(a)-uses(b), strings.Compare(a.name, b.name), strings.Compare(a.repo, b.repo))
	})
	left := graph.MaxIncomingSourceCandidateRows
	for _, t := range types {
		same := 0
		for _, n := range g.FindNodesByNameInRepo(t.name, t.repo) {
			if declaresType(n) {
				same++
			}
		}
		if same != 1 {
			continue
		}
		if left -= uses(t); left < 0 {
			over = append(over, t.name)
			continue
		}
		for _, key := range t.keys {
			if len(rows[key]) > 0 {
				admitted[key] = rows[key]
			}
		}
	}
	return over
}
