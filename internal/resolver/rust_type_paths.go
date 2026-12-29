package resolver

import (
	"path"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// Only an unqualified type name without explicit import evidence can fall
// through to the generic cascade. A missing qualified target is not a
// license to bind a same-named type from another module.
//
// Resolution is mount-aware but small: paths start from the caller's
// own module (rustCallModule{file, scope}) or, for crate::, from the
// caller's actual crate root — found by climbing proven mounts from
// the caller, never by preferring lib.rs over main.rs by filename.
// Segments walk actual `mod` declarations over pass-local immutable
// per-file evidence (built once per file through rustModuleCalls,
// then read lock-free from sync.Maps). A declared mount that cannot
// be resolved (blocked, competing, missing file) fails closed, as
// does a missing declaration when the crate root is known: an
// unmounted file that merely shares the conventional path is not
// proof. The file-derived matcher remains only for the narrow case
// of no known crate root. Explicit re-exports at the reached module
// are followed with ambiguity and cycle guards. Bindings keep the
// extractor's origin: a parameter's verified typed_as stays
// AST-inferred, which the impact traversal requires.
func (r *Resolver) bindRustQualifiedTypePath(e *graph.Edge, raw string, stats *ResolveStats) bool {
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return false
	}
	target, proven := r.rustQualifiedTypeTarget(e, r.rustCallerWithEdgeScope(e, caller), raw)
	if target != nil {
		e.To = target.ID
		stats.Resolved++
		return true
	}
	if proven {
		stats.Unresolved++
		return true
	}
	return false
}

// rustCallerWithEdgeScope returns a shallow copy of caller carrying
// the inline scope the extractor stamped on a file-owned edge, so
// paths written inside a nested module resolve against that module
// instead of the file root.
func (r *Resolver) rustCallerWithEdgeScope(e *graph.Edge, caller *graph.Node) *graph.Node {
	scope, _ := e.Meta["rust_scope_mod"].(string)
	if scope == "" {
		return caller
	}
	if cur, _ := caller.Meta["scope_mod"].(string); cur == scope {
		return caller
	}
	clone := *caller
	meta := make(map[string]any, len(caller.Meta)+1)
	for k, v := range caller.Meta {
		meta[k] = v
	}
	meta["scope_mod"] = scope
	clone.Meta = meta
	return &clone
}

func (r *Resolver) rustQualifiedTypeTarget(e *graph.Edge, caller *graph.Node, raw string) (*graph.Node, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || caller == nil {
		return nil, false
	}
	if strings.HasPrefix(raw, "::") {
		trimmed := strings.TrimPrefix(raw, "::")
		if !strings.HasPrefix(trimmed, "crate::") {
			return nil, true // absolute extern-prelude path: never a local namesake
		}
		raw = trimmed
	}
	if strings.HasPrefix(raw, rustAbsoluteImport+"::") {
		return nil, true
	}
	proven := strings.Contains(raw, "::")
	head, tail, qualified := strings.Cut(raw, "::")
	if head != "crate" && head != "self" && head != "super" {
		source, found, ambiguous := r.rustFileUseSource(caller, head)
		if ambiguous {
			return nil, true
		}
		if found {
			raw = source
			if qualified {
				raw += "::" + tail
			}
			proven = true
		}
	}
	if strings.HasPrefix(raw, rustAbsoluteImport+"::") {
		return nil, true // `use ::serde::Serialize as Wire`: extern, never local
	}
	find := func(name, repo string) []*graph.Node {
		candidates := r.cachedFindNodesByNameInRepoForEdge(name, repo, e)
		candidates = r.dropRustExampleCandidates(repo, caller.FilePath, candidates)
		// Block-local, impl-local, and associated declarations share
		// the type namespace's spelling but are not module types: a
		// module path can never name them, and counting them would
		// falsely ambiguous-block the real declaration beside them.
		// The cached finder slice is shared — copy only when filtering.
		var out []*graph.Node
		filtered := false
		for i, n := range candidates {
			if n != nil && (n.Meta["rust_block_local"] == true || n.Meta["rust_in_impl"] == true || n.Meta["type_flavor"] == "associated_type") {
				if !filtered {
					filtered = true
					out = append(out, candidates[:i]...)
				}
				continue
			}
			if filtered {
				out = append(out, n)
			}
		}
		if !filtered {
			return candidates
		}
		return out
	}
	// A derive can imply a trait implementation, never an implementation
	// of a same-named struct. Keep the annotation when the trait is external.
	kinds := []graph.NodeKind{graph.KindType, graph.KindInterface}
	derive := e.Meta["via"] == "derive"
	if derive {
		kinds = []graph.NodeKind{graph.KindInterface}
	}
	if target, settled, applicable := r.rustMountTypeTarget(caller, raw, kinds, find); applicable {
		if derive {
			return target, true
		}
		return target, proven || settled
	}
	target := rustNamedTypeInScopeKinds(r.graph, nil, caller, raw, find, kinds...)
	if derive {
		return target, true
	}
	return target, proven
}

