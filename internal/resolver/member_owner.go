package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// resolveMemberOwner links a member to its type in another file: a method of a
// Rust impl block or a member of a Swift extension. The type has to be of the
// member's repository and language, and the only one that the name can mean.
// Otherwise the link stays open.
func (r *Resolver) resolveMemberOwner(e *graph.Edge, name string, stats *ResolveStats) {
	member := r.cachedGetNode(e.From)
	if member == nil {
		stats.Unresolved++
		return
	}
	repo := r.callerRepoPrefix(e)
	types := slices.DeleteFunc(slices.Clone(r.cachedFindNodesByNameInRepoForEdge(name, repo, e)), func(n *graph.Node) bool {
		return n == nil || n.Language != member.Language || n.RepoPrefix != repo || (n.Kind != graph.KindType && n.Kind != graph.KindInterface)
	})
	var owner *graph.Node
	switch member.Language {
	case "rust":
		path, _ := e.Meta["rust_path"].(string)
		owner = r.rustTypeOfPath(member, path, rustTypes(types))
	case "swift":
		imports, _ := e.Meta["swift_imports"].(string)
		owner = r.swiftTypeOfPath(member, edgeReceiverType(e), strings.Split(imports, ","), types)
	}
	if owner == nil {
		stats.Unresolved++
		return
	}
	e.To = owner.ID
	stats.Resolved++
}

// swiftTypeOfPath picks the type that an extension names. A nested one needs
// its outer type in front: `extension Data` never means `Model.Data`. The own
// module comes first, and a type of another one has to be imported.
func (r *Resolver) swiftTypeOfPath(member *graph.Node, path string, imports []string, types []*graph.Node) *graph.Node {
	outer := ""
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		outer = path[:i]
		outer = outer[strings.LastIndexByte(outer, '.')+1:]
	}
	module := r.swiftModule(member.FilePath)
	var own, imported []*graph.Node
	for _, n := range types {
		if in, _ := n.Meta["swift_outer"].(string); in != outer || n.Meta["visibility"] == "private" {
			continue
		}
		in := r.swiftModule(n.FilePath)
		if in == module {
			own = append(own, n)
		} else if in != "" && (slices.Contains(imports, "@"+in) || n.Meta["visibility"] == "public" && slices.Contains(imports, in)) {
			imported = append(imported, n)
		}
	}
	if len(own) > 0 {
		return onlyNode(own)
	}
	return onlyNode(imported)
}

// swiftModule returns the module of a file in the usual layout of a Swift
// package, Sources/<module>/ or Tests/<module>/ next to the manifest. The rest
// of a repository counts as one module, "". It looks for a manifest once in a
// pass.
func (r *Resolver) swiftModule(file string) string {
	parts := strings.Split(file, "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] != "Sources" && parts[i] != "Tests" {
			continue
		}
		manifest := strings.Join(append(parts[:i:i], "Package.swift"), "/")
		if r.isSwiftPackage(manifest) {
			return parts[i+1]
		}
	}
	return ""
}

func (r *Resolver) isSwiftPackage(manifest string) bool {
	r.targetMarksMu.Lock()
	defer r.targetMarksMu.Unlock()
	known, read := r.swiftPackages[manifest]
	if !read {
		if r.swiftPackages == nil {
			r.swiftPackages = make(map[string]bool)
		}
		known = r.cachedGetNode(manifest) != nil
		r.swiftPackages[manifest] = known
	}
	return known
}

// rustTypeOfPath picks the type that an impl block of member's file takes from
// path (see linkRustOuterOwners). A type declared right in the module of the
// path comes first. Failing that, a path without a glob names a type that the
// module re-exports, usually from a module inside it: the only one there.
func (r *Resolver) rustTypeOfPath(member *graph.Node, path string, types []*graph.Node) *graph.Node {
	if path == "" || len(types) == 0 {
		return nil
	}
	crate, module := rustFactoryModule(member)
	// These are crates of their own, and the graph doesn't know their root.
	ownRoot := !strings.Contains("/"+member.FilePath, "/src/") || rustBinTargetFile(member.FilePath)
	var declared, inside []*graph.Node
	for _, path := range strings.Split(path, ",") {
		in, last := "", path
		if i := strings.LastIndex(path, "::"); i >= 0 {
			in, last = path[:i], path[i+2:]
		}
		parts := splitRustModulePath(in)
		if len(parts) == 0 || ownRoot && parts[0] == "crate" {
			continue
		}
		own, ownKnown := rustAbsoluteModule(module, parts)
		for _, n := range types {
			nodeCrate, nodeModule := rustFactoryModule(n)
			switch {
			case n.Meta["rust_in_impl"] == true:
			case nodeCrate == crate && ownKnown && nodeModule == own:
				declared = append(declared, n)
			case nodeCrate == crate && ownKnown && !ownRoot && last != "*" && rustModuleInside(nodeModule, own):
				inside = append(inside, n)
			case !rustCrateKeyword(parts[0]) && rustNamesCrate(parts[0], nodeCrate, r.rustLibraryOf(n)):
				if from := strings.Join(parts[1:], "::"); nodeModule == from {
					declared = append(declared, n)
				} else if last != "*" && rustModuleInside(nodeModule, from) {
					inside = append(inside, n)
				}
			}
		}
	}
	if len(declared) > 0 {
		return onlyNode(declared)
	}
	return onlyNode(inside)
}

func rustModuleInside(module, outer string) bool {
	return outer == "" || strings.HasPrefix(module, outer+"::")
}

// rustAbsoluteModule follows a path from a module and returns the module it
// leads to, from the root of the crate.
func rustAbsoluteModule(from string, path []string) (string, bool) {
	in := splitRustModulePath(from)
	for ; len(path) > 0 && rustCrateKeyword(path[0]); path = path[1:] {
		switch path[0] {
		case "crate":
			in = nil
		case "super":
			if len(in) == 0 {
				return "", false
			}
			in = in[:len(in)-1]
		}
	}
	return strings.Join(append(in[:len(in):len(in)], path...), "::"), true
}

func onlyNode(nodes []*graph.Node) *graph.Node {
	var only *graph.Node
	for _, n := range nodes {
		if only != nil && only.ID != n.ID {
			return nil
		}
		only = n
	}
	return only
}
