package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func (c *rustCargoProviders) clear() {
	c.packages.Clear()
	c.files.Clear()
}

// rustValueLookup walks declarations starting from a proven file. Candidate
// lookup by name alone loses module identity, even within a single crate.
type rustValueLookup struct {
	get     func(string) *graph.Node
	byName  func(string) []*graph.Node
	out     func(string) []*graph.Edge
	repo    string
	kind    graph.EdgeKind
	typeRef bool
	// library returns the entry file of the crate a file knows by name.
	library func(file, name string) string

	ambiguous bool
	followed  map[string]bool
	// private also follows imports that only the module and its children see.
	private bool
}

func (l *rustValueLookup) member(file, scope, name string) *graph.Node {
	var found *graph.Node
	for _, n := range l.byName(name) {
		if n.FilePath != file || n.RepoPrefix != l.repo || n.Language != "rust" || n.Meta["receiver"] != nil {
			continue
		}
		module, _ := n.Meta["scope_mod"].(string)
		if module != scope || n.Meta["rust_block_local"] == true {
			continue
		}
		if n.Kind != graph.KindPackage && n.Kind != graph.KindType && n.Kind != graph.KindConstant && n.Kind != graph.KindInterface && (n.Kind != graph.KindVariable || n.Meta["decl"] != "static") {
			continue
		}
		if found != nil && found.ID != n.ID {
			l.ambiguous = true
			return nil
		}
		found = n
	}
	return found
}

// Public re-exports may name an item inside a private implementation module.
// A private use or pub(crate) use does not grant that access.
func (l *rustValueLookup) exportedPath(file, item string) (string, bool) {
	var source string
	for _, e := range l.out(file) {
		if e.Kind != graph.EdgeImports || e.Meta["rust_public_use"] != true {
			continue
		}
		raw := rustVariantImportEvidence(e)
		if !strings.Contains(raw, item) || strings.Contains(raw, "/") {
			continue
		}
		for _, binding := range parseRustUseBindings(raw) {
			if binding.local != item {
				continue
			}
			if source != "" && source != binding.source {
				l.ambiguous = true
				return "", false
			}
			source = binding.source
		}
	}
	if source == "" {
		return item, false
	}
	return strings.TrimPrefix(strings.TrimPrefix(source, "crate::"), "self::"), true
}

// A crate root, including a custom [lib] path, owns modules beside it.
// A non-root foo.rs owns them under foo/ just like foo/mod.rs does.
func (l rustValueLookup) moduleFile(n *graph.Node, root bool) string {
	if n == nil || n.Meta["rust_default_module_file"] != true {
		return ""
	}
	dir := path.Dir(n.FilePath)
	if !root && path.Base(n.FilePath) != "mod.rs" {
		dir = strings.TrimSuffix(n.FilePath, ".rs")
	}
	stem := path.Join(dir, n.Name)
	a, b := l.get(stem+".rs"), l.get(stem+"/mod.rs")
	if (a == nil) == (b == nil) {
		return ""
	}
	if a == nil {
		a = b
	}
	return a.FilePath
}

// A source module can belong to main.rs, lib.rs, or both. Follow the
// declarations back to the caller rather than guessing by sibling filename.
func (l *rustValueLookup) crateRoot(caller string) (string, string) {
	crate, module := rustTraitCrateAndModule(caller)
	src := path.Join(crate, "src")
	if module == "" || !strings.HasPrefix(caller, src+"/") || rustNamedTypeInBinary(crate, caller) {
		return caller, ""
	}
	var root string
	hasRoot := false
	for _, base := range []string{"lib.rs", "main.rs"} {
		entry := path.Join(src, base)
		if l.get(entry) == nil {
			continue
		}
		hasRoot = true
		file := entry
		for name := range strings.SplitSeq(module, "::") {
			file = l.moduleFile(l.member(file, "", name), file == entry)
			if file == "" {
				break
			}
		}
		if file == caller {
			if root != "" {
				l.ambiguous = true
				return "", ""
			}
			root = entry
		}
	}
	if !hasRoot {
		return caller, ""
	}
	return root, module
}

func (l *rustValueLookup) lookup(file, scope, item string, public bool) *graph.Node {
	if n := l.declared(file, scope, item, public); n != nil || l.ambiguous {
		return n
	}
	return l.reexported(file, scope, item, true, public)
}

// A path of re-exports longer than this proves nothing.
const rustReexportPlaces = 64

