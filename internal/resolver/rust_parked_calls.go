package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// followParkedRustCall links a Rust call that a save has parked, whatever its form,
// to the function or method that it was linked to. It reports whether it did. That
// can also be a later save, if the old file of a type is saved before the new one. The
// file of the call is as it was, and Rust has no overloads: another signature is
// still the same function.
//
// If the file of a method no longer declares it, the call follows it into another
// file of the crate, unless RustMoves has noted that it may not. One type at most may
// have the name of its type there, and one method of that type its own name. A
// function is followed only where its module has changed its file, from pool.rs to
// pool/mod.rs or back. Where else it has gone, the path of the call can tell
// (linkOpenRustPathCalls).
//
// The call stays open if the file declares the name twice for one type, in two
// modules say: the first declaration has the plain ID then, whichever it is.
func (r *Resolver) followParkedRustCall(e *graph.Edge, stats *ResolveStats) bool {
	last := graph.LastLink(e)
	prev := last.ID
	if prev == "" || e.CrossRepo {
		return false // the imports decide a call into another repository
	}
	name, caller := selectorCallName(e.To), r.cachedGetNode(e.From)
	file, symbol, rust := strings.Cut(prev, ".rs::")
	if !rust || name == "" || caller == nil {
		return false
	}
	file += ".rs"
	owner, method := strings.CutSuffix(symbol, "."+name)
	switch {
	case method:
		owner = rustBaseTypeName(owner)
	case symbol == name:
		owner = ""
	default:
		return false // the ID has a line, because the file declares the name twice: lines move
	}
	var here, moved []*graph.Node
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e) {
		if n == nil || n.Language != "rust" || n.Kind != graph.KindFunction && n.Kind != graph.KindMethod ||
			rustBaseTypeName(nodeReceiverType(n)) != owner {
			continue
		}
		if n.FilePath == file {
			here = append(here, n)
		} else if owner != "" && rustSameCrate(n.FilePath, file) || rustModuleFile(n.FilePath) == rustModuleFile(file) {
			moved = append(moved, n)
		}
	}
	target := here
	if len(here) == 0 && len(moved) == 1 && !graph.RestubConfined(e) && (owner == "" || r.oneRustType(owner, file, caller.RepoPrefix, e)) {
		target = moved
	}
	if len(target) != 1 || len(here) == 1 && here[0].ID != prev {
		return false
	}
	if len(here) == 1 && last.Origin == graph.OriginTextMatched {
		return false // a guess, made while its type was away perhaps: the name says it anew
	}
	e.To = target[0].ID
	graph.FollowLastTarget(e)
	stats.Resolved++
	return true
}

// oneRustType reports whether the crate of file has no second type of name.
func (r *Resolver) oneRustType(name, file, repo string, e *graph.Edge) bool {
	return len(rustTypesInCrate(r.cachedFindNodesByNameInRepoForEdge(name, repo, e), file)) <= 1
}

// rustTypesInCrate returns the types among nodes that the crate of file declares.
func rustTypesInCrate(nodes []*graph.Node, file string) []*graph.Node {
	var types []*graph.Node
	for _, n := range nodes {
		if n != nil && n.Language == "rust" && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) &&
			nodeReceiverType(n) == "" && rustSameCrate(n.FilePath, file) { // an associated type has a receiver
			types = append(types, n)
		}
	}
	return types
}

// RustMoves decides which of the calls that a save parks may follow their method
// into another file. It asks while the store still holds what the save removes. If
// the crate has a second type of the name at that moment, the one that goes may come
// back, or only have another name from now on: its calls do not follow to the other.
//
// It also decides which calls the rules for names may link. If its file does not have the
// type any longer, also not by another name, those would find a method of another one.
type RustMoves struct {
	g     graph.Store
	fresh *parser.ExtractionResult // of the file with the methods; nil if it goes
	types map[string]rustMove      // by name
}

type rustMove struct{ free, away bool }

// NewRustMoves returns the RustMoves of one file in a save, which has fresh from now on.
func NewRustMoves(g graph.Store, fresh *parser.ExtractionResult) *RustMoves {
	return &RustMoves{g: g, fresh: fresh, types: make(map[string]rustMove)}
}

