package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ownedInOtherFile reports a member of a Rust impl block or a Swift extension
// that names its type. In other languages the rules for names link it.
func ownedInOtherFile(e *graph.Edge) bool {
	return e.Kind == graph.EdgeMemberOf && (strings.HasSuffix(e.FilePath, ".rs") || strings.HasSuffix(e.FilePath, ".swift"))
}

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

// rustBinTargetFile reports a file under src/bin/, which belongs to a binary crate
// and not to the library crate that crate:: names in a src/ file.
func rustBinTargetFile(file string) bool {
	return strings.Contains("/"+file, "/src/bin/")
}

// rustTypeOfPath picks the type that an impl block of member's file takes from
// path (see linkRustOuterOwners). A type declared right in the module of the
// path comes first. Failing that, a path without a glob names a type that the
// module re-exports.
func (r *Resolver) rustTypeOfPath(member *graph.Node, path string, types []*graph.Node) *graph.Node {
	if path == "" || len(types) == 0 {
		return nil
	}
	crate, module := rustFactoryModule(member)
	// These are crates of their own, and the graph doesn't know their root.
	ownRoot := !strings.Contains("/"+member.FilePath, "/src/") || rustBinTargetFile(member.FilePath)
	var declared, reexported []*graph.Node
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
			case nodeCrate == crate && ownKnown && !ownRoot && last != "*" && r.rustReexported(crate, own, nodeModule, n.Name, make(map[string]bool)):
				reexported = append(reexported, n)
			case !rustCrateKeyword(parts[0]) && rustNamesCrate(parts[0], nodeCrate, r.rustLibraryOf(n)):
				if from := strings.Join(parts[1:], "::"); nodeModule == from {
					declared = append(declared, n)
				} else if last != "*" && r.rustReexported(nodeCrate, from, nodeModule, n.Name, make(map[string]bool)) {
					reexported = append(reexported, n)
				}
			}
		}
	}
	if len(declared) > 0 {
		return onlyNode(declared)
	}
	return onlyNode(reexported)
}

// rustReexported reports whether the re-exports of a module lead, under the
// same name, to the one that declares it. It follows them through the modules
// of the crate, each once.
func (r *Resolver) rustReexported(crate, module, declaredIn, name string, seen map[string]bool) bool {
	if seen[module] {
		return false
	}
	seen[module] = true
	root := strings.TrimPrefix(crate+"/src/", "/")
	files := []string{root + "lib.rs", root + "main.rs"}
	if module != "" {
		file := root + strings.ReplaceAll(module, "::", "/")
		files = []string{file + ".rs", file + "/mod.rs"}
	}
	for _, file := range files {
		for _, source := range r.rustReexportsOf(file) {
			for _, use := range expandRustUseTree("", normalizeRustUsePath(source)) {
				from, last := "", use.source
				if i := strings.LastIndex(last, "::"); i >= 0 {
					from, last = last[:i], last[i+2:]
				}
				if last != "*" && (last != name || use.local != name) {
					continue
				}
				if in, known := rustAbsoluteModule(module, splitRustModulePath(from)); known &&
					(in == declaredIn || r.rustReexported(crate, in, declaredIn, name, seen)) {
					return true
				}
			}
		}
	}
	return false
}

// RustReexportedNames returns the names that a file re-exports at its root, each
// with the paths it takes them from. A glob has no names.
func RustReexportedNames(file *graph.Node) map[string]string {
	if file == nil || file.Kind != graph.KindFile {
		return nil
	}
	sources, _ := file.Meta["rust_reexports"].(string)
	var names map[string]string
	for source := range strings.Lines(sources) {
		for _, use := range parseRustUseBindings(source) {
			if names == nil {
				names = make(map[string]string)
			}
			names[use.local] += use.source + "\n"
		}
	}
	return names
}

// RustGlobReexportSignature records the root glob imports separately from the
// named re-exports. Reordering or repeating a glob does not change its set.
func RustGlobReexportSignature(file *graph.Node) string {
	if file == nil || file.Kind != graph.KindFile || file.Language != "rust" {
		return ""
	}
	sources, _ := file.Meta["rust_reexports"].(string)
	var globs []string
	for source := range strings.Lines(sources) {
		for _, use := range expandRustUseTree("", normalizeRustUsePath(source)) {
			if use.local == "*" {
				globs = append(globs, normalizeRustUsePath(use.source))
			}
		}
	}
	slices.Sort(globs)
	return strings.Join(slices.Compact(globs), "\n")
}

// RustGlobOwnerNames finds type names whose owner paths might change after a
// root glob changes. Re-exports can be transitive, so types in the changed
// crate are candidates. The crate key is path-based, as in member-owner
// resolution. An unchanged save does no scan.
// files maps each changed file path to its repository.
func RustGlobOwnerNames(g graph.Store, files map[string]string) map[string][]string {
	if len(files) == 0 {
		return nil
	}
	crates := make(map[string]map[string]bool)
	var repos []string
	for file, repo := range files {
		crate, _ := rustTraitCrateAndModule(file)
		if crates[repo] == nil {
			crates[repo] = make(map[string]bool)
			repos = append(repos, repo)
		}
		crates[repo][crate] = true
	}
	slices.Sort(repos)
	names := make(map[string][]string)
	for n := range graph.NodesLightByKindsInScopeSeq(g, repos, nil, graph.KindType, graph.KindInterface) {
		if n == nil || n.Language != "rust" || n.Name == "" {
			continue
		}
		crate, _ := rustTraitCrateAndModule(n.FilePath)
		if crates[n.RepoPrefix][crate] {
			names[n.RepoPrefix] = append(names[n.RepoPrefix], n.Name)
		}
	}
	for repo, wanted := range names {
		slices.Sort(wanted)
		names[repo] = slices.Compact(wanted)
	}
	return names
}

// rustReexportStubs returns the stub keys of the names that a file re-exports,
// with what decides them. What waits on such a name can bind when it changes.
func rustReexportStubs(file *graph.Node) map[string]string {
	names := RustReexportedNames(file)
	stubs := make(map[string]string, len(names))
	for name, sources := range names {
		stubs[graph.UnresolvedMarker+name] = file.ID + "\x1f" + sources
	}
	return stubs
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
