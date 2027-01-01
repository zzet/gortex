package resolver

import (
	"path"
	"slices"
	"strings"
	"sync"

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
	if last.Origin == "" && e.Meta["resolution"] == "rust_use" {
		return false // one of several versions, and the save may leave only this one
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
	home, only := r.rustHome(owner, file, caller.RepoPrefix, last, e)
	var here, moved []*graph.Node
	guess, added := last.Origin == graph.OriginTextMatched, false
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e) {
		if n == nil || n.Language != "rust" || n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			continue
		}
		added = added || guess && n.ID != prev && r.addedBySave(n)
		if r.rustExampleMismatch(caller.RepoPrefix, caller.FilePath, n.FilePath) {
			continue // an example target is not a crate the call can follow into
		}
		if rustBaseTypeName(nodeReceiverType(n)) != owner {
			continue
		}
		if n.FilePath == file {
			here = append(here, n)
		} else if home != "" && (n.FilePath == home || only && last.Others == "" && rustSameCrate(n.FilePath, home)) ||
			owner == "" && rustModuleFile(n.FilePath) == rustModuleFile(file) {
			moved = append(moved, n)
		}
	}
	target := here
	if len(here) == 0 && len(moved) == 1 {
		target = moved
	}
	if len(target) != 1 || len(here) == 1 && here[0].ID != prev {
		return false
	}
	if added {
		return false // a guess, made without what the save adds: the name says it anew
	}
	e.To = target[0].ID
	graph.FollowLastTarget(e)
	stats.Resolved++
	return true
}

// rustHome returns the file that has the type owner now which file had, or "": of the
// types with the name in its crate, the only one in no file of last.Others, which had one
// before already. If file is one of them, it had two. If its crate has none, that may be
// one in another crate (rustTypesFrom). A type that no file declares, but a macro, is
// still where it was. If several are left, because two types of the name have moved in one
// save, it is the one in the module of file, and not the only one: a call that names just
// the type does not follow there.
func (r *Resolver) rustHome(owner, file, repo string, last graph.FormerTarget, e *graph.Edge) (home string, only bool) {
	others := strings.Split(last.Others, "\n")
	if owner == "" || slices.Contains(others, file) {
		return "", false
	}
	named := r.cachedFindNodesByNameInRepoForEdge(owner, repo, e)
	types := rustTypesInCrate(named, file)
	// A structural copy in a sibling module is not a move when the caller
	// explicitly imported the original owner. Its old module must still
	// declare the type or forward the name to the new declaration.
	if last.Waits && len(types) != 0 && (e.Meta["rust_resolution"] == "impl_owner_alias" || e.Meta["rust_resolution"] == "receiver_type_alias" || r.rustOwnerFromGlob(e, owner, file)) {
		if from := r.rustUsePlace(file); from.ok && r.cachedGetNode(file) != nil {
			types = slices.DeleteFunc(types, func(t *graph.Node) bool {
				return !r.rustPathReaches([]string{"self"}, from, t, 4)
			})
			if len(types) == 1 {
				return types[0].FilePath, false
			}
			return "", false
		}
	}
	if len(types) == 0 {
		types = r.rustTypesFrom(file, owner, rustTypes(named))
	}
	if len(types) == 0 {
		return file, true
	}
	types = slices.DeleteFunc(types, func(t *graph.Node) bool { return slices.Contains(others, t.FilePath) })
	if only = len(types) == 1; !only {
		module := rustModuleFile(file)
		if path, _ := openRustPathCall(e); len(path) == 1 {
			// A previously imported owner can keep its module across
			// foo.rs <-> foo/mod.rs. A bare name alone cannot pick a twin.
			if e.Meta["rust_resolution"] != "impl_owner_alias" {
				return "", false
			}
			types = slices.DeleteFunc(types, func(t *graph.Node) bool { return rustModuleFile(t.FilePath) != module })
		}
		types = slices.DeleteFunc(types, func(t *graph.Node) bool {
			return rustModuleFile(t.FilePath) != module && !strings.HasPrefix(t.FilePath, strings.TrimSuffix(module, ".rs")+"/")
		})
	}
	if len(types) != 1 {
		return "", false
	}
	return types[0].FilePath, only
}

// An unchanged glob that led to the old declaration cannot follow a
// structural copy outside that module when the original disappears.
func (r *Resolver) rustOwnerFromGlob(e *graph.Edge, owner, file string) bool {
	if path, _ := openRustPathCall(e); len(path) != 1 || path[0] != owner || e.FilePath == file {
		return false
	}
	use := r.rustUsePath(e, owner)
	return !use.explicit && len(use.globs) != 0
}