// --- Immutable per-file mount evidence --------------------------------

type rustMountChild struct {
	decl   *graph.Node
	module rustCallModule
}

// rustMountEvidence is one file's resolved module surface: every
// `mod` declaration's child module (through the same child() rules
// the scope pass uses, cfg duplicates included) and every use
// binding fileUses would report. Built once per pass per file; walks
// afterwards read only these maps.
type rustMountEvidence struct {
	decls map[rustModuleUseKey]rustModuleChild
	uses  map[rustModuleUseKey]rustModuleUse
}

func (r *Resolver) rustMountEvidenceFor(repo, file string) *rustMountEvidence {
	key := repo + "\x00" + file
	load, ok := r.rustValueProviders.mountEvidence.Load(key)
	if !ok {
		load, _ = r.rustValueProviders.mountEvidence.LoadOrStore(key, sync.OnceValue(func() *rustMountEvidence {
			calls := &rustModuleCalls{g: r.graph}
			ev := &rustMountEvidence{
				decls: make(map[rustModuleUseKey]rustModuleChild),
				uses:  make(map[rustModuleUseKey]rustModuleUse),
			}
			for k, u := range calls.fileUses(file).named {
				ev.uses[k] = u
			}
			seen := make(map[rustModuleUseKey]bool)
			for _, n := range r.graph.GetFileNodes(file) {
				if n == nil || n.Kind != graph.KindPackage || n.Language != "rust" || n.RepoPrefix != repo || n.Meta["rust_block_local"] == true {
					continue
				}
				scope, _ := n.Meta["scope_mod"].(string)
				k := rustModuleUseKey{scope: scope, name: n.Name}
				if seen[k] {
					continue
				}
				seen[k] = true
				child := calls.child(repo, rustCallModule{file: file, scope: scope}, n.Name)
				ev.decls[k] = rustModuleChild{decl: child.decl, module: child.module}
			}
			return ev
		}))
	}
	return load.(func() *rustMountEvidence)()
}

func (r *Resolver) rustMountChildModule(repo string, at rustCallModule, name string) rustModuleChild {
	return r.rustMountEvidenceFor(repo, at.file).decls[rustModuleUseKey{scope: at.scope, name: name}]
}

func (r *Resolver) rustMountUse(repo string, at rustCallModule, name string) (rustModuleUse, bool) {
	u, ok := r.rustMountEvidenceFor(repo, at.file).uses[rustModuleUseKey{scope: at.scope, name: name}]
	return u, ok
}

// rustMountParent mirrors rustModuleCalls.parent over the evidence:
// inline scopes trim in place; file modules climb to the unique
// parent file whose declaration denotes this module.
func (r *Resolver) rustMountParent(repo string, at rustCallModule) rustCallModule {
	if at.scope != "" {
		if i := strings.LastIndex(at.scope, "::"); i >= 0 {
			at.scope = at.scope[:i]
		} else {
			at.scope = ""
		}
		return at
	}
	if at.root() {
		return rustCallModule{}
	}
	dir, name := path.Split(at.dir())
	dir = path.Clean(dir)
	parents := []string{dir + ".rs", path.Join(dir, "mod.rs")}
	if path.Base(dir) == "src" || dir == "." {
		parents = []string{path.Join(dir, "lib.rs"), path.Join(dir, "main.rs")}
	}
	var parent rustCallModule
	for _, file := range parents {
		candidate := rustCallModule{file: file}
		if r.rustMountChildModule(repo, candidate, name).module != at {
			continue
		}
		if parent.file != "" {
			return rustCallModule{}
		}
		parent = candidate
	}
	return parent
}

