package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustUsedFunction follows the use line that brings the name of a bare call into scope to
// the function it leads to, or returns nil:
//
//	use lemon_db::connection::get_conn;
//	let conn = get_conn(pool);
//
// candidates are the functions of this name in the repository. The path has to name the
// module of the function, or a module that re-exports it from there: in lemon_db::get_conn,
// the crate can have the function itself, pass on its own from another module, or pass on
// that of a library. Without such a line a glob use may bring the name in
// instead; rustGlobUsedFunction follows it.
// A module can have one version of the function per #[cfg]. Then it is the first one, and
// open is true.
// blocked reports that an import in scope binds the name to another
// crate but reaches no candidate, so no other rule may bind a same-named
// function in its place. It is set only for bare calls; qualified paths keep
// their existing resolution.
func (r *Resolver) rustUsedFunction(e *graph.Edge, name string, candidates []*graph.Node) (target *graph.Node, open, blocked bool) {
	if e.Kind != graph.EdgeCalls || !strings.HasSuffix(e.FilePath, ".rs") || e.Meta["rust_macro"] != nil || graph.UnresolvedName(e.To) != name {
		return nil, false, false
	}
	bare := e.Meta["rust_bare_call"] == true
	lookup := r.rustUsePath(e, name)
	if len(lookup.path) == 0 {
		target, blocked = r.rustGlobUsedFunction(e, name, candidates, lookup)
		return target, false, blocked
	}
	path, inline := lookup.path, lookup.inline
	caller := r.cachedGetNode(e.From)
	_, in := rustFactoryModule(caller)
	from := r.rustUsePlace(e.FilePath)
	if !from.src && !strings.Contains(strings.TrimPrefix(e.FilePath, from.crate+"/"), "/") {
		from.module = "" // the root of its own crate
	}
	if inline {
		from = from.in(caller)
	}
	blocked = bare && r.rustLeavesCrate(path[0], e.FilePath)
	for _, n := range candidates {
		if n.Kind != graph.KindFunction || n.Language != "rust" || nodeReceiverType(n) != "" {
			continue
		}
		if _, module := rustFactoryModule(n); n.FilePath == e.FilePath && module == in {
			return nil, false, false // what the module of the caller declares comes first
		}
		// A function inside another one can't be imported.
		if n.Meta["rust_root_function"] != true && n.Meta["scope_mod"] == nil || !r.rustPathReaches(path, from, n, 4) {
			continue
		}
		if target == nil {
			target = n
			continue
		}
		if r.rustUsePlace(n.FilePath).in(n) != r.rustUsePlace(target.FilePath).in(target) {
			return nil, false, blocked
		}
		open = true
		if n.StartLine < target.StartLine {
			target = n
		}
	}
	return target, open, target == nil && blocked
}

// rustLeavesCrate reports whether a path that file begins with head starts in another
// crate. One that stays in the crate can lead through a module that the graph doesn't know:
// if it reaches nothing, that is no evidence against a function nearby.
func (r *Resolver) rustLeavesCrate(head, file string) bool {
	if rustCrateKeyword(head) {
		return false
	}
	if n := r.cachedGetNode(file + "::" + head); n != nil && (n.Kind == graph.KindPackage || n.Meta["kind"] == "enum") {
		return false
	}
	if rustStandardCrate(head) {
		return true
	}
	// A macro can declare the module, and in the 2015 edition the path starts at the root
	// of the crate. Then only the file of the module shows that it is one.
	below, name := path.Split(strings.TrimSuffix(file, ".rs"))
	if name != "lib" && name != "main" && name != "mod" {
		below += name + "/"
	}
	place := r.rustUsePlace(file)
	root := place.crate + "/"
	if place.src {
		root += "src/"
	}
	for _, dir := range []string{below, strings.TrimPrefix(root, "/")} {
		for _, module := range []string{dir + head + ".rs", dir + head + "/mod.rs"} {
			if module != file && r.cachedGetNode(module) != nil {
				return false
			}
		}
	}
	return true
}

// rustPlace is a module of a crate, as seen from one file.
type rustPlace struct {
	file   string
	crate  string // the folder of the crate, or of the modules in its tests
	module string
	src    bool // the modules are in src
	ok     bool
}

// in returns the inline module of file that n is in.
func (p rustPlace) in(n *graph.Node) rustPlace {
	if inline, _ := n.Meta["scope_mod"].(string); inline != "" {
		p.module = strings.TrimPrefix(p.module+"::"+inline, "::")
	}
	return p
}

