package resolver

import (
	"path"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

func (c *rustCargoProviders) clear() {
	c.packages.Clear()
	c.files.Clear()
	c.items.Clear()
	c.uses.Clear()
	c.roots.Clear()
	c.answers.Clear()
	c.mountEvidence.Clear()
	c.typeRoots.Clear()
}

type rustItemKey struct {
	scope, name string
}

// itemsOf returns what a file declares outside of blocks and impls, by inline
// module and name. An entry without a node has two declarations.
func (c *rustCargoProviders) itemsOf(read func(string) []*graph.Node, file string) map[rustItemKey]*graph.Node {
	load, ok := c.items.Load(file)
	if !ok {
		load, _ = c.items.LoadOrStore(file, sync.OnceValue(func() map[rustItemKey]*graph.Node {
			items := make(map[rustItemKey]*graph.Node)
			for _, n := range read(file) {
				if n.FilePath != file || n.Language != "rust" || n.Meta["receiver"] != nil || n.Meta["rust_block_local"] == true || n.Meta["synthetic"] == true {
					continue
				}
				switch n.Kind {
				case graph.KindPackage, graph.KindType, graph.KindConstant, graph.KindInterface:
				case graph.KindVariable:
					if n.Meta["decl"] != "static" {
						continue
					}
				default:
					continue
				}
				scope, _ := n.Meta["scope_mod"].(string)
				key := rustItemKey{scope, n.Name}
				if have, seen := items[key]; seen && (have == nil || have.ID != n.ID) {
					n = rustSameModule(have, n)
				}
				items[key] = n
			}
			return items
		}))
	}
	return load.(func() map[rustItemKey]*graph.Node)()
}

// rustSameModule returns the module that two declarations share: `mod sync;`
// under one cfg and `pub mod sync;` under another read the same file.
func rustSameModule(a, b *graph.Node) *graph.Node {
	if a == nil || a.Kind != graph.KindPackage || b.Kind != graph.KindPackage {
		return nil
	}
	for _, key := range []string{"declaration_only", "rust_default_module_file", "rust_module_path", "rust_mount_blocked"} {
		if a.Meta[key] != b.Meta[key] {
			return nil
		}
	}
	if b.Meta["visibility"] == "public" {
		return b
	}
	return a
}

// rustUseItem is one name that a module's `use` brings in, or a glob, which
// has no name.
type rustUseItem struct {
	name, source        string
	reexport, crateOnly bool
}

// usesOf returns the `use` declarations of a file's modules.
func (c *rustCargoProviders) usesOf(out func(string) []*graph.Edge, file string) map[string][]rustUseItem {
	load, ok := c.uses.Load(file)
	if !ok {
		load, _ = c.uses.LoadOrStore(file, sync.OnceValue(func() map[string][]rustUseItem {
			uses := make(map[string][]rustUseItem)
			for _, e := range out(file) {
				raw, _ := e.Meta["rust_source_use_path"].(string)
				if e.Kind != graph.EdgeImports || e.Meta["rust_use_scope_kind"] == "fn" || strings.Contains(raw, "/") {
					continue
				}
				scope, _ := e.Meta["scope_mod"].(string)
				for _, use := range expandRustUseTree("", normalizeRustUsePath(raw)) {
					one := rustUseItem{name: use.local, source: use.source, reexport: e.Meta["reexport"] == true, crateOnly: e.Meta["rust_crate_use"] == true}
					if source, glob := strings.CutSuffix(use.source, "::*"); glob {
						one.name, one.source = "", source
					}
					uses[scope] = append(uses[scope], one)
				}
			}
			return uses
		}))
	}
	return load.(func() map[string][]rustUseItem)()
}

// rustValueLookup walks declarations starting from a proven file. Candidate
// lookup by name alone loses module identity, even within a single crate.
type rustValueLookup struct {
	get     func(string) *graph.Node
	nodes   func(file string) []*graph.Node
	out     func(string) []*graph.Edge
	shared  *rustCargoProviders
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
	if file == "" {
		return nil
	}
	n, ok := l.shared.itemsOf(l.nodes, file)[rustItemKey{scope, name}]
	if n == nil {
		l.ambiguous = l.ambiguous || ok
		return nil
	}
	if n.RepoPrefix != l.repo {
		return nil
	}
	return n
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
	if n == nil {
		return ""
	}
	if own, _ := n.Meta["rust_module_path"].(string); own != "" && n.Meta["rust_mount_blocked"] != true && n.Meta["scope_mod"] == nil {
		if file := l.get(path.Join(path.Dir(n.FilePath), own)); file != nil {
			return file.FilePath
		}
		return ""
	}
	if n.Meta["rust_default_module_file"] != true {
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
	place := rustValuePlace{repo: l.repo, file: caller}
	if have, ok := l.shared.roots.Load(place); ok {
		root := have.(rustValueRoot)
		l.ambiguous = l.ambiguous || root.ambiguous
		return root.file, root.module
	}
	before := l.ambiguous
	l.ambiguous = false
	file, module := l.findCrateRoot(caller)
	l.shared.roots.Store(place, rustValueRoot{file, module, l.ambiguous})
	l.ambiguous = l.ambiguous || before
	return file, module
}

type rustValueRoot struct {
	file, module string
	ambiguous    bool
}

func (l *rustValueLookup) findCrateRoot(caller string) (string, string) {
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

// rustValuePlace is a question that many files ask in one pass: what a path
// means from the root of a crate.
type rustValuePlace struct {
	repo, file, item         string
	kind                     graph.EdgeKind
	typeRef, public, private bool
}

type rustValueAnswer struct {
	node      *graph.Node
	ambiguous bool
}

// fromRoot looks up a path from the root of a crate and keeps the answer for
// the rest of the pass.
func (l *rustValueLookup) fromRoot(file, item string, public bool) *graph.Node {
	if l.ambiguous || len(l.followed) > 0 {
		return l.lookup(file, "", item, public)
	}
	place := rustValuePlace{l.repo, file, item, l.kind, l.typeRef, public, l.private}
	if have, ok := l.shared.answers.Load(place); ok {
		answer := have.(rustValueAnswer)
		l.ambiguous = answer.ambiguous
		return answer.node
	}
	n := l.lookup(file, "", item, public)
	l.shared.answers.Store(place, rustValueAnswer{n, l.ambiguous})
	return n
}

func (l *rustValueLookup) lookup(file, scope, item string, public bool) *graph.Node {
	if n := l.declared(file, scope, item, public); n != nil || l.ambiguous {
		return n
	}
	return l.reexported(file, scope, item, true, public)
}

// A path of re-exports longer than this proves nothing.
const rustReexportPlaces = 512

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
	for _, use := range l.shared.usesOf(l.out, file)[scope] {
		if !use.reexport && !l.private || public && use.crateOnly {
			continue
		}
		switch use.name {
		case "":
			if throughGlobs {
				globs = append(globs, joinRustUsePath(use.source, item))
			}
		case name:
			source := joinRustUsePath(use.source, rest)
			if named != "" && named != source {
				l.ambiguous = true
				return nil
			}
			named = source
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

// rustValueTarget returns what a written path names, and whether the path
// proves it.
func (r *Resolver) rustValueTarget(e *graph.Edge, raw string) (*graph.Node, bool) {
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return nil, false
	}
	l := rustValueLookup{
		get: r.requireGetNode, nodes: r.graph.GetFileNodes, out: r.callerOutEdges, shared: &r.rustValueProviders,
		repo: caller.RepoPrefix, kind: e.Kind, typeRef: e.Meta["rust_type_reference"] == true,
	}
	l.library = func(file, name string) string {
		entry, _ := r.rustValueProviders.lookup(l.get, caller.RepoPrefix, file, name)
		return entry
	}
	target := l.choose(e, caller, raw, func(head, item string) *graph.Node {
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
		target := l.fromRoot(entry, item, true)
		if target == nil || !r.externWorkspaceEligible(e, target, head) || !rustValueSameProject(caller, target) {
			return nil
		}
		return target
	})
	if target != nil || e.Meta["rust_value_globs"] != nil {
		return target, true
	}
	target = l.onlyBelow(caller, raw, func(name string) []*graph.Node {
		return r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e)
	})
	if target != nil && !rustValueSameProject(caller, target) {
		return nil, false
	}
	return target, false
}

// onlyBelow finds what a path names when its last module neither declares nor
// re-exports the name: a macro may do that. Then the only declaration of the
// name in that module's folder is meant, unless a `use` says otherwise.
func (l *rustValueLookup) onlyBelow(caller *graph.Node, raw string, named func(string) []*graph.Node) *graph.Node {
	if l.ambiguous || !strings.Contains(raw, "::") || strings.HasPrefix(raw, "::") {
		return nil
	}
	l.repo = caller.RepoPrefix
	scope, _ := caller.Meta["scope_mod"].(string)
	file, item := caller.FilePath, strings.TrimPrefix(raw, "self::")
	switch head, rest, _ := strings.Cut(item, "::"); {
	case head == "crate" || head == "super":
		root, module := l.crateRoot(file)
		parts := splitRustModulePath(joinRustUsePath(module, scope))
		if head == "crate" {
			parts, item = nil, rest
		}
		for strings.HasPrefix(item, "super::") {
			if len(parts) == 0 {
				return nil
			}
			parts, item = parts[:len(parts)-1], strings.TrimPrefix(item, "super::")
		}
		file, scope, item = root, "", joinRustUsePath(strings.Join(parts, "::"), item)
	case l.member(file, scope, head) == nil && l.library != nil:
		if entry := l.library(file, head); entry != "" {
			file, scope, item = entry, "", rest
		}
	}
	name, rest, more := strings.Cut(item, "::")
	for ; more && !isRustTypeName(name); name, rest, more = strings.Cut(rest, "::") {
		if n := l.member(file, scope, name); n == nil || n.Kind != graph.KindPackage {
			return nil
		} else if n.Meta["declaration_only"] == true {
			base := path.Base(file)
			file, scope = l.moduleFile(n, base == "lib.rs" || base == "main.rs"), ""
		} else {
			scope = joinRustUsePath(scope, name)
		}
		if file == "" {
			return nil
		}
	}
	if scope != "" || !isRustTypeName(name) || l.ambiguous || l.member(file, scope, name) != nil {
		return nil
	}
	for _, use := range l.shared.usesOf(l.out, file)[scope] {
		if use.name == name || use.name == "" && !l.known(file, scope, use.source) {
			return nil
		}
	}
	dir := path.Dir(file)
	switch path.Base(file) {
	case "lib.rs", "main.rs", "mod.rs":
	default:
		dir = strings.TrimSuffix(file, ".rs")
	}
	var only *graph.Node
	for _, n := range named(name) {
		if n == nil || n.Language != "rust" || n.RepoPrefix != l.repo || n.Meta["rust_block_local"] == true || n.Meta["synthetic"] == true ||
			n.Kind != graph.KindType && n.Kind != graph.KindInterface || !strings.HasPrefix(n.FilePath, dir+"/") {
			continue
		}
		if only != nil && only.ID != n.ID {
			return nil
		}
		only = n
	}
	if only == nil {
		return nil
	}
	scope, _ = only.Meta["scope_mod"].(string)
	if more {
		name += "::" + rest
	}
	return l.declared(only.FilePath, scope, name, false)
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
	// A leading :: is an absolute extern-prelude path. Preserve that
	// meaning before normalization strips it into a crate-relative
	// spelling: `::serde::Serialize` is not the local `mod serde`,
	// so it goes straight to the extern provider and never to the
	// local member shortcut below.
	absolute := strings.HasPrefix(raw, "::") && !strings.HasPrefix(raw, "::crate::")
	head, item, qualified := strings.Cut(strings.TrimPrefix(raw, "::"), "::")
	if absolute && qualified {
		defer func(private bool) { l.private = private }(l.private)
		l.private = false
		return provider(head, item)
	}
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
		return l.fromRoot(file, item, false)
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
	l := rustValueLookup{get: cr.requireGetNode, nodes: cr.graph.GetFileNodes, out: cr.cachedOutEdges, shared: &cr.rustValueProviders, kind: e.Kind, typeRef: e.Meta["rust_type_reference"] == true}
	l.library = func(file, name string) string {
		entry, _ := cr.rustValueProviders.lookup(l.get, l.repo, file, name)
		return entry
	}
	return l.choose(e, caller, raw, func(head, item string) *graph.Node {
		// In a mixed scope a Cargo path dependency can compete with a
		// reachable foreign library just as a local crate:: module can.
		if mixed {
			if entry, _ := cr.rustValueProviders.lookup(l.get, caller.RepoPrefix, caller.FilePath, head); entry != "" {
				target := l.fromRoot(entry, item, true)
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
		target := l.fromRoot(entry, item, true)
		if target == nil || !rustValueSameProject(caller, target) || !cr.crossWorkspaceEligible(cr.callerWorkspaceID(e), candidateWorkspaceID(target), "") {
			return nil
		}
		return target
	})
}