// rustMountVisible mirrors rustModuleCalls.visible for same-crate
// callers (external=false) over the evidence parent walk.
func (r *Resolver) rustMountVisible(repo string, from, owner rustCallModule, visibility string) bool {
	switch {
	case visibility == "pub" || visibility == "crate":
		return true
	case strings.HasPrefix(visibility, "crate::"):
		_, module := rustTraitCrateAndModule(from.file)
		module = joinRustUsePath(module, from.scope)
		within := strings.TrimPrefix(visibility, "crate::")
		return module == within || strings.HasPrefix(module, within+"::")
	case visibility != "self":
		for _, part := range strings.Split(visibility, "::") {
			if part != "super" || owner.file == "" {
				return false
			}
			owner = r.rustMountParent(repo, owner)
		}
	}
	for step := 0; from.file != "" && step < 64; step++ {
		if from == owner {
			return true
		}
		from = r.rustMountParent(repo, from)
	}
	return false
}

// --- Mount-aware resolution -------------------------------------------

type rustMountTypeResult struct {
	target     *graph.Node
	settled    bool
	applicable bool
}

// rustCallerCrateRoot climbs proven mounts from the caller's own
// module to its crate root file: a module mounted only by main.rs
// roots at main.rs even when lib.rs exists beside it. Falls back to
// direct derivation (lib.rs preferred, then main.rs; binary roots
// by path shape) when the climb cannot reach a root.
func (r *Resolver) rustCallerCrateRoot(caller *graph.Node) string {
	scope, _ := caller.Meta["scope_mod"].(string)
	at := rustCallModule{file: caller.FilePath, scope: scope}
	for step := 0; step < 64; step++ {
		if at.root() {
			return at.file
		}
		parent := r.rustMountParent(caller.RepoPrefix, at)
		if parent.file == "" {
			break
		}
		at = parent
	}
	return r.rustTypeCrateRoot(caller)
}

// rustTypeCrateRoot returns the file that roots the caller's crate
// module tree by path shape: the library root for library files,
// the binary's own root for binary-crate files (src/main.rs,
// src/bin/<name>.rs, src/bin/<name>/main.rs). "" when no root is in
// the graph. Fallback for when the mount climb cannot reach a root.
func (r *Resolver) rustTypeCrateRoot(caller *graph.Node) string {
	crate, _ := rustFactoryModule(caller)
	file := strings.Trim(strings.ReplaceAll(caller.FilePath, "\\", "/"), "/")
	if rustNamedTypeInBinary(crate, file) {
		if path.Base(file) == "main.rs" {
			return file
		}
		srcDir := path.Join(crate, "src")
		rel, ok := strings.CutPrefix(file, srcDir+"/bin/")
		if !ok {
			return file
		}
		parts := strings.Split(rel, "/")
		if len(parts) == 1 {
			return file
		}
		root := path.Join(srcDir, "bin", parts[0], "main.rs")
		if r.graph.GetNode(root) != nil {
			return root
		}
		return ""
	}
	srcDir := path.Join(crate, "src")
	if root := path.Join(srcDir, "lib.rs"); r.graph.GetNode(root) != nil {
		return root
	}
	if root := path.Join(srcDir, "main.rs"); r.graph.GetNode(root) != nil {
		return root
	}
	return ""
}