// rustUsePlace returns the module of a file. Each file in tests, benches, examples or
// src/bin is a crate, and so is a folder there with a main.rs. Their modules are next to
// them, so tests/common/mod.rs is the module common of every file in tests.
func (r *Resolver) rustUsePlace(file string) rustPlace {
	place := rustPlace{file: file}
	for _, dir := range []string{"src/bin/", "tests/", "benches/", "examples/"} {
		i := strings.LastIndex("/"+file, "/"+dir)
		if i < 0 || dir != "src/bin/" && strings.Contains("/"+file, "/src/") {
			continue
		}
		place.crate, place.ok = file[:i+len(dir)-1], true
		rest := file[i+len(dir):]
		if folder, inside, deep := strings.Cut(rest, "/"); deep && r.cachedGetNode(place.crate+"/"+folder+"/main.rs") != nil {
			place.crate, rest = place.crate+"/"+folder, inside
		}
		_, place.module = rustTraitCrateAndModule(rest)
		return place
	}
	place.crate, place.module = rustTraitCrateAndModule(file)
	place.src = true
	place.ok = strings.HasPrefix(file, "src/") || strings.Contains(file, "/src/")
	return place
}

// rustUsePath returns what the use lines of the caller's file give name: the
// module an explicit use for it is about, whether that line is in the
// caller's function or inline module, and the glob modules in scope. Such a
// line comes before those at the root of the file. Lines that disagree name
// none but still count as an explicit use in scope.
func (r *Resolver) rustUsePath(e *graph.Edge, name string) rustUseLookup {
	var lookup rustUseLookup
	caller := r.cachedGetNode(e.From)
	if caller == nil {
		return lookup
	}
	// An inline module has the names of the file only with use super::*.
	scope, _ := caller.Meta["scope_mod"].(string)
	depth := len(splitRustModulePath(scope))
	seesFile := depth == 0
	var source, root string
	var innerExplicit, rootExplicit, innerBad, rootBad bool
	for _, use := range r.callerOutEdges(e.FilePath) {
		if use.Kind != graph.EdgeImports {
			continue
		}
		raw, _ := use.Meta["rust_source_use_path"].(string)
		if !seesFile && rustSuperGlob(raw) == depth && r.rustUseInScope(caller, use) {
			seesFile = true
		}
		nonRoot := use.Meta["rust_use_non_root"] == true
		if nonRoot && !r.rustUseInScope(caller, use) {
			continue
		}
		if !strings.Contains(raw, name) && !strings.Contains(raw, "*") {
			continue
		}
		for _, binding := range expandRustUseTree("", normalizeRustUsePath(raw)) {
			if binding.local == "*" {
				if module := strings.TrimSuffix(binding.source, "::*"); module != "" {
					lookup.globs = append(lookup.globs, rustGlobUse{path: strings.Split(module, "::"), inline: nonRoot})
				}
				continue
			}
			if binding.local != name || binding.source == "" {
				continue
			}
			binding.source = normalizeRustUsePath(binding.source)
			if nonRoot {
				innerExplicit = true
				if !innerBad && source != "" && source != binding.source {
					innerBad, source = true, ""
				} else if !innerBad {
					source = binding.source
				}
			} else {
				rootExplicit = true
				if !rootBad && root != "" && root != binding.source {
					rootBad, root = true, ""
				} else if !rootBad {
					root = binding.source
				}
			}
		}
	}
	lookup.seesFile = seesFile
	lookup.explicit = innerExplicit || seesFile && rootExplicit
	chosen := root
	if innerExplicit {
		lookup.inline, chosen = true, source
	} else if !seesFile {
		chosen = ""
	}
	if module, ok := strings.CutSuffix(chosen, "::"+name); ok && module != "" {
		lookup.path = strings.Split(module, "::")
	}
	return lookup
}

// rustSuperGlob returns how many modules further out a use line takes all names from: 1 for
// use super::*, and 0 for a line that does not.
func rustSuperGlob(raw string) int {
	rest, out := normalizeRustUsePath(raw), 0
	for strings.HasPrefix(rest, "super::") {
		rest, out = rest[len("super::"):], out+1
	}
	names := []string{rest}
	if group, ok := strings.CutPrefix(rest, "{"); ok {
		names = splitRustUseGroup(strings.TrimSuffix(group, "}"))
	}
	if !slices.Contains(names, "*") {
		return 0
	}
	return out
}

// rustNamesFrom returns the modules whose names a path of the caller can begin with: its
// own, and those around it in the file that it takes all names from.
func (r *Resolver) rustNamesFrom(caller *graph.Node) []string {
	_, own := rustFactoryModule(caller)
	modules := []string{own}
	scope, _ := caller.Meta["scope_mod"].(string)
	depth := len(splitRustModulePath(scope))
	if depth == 0 {
		return modules
	}
	for _, use := range r.callerOutEdges(caller.FilePath) {
		raw, _ := use.Meta["rust_source_use_path"].(string)
		if out := rustSuperGlob(raw); use.Kind == graph.EdgeImports && out > 0 && out <= depth && r.rustLineInScope(caller, use.Line) {
			in := splitRustModulePath(own)
			modules = append(modules, strings.Join(in[:len(in)-out], "::"))
		}
	}
	return modules
}

