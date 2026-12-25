package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// followParkedRustCall links a Rust call that a save has parked, whatever its form,
// to the function or method that it was linked to. It reports whether it did. The
// file of the call is as it was, and Rust has no overloads: another signature is
// still the same function.
//
// If the file of a method no longer declares it, the call follows it into another
// file of the crate. One type at most may have the name of its type there, and one
// method of that type its own name, and RustMoves has not confined it. A function is followed only where its module has
// changed its file, from pool.rs to pool/mod.rs or back. Where else it has gone, the
// path of the call can tell (linkOpenRustPathCalls).
//
// The call stays open if the file declares the name twice for one type, in two
// modules say: the first declaration has the plain ID then, whichever it is.
func (r *Resolver) followParkedRustCall(e *graph.Edge, stats *ResolveStats) bool {
	stashed, prev := restubStash(e)
	if !stashed || e.CrossRepo {
		return false // the imports decide a call into another repository
	}
	name, caller := selectorCallName(e.To), r.cachedGetNode(e.From)
	file, symbol, rust := strings.Cut(prev, ".rs::")
	if !rust || name == "" || caller == nil {
		return false
	}
	file += ".rs"
	owner := ""
	if of, method := strings.CutSuffix(symbol, "."+name); method {
		owner = rustBaseTypeName(of)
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
	e.To = target[0].ID
	graph.FollowRestubProvenance(e)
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
type RustMoves struct {
	g    graph.Store
	free map[string]bool // by file and type
}

// NewRustMoves returns the RustMoves of one save.
func NewRustMoves(g graph.Store) *RustMoves {
	return &RustMoves{g: g, free: make(map[string]bool)}
}

// Park confines e, which the save has just parked, to method, its target until now,
// if it must not go anywhere else. The save removes the ID of method; the file of
// method has the edges fresh from now on.
func (m *RustMoves) Park(e *graph.Edge, method *graph.Node, fresh []*graph.Edge) {
	owner := rustBaseTypeName(nodeReceiverType(method))
	if method.Language != "rust" || method.Kind != graph.KindMethod || owner == "" {
		return
	}
	key := method.FilePath + "::" + owner
	free, known := m.free[key]
	if !known {
		free = m.onlyCopies(owner, method, fresh)
		m.free[key] = free
	}
	if !free {
		graph.ConfineRestub(e)
	}
}

// onlyCopies reports whether each other type of the name owner in the crate of
// method stands for the one that method belongs to. Its old file may re-export the
// other one now, or that is a copy, since the new file of a type that moves can be
// saved first.
func (m *RustMoves) onlyCopies(owner string, method *graph.Node, fresh []*graph.Edge) bool {
	types := rustTypesInCrate(m.g.FindNodesByNameInRepo(owner, method.RepoPrefix), method.FilePath)
	if len(types) <= 1 {
		return true
	}
	members, own := rustMembers(m.g.GetFileNodes(method.FilePath), owner), 0
	for _, t := range types {
		if t.FilePath == method.FilePath {
			own++
		} else if !slices.ContainsFunc(fresh, func(e *graph.Edge) bool { return e.Kind == graph.EdgeImports && rustReexports(e, t, owner) }) && !m.copyOf(t, owner, members) {
			return false
		}
	}
	return own <= 1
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

// rustCallFollowed reports whether followParkedRustCall has linked e, which had a
// remembered target if parked: nothing else that resolves a Rust reference drops
// that. Its link is the one that an index has judged, not a guess from the name.
func rustCallFollowed(parked bool, e *graph.Edge) bool {
	return parked && strings.HasSuffix(e.FilePath, ".rs") && !graph.HasRestubProvenance(e)
}
