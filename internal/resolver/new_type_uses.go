package resolver

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A pass that has too many waiting references looks only at those that outlive that. A
// file with a much used type often has so many: most wait for a few names of its methods,
// which other types have too. When the file comes back or the type moves to a new one, the
// references to what it declares newly are looked at nevertheless, except for those names.
// A call that remembers its target stays parked until that is back: a function of the same
// name in another file is no evidence that it has moved there.

// newDeclaration is a type that a save has newly declared, or the name of functions and
// methods that a file did not have, with the keys under which the references wait that
// name it. A call on a value waits under another key than the use of a type.
type newDeclaration struct {
	name, repo string
	keys       []string
	callable   bool
}

// newDeclarationsOf returns what the files of a pass declare now and, as before says, did
// not declare until the save. If before has nothing about a file, it returns none.
func newDeclarationsOf(paths []string, nodesByFile map[string][]*graph.Node, before map[string]DeclarationSurface) []newDeclaration {
	var found []newDeclaration
	seen := make(map[string]bool) // a type's name covers its constructors, a method's name all of that name
	add := func(callable bool) {
		for _, path := range paths {
			surface, known := before[path]
			if !known {
				continue
			}
			for _, n := range nodesByFile[path] {
				if n == nil || n.Name == "" || callable != (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) || !callable && !declaresType(n) {
					continue
				}
				keys := slices.DeleteFunc(graph.UnresolvedNameCandidateIDs(n), func(key string) bool {
					_, declared := surface[key]
					return declared || !callable && strings.Contains(key, graph.UnresolvedMarker+"*.")
				})
				name := n.RepoPrefix + "\x00" + n.Name
				if len(keys) > 0 && (!callable || !seen[name]) {
					found = append(found, newDeclaration{name: n.Name, repo: n.RepoPrefix, keys: keys, callable: callable})
					seen[name] = true
				}
			}
		}
	}
	add(false)
	add(true)
	return found
}

// declaresType reports whether n is a type that a file declares. The node that stands for
// an annotation in all the files that use it, such as @property, is none.
func declaresType(n *graph.Node) bool {
	return n != nil && n.Name != "" && isTypeNodeKind(n.Kind) && n.Meta["synthetic"] != true
}

// addUsesOfNew adds to admitted the references of rows that name one of declared: first
// those to types, then those to functions and methods, each the rarest name first. The
// limit of a pass holds for them alone; over are the names beyond it. If the repository has
// another type of a type's name, its uses stay open, because they do not say which one they
// mean.
func addUsesOfNew(g graph.Store, admitted, rows map[string][]*graph.Edge, declared []newDeclaration) (over []string) {
	type waiting struct {
		newDeclaration
		uses int
		rows map[string][]*graph.Edge
	}
	var names []waiting
	for _, d := range declared {
		w := waiting{newDeclaration: d, rows: make(map[string][]*graph.Edge)}
		for _, key := range d.keys {
			for _, e := range rows[key] {
				if !d.callable || graph.LastLink(e).ID == "" {
					w.rows[key] = append(w.rows[key], e)
					w.uses++
				}
			}
		}
		if w.uses > 0 {
			names = append(names, w)
		}
	}
	slices.SortFunc(names, func(a, b waiting) int {
		if a.callable != b.callable {
			if b.callable {
				return -1
			}
			return 1
		}
		return cmp.Or(a.uses-b.uses, strings.Compare(a.name, b.name), strings.Compare(a.repo, b.repo))
	})
	left := graph.MaxIncomingSourceCandidateRows
	for _, w := range names {
		if !w.callable && !onlyTypeOfName(g, w.newDeclaration) {
			continue
		}
		if w.uses > left {
			over = append(over, w.name)
			continue
		}
		left -= w.uses
		for key, uses := range w.rows {
			if w.callable {
				uses = append(slices.Clone(admitted[key]), uses...) // the others remember a target that is back
			}
			admitted[key] = uses
		}
	}
	return over
}

// onlyTypeOfName reports whether the repository of d has no other type of its name.
func onlyTypeOfName(g graph.Store, d newDeclaration) bool {
	same := 0
	for _, n := range g.FindNodesByNameInRepo(d.name, d.repo) {
		if declaresType(n) {
			same++
		}
	}
	return same == 1
}