// rustUseInScope reports whether the use edge use is scoped to the caller:
// by the identity the extractor stamped on it (enclosing function name and
// start line, or enclosing module path) when present, else by line range.
// The stamp is what tells same-line siblings apart, which line ranges
// cannot.
func (r *Resolver) rustUseInScope(caller *graph.Node, use *graph.Edge) bool {
	kind, _ := use.Meta["rust_use_scope_kind"].(string)
	name, _ := use.Meta["rust_use_scope_name"].(string)
	switch kind {
	case "fn":
		start, _ := use.Meta["rust_use_scope_start"].(int)
		return caller.Name == name && caller.StartLine == start
	case "mod":
		scope, _ := caller.Meta["scope_mod"].(string)
		return scope == name
	}
	return r.rustLineInScope(caller, use.Line)
}

// rustLineInScope reports whether a line is in the function n or in its inline module.
func (r *Resolver) rustLineInScope(n *graph.Node, line int) bool {
	within := func(n *graph.Node) bool { return n.StartLine <= line && line <= n.EndLine }
	if within(n) {
		return true
	}
	scope, _ := n.Meta["scope_mod"].(string)
	if scope == "" {
		return false
	}
	module := r.cachedGetNode(n.FilePath + "::" + rustUseBindingName(scope))
	if module == nil || module.Kind != graph.KindPackage {
		return false
	}
	outer, _ := module.Meta["scope_mod"].(string)
	return joinRustUsePath(outer, module.Name) == scope && within(module)
}

// rustPathReaches reports whether path, written in the module from, names the module of the
// function n, or after up to hops re-exports.
func (r *Resolver) rustPathReaches(path []string, from rustPlace, n *graph.Node, hops int) bool {
	declared := r.rustUsePlace(n.FilePath).in(n)
	module, ok := r.rustModuleInCrate(path, from, declared, n)
	if !ok {
		return false
	}
	if module == declared.module {
		return true
	}
	if hops == 0 {
		return false
	}
	base := declared.crate + "/"
	if declared.src {
		base += "src/"
	}
	base = strings.TrimPrefix(base, "/")
	names := []string{"lib.rs", "main.rs"}
	if module != "" {
		under := strings.ReplaceAll(module, "::", "/")
		names = []string{under + ".rs", under + "/mod.rs"}
	}
	for _, name := range names {
		var named string
		var globs []string
		for _, source := range r.rustReexportsOf(base + name) {
			for _, use := range expandRustUseTree("", normalizeRustUsePath(source)) {
				switch use.local {
				case "*":
					globs = append(globs, strings.TrimSuffix(use.source, "::*"))
				case n.Name:
					if named != "" && named != use.source {
						return false // one per feature
					}
					named = use.source
				}
			}
		}
		if named != "" { // comes before every glob
			from, same := strings.CutSuffix(named, "::"+n.Name)
			if !same {
				return false
			}
			globs = []string{from}
		}
		at := rustPlace{file: base + name, crate: declared.crate, module: module, src: declared.src, ok: true}
		if slices.ContainsFunc(globs, func(from string) bool { return r.rustPathReaches(strings.Split(from, "::"), at, n, hops-1) }) {
			return true
		}
	}
	return false
}

// rustModuleInCrate returns the module that path, written in the module from, names in the
// crate of n, which is declared in to. It is false if the path leads to another crate.
func (r *Resolver) rustModuleInCrate(path []string, from, to rustPlace, n *graph.Node) (string, bool) {
	if !to.ok {
		return "", false
	}
	if !rustCrateKeyword(path[0]) {
		if child := r.cachedGetNode(from.file + "::" + path[0]); child == nil || child.Kind != graph.KindPackage {
			return strings.Join(path[1:], "::"), to.src && rustNamesCrate(path[0], to.crate, r.rustLibraryOf(n))
		}
	}
	if !from.ok || from.crate != to.crate {
		return "", false
	}
	in := splitRustModulePath(from.module)
	for ; len(path) > 0 && rustCrateKeyword(path[0]); path = path[1:] {
		if path[0] == "crate" {
			in = nil
		} else if path[0] == "super" && len(in) > 0 {
			in = in[:len(in)-1]
		}
	}
	return strings.Join(append(slices.Clip(in), path...), "::"), true
}