// reexported follows the `pub use` declarations of a module to an item that
// the module does not declare: by name first, then through its globs. Each
// place is visited once.
func (l *rustValueLookup) reexported(file, scope, item string, throughGlobs, public bool) *graph.Node {
	place := file + "\x00" + scope + "\x00" + item
	if file == "" || item == "" || l.followed[place] || len(l.followed) >= rustReexportPlaces {
		return nil
	}
	if l.followed == nil {
		l.followed = map[string]bool{}
	}
	l.followed[place] = true
	name, rest, _ := strings.Cut(item, "::")
	if n := l.member(file, scope, name); l.ambiguous || n != nil && n.Kind != graph.KindPackage {
		return nil // the module's own item hides what it re-exports
	} else if n != nil {
		if n.Meta["declaration_only"] != true {
			return l.reexported(file, joinRustUsePath(scope, name), rest, true, public)
		}
		base := path.Base(file)
		return l.reexported(l.moduleFile(n, base == "lib.rs" || base == "main.rs"), "", rest, true, public)
	}
	var named string
	var globs []string
	for _, e := range l.out(file) {
		if e.Kind != graph.EdgeImports || e.Meta["reexport"] != true && !l.private || e.Meta["rust_use_scope_kind"] == "fn" ||
			public && e.Meta["rust_crate_use"] == true {
			continue
		}
		module, _ := e.Meta["scope_mod"].(string)
		raw, _ := e.Meta["rust_source_use_path"].(string)
		if module != scope || strings.Contains(raw, "/") {
			continue
		}
		for _, use := range expandRustUseTree("", normalizeRustUsePath(raw)) {
			if source, glob := strings.CutSuffix(use.source, "::*"); glob {
				if throughGlobs {
					globs = append(globs, joinRustUsePath(source, item))
				}
			} else if use.local == name {
				source = joinRustUsePath(use.source, rest)
				if named != "" && named != source {
					l.ambiguous = true
					return nil
				}
				named = source
			}
		}
	}
	if named != "" {
		// `pub use derive::Parser` can name only the macro of that name; the
		// trait then comes through a glob. An outside crate proves neither.
		n := l.spelled(file, scope, named)
		if n != nil || l.ambiguous || !l.known(file, scope, named) {
			return n
		}
	}
	var found *graph.Node
	for _, source := range globs {
		n := l.spelled(file, scope, source)
		if l.ambiguous || n != nil && found != nil && n.ID != found.ID {
			l.ambiguous = true
			return nil
		}
		if n != nil {
			found = n
		}
	}
	return found
}

// known reports whether a path starts in a module or crate of this project.
func (l *rustValueLookup) known(file, scope, raw string) bool {
	head, _, _ := strings.Cut(raw, "::")
	return head == "crate" || head == "self" || head == "super" || l.member(file, scope, head) != nil ||
		l.library != nil && l.library(file, head) != ""
}

// spelled looks up a path as a `use` in this module writes it.
func (l *rustValueLookup) spelled(file, scope, raw string) *graph.Node {
	raw = strings.TrimPrefix(raw, "self::")
	head, item, _ := strings.Cut(raw, "::")
	if head == "crate" || head == "super" {
		root, module := l.crateRoot(file)
		parts := splitRustModulePath(joinRustUsePath(module, scope))
		for head == "super" {
			if len(parts) == 0 {
				return nil
			}
			parts = parts[:len(parts)-1]
			raw = item
			head, item, _ = strings.Cut(raw, "::")
			if head != "super" {
				return l.lookup(root, "", joinRustUsePath(strings.Join(parts, "::"), raw), false)
			}
		}
		return l.lookup(root, "", item, false)
	}
	if l.member(file, scope, head) != nil || l.library == nil || l.ambiguous {
		return l.lookup(file, scope, raw, false)
	}
	if entry := l.library(file, head); entry != "" {
		defer func(private bool) { l.private = private }(l.private)
		l.private = false
		return l.lookup(entry, "", item, true)
	}
	// The module can have the head from a re-export of its own. A glob would
	// ask for the same unknown head again.
	return l.reexported(file, scope, raw, false, false)
}