// Park notes on e, which the save has just parked, how far it may go from method, its
// target until now, whose ID the save removes.
func (m *RustMoves) Park(e *graph.Edge, method *graph.Node) {
	owner := rustBaseTypeName(nodeReceiverType(method))
	if method.Language != "rust" || method.Kind != graph.KindMethod || owner == "" {
		return
	}
	move, known := m.types[owner]
	if !known {
		before := m.g.GetFileNodes(method.FilePath)
		gone, renamed := m.now(owner, before)
		move = rustMove{free: m.onlyCopies(owner, method, before, renamed), away: gone && !renamed}
		m.types[owner] = move
	}
	if !move.free || move.away {
		graph.ConfineRestub(e, move.free)
	}
}

// now reports whether the file, which had the nodes before, declares the type owner no
// longer, and whether it has the type under another name instead: a new one with the
// same members.
func (m *RustMoves) now(owner string, before []*graph.Node) (gone, renamed bool) {
	if m.fresh == nil {
		return true, false
	}
	types := rustTypeNames(m.fresh.Nodes)
	if types[owner] {
		return false, false
	}
	names, had := rustMemberNames(before, owner), rustTypeNames(before)
	for name := range types {
		if !had[name] && slices.Equal(names, rustMemberNames(m.fresh.Nodes, name)) {
			return true, true
		}
	}
	return true, false
}

// onlyCopies reports whether each other type of the name owner in the crate of
// method stands for the one that method belongs to. Its old file may re-export the
// other one now, or that is a copy, since the new file of a type that moves can be
// saved first. If the type is only renamed, a copy is just another type.
func (m *RustMoves) onlyCopies(owner string, method *graph.Node, before []*graph.Node, renamed bool) bool {
	types := rustTypesInCrate(m.g.FindNodesByNameInRepo(owner, method.RepoPrefix), method.FilePath)
	if len(types) <= 1 {
		return true
	}
	members, own := rustMembers(before, owner), 0
	for _, t := range types {
		if t.FilePath == method.FilePath {
			own++
		} else if !m.reexports(t, owner) && (renamed || !m.copyOf(t, owner, members)) {
			return false
		}
	}
	return own <= 1
}

func (m *RustMoves) reexports(t *graph.Node, owner string) bool {
	return m.fresh != nil && slices.ContainsFunc(m.fresh.Edges, func(e *graph.Edge) bool {
		return e.Kind == graph.EdgeImports && rustReexports(e, t, owner)
	})
}

// copyOf reports whether t has just these members, of the type of the same name owner,
// and they are the same code, as far as their nodes tell. That nothing uses t yet says
// little: the graph may have linked its uses to the other one.
func (m *RustMoves) copyOf(t *graph.Node, owner string, members []*graph.Node) bool {
	theirs := rustMembers(m.g.GetFileNodes(t.FilePath), owner)
	return len(theirs) == len(members) && !slices.ContainsFunc(members, func(n *graph.Node) bool {
		return !slices.ContainsFunc(theirs, func(o *graph.Node) bool {
			return o.Kind == n.Kind && o.Name == n.Name && o.EndLine-o.StartLine == n.EndLine-n.StartLine &&
				o.Meta["signature"] == n.Meta["signature"] && o.Meta["field_type"] == n.Meta["field_type"]
		})
	})
}

// rustMembers returns the members of the type owner among the nodes of a file.
func rustMembers(nodes []*graph.Node, owner string) []*graph.Node {
	return slices.DeleteFunc(slices.Clone(nodes), func(n *graph.Node) bool {
		return n == nil || rustBaseTypeName(nodeReceiverType(n)) != owner
	})
}

func rustMemberNames(nodes []*graph.Node, owner string) (names []string) {
	for _, n := range rustMembers(nodes, owner) {
		names = append(names, n.Name)
	}
	slices.Sort(names)
	return slices.Compact(names) // a field and a method of one name have one ID: the graph keeps one
}

func rustTypeNames(nodes []*graph.Node) map[string]bool {
	names := make(map[string]bool)
	for _, n := range nodes {
		if n != nil && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) {
			names[n.Name] = true
		}
	}
	return names
}

// rustModuleFile returns the short form of the two that the file of a module can
// have: pool.rs for pool/mod.rs.
func rustModuleFile(file string) string {
	if dir, long := strings.CutSuffix(file, "/mod.rs"); long {
		return dir + ".rs"
	}
	return file
}

func rustSameCrate(a, b string) bool {
	crate := rustCrateOf(a)
	return crate != "" && crate == rustCrateOf(b)
}