// rustTypesFrom returns which of types, all of the name owner and in other crates, the one
// that file had can be now: file re-exports it from their crate, or it is gone and that has
// the same file in a crate of the same name, since the folder of the crate has moved.
func (r *Resolver) rustTypesFrom(file, owner string, types []*graph.Node) []*graph.Node {
	if len(types) == 0 {
		return nil
	}
	var from []string // crates
	there := r.cachedGetNode(file) != nil
	if there {
		for _, source := range r.rustReexportsOf(file) {
			if rustUseGives(source, owner) {
				crate, _, _ := strings.Cut(source, "::")
				from = append(from, crate)
			}
		}
	}
	old := rustCrateOf(file)
	return slices.DeleteFunc(types, func(t *graph.Node) bool {
		crate := rustCrateOf(t.FilePath)
		if there {
			return !slices.ContainsFunc(from, func(part string) bool { return rustNamesCrate(part, crate, r.rustLibraryOf(t)) })
		}
		return path.Base(crate) != path.Base(old) || strings.TrimPrefix(t.FilePath, crate) != strings.TrimPrefix(file, old)
	})
}

// rustReexportsOf returns the paths that file re-exports at its root. It reads them once in a pass.
func (r *Resolver) rustReexportsOf(file string) []string {
	r.targetMarksMu.Lock()
	defer r.targetMarksMu.Unlock()
	sources, read := r.rustReexports[file]
	if !read {
		for _, e := range r.graph.GetOutEdges(file) {
			if source, _ := e.Meta["rust_source_use_path"].(string); e.Kind == graph.EdgeImports && e.Meta["reexport"] == true && e.Meta["rust_use_non_root"] != true && source != "" {
				sources = append(sources, source)
			}
		}
		if r.rustReexports == nil {
			r.rustReexports = make(map[string][]string)
		}
		r.rustReexports[file] = sources
	}
	return sources
}

// rustLibraryOf returns the name of the crate of n in its manifest, "" if that is not known.
// It reads a manifest once in a pass.
func (r *Resolver) rustLibraryOf(n *graph.Node) string {
	r.targetMarksMu.Lock()
	defer r.targetMarksMu.Unlock()
	if r.rustLibraries == nil {
		r.rustLibraries = make(rustLibraryNames)
	}
	return r.rustLibraries.member(r.cachedGetNode, n)
}

// rustUseGives reports whether an import with this path has something of the name.
func rustUseGives(source, name string) bool {
	return strings.HasSuffix(source, "::*") || slices.ContainsFunc(parseRustUseBindings(source), func(use rustUseBinding) bool { return use.local == name })
}

// rustTypes returns the types among nodes.
func rustTypes(nodes []*graph.Node) []*graph.Node {
	var types []*graph.Node
	for _, n := range nodes {
		if n != nil && n.Language == "rust" && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) &&
			nodeReceiverType(n) == "" { // an associated type has a receiver
			types = append(types, n)
		}
	}
	return types
}

// rustTypesInCrate returns the types among nodes that the crate of file declares.
func rustTypesInCrate(nodes []*graph.Node, file string) []*graph.Node {
	return slices.DeleteFunc(rustTypes(nodes), func(n *graph.Node) bool { return !rustSameCrate(n.FilePath, file) })
}

// RustMoves decides where the calls that a save parks may follow their method. It asks
// while the store still holds what the save removes. If the crate has a second type of the
// name at that moment, the one that goes may come back, or only have another name from
// now on: its calls do not follow to the other.
//
// It also decides which calls the rules for names may link. If its file does not have the
// type any longer, also not by another name, those would find a method of another one.
type RustMoves struct {
	g       graph.Store
	fresh   *parser.ExtractionResult      // of the file with the methods; nil if it goes
	renames func(file, owner string) bool // see RustRenames
	types   map[string]rustMove           // by name

	libraries rustLibraryNames
}

type rustMove struct {
	others string // files, one per line
	away   bool
}

// NewRustMoves returns the RustMoves of a file which has fresh from now on. The files of
// one save share renames.
func NewRustMoves(g graph.Store, fresh *parser.ExtractionResult, renames func(file, owner string) bool) *RustMoves {
	return &RustMoves{g: g, fresh: fresh, renames: renames, types: make(map[string]rustMove), libraries: make(rustLibraryNames)}
}

// RustRenames returns a function that reports whether one of the saved files, by path,
// re-exports something under the name owner that has another one, in the crate of file.
// It reads them when it is first called.
func RustRenames(saved map[string]*parser.ExtractionResult) func(file, owner string) bool {
	type name struct{ crate, local string }
	names := sync.OnceValue(func() map[name]bool {
		names := make(map[name]bool)
		for file, result := range saved {
			if result == nil || !strings.HasSuffix(file, ".rs") {
				continue
			}
			for _, e := range result.Edges {
				if e.Kind != graph.EdgeImports || e.Meta["reexport"] != true {
					continue
				}
				source, _ := e.Meta["rust_source_use_path"].(string)
				for _, use := range parseRustUseBindings(source) {
					if rustUseBindingName(use.source) != use.local {
						names[name{rustAliasCrate(file), use.local}] = true
					}
				}
			}
		}
		return names
	})
	return func(file, owner string) bool { return names()[name{rustAliasCrate(file), owner}] }
}