// declared walks module declarations from a file to an item.
func (l *rustValueLookup) declared(file, scope, item string, public bool) *graph.Node {
	if file == "" {
		return nil
	}
	root := public || path.Base(file) == "lib.rs" || path.Base(file) == "main.rs"
	reexport := false
	if scope == "" {
		// A re-export can name the receiver of a variant or associated
		// constant as well as a standalone type.
		head, tail, more := strings.Cut(item, "::")
		if !more || isRustTypeName(head) {
			item, reexport = l.exportedPath(file, head)
			if more {
				item += "::" + tail
			}
		}
	}
	for item != "" {
		name, rest, more := strings.Cut(item, "::")
		n := l.member(file, scope, name)
		if n == nil || public && (!more || !reexport) && n.Meta["visibility"] != "public" {
			return nil
		}
		if !more {
			if l.typeRef && (n.Kind == graph.KindType || n.Kind == graph.KindInterface || n.Kind == graph.KindVariable && n.Meta["decl"] == "static") {
				return n // a use leaf names the item itself: type, trait or static
			}
			if l.kind == graph.EdgeInstantiates && n.Kind == graph.KindType && n.Meta["type_flavor"] == "struct" ||
				l.kind == graph.EdgeReferences && (n.Kind == graph.KindConstant || n.Kind == graph.KindType && n.Meta["rust_unit_struct"] == true) {
				return n
			}
			return nil
		}
		if n.Kind == graph.KindType && (l.kind == graph.EdgeReferences || l.kind == graph.EdgeInstantiates) && !strings.Contains(rest, "::") {
			member := l.get(n.ID + "." + rest)
			if member != nil && member.Kind == graph.KindConstant && l.kind == graph.EdgeReferences && (!public || member.Meta["visibility"] == "public") {
				return member
			}
			// A Type::Variant value path (unit or tuple form) names the
			// variant declaration under its enum; the enum's own
			// visibility was already checked above for public paths.
			if member != nil && member.Kind == graph.KindVariable && member.Meta["kind"] == "enum_variant" {
				return member
			}
			return nil
		}
		if n.Kind != graph.KindPackage {
			return nil
		}
		item = rest
		if n.Meta["declaration_only"] != true {
			scope = joinRustUsePath(scope, name)
			continue
		}
		file = l.moduleFile(n, root)
		if file == "" {
			return nil
		}
		scope, root = "", false
	}
	return nil
}

// A missing glob source (e.g. an external test helper) proves nothing.
// Two paths to the same declaration agree, but a second declaration or
// ambiguity within a path blocks both this scope and all outer fallbacks.
func (l *rustValueLookup) choose(e *graph.Edge, caller *graph.Node, raw string, provider func(string, string) *graph.Node) *graph.Node {
	globs, _ := e.Meta["rust_value_globs"].(string)
	if globs == "" {
		return l.rustValuePath(caller, raw, provider)
	}
	for scope := range strings.SplitSeq(globs, "\n") {
		var found *graph.Node
		for path := range strings.SplitSeq(scope, " ") {
			if strings.HasSuffix(path, "::") {
				path += raw
			}
			n := l.rustValuePath(caller, path, provider)
			if l.ambiguous || n != nil && found != nil && n.ID != found.ID {
				return nil
			}
			if n != nil {
				found = n
			}
		}
		if found != nil {
			return found
		}
	}
	return nil
}

func (r *Resolver) rustValueTarget(e *graph.Edge, raw string) *graph.Node {
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return nil
	}
	l := rustValueLookup{
		get: r.requireGetNode, out: r.callerOutEdges, repo: caller.RepoPrefix, kind: e.Kind, typeRef: e.Meta["rust_type_reference"] == true,
		byName: func(name string) []*graph.Node {
			return r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e)
		},
	}
	l.library = func(file, name string) string {
		entry, _ := r.rustValueProviders.lookup(l.get, caller.RepoPrefix, file, name)
		return entry
	}
	return l.choose(e, caller, raw, func(head, item string) *graph.Node {
		entry, _ := r.rustValueProviders.lookup(l.get, caller.RepoPrefix, caller.FilePath, head)
		if entry == "" && e.Meta["rust_value_globs"] != nil && caller.RepoPrefix != "" {
			// A resolved local edge will not be visited by the cross-repo
			// pass. Leave mixed choices open until imports are settled.
			for _, imp := range r.callerOutEdges(caller.FilePath) {
				if imp.Kind == graph.EdgeImports && (imp.CrossRepo || graph.UnresolvedName(imp.To) == "import::"+head) {
					l.ambiguous = true
					return nil
				}
			}
		}
		target := l.lookup(entry, "", item, true)
		if target == nil || !r.externWorkspaceEligible(e, target, head) || !rustValueSameProject(caller, target) {
			return nil
		}
		return target
	})
}

