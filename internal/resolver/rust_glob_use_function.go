package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustUseLookup is what the use lines of a file give a bare call in it: the
// module an explicit use for the name is about, the glob modules in scope,
// and whether an explicit use for the name is in scope at all.
type rustUseLookup struct {
	path     []string
	inline   bool
	globs    []rustGlobUse
	explicit bool
	seesFile bool
}

// rustGlobUse is one module a glob use takes all names from, as written.
type rustGlobUse struct {
	path   []string
	inline bool // the use is in the caller's function or inline module
}

// rustGlobUsedFunction follows a glob use that brings the name of a bare call
// into scope to the function it leads to, or returns nil:
//
//	use lemon_db::connection::*;
//	let conn = get_conn(pool);
//
// It runs only when no explicit use for the name is in scope: an explicit
// import shadows every glob, and a glob in the caller's function or inline
// module shadows one at the root of its file. A name brought in by more than
// one glob candidate, or by none, resolves to nothing here, and if every glob is
// of another crate, no same-named function elsewhere takes its place. Visibility is checked for glob matches: a
// candidate outside the caller's crate must be public, and a private one is
// visible only in its own module and below it; a module named directly
// across crates must be declared public. A bare super::* glob is never bound
// here: rustParentGlobFunction, which runs first, owns that shape and has
// already declined it, so its matches only count towards ambiguity.
func (r *Resolver) rustGlobUsedFunction(e *graph.Edge, name string, candidates []*graph.Node, lookup rustUseLookup) (*graph.Node, bool) {
	if e.Kind != graph.EdgeCalls || e.Meta["rust_bare_call"] != true || e.Meta["rust_macro"] != nil || graph.UnresolvedName(e.To) != name {
		return nil, false
	}
	if lookup.explicit {
		return nil, false // an explicit import in scope binds the name
	}
	if len(lookup.globs) == 0 {
		return nil, false
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil {
		return nil, false
	}
	globs := r.rustRewriteGlobAliases(e, caller, lookup.globs, lookup.seesFile)
	blocked := false // every glob in scope is of another crate
	for _, glob := range globs {
		if glob.inline || lookup.seesFile {
			if blocked = r.rustLeavesCrate(glob.path[0], e.FilePath); !blocked {
				break
			}
		}
	}
	var providers rustCargoProviders
	_, in := rustFactoryModule(caller)
	from := r.rustUsePlace(e.FilePath)
	if !from.src && !strings.Contains(strings.TrimPrefix(e.FilePath, from.crate+"/"), "/") {
		from.module = "" // the root of its own crate
	}
	for pass := range 2 {
		inline := pass == 0
		if !inline && !lookup.seesFile {
			continue
		}
		place := from
		if inline {
			place = from.in(caller)
		}
		var target *graph.Node
		superOnly := false
		for _, n := range candidates {
			if n.Kind != graph.KindFunction || n.Language != "rust" || nodeReceiverType(n) != "" {
				continue
			}
			if _, module := rustFactoryModule(n); n.FilePath == e.FilePath && module == in {
				return nil, false // what the module of the caller declares comes first
			}
			if n.Meta["rust_root_function"] != true && n.Meta["scope_mod"] == nil {
				continue // a function inside another one can't be imported
			}
			if !r.rustGlobVisible(n, place) {
				continue
			}
			declared := r.rustUsePlace(n.FilePath).in(n)
			matched, viaSuper := false, true
			for _, glob := range globs {
				if glob.inline != inline {
					continue
				}
				path := glob.path
				if !rustCrateKeyword(glob.path[0]) {
					// A manifest in the graph decides which crate the
					// head names: an undeclared dep, or one whose
					// library lives elsewhere, matches nothing here. A
					// renamed dependency is named by its library here,
					// not by the alias the manifest gives it.
					providerFile, scoped := providers.lookup(r.cachedGetNode, caller.RepoPrefix, e.FilePath, glob.path[0])
					if scoped {
						if providerFile == "" || declared.crate != r.rustUsePlace(providerFile).crate {
							continue
						}
						if lib := r.rustLibraryOf(n); lib != "" && lib != path[0] {
							path = append([]string{lib}, path[1:]...)
						}
					}
				}
				if !r.rustPathReaches(path, place, n, 4) {
					continue
				}
				if module, ok := r.rustModuleInCrate(path, place, declared, n); ok && module == declared.module &&
					!r.rustGlobModuleChainVisible(declared, place) {
					continue // the glob names the module directly, across a private declaration
				}
				matched = true
				if !rustPureSuperGlob(path) {
					viaSuper = false
				}
			}
			if !matched {
				continue
			}
			if target != nil && target.ID != n.ID {
				return nil, blocked // brought in by globs naming different functions
			}
			target, superOnly = n, viaSuper
		}
		if target != nil {
			if superOnly {
				return nil, false
			}
			return target, false
		}
	}
	return nil, blocked
}

// rustRewriteGlobAliases expands a glob whose first segment is a name a use
// line of the file binds to a module: in
//
//	use dep::mod as alias;
//	use alias::*;
//
// the glob is dep::mod. A child module of the file shadows such a binding,
// and a keyword segment needs none. The slice is copied on the first rewrite.
func (r *Resolver) rustRewriteGlobAliases(e *graph.Edge, caller *graph.Node, globs []rustGlobUse, seesFile bool) []rustGlobUse {
	rewritten, copied := globs, false
	for i := range rewritten {
		for range 3 {
			path := rewritten[i].path
			if len(path) == 0 || rustCrateKeyword(path[0]) {
				break
			}
			if child := r.cachedGetNode(e.FilePath + "::" + path[0]); child != nil && child.Kind == graph.KindPackage {
				break
			}
			source, ok := r.rustGlobAliasSource(e, caller, path[0], rewritten[i].inline, seesFile)
			if !ok || source == "" {
				break
			}
			segments := strings.Split(source, "::")
			if len(segments) == 0 || segments[0] == path[0] && len(segments) == 1 {
				break
			}
			if !copied {
				rewritten, copied = slices.Clone(globs), true
			}
			next := make([]string, 0, len(segments)+len(path)-1)
			next = append(next, segments...)
			rewritten[i].path = append(next, path[1:]...)
		}
	}
	return rewritten
}

// rustGlobAliasSource returns the path the name head is bound to by a use in
// scope for a glob of the given tier, if exactly one is.
func (r *Resolver) rustGlobAliasSource(e *graph.Edge, caller *graph.Node, head string, inlineGlob, seesFile bool) (string, bool) {
	var inner, root string
	var innerBad, rootBad bool
	for _, use := range r.callerOutEdges(e.FilePath) {
		if use.Kind != graph.EdgeImports {
			continue
		}
		nonRoot := use.Meta["rust_use_non_root"] == true
		if nonRoot && (!inlineGlob || !r.rustUseInScope(caller, use)) {
			continue
		}
		bind := func(slot *string, bad *bool, source string) {
			if *slot != "" && *slot != source {
				*bad = true
			} else {
				*slot = source
			}
		}
		if use.Meta["extern_crate"] == true {
			crate := strings.TrimPrefix(use.To, "unresolved::import::")
			local := crate
			if alias, _ := use.Meta["alias"].(string); alias != "" {
				local = alias
			}
			if local == head && crate != "" {
				bind(&root, &rootBad, crate)
			}
			continue
		}
		raw, _ := use.Meta["rust_source_use_path"].(string)
		if !strings.Contains(raw, head) {
			continue
		}
		for _, binding := range expandRustUseTree("", normalizeRustUsePath(raw)) {
			if binding.local != head {
				continue
			}
			if nonRoot {
				bind(&inner, &innerBad, normalizeRustUsePath(binding.source))
			} else {
				bind(&root, &rootBad, normalizeRustUsePath(binding.source))
			}
		}
	}
	if inlineGlob && inner != "" && !innerBad {
		return inner, true
	}
	if innerBad || rootBad || root == "" || inlineGlob && !seesFile {
		return "", false
	}
	return root, true
}

// rustPureSuperGlob reports whether a glob path is only super segments, as in
// use super::*; the parent-glob resolver owns that shape.
func rustPureSuperGlob(path []string) bool {
	return len(path) > 0 && !slices.ContainsFunc(path, func(part string) bool { return part != "super" })
}

// rustGlobVisible reports whether n may be named in callerPlace through a
// glob: a public function anywhere, a pub(crate) one only in its own crate,
// and a private one only in its module and the modules below it.
func (r *Resolver) rustGlobVisible(n *graph.Node, callerPlace rustPlace) bool {
	visibility, _ := n.Meta["visibility"].(string)
	if visibility == "public" {
		return true
	}
	declared := r.rustUsePlace(n.FilePath)
	if !declared.ok || !callerPlace.ok || declared.crate != callerPlace.crate {
		return false
	}
	if visibility == "internal" {
		return true
	}
	module := declared.in(n).module
	return module == "" || callerPlace.module == module || strings.HasPrefix(callerPlace.module, module+"::")
}

// rustGlobModuleChainVisible reports whether the modules named directly by a
// glob path may be entered from callerPlace. Only declarations found in the
// module's own files count: across crates each must be public, and a private
// one is visible only in its parent module and below. A module reached
// through a re-export is not named directly and is not checked here.
func (r *Resolver) rustGlobModuleChainVisible(declared, callerPlace rustPlace) bool {
	segments := splitRustModulePath(declared.module)
	if len(segments) == 0 {
		return true
	}
	cross := !callerPlace.ok || callerPlace.crate != declared.crate
	base := declared.crate + "/"
	if declared.src {
		base += "src/"
	}
	base = strings.TrimPrefix(base, "/")
	for i, segment := range segments {
		var files []string
		if i == 0 {
			files = []string{base + "lib.rs", base + "main.rs"}
		} else {
			under := strings.ReplaceAll(strings.Join(segments[:i], "::"), "::", "/")
			files = []string{base + under + ".rs", base + under + "/mod.rs"}
		}
		var declaration *graph.Node
		for _, file := range files {
			if node := r.cachedGetNode(file + "::" + segment); node != nil && node.Kind == graph.KindPackage {
				declaration = node
				break
			}
		}
		if declaration == nil {
			continue
		}
		visibility, _ := declaration.Meta["visibility"].(string)
		switch {
		case visibility == "public":
			continue
		case cross:
			return false
		case visibility == "internal":
			continue
		case i == 0:
			continue // a root module's private items are visible in the whole crate
		}
		parent := strings.Join(segments[:i], "::")
		if callerPlace.module != parent && !strings.HasPrefix(callerPlace.module, parent+"::") {
			return false
		}
	}
	return true
}