// Park notes on e, which the save has just parked, how far it may go from method, its
// target until now, whose ID the save removes. If its file did not have the type, only the
// methods go, and the rules for names find them.
func (m *RustMoves) Park(e *graph.Edge, method *graph.Node) {
	owner := rustBaseTypeName(nodeReceiverType(method))
	if method.Language != "rust" || method.Kind != graph.KindMethod || owner == "" {
		return
	}
	move, known := m.types[owner]
	if !known {
		if before := m.g.GetFileNodes(method.FilePath); rustTypeNames(before)[owner] {
			gone, renamed := m.now(owner, method.FilePath, before)
			move = rustMove{others: m.others(owner, method, before, renamed), away: gone && !renamed}
		}
		m.types[owner] = move
	}
	if move.others != "" || move.away {
		graph.ConfineRestub(e, move.others)
	}
}

// now reports whether the file, which had the nodes before, declares the type owner no
// longer, and whether it has the type under another name instead: a new one with the same
// members, or one that a file of its crate re-exports under the old name in this save. If
// nothing tells, the calls of unchanged files wait until their own file is saved.
func (m *RustMoves) now(owner, file string, before []*graph.Node) (gone, renamed bool) {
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
	return true, m.renames(file, owner)
}

// others returns the files with the other types of the name owner in the crate of method,
// one per line, except those that stand for the one that method belongs to. Its old file
// may re-export the other one now, or take its name from it, or that is a copy, since the
// new file of a type that moves can be saved first. If the type is only renamed, the last
// two are just other types.
func (m *RustMoves) others(owner string, method *graph.Node, before []*graph.Node, renamed bool) string {
	types := rustTypesInCrate(m.g.FindNodesByNameInRepo(owner, method.RepoPrefix), method.FilePath)
	if len(types) <= 1 {
		return ""
	}
	members, own := rustMembers(before, owner), 0
	if m.fresh != nil && !rustTypeNames(m.fresh.Nodes)[owner] {
		stay := rustMemberNames(m.fresh.Nodes, owner) // the methods of another impl block
		members = slices.DeleteFunc(members, func(n *graph.Node) bool { return slices.Contains(stay, n.Name) })
	}
	var files []string
	for _, t := range types {
		if t.FilePath == method.FilePath {
			own++
		} else if !m.uses(t, owner, rustReexports) && (renamed || !m.uses(t, owner, rustUseBrings) && !m.copyOf(t, owner, members)) {
			files = append(files, t.FilePath)
		}
	}
	if own > 1 {
		files = append(files, method.FilePath)
	}
	return strings.Join(files, "\n")
}

// uses reports whether a use line of the saved file brings in the type t under its name.
func (m *RustMoves) uses(t *graph.Node, owner string, brings func(e *graph.Edge, n *graph.Node, name, library string) bool) bool {
	return m.fresh != nil && slices.ContainsFunc(m.fresh.Edges, func(e *graph.Edge) bool {
		return e.Kind == graph.EdgeImports && brings(e, t, owner, m.libraries.member(m.g.GetNode, t))
	})
}

// copyOf reports whether t, of the type of the same name owner, is a copy of the one with
// these members. A type may change while it moves, so with a field among them it is enough
// that t has all of these, or that both have half of all the members. Many types have only
// new(), so without a field all of them must be the same code, as far as their nodes tell.
// That nothing uses t yet says little: the graph may have linked its uses to the other one.
func (m *RustMoves) copyOf(t *graph.Node, owner string, members []*graph.Node) bool {
	theirs := rustMembers(m.g.GetFileNodes(t.FilePath), owner)
	names, code, field := 0, 0, false
	for _, n := range members {
		named := func(o *graph.Node) bool { return o.Kind == n.Kind && o.Name == n.Name }
		if !slices.ContainsFunc(theirs, named) {
			continue
		}
		names, field = names+1, field || n.Kind != graph.KindMethod
		if slices.ContainsFunc(theirs, func(o *graph.Node) bool {
			return named(o) && o.EndLine-o.StartLine == n.EndLine-n.StartLine && o.Meta["signature"] == n.Meta["signature"]
		}) {
			code++
		}
	}
	return field && (names == len(members) || 3*names >= len(members)+len(theirs)) || code == len(members) && code == len(theirs)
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

// rustCallOnValue reports whether a save has parked a Rust call x.turn(). Its stub has no
// dot, but the call led to a method, and it can't mean a function of a module.
func rustCallOnValue(e *graph.Edge) bool {
	if e.Kind != graph.EdgeCalls || !strings.HasSuffix(e.FilePath, ".rs") || e.Meta["rust_path"] != nil {
		return false
	}
	_, former, _ := strings.Cut(graph.LastLink(e).ID, "::")
	return strings.Contains(former, ".")
}