func rustSplitTypePath(rest string) []string {
	var parts []string
	for _, p := range strings.Split(rest, "::") {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

// rustMountTypeTarget resolves a written type path by walking actual
// module mounts. applicable=false means no crate root is known, so
// the caller keeps the file-derived matcher; once a root is known
// the outcome is settled here — a missing declaration is a miss, not
// a fallback to whichever file shares the conventional path.
func (r *Resolver) rustMountTypeTarget(caller *graph.Node, raw string, kinds []graph.NodeKind, find func(name, repo string) []*graph.Node) (*graph.Node, bool, bool) {
	root := r.rustCallerCrateRoot(caller)
	if root == "" {
		return nil, false, false
	}
	scope, _ := caller.Meta["scope_mod"].(string)
	kindKey := ""
	for _, k := range kinds {
		kindKey += string(k) + ","
	}
	// The key carries repo, caller file, and the caller's inline
	// scope (already merged from any edge stamp by the caller), plus
	// the accepted kinds — inline scopes and trait-only (derive)
	// acceptance can never coalesce with root-scope or type queries.
	key := caller.RepoPrefix + "\x00" + root + "\x00" + caller.FilePath + "\x00" + scope + "\x00" + raw + "\x00" + kindKey
	if v, ok := r.rustMountCache.Load(key); ok {
		res := v.(rustMountTypeResult)
		return res.target, res.settled, res.applicable
	}
	target, settled := r.rustMountResolve(caller, root, raw, kinds, find)
	r.rustMountCache.Store(key, rustMountTypeResult{target: target, settled: settled, applicable: true})
	return target, settled, true
}

func (r *Resolver) rustMountResolve(caller *graph.Node, root, raw string, kinds []graph.NodeKind, find func(name, repo string) []*graph.Node) (*graph.Node, bool) {
	repo := caller.RepoPrefix
	scope, _ := caller.Meta["scope_mod"].(string)
	callerMod := rustCallModule{file: caller.FilePath, scope: scope}
	rootMod := rustCallModule{file: root}

	// Interpret the written path's first segment against a start
	// module: crate:: anchors at the caller's actual root, self:: at
	// the caller, super:: climbs parents, anything else is
	// module-relative.
	start, segs, name, ok := r.rustInterpretWrittenPath(repo, callerMod, rootMod, raw)
	if !ok {
		return nil, true
	}
	visited := map[string]bool{}
	for range 8 {
		at, state := r.rustWalkMounts(repo, start, segs)
		if state != 0 {
			return nil, true
		}
		cand, ambiguous := rustMountCandidate(at, name, kinds, find(name, repo))
		if ambiguous {
			return nil, true
		}
		if cand != nil {
			return cand, true
		}
		// Follow an explicit re-export at the reached module.
		use, named := r.rustMountUse(repo, at, name)
		if !named || use.ambiguous {
			return nil, true
		}
		if !r.rustMountVisible(repo, callerMod, at, use.visibility) {
			return nil, true
		}
		key := at.file + "\x00" + at.scope + "\x00" + name
		if visited[key] {
			return nil, true
		}
		visited[key] = true
		start, segs, name, ok = r.rustInterpretUseSource(repo, at, rootMod, use.source)
		if !ok {
			return nil, true
		}
	}
	return nil, true
}

// rustInterpretWrittenPath maps a written type path to its walk
// start module, remaining segments, and type name.
func (r *Resolver) rustInterpretWrittenPath(repo string, callerMod, rootMod rustCallModule, raw string) (rustCallModule, []string, string, bool) {
	rest := raw
	start := callerMod
	switch {
	case strings.HasPrefix(rest, "crate::"):
		rest = strings.TrimPrefix(rest, "crate::")
		start = rootMod
	case strings.HasPrefix(rest, "self::"):
		rest = strings.TrimPrefix(rest, "self::")
	default:
		for strings.HasPrefix(rest, "super::") {
			rest = strings.TrimPrefix(rest, "super::")
			start = r.rustMountParent(repo, start)
			if start.file == "" {
				return start, nil, "", false
			}
		}
	}
	parts := rustSplitTypePath(rest)
	if len(parts) == 0 {
		return start, nil, "", false
	}
	return start, parts[:len(parts)-1], parts[len(parts)-1], true
}

// rustInterpretUseSource reads a use source relative to the module
// that declares it, returning the walk start, remaining segments,
// and the name.
func (r *Resolver) rustInterpretUseSource(repo string, at, rootMod rustCallModule, source string) (rustCallModule, []string, string, bool) {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, rustAbsoluteImport) {
		return at, nil, "", false
	}
	rest := source
	start := at
	switch {
	case strings.HasPrefix(rest, "crate::"):
		rest = strings.TrimPrefix(rest, "crate::")
		start = rootMod
	case strings.HasPrefix(rest, "self::"):
		rest = strings.TrimPrefix(rest, "self::")
	default:
		for strings.HasPrefix(rest, "super::") {
			rest = strings.TrimPrefix(rest, "super::")
			start = r.rustMountParent(repo, start)
			if start.file == "" {
				return start, nil, "", false
			}
		}
	}
	parts := rustSplitTypePath(rest)
	if len(parts) == 0 {
		return start, nil, "", false
	}
	return start, parts[:len(parts)-1], parts[len(parts)-1], true
}

// rustWalkMounts follows segments from start through actual mod
// declarations over the evidence. state: 0 reached, 1 no declaration
// for a segment, 2 declared but mount unresolved — blocked,
// competing, or missing file, as child() decided at evidence build.
func (r *Resolver) rustWalkMounts(repo string, start rustCallModule, segs []string) (rustCallModule, int) {
	at := start
	for _, seg := range segs {
		child := r.rustMountChildModule(repo, at, seg)
		if child.decl == nil {
			return at, 1
		}
		if child.module.file == "" {
			return at, 2
		}
		at = child.module
	}
	return at, 0
}

func rustMountCandidate(at rustCallModule, name string, kinds []graph.NodeKind, candidates []*graph.Node) (*graph.Node, bool) {
	var hit *graph.Node
	for _, n := range candidates {
		if n == nil || n.FilePath != at.file {
			continue
		}
		if s, _ := n.Meta["scope_mod"].(string); s != at.scope {
			continue
		}
		match := false
		for _, k := range kinds {
			if n.Kind == k {
				match = true
				break
			}
		}
		if !match {
			continue
		}
		if hit != nil && hit.ID != n.ID {
			return nil, true
		}
		hit = n
	}
	return hit, false
}

// --- Parsed import evidence (cached per file+scope) -------------------

// rustParsedFileUses returns the caller's file use bindings for one
// inline scope, parsed once per pass from the already-cached
// out-edges. Absolute imports keep their rustAbsoluteImport marker
// so substitution can never land on a local namesake. Block-local
// uses and globs prove nothing here.
func (r *Resolver) rustParsedFileUses(file, scope string) []rustUseBinding {
	key := file + "\x00" + scope
	if v, ok := r.rustParsedImports.Load(key); ok {
		return v.([]rustUseBinding)
	}
	var out []rustUseBinding
	for _, e := range r.callerOutEdges(file) {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		if e.Meta["rust_use_scope_kind"] == "fn" {
			continue
		}
		if s, _ := e.Meta["scope_mod"].(string); s != scope {
			continue
		}
		raw := rustVariantImportEvidence(e)
		fromSource := false
		if raw == "" {
			raw, _ = e.Meta["rust_source_use_path"].(string)
			fromSource = true
		}
		if raw == "" || strings.Contains(raw, "*") {
			continue
		}
		absolute := strings.Contains(raw, rustAbsoluteImport+"::")
		if fromSource && strings.HasPrefix(raw, "::") {
			absolute = true
		}
		for _, binding := range parseRustUseBindings(raw) {
			src := binding.source
			if absolute && !strings.HasPrefix(src, rustAbsoluteImport) {
				src = rustAbsoluteImport + "::" + src
			}
			out = append(out, rustUseBinding{source: src, local: binding.local})
		}
	}
	actual, _ := r.rustParsedImports.LoadOrStore(key, out)
	return actual.([]rustUseBinding)
}

// rustFileUseSource returns the source path the caller's own imports
// bind to name (the head of a written type path). Conflicting
// bindings for one name are ambiguous.
func (r *Resolver) rustFileUseSource(caller *graph.Node, name string) (string, bool, bool) {
	scope, _ := caller.Meta["scope_mod"].(string)
	var source string
	found := false
	for _, binding := range r.rustParsedFileUses(caller.FilePath, scope) {
		if binding.local != name {
			continue
		}
		if found && binding.source != source {
			return "", true, true
		}
		source, found = binding.source, true
	}
	return source, found, false
}