func (l *rustValueLookup) rustValuePath(caller *graph.Node, raw string, provider func(string, string) *graph.Node) *graph.Node {
	n := l.rustValuePathThrough(caller, raw, provider)
	if n == nil && !l.ambiguous {
		// A module sees the private imports of the modules around it.
		l.private, l.followed = true, nil
		n = l.rustValuePathThrough(caller, raw, provider)
		l.private = false
	}
	l.followed = nil
	return n
}

func (l *rustValueLookup) rustValuePathThrough(caller *graph.Node, raw string, provider func(string, string) *graph.Node) *graph.Node {
	l.repo = caller.RepoPrefix
	scope, _ := caller.Meta["scope_mod"].(string)
	head, item, qualified := strings.Cut(strings.TrimPrefix(raw, "::"), "::")
	if !qualified {
		return l.declared(caller.FilePath, scope, raw, false) // imports are already expanded
	}
	if head == "self" {
		return l.lookup(caller.FilePath, scope, item, false)
	}
	if head == "crate" || head == "super" {
		file, module := l.crateRoot(caller.FilePath)
		if head == "super" {
			parts := splitRustModulePath(joinRustUsePath(module, scope))
			for strings.HasPrefix(raw, "super::") {
				if len(parts) == 0 {
					return nil
				}
				parts = parts[:len(parts)-1]
				raw = strings.TrimPrefix(raw, "super::")
			}
			item = joinRustUsePath(strings.Join(parts, "::"), raw)
		}
		return l.lookup(file, "", item, false)
	}
	if n := l.member(caller.FilePath, scope, head); n != nil && n.Kind == graph.KindPackage {
		return l.lookup(caller.FilePath, scope, raw, false)
	}
	defer func(private bool) { l.private = private }(l.private)
	l.private = false
	return provider(head, item)
}

// Binding replaces the unresolved spelling with a declaration ID. Keep
// qualifications which would otherwise be lost if the target is parked.
func bindRustValue(e *graph.Edge, path string, target *graph.Node) {
	if path != target.Name {
		e.Meta["rust_value_path"] = path
	}
	e.To = target.ID
}

func rustValueSameProject(caller, target *graph.Node) bool {
	return caller.ProjectID == "" || target.ProjectID == "" || caller.ProjectID == target.ProjectID
}

func (cr *CrossRepoResolver) rustCrossRepoValue(e *graph.Edge, raw string) *graph.Node {
	file := cr.rustImportsByFile[cr.callerFileID(e)]
	mixed := e.Meta["rust_value_globs"] != nil
	if file == nil && !mixed {
		return nil
	}
	caller := cr.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return nil
	}
	l := rustValueLookup{get: cr.requireGetNode, out: cr.cachedOutEdges, byName: cr.cachedFindNodesByName, kind: e.Kind, typeRef: e.Meta["rust_type_reference"] == true}
	l.library = func(file, name string) string {
		entry, _ := cr.rustValueProviders.lookup(l.get, l.repo, file, name)
		return entry
	}
	return l.choose(e, caller, raw, func(head, item string) *graph.Node {
		// In a mixed scope a Cargo path dependency can compete with a
		// reachable foreign library just as a local crate:: module can.
		if mixed {
			if entry, _ := cr.rustValueProviders.lookup(l.get, caller.RepoPrefix, caller.FilePath, head); entry != "" {
				target := l.lookup(entry, "", item, true)
				if target == nil || !rustValueSameProject(caller, target) || !cr.crossWorkspaceEligible(cr.callerWorkspaceID(e), candidateWorkspaceID(target), head) {
					return nil
				}
				return target
			}
		}
		if file == nil {
			return nil
		}
		lib := file.libraries[head]
		if item == "" || !isCrossRepoHop(cr.callerRepoPrefix(e), lib.repo) || !cr.reachabilityChecker(e)(lib.repo) {
			return nil
		}
		var entry string
		if pkg := cr.requireGetNode(path.Join(lib.root, "Cargo.toml::[package]")); pkg == nil {
			entry = path.Join(lib.root, "src/lib.rs")
		} else if pkg.RepoPrefix == lib.repo && pkg.Meta["cargo_library_name"] == head {
			entry = rustValueLibrary(pkg)
		}
		l.repo = lib.repo
		target := l.lookup(entry, "", item, true)
		if target == nil || !rustValueSameProject(caller, target) || !cr.crossWorkspaceEligible(cr.callerWorkspaceID(e), candidateWorkspaceID(target), "") {
			return nil
		}
		return target
	})
}
