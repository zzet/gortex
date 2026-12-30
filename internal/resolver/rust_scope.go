package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Rust selectors must not enter the generic caller-owner or name-only
// fallbacks. Keep the same-file fast path for plain, concrete receivers.
func (r *Resolver) rustLocalReceiverMethod(e *graph.Edge, name string) *graph.Node {
	owner := edgeReceiverType(e)
	if owner == "" || e.Meta["rust_recv_expr"] != nil {
		return nil
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.HasTypeParam(owner) {
		return nil
	}
	if scope, _ := caller.Meta["scope_mod"].(string); scope != "" {
		// A child module can name its file-root owner via an explicit
		// super import. Imports in a sibling or a nested block do not apply.
		if strings.Contains(scope, "::") {
			return nil
		}
		found := false
		for _, use := range r.callerOutEdges(e.FilePath) {
			if use.Kind != graph.EdgeImports || use.Meta["scope_mod"] != scope {
				continue
			}
			raw, _ := use.Meta["rust_source_use_path"].(string)
			for _, binding := range parseRustUseBindings(raw) {
				if binding.local != owner {
					continue
				}
				if binding.source != "super::"+owner {
					return nil
				}
				found = true
			}
		}
		if !found {
			return nil
		}
	}
	var hit *graph.Node
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e) {
		// A block-local impl may use the same type name as a module item.
		if n.Kind != graph.KindMethod || n.FilePath != caller.FilePath || nodeReceiverType(n) != owner || n.Meta["rust_file_root"] != true {
			continue
		}
		if hit != nil || n.Meta["trait_decl"] == "true" {
			return nil
		}
		hit = n
	}
	return hit
}

// ResolveRustScopeCalls is the graph-wide materialisation pass for the
// Rust-specific scope layer. It lands Rust call edges the generic
// resolver leaves unresolved by applying Rust's own scoping rules:
//
//  1. impl-block method owner. `Foo::new()` resolves to the `new`
//     method defined in `impl Foo { fn new(...) }`. The Rust extractor
//     stamps the full scoped path on the call edge as Meta["rust_path"]
//     ("Foo::new"); this pass reads the qualifier ("Foo") and binds the
//     trailing segment to a method whose owner type (Node.Meta
//     ["receiver"]) is that qualifier. Resolved at ast_resolved — the
//     receiver type is named in source, so the binding is structurally
//     unambiguous within the qualifier's type.
//
//  2. self / Self receiver. Inside `impl Foo`, `self.bar()` and
//     `Self::new()` resolve to Foo's methods. The caller is a Rust
//     method node carrying Meta["receiver"]="Foo", so the enclosing
//     impl type is read off the caller and the call binds to a method
//     of that owner. Resolved at ast_resolved.
//
//  3. module-path. `crate::module::func()`, `super::func()`,
//     `self::func()` and `module::func()` resolve to a free function
//     reached through module declarations and explicit use bindings.
//     A matching name elsewhere in the repository is not a fallback.
//
// Local-shadows-import precedence: before binding a module-path call to
// a free function, the pass checks whether the caller has a parameter
// of the same name (a local binding that, in Rust, shadows an imported
// item of the same identifier). When it does, the call is left
// unresolved rather than bound to the (shadowed) import target.
//
// Ordinary scope resolution fills unresolved placeholders. Cargo test
// mounts then reconcile even already-bound sites: the same fixture may
// have a different crate root (and hence a different target) in each test.
//
// Ambiguity is resolved conservatively: when more than one candidate
// matches, the pass skips the edge (zero false positives over breadth).
//
// Cross-repository calls are handled separately by the cross-repo resolver.
//
// Returns the number of Rust module-import, supertrait, override, and call
// edges this pass landed on concrete nodes.
func ResolveRustScopeCalls(g graph.Store) int {
	return resolveRustScopeCalls(g, nil)
}

// resolveRustScopeCalls is the census-multiplexed form: cands, when
// non-nil, supplies the pre-matched unresolved-call candidates and the
// shared node snapshot for the scope index's method / function / param
// sweeps. The module-import, trait-override, alias, and field scans keep
// their own streams — their kinds are not part of the shared walks.
func resolveRustScopeCalls(g graph.Store, cands *frameworkPassCandidates) int {
	if g == nil {
		return 0
	}

	// Module-path `use crate::…`/`self::…`/`super::…` → module-file binding.
	// Independent of the call-edge resolution below, so it runs even when the
	// graph has no unresolved Rust call edges.
	bound := resolveRustModuleImports(g) + resolveRustAssertedFields(g, cands)
	bound += resolveRustAssertedArc(g, cands)

	var snap *frameworkNodeSnapshot
	if cands != nil {
		snap = cands.nodes
	}
	idx, extendsResolved := buildRustScopeIndex(g, snap)
	bound += extendsResolved
	if idx == nil {
		// A test root may contain only module declarations and imports.
		return bound + resolveRustTestMounts(g, nil)
	}

	// Trait-impl override edges bind independently of unresolved call edges,
	// so resolve them before the call-edge early-out below.
	resolved := resolveRustTraitOverrides(g, idx)
	var mounts rustMountFiles
	resolved += resolveRustVariantReferences(g, cands, &mounts)
	var reindexBatch []graph.EdgeReindex

	// Collect candidate edges (still-unresolved Rust EdgeCalls) plus the
	// caller IDs we need to read receiver type / repo / params off, so
	// the per-edge node lookups collapse to one batch.
	type candEdge struct {
		edge *graph.Edge
	}
	var callCands []candEdge
	fromIDs := make(map[string]struct{})
	callStream := g.EdgesByKind(graph.EdgeCalls)
	if cands != nil {
		callStream = frameworkEdgeSeq(cands.calls)
	}
	for e := range callStream {
		if e == nil {
			continue
		}
		if mounts.collect(e) || !graph.IsUnresolvedTarget(e.To) {
			continue
		}
		if !rustScopeEdgeCandidate(e) || graph.RestubConfined(e) {
			continue
		}
		callCands = append(callCands, candEdge{edge: e})
		if e.From != "" {
			fromIDs[e.From] = struct{}{}
		}
	}
	if len(callCands) == 0 {
		return bound + resolved + resolveRustTestMounts(g, mounts)
	}

	fromList := make([]string, 0, len(fromIDs))
	for id := range fromIDs {
		fromList = append(fromList, id)
	}
	callerNodes := g.GetNodesByIDs(fromList)

	for _, c := range callCands {
		e := c.edge
		caller := callerNodes[e.From]
		if caller == nil || caller.Language != "rust" {
			continue
		}
		var targetID string
		idx.inferred, idx.receiver = false, ""
		if expr, ok := rustReceiverChain(e); ok {
			targetID = idx.resolveReceiverChain(g, e, caller, expr)
		} else if targetID = idx.borrowedFieldTraitMethod(g, e, caller); targetID != "" {
			idx.set(graph.OriginASTResolved, 0.88, "borrowed_trait_field")
		} else if expr, ok := rustAsyncReceiverExpr(e); ok {
			targetID = idx.resolveRustAsyncChain(e, caller, expr)
		} else {
			targetID = idx.resolve(e, caller)
		}
		// Token-only receivers must prove every hop, even if the method
		// has a unique name in this repository.
		stub := graph.UnresolvedName(e.To)
		opaque := strings.HasPrefix(stub, graph.RustOpaqueMacroSelectorPrefix)
		if targetID == "" && !opaque {
			targetID = idx.onlyNamed(e, caller)
		}
		if targetID == "" || targetID == e.To {
			continue
		}
		if idx.exampleBlocked(caller, targetID) {
			continue
		}
		oldTo := e.To
		e.To = targetID
		e.Origin = idx.lastOrigin
		e.Confidence = idx.lastConfidence
		e.ConfidenceLabel = graph.ConfidenceLabelFor(graph.EdgeCalls, idx.lastConfidence)
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		if opaque {
			// A save must retry the full chain, including its same-line
			// ordinal, rather than looking up the bare method name.
			e.Meta["rust_macro_selector"] = stub
		}
		e.Meta["rust_resolution"] = idx.lastReason
		reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
		resolved++
	}

	if len(reindexBatch) > 0 {
		g.ReindexEdges(reindexBatch)
	}
	return bound + resolved + resolveRustTestMounts(g, mounts)
}

// resolveRustTraitOverrides binds the unresolved EdgeOverrides the extractor
// emits for `impl Trait for Type` methods (target unresolved::<Trait>.<method>)
// to the trait declaration's method node. The trait may live in another file
// or crate, so the binding runs off the trait-method index rather than the
// caller's file. Returns the number of override edges bound.
func resolveRustTraitOverrides(g graph.Store, idx *rustScopeIndex) int {
	var cands []*graph.Edge
	fromIDs := make(map[string]struct{})
	for e := range g.EdgesByKind(graph.EdgeOverrides) {
		if e == nil {
			continue
		}
		if _, _, ok := parseRustOverrideTarget(graph.RustOverrideOpenTarget(e)); !ok {
			continue
		}
		cands = append(cands, e)
		if e.From != "" {
			fromIDs[e.From] = struct{}{}
		}
	}
	if len(cands) == 0 {
		return 0
	}
	fromList := make([]string, 0, len(fromIDs))
	for id := range fromIDs {
		fromList = append(fromList, id)
	}
	fromNodes := g.GetNodesByIDs(fromList)

	bound := 0
	var batch []graph.EdgeReindex
	for _, e := range cands {
		trait, method, _ := parseRustOverrideTarget(graph.RustOverrideOpenTarget(e))
		from := fromNodes[e.From]
		if from == nil || from.Language != "rust" {
			continue
		}
		if path, _ := from.Meta["rust_impl_trait"].(string); path != "" {
			trait = rustBaseTypeName(path)
		}
		target := idx.uniqueTraitMethod(from, trait, method)
		if target == "" || idx.exampleBlocked(from, target) {
			continue
		}
		oldTo := e.To
		e.To = target
		e.Origin = graph.OriginASTResolved
		e.Confidence = 1.0
		e.ConfidenceLabel = graph.ConfidenceLabelFor(graph.EdgeOverrides, 1.0)
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		delete(e.Meta, graph.MetaRustOverrideFallback)
		e.Meta["rust_resolution"] = "trait_override"
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
		bound++
	}
	if len(batch) > 0 {
		g.ReindexEdges(batch)
	}
	return bound
}

// parseRustOverrideTarget splits an unresolved::<Trait>.<method> override
// target into its trait + method components.
func parseRustOverrideTarget(to string) (trait, method string, ok bool) {
	name := graph.UnresolvedName(to)
	i := strings.LastIndex(name, ".")
	if i <= 0 || i >= len(name)-1 {
		return "", "", false
	}
	return name[:i], name[i+1:], true
}

// rustScopeEdgeCandidate reports whether an unresolved call edge is one
// this pass can attempt: a path call (Meta["rust_path"] set), a self/Self
// selector call (Meta["rust_recv"] in {self, Self}), or a selector call on
// a typed receiver (Meta["receiver_type"] set) that the generic resolver
// left unresolved because it keys methods by their verbatim (generic)
// receiver. Every other selector call is left to the generic resolver.
func rustScopeEdgeCandidate(e *graph.Edge) bool {
	if e.Meta == nil {
		return false
	}
	if _, ok := rustAsyncReceiverExpr(e); ok {
		return true
	}
	if p, _ := e.Meta["rust_path"].(string); strings.Contains(p, "::") {
		return true
	}
	if r, _ := e.Meta["rust_recv"].(string); r == "self" || r == "Self" {
		return true
	}
	if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
		return true
	}
	if ex, _ := e.Meta["rust_recv_expr"].(string); strings.HasPrefix(ex, "self.") || strings.HasSuffix(ex, "#unit") {
		return true
	}
	_, ok := rustReceiverChain(e)
	return ok
}

// rustScopeIndex holds the per-repo method/function lookup tables this
// pass binds against. lastOrigin / lastConfidence / lastReason carry the
// provenance of the most recent resolve() call so the edge-rewrite loop
// can stamp it without resolve() returning a struct.
type rustScopeIndex struct {
	// examples, getNode and outEdges carry the Cargo example target guard
	// (see rust_cargo_targets.go). All may be nil in small hand-built
	// indexes, where the guard falls back to path shape.
	examples *rustExampleCache
	getNode  func(string) *graph.Node
	outEdges func(string) []*graph.Edge

	// methodsByOwner: (repo, ownerType) → method nodes of that type.
	methodsByOwner map[rustOwnerKey][]*graph.Node
	// A glob needs a declaration, not just an impl with a matching name.
	globTypes map[rustScopedOwner]string // declaration visibility; empty blocks the name
	// Lazy lookups for named libraries and crate:: paths outside src/.
	store         graph.Store
	libraries     rustLibraryNames
	moduleParents map[string]*graph.Node
	// traitTargets resolves a bound path relative to its caller to a concrete
	// trait node. traitMethodsByID keeps direct and inherited methods attached
	// to that concrete identity so same-named traits in different modules do
	// not cross-pollinate through a basename alias.
	traitTargets     *rustTraitTargetIndex
	traitMethodsByID map[string][]*graph.Node
	// typeAliases follows file-scoped use aliases and crate-visible re-export
	// chains before owner and trait lookup. Ambiguous aliases fail closed.
	typeAliases *rustTypeAliasIndex
	// Built lazily only for Arc trait-object calls.
	arcImplTraits map[rustNameKey]bool
	moduleCalls   rustModuleCalls
	// freeFuncsByName: (repo, name) → free function nodes.
	freeFuncsByName map[rustNameKey][]*graph.Node
	// paramsByOwner: caller function/method ID → set of param names,
	// for local-shadows-import precedence.
	paramsByOwner map[string]map[string]struct{}
	// fieldTypesByOwner: (repo, ownerType, fieldName) → declared field type
	// (base name), for walking self.<field>.<field> receiver chains.
	fieldTypesByOwner map[rustFieldKey]string
	// fieldByIdentity indexes field declarations by qualified owner
	// identity for this pass only; a nil value marks a duplicate key.
	fieldByIdentity map[rustFieldIdentityKey]*rustFieldIdentityEntry
	// ownerTypes indexes Rust type declarations by (repo, base name) so
	// canonicalOwner can confirm a resolved path against a real decl.
	ownerTypes map[rustOwnerKey][]*graph.Node
	// crateModules caches crateModuleOf by (repo, file, inline scope).
	crateModules map[string]rustCrateModule
	// moduleExports is built by buildRustOwnerPathIndexes
	// (rust_owner_path.go); crateByLibrary is its lazy per-pass
	// library-name cache, filled on first demand only.
	moduleExports  map[rustModuleExportKey]rustModuleExport
	moduleImports  map[rustModuleExportKey]rustModuleExport // built on first use
	crateByLibrary map[rustOwnerLibraryKey]string
	// localModules holds every (crate, module) prefix a declaration
	// or method file lives under, for extern-prelude shadowing.
	localModules map[rustCrateModule]struct{}
	otherModules map[rustOwnerKey]bool             // answers of hasModule that localModules lacks
	moduleNames  map[rustNameKey][]rustCrateModule // the places of the modules of a name
	// declTried records owner names already census- or exact-read
	// for declarations (see ownerDecls).
	declTried    map[rustOwnerKey]bool
	manifestLibs map[string]map[string]string // repository -> library -> manifest
	// exportBySource indexes module exports by (repo, crate, name,
	// normalized source) so exportingModule is one lookup, built
	// once after moduleExports is final.
	exportBySource map[rustExportSourceKey]rustExportSource
	moduleGlobs    map[rustModuleExportKey][]rustModuleExport // the `pub use x::*` of a module; name is empty
	canonical      map[rustOwnerQuery]rustOwnerAnswer

	methodsByName  map[rustNameKey][]*graph.Node
	inferred       bool                         // the current call was answered by onlyOwnerMethod
	receiver       string                       // the type that the current chain ended at without a target
	scopeGlobs     map[rustImportScope][]string // heads of the bare globs of a module
	globModules    map[rustCrateModule]bool     // modules with a glob
	lastOrigin     string
	lastConfidence float64
	lastReason     string
}

type rustOwnerKey struct {
	repo  string
	owner string
}

type rustScopedOwner struct {
	rustImportScope
	name string
}

type rustNameKey struct {
	repo string
	name string
}

type rustFieldKey struct {
	repo  string
	crate string
	owner string
	field string
}

// buildRustScopeIndex walks the graph once and indexes Rust method
// owners, free functions, and caller params. Supertrait edges are resolved
// before the method/function early-out; the returned count includes those
// rewrites even when the graph contains marker traits only. A non-nil snap
// feeds the method / function / param sweeps from the run-wide shared node
// snapshot instead of this pass's own kind scans.
func buildRustScopeIndex(g graph.Store, snap *frameworkNodeSnapshot) (*rustScopeIndex, int) {
	typeAliases := newRustTypeAliasIndex(g)
	traitTargets := newRustTraitTargetIndex(g)
	extendsResolved := resolveRustTraitExtendsWithIndex(g, traitTargets, typeAliases)
	examples := &rustExampleCache{}
	getNode := g.GetNode
	g = &rustScopeStore{Store: g, cache: examples}
	idx := &rustScopeIndex{
		examples:          examples,
		getNode:           getNode,
		outEdges:          g.GetOutEdges,
		methodsByOwner:    map[rustOwnerKey][]*graph.Node{},
		store:             g,
		traitTargets:      traitTargets,
		traitMethodsByID:  map[string][]*graph.Node{},
		typeAliases:       typeAliases,
		moduleCalls:       rustModuleCalls{g: g},
		freeFuncsByName:   map[rustNameKey][]*graph.Node{},
		methodsByName:     map[rustNameKey][]*graph.Node{},
		paramsByOwner:     map[string]map[string]struct{}{},
		fieldTypesByOwner: map[rustFieldKey]string{},
		fieldByIdentity:   map[rustFieldIdentityKey]*rustFieldIdentityEntry{},
		ownerTypes:        map[rustOwnerKey][]*graph.Node{},
		crateModules:      map[string]rustCrateModule{},
	}
	any := false
	for _, n := range frameworkKindNodes(g, snap, graph.KindMethod) {
		if n == nil || n.Language != "rust" {
			continue
		}
		idx.methodsByName[rustNameKey{repo: n.RepoPrefix, name: n.Name}] = append(
			idx.methodsByName[rustNameKey{repo: n.RepoPrefix, name: n.Name}], n)
		if n.Meta != nil {
			if traitDecl, _ := n.Meta["trait_decl"].(string); traitDecl == "true" {
				// Concrete trait identity is indexed after extends resolution;
				// indexing a declaration under its basename here would merge
				// same-named traits from different modules. Synthetic legacy
				// graphs without interface nodes retain exact-owner lookup only.
				if traitTargets == nil {
					if owner := rustBaseTypeName(nodeReceiverType(n)); owner != "" {
						key := rustOwnerKey{repo: n.RepoPrefix, owner: owner}
						idx.methodsByOwner[key] = append(idx.methodsByOwner[key], n)
					}
				}
				any = true
				continue
			}
		}
		owner := nodeReceiverType(n)
		if owner == "" {
			continue
		}
		// Index under the verbatim owner AND a generics/lifetime-stripped
		// base (Candidate<'a> -> Candidate) so a call qualifier or inferred
		// receiver_type that names the base binds to a method whose impl type
		// carries generic args. The module path is kept to avoid cross-module
		// name collisions (io::Error stays io::Error).
		for _, key := range rustOwnerLookupKeys(owner) {
			k := rustOwnerKey{repo: n.RepoPrefix, owner: key}
			idx.methodsByOwner[k] = append(idx.methodsByOwner[k], n)
		}
		any = true
	}
	for _, n := range frameworkKindNodes(g, snap, graph.KindType) {
		if n == nil || n.Language != "rust" {
			continue
		}
		if name := rustBaseTypeName(n.Name); name != "" {
			key := rustOwnerKey{repo: n.RepoPrefix, owner: name}
			idx.ownerTypes[key] = append(idx.ownerTypes[key], n)
		}
	}
	// Trait declarations confirm external trait paths (e.g. a bound
	// `grep_matcher::Matcher`) that traitTargets.resolve cannot map
	// across crates; see uniqueGenericBoundTraitMethod.
	for _, n := range frameworkKindNodes(g, snap, graph.KindInterface) {
		if n == nil || n.Language != "rust" {
			continue
		}
		if name := rustBaseTypeName(n.Name); name != "" {
			key := rustOwnerKey{repo: n.RepoPrefix, owner: name}
			idx.ownerTypes[key] = append(idx.ownerTypes[key], n)
		}
	}
	for _, n := range frameworkKindNodes(g, snap, graph.KindFunction) {
		if n == nil || n.Language != "rust" {
			continue
		}
		idx.freeFuncsByName[rustNameKey{repo: n.RepoPrefix, name: n.Name}] = append(
			idx.freeFuncsByName[rustNameKey{repo: n.RepoPrefix, name: n.Name}], n)
		any = true
	}
	if !any {
		return nil, extendsResolved
	}
	if typeAliases != nil && len(idx.methodsByOwner) != 0 {
		for _, use := range typeAliases.globs {
			if !use.ambiguous {
				idx.indexGlobTypes(g)
				break
			}
		}
	}
	// Params are read lazily-but-once: index every Rust param by its
	// enclosing function/method ID for the shadow check.
	for _, n := range frameworkKindNodes(g, snap, graph.KindParam) {
		if n == nil || n.Language != "rust" {
			continue
		}
		owner := enclosingFunctionForBinding(n.ID)
		if owner == "" {
			continue
		}
		set := idx.paramsByOwner[owner]
		if set == nil {
			set = map[string]struct{}{}
			idx.paramsByOwner[owner] = set
		}
		set[n.Name] = struct{}{}
	}
	// Struct fields carry their declared type + owner in Meta, indexed by
	// generics-stripped base names so a self.<field> chain can be walked.
	for n := range g.NodesByKind(graph.KindField) {
		if n == nil || n.Language != "rust" {
			continue
		}
		owner, _ := n.Meta["receiver"].(string)
		ft, _ := n.Meta["field_type"].(string)
		if owner == "" || ft == "" {
			continue
		}
		key := rustFieldKey{repo: n.RepoPrefix, crate: rustCrateOf(n.FilePath), owner: rustBaseTypeName(owner), field: n.Name}
		if _, duplicate := idx.fieldTypesByOwner[key]; duplicate {
			idx.fieldTypesByOwner[key] = ""
		} else {
			idx.fieldTypesByOwner[key] = rustBaseTypeName(ft)
		}
		enumPart, variant := rustFieldVariantOf(owner)
		ownerQ := idx.rustQualifiedType(n, enumPart)
		if ownerQ == "" {
			continue
		}
		entry := &rustFieldIdentityEntry{
			rawType:       ft,
			typeQualified: idx.rustQualifiedType(n, ft),
			node:          n,
		}
		ikey := rustFieldIdentityKey{repo: n.RepoPrefix, crate: rustCrateOf(n.FilePath), owner: ownerQ, variant: variant, field: n.Name}
		if prev, dup := idx.fieldByIdentity[ikey]; dup {
			if prev == nil || prev.rawType != ft || prev.typeQualified != entry.typeQualified {
				idx.fieldByIdentity[ikey] = nil
			}
		} else {
			idx.fieldByIdentity[ikey] = entry
		}
	}
	inheritRustTraitMethods(g, idx, traitTargets)
	idx.buildRustOwnerPathIndexes(g)
	return idx, extendsResolved
}

func rustReceiverChain(e *graph.Edge) (string, bool) {
	expr, _ := e.Meta["rust_recv_expr"].(string)
	return expr, e.Meta["rust_chain_root"] != nil || strings.Contains(expr, "::") || strings.Contains(expr, "()") ||
		strings.Contains(expr, "?") || strings.Contains(expr, "#field")
}

// Follow the declared result of every actual call. A return path belongs to
// the function that declares it, not to the file where the chain is used.
// Chain tokens are method hops, `field#field` field hops, and a trailing
// `?` try/pattern unwrap (Result<T,E>/Option<T> -> T) applied after the
// hop it marks. `unwrap`/`expect`/`unwrap_err` hops are read from the
// previous declaration's verbatim return wrapper, never from the name
// alone. A Box/Rc/Arc receiver may auto-deref to an inherent method of
// the inner type; trait methods are not credited through the deref, so
// `Box<Error>::clone` stays a Box clone.
func (idx *rustScopeIndex) resolveReceiverChain(g graph.Reader, e *graph.Edge, caller *graph.Node, expr string) string {
	parts := strings.Split(expr, ".")
	root := parts[0]
	rootUnwrap := strings.HasSuffix(root, "?")
	root = strings.TrimSuffix(root, "?")
	tokens := append([]string{}, parts[1:]...)
	tokens = append(tokens, selectorCallName(e.To))
	lookup := func(id string) *graph.Node {
		if id == "" {
			return nil
		}
		return g.GetNode(id)
	}
	var method *graph.Node
	var currentType string
	// ctx is the declaration that produced currentType: each hop's
	// written return/field type is resolved in that declaration's
	// module, never the call site's (a return type like `First` need
	// not be imported by the caller at all).
	ctx := caller
	derivedDefault := false
	if owner, _ := e.Meta["rust_chain_root"].(string); owner != "" {
		currentType = owner
	} else if fn, ok := strings.CutSuffix(root, "()"); ok {
		// A unique name alone cannot prove a factory in a sibling module.
		name := rustUseBindingName(fn)
		for _, candidate := range idx.freeFuncsByName[rustNameKey{repo: caller.RepoPrefix, name: name}] {
			if !idx.rustFactoryAccessible(caller, candidate, fn, name) {
				continue
			}
			if method != nil {
				return ""
			}
			method = candidate
		}
		if method == nil {
			return ""
		}
		ctx = method
		currentType = rustChainReturnRaw(method)
	} else {
		i := strings.LastIndex(root, "::")
		if i <= 0 {
			return ""
		}
		owner, name := root[:i], root[i+2:]
		if owner == "Self" {
			owner = nodeReceiverType(caller)
		}
		if id, _ := idx.ownerMethod(caller, owner, name); id != "" {
			method = lookup(id)
			ctx = method
			currentType = rustChainReturnRaw(method)
		} else if name == "default" {
			// Default derives have no function node. Require the derive
			// on the owner of the first proven selector instead.
			currentType, derivedDefault = owner, true
		} else {
			return ""
		}
	}
	if rootUnwrap {
		inner := idx.rustWrapperInnerFor(ctx, currentType, false)
		if inner == "" {
			return ""
		}
		currentType, method = inner, nil
	}
	for i, token := range tokens {
		if token == "" {
			return ""
		}
		unwrapMark := strings.HasSuffix(token, "?")
		token = strings.TrimSuffix(token, "?")
		isField := strings.Contains(token, "#field")
		variant := ""
		if before, after, ok := strings.Cut(token, "#field:"); ok {
			token, variant = before, after
		} else {
			token = strings.TrimSuffix(token, "#field")
		}
		if token == "" || idx.lastMethodIsAsync(method) {
			return ""
		}
		switch {
		case isField:
			next, declNode := idx.rustFieldRawType(ctx, currentType, token, variant)
			if next == "" {
				return ""
			}
			if declNode != nil {
				ctx = declNode
			}
			currentType, method = next, nil
		case (token == "unwrap" || token == "expect") && idx.rustWrapperInnerFor(ctx, currentType, false) != "":
			currentType, method = idx.rustWrapperInnerFor(ctx, currentType, false), nil
		case token == "unwrap_err" && idx.rustWrapperInnerFor(ctx, currentType, true) != "":
			currentType, method = idx.rustWrapperInnerFor(ctx, currentType, true), nil
		default:
			// A type parameter's bounds live on the enclosing impl at
			// the call site; a concrete type's spelling lives in its
			// producer's module. Choose context accordingly.
			hopCtx := ctx
			if caller.HasTypeParam(rustBaseTypeName(currentType)) {
				hopCtx = caller
			}
			found := idx.chainMethodOn(hopCtx, currentType, token, lookup)
			if found == nil && token == "clone" && i < len(tokens)-1 {
				continue // a derived Clone has no method here; the type stays
			}
			if found == nil || derivedDefault && !rustMethodOwnerDerivesDefault(g, found) {
				if i == len(tokens)-1 {
					idx.receiver = currentType
				}
				return ""
			}
			derivedDefault = false
			method = found
			ctx = found
			currentType = rustChainReturnRaw(method)
		}
		if unwrapMark {
			inner := idx.rustWrapperInnerFor(ctx, currentType, false)
			if inner == "" {
				return ""
			}
			currentType, method = inner, nil
		}
	}
	if method == nil || method.Kind != graph.KindMethod {
		return ""
	}
	idx.set(graph.OriginASTResolved, 0.88, "receiver_chain")
	return method.ID
}

func (idx *rustScopeIndex) lastMethodIsAsync(m *graph.Node) bool {
	return m != nil && m.Meta["is_async"] == true
}

// chainMethodOn resolves one method hop on a declared receiver type,
// including trait-bound generic receivers and a single inherent-only
// auto-deref through Box/Rc/Arc.
func (idx *rustScopeIndex) chainMethodOn(caller *graph.Node, currentType, name string, lookup func(string) *graph.Node) *graph.Node {
	if id, _ := idx.ownerMethod(caller, currentType, name); id != "" {
		return lookup(id)
	}
	if id := idx.receiverMethod(caller, currentType, name); id != "" {
		if m := lookup(id); m != nil {
			return m
		}
	}
	for depth := 0; depth < 4; depth++ {
		inner := idx.rustDerefInnerFor(caller, currentType)
		if inner == "" {
			return nil
		}
		if id, _ := idx.ownerMethod(caller, inner, name); id != "" {
			if m := lookup(id); m != nil && m.Meta["rust_impl_trait"] == nil {
				return m
			}
			return nil
		}
		if id := idx.receiverMethod(caller, inner, name); id != "" {
			if m := lookup(id); m != nil && m.Meta["rust_impl_trait"] == nil {
				return m
			}
			return nil
		}
		currentType = inner
	}
	return nil
}

func rustFactoryModule(n *graph.Node) (crate, module string) {
	crate, module = rustTraitCrateAndModule(n.FilePath)
	if inline, _ := n.Meta["scope_mod"].(string); inline != "" {
		module = strings.TrimPrefix(module+"::"+inline, "::")
	}
	return crate, module
}

func rustMethodOwnerDerivesDefault(g graph.Reader, method *graph.Node) bool {
	if method.Kind != graph.KindMethod {
		return false
	}
	for _, member := range g.GetOutEdges(method.ID) {
		if member.Kind != graph.EdgeMemberOf {
			continue
		}
		for _, impl := range g.GetOutEdges(member.To) {
			if impl.Kind != graph.EdgeImplements || impl.Meta["via"] != "derive" {
				continue
			}
			if graph.UnresolvedName(impl.To) == "Default" {
				return true
			}
			if trait := g.GetNode(impl.To); trait != nil && trait.Language == "rust" && trait.Name == "Default" &&
				(trait.Kind == graph.KindInterface || trait.Meta["kind"] == "annotation") {
				return true
			}
		}
	}
	return false
}

// resolve is resolveCall with the Cargo example guard: a call binds only
// into the caller's own example target, never into another target by name.
// When the plain rules fail solely because an unreachable example
// declaration made a method name ambiguous, recoverExampleAmbiguity (in
// rust_cargo_targets.go) makes the narrow reachable-only selection.
func (idx *rustScopeIndex) resolve(e *graph.Edge, caller *graph.Node) string {
	id := idx.resolveCall(e, caller)
	if id != "" {
		if idx.exampleBlocked(caller, id) {
			return ""
		}
		return id
	}
	return idx.recoverExampleAmbiguity(e, caller)
}

// resolveCall records provenance for a successful, unambiguous Rust call binding.
func (idx *rustScopeIndex) resolveCall(e *graph.Edge, caller *graph.Node) string {
	repo := caller.RepoPrefix

	// Selector self/Self call: bind to a method of the caller's owner
	// type. The caller is the enclosing impl method, so its receiver is
	// the impl type.
	if recv, _ := e.Meta["rust_recv"].(string); recv == "self" || recv == "Self" {
		owner := nodeReceiverType(caller)
		if owner == "" {
			return ""
		}
		name := selectorCallName(e.To)
		if name == "" {
			return ""
		}
		if id, _ := idx.ownerMethod(caller, owner, name); id != "" {
			idx.set(graph.OriginASTResolved, 0.92, "self_receiver")
			return id
		}
		return ""
	}

	// Selector call on a self-rooted field-access receiver
	// (`self.config.line_term.as_byte()`). Walk the field types from the
	// enclosing impl type down the chain, then bind the method on the type
	// the chain lands on.
	if expr, _ := e.Meta["rust_recv_expr"].(string); strings.HasPrefix(expr, "self.") {
		if name := selectorCallName(e.To); name != "" {
			if t := idx.fieldWalk(caller, expr); t != "" {
				if id, _ := idx.ownerMethod(caller, t, name); id != "" {
					idx.set(graph.OriginASTResolved, 0.82, "field_receiver")
					return id
				}
			}
		}
	}

	if expr, _ := e.Meta["rust_recv_expr"].(string); strings.HasSuffix(expr, "#unit") {
		return idx.unitReceiverMethod(caller, strings.TrimSuffix(expr, "#unit"), selectorCallName(e.To))
	}
	if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
		return idx.receiverMethod(caller, rt, selectorCallName(e.To))
	}

	path, _ := e.Meta["rust_path"].(string)
	if !strings.Contains(path, "::") {
		return ""
	}
	if strings.HasPrefix(path, "<") {
		// `<X as Trait>::name` is never a module path: bind to the method of
		// a repository trait (or of X's impl), otherwise stay open.
		end := strings.LastIndex(path, ">::")
		if end < 0 {
			return ""
		}
		name := path[end+3:]
		inner := path[1:end]
		typ, trait, ok := strings.Cut(inner, " as ")
		if !ok || name == "" || strings.Contains(name, "::") {
			return ""
		}
		trait = rustBaseTypeName(trait)
		owner, imported, valid := idx.ownerPath(caller, rustBaseTypeName(typ))
		if valid {
			if impl := idx.uniqueMethod(caller, owner, name, trait, imported); impl != nil {
				idx.set(graph.OriginASTResolved, 0.9, "impl_owner")
				return impl.ID
			}
		}
		if id := idx.uniqueTraitMethod(caller, trait, name); id != "" {
			idx.set(graph.OriginASTResolved, 0.88, "qualified_trait_path")
			return id
		}
		return ""
	}
	segments := strings.Split(path, "::")
	last := segments[len(segments)-1]
	if last == "" {
		return ""
	}
	qualifier := segments[len(segments)-2]
	// Do not turn a rejected foreign call (ambiguous, private or outside
	// workspace policy) back into a local call with the same final name.
	if aliases := idx.typeAliases; aliases != nil && len(aliases.foreign) != 0 {
		head := segments[0]
		if use, ok := aliases.rootUses[rustAliasKey{repo: repo, file: caller.FilePath, name: head}]; ok {
			if use.ambiguous {
				return ""
			}
			head, _, _ = strings.Cut(use.source, "::")
		}
		if aliases.foreign[rustAliasKey{file: caller.FilePath, name: head}] {
			return ""
		}
	}

	switch {
	case qualifier == "Self":
		// Self::method() — same binding as the self selector case.
		owner := nodeReceiverType(caller)
		if owner == "" {
			return ""
		}
		if id, _ := idx.ownerMethod(caller, owner, last); id != "" {
			idx.set(graph.OriginASTResolved, 0.92, "self_path")
			return id
		}
		return ""

	case isRustTypeName(qualifier):
		owner := strings.TrimSuffix(path, "::"+last)
		if id, aliased := idx.ownerMethod(caller, owner, last); id != "" {
			reason := "impl_owner"
			if aliased {
				reason = "impl_owner_alias"
			}
			idx.set(graph.OriginASTResolved, 0.9, reason)
			return id
		}
		return ""

	default:
		if e.Meta["rust_macro"] == true || idx.callerShadows(e.From, last) {
			return ""
		}
		if id := idx.uniqueFreeFunc(caller, segments); id != "" {
			idx.set(graph.OriginASTInferred, 0.75, "module_path")
			return id
		}
		return ""
	}
}

func (idx *rustScopeIndex) set(origin string, conf float64, reason string) {
	if idx.inferred {
		origin, conf, reason = graph.OriginASTInferred, min(conf, 0.7), "only_owner"
	}
	idx.lastOrigin = origin
	idx.lastConfidence = conf
	idx.lastReason = reason
}

// Preserve an explicit owner path. A file's import of Book must not
// redirect crate::archive::Book just because the last identifier matches.
func (idx *rustScopeIndex) ownerPath(caller *graph.Node, owner string) (string, bool, bool) {
	if owner == "" || caller.HasTypeParam(owner) {
		return "", false, false
	}
	aliases := idx.typeAliases
	if aliases == nil {
		return owner, false, true
	}
	head, tail, qualified := strings.Cut(owner, "::")
	if use, found := aliases.blockUses[rustBlockUseKey{caller.RepoPrefix, caller.FilePath, caller.Name, caller.StartLine, head}]; found {
		return joinRustUsePath(use.source, tail), true, !use.ambiguous
	}
	// A file-root import is not inherited by a child module. Only a chain of
	// direct, unshadowed super globs can bring it into scope (`mod tests`
	// with a `mod render` inside, each with `use super::*`).
	scope, up := rustNodeImportScope(caller), ""
	for scope.inline != "" {
		if use, found := aliases.inlineUses[rustScopedOwner{scope, head}]; found {
			return joinRustUsePath(rustUseSeenFromChild(use.source, up), tail), true, !use.ambiguous
		}
		if idx.globPrefixIn(scope, head) != "super" {
			if _, declared := idx.globTypes[rustScopedOwner{scope, head}]; declared {
				return up + owner, false, true
			}
			return owner, false, true
		}
		scope.inline, up = rustParentModule(scope.inline), up+"super::"
	}
	use, imported := aliases.rootUses[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath, name: head}]
	if imported && use.ambiguous {
		return "", true, false
	}
	use.source = rustUseSeenFromChild(use.source, up)
	if !qualified {
		// A Self result belongs to this impl. A re-export elsewhere in
		// the crate must not move its next hop to a sibling module.
		if !imported && rustBaseTypeName(nodeReceiverType(caller)) == owner {
			return owner, false, true
		}
		// So does a type that the file declares itself: two parent modules
		// that both re-export it make only the re-export ambiguous.
		if !imported && slices.ContainsFunc(idx.ownerDecls(caller.RepoPrefix, owner), func(n *graph.Node) bool {
			return n.FilePath == caller.FilePath && rustNodeImportScope(n).inline == ""
		}) {
			return up + owner, false, true
		}
		path, aliased, ok := aliases.resolve(caller, owner)
		// Follow actual renames (Pattern -> RegexLiteral -> Literal),
		// but keep an explicit module qualifier for same-name exports:
		// a and b may each re-export their own inner::Config.
		if !imported || ok && aliased && rustUseBindingName(path) != rustUseBindingName(use.source) {
			return path, aliased, ok
		}
	}
	if imported {
		return joinRustUsePath(use.source, tail), true, true
	}
	return owner, false, true
}

// rustUseSeenFromChild rewrites the source of a use declaration for a module
// below the one that has it; up holds one "super::" per level.
func rustUseSeenFromChild(source, up string) string {
	head, rest, _ := strings.Cut(source, "::")
	switch {
	case up != "" && head == "super":
		return up + source
	case up != "" && head == "self":
		return up + rest
	}
	return source
}

func (idx *rustScopeIndex) ownerMethod(caller *graph.Node, owner, name string) (string, bool) {
	path, aliased, ok := idx.ownerPath(caller, rustBaseTypeName(owner))
	for range rustAliasDepthLimit {
		alias := idx.typeAliasAt(caller, path, aliased)
		if !ok || alias == nil {
			break
		}
		target, _ := alias.Meta["aliases"].(string)
		caller = alias
		path, _, ok = idx.ownerPath(alias, rustBaseTypeName(target))
		aliased = true
	}
	if ok {
		if method := idx.uniqueMethod(caller, path, name, "", aliased); method != nil {
			return method.ID, aliased
		}
		if method := idx.onlyOwnerMethod(caller, path, name, aliased); method != nil {
			idx.inferred = true
			return method.ID, aliased
		}
	}
	return "", aliased
}

// typeAliasAt returns the `type Error = error::Error<…>` declaration that a
// path leads to, if it is one.
func (idx *rustScopeIndex) typeAliasAt(caller *graph.Node, path string, imported bool) *graph.Node {
	owner := rustUseBindingName(path)
	alias := func(n *graph.Node) bool { return n.Meta["type_flavor"] == "alias" && n.Meta["rust_in_impl"] != true }
	decls := idx.ownerDecls(caller.RepoPrefix, owner)
	if !slices.ContainsFunc(decls, alias) {
		return nil
	}
	canon, ok := idx.canonicalOwner(caller, path, owner, imported)
	if !ok {
		return nil
	}
	i := slices.IndexFunc(decls, func(n *graph.Node) bool { return n.ID == canon.declID && alias(n) })
	if i < 0 {
		return nil
	}
	return decls[i]
}

// onlyOwnerMethod answers a Type::method call whose path was not followed to
// a declaration (a re-export inside an inline module, two globs in a scope,
// a type alias). Code that compiles names some type there. When the
// repository has one such method, and nothing says that the name comes from
// outside it or belongs to another type, that method is meant.
func (idx *rustScopeIndex) onlyOwnerMethod(caller *graph.Node, path, name string, imported bool) *graph.Node {
	owner := rustUseBindingName(path)
	answer := idx.ownerAnswer(caller, path, owner, imported)
	written := strings.Contains(path, "::")
	if answer.owner != nil {
		return nil // the type is known and has no such method
	}
	if !idx.ownsType(caller.RepoPrefix, owner) {
		return idx.onlyTraitMethodOn(caller, owner, name)
	}
	if written && !answer.here || !written && !imported && rustPreludeTypes[owner] {
		return nil // the name is not from here
	}
	from := idx.crateModuleOf(caller)
	at := from
	if written {
		at = answer.lost
	}
	var hits []*graph.Node
	for _, n := range idx.methodsByOwner[rustOwnerKey{repo: caller.RepoPrefix, owner: owner}] {
		if n.Name == name {
			hits = append(hits, n)
		}
	}
	narrow := func(keep func(cm rustCrateModule) bool) {
		if some := slices.DeleteFunc(slices.Clone(hits), func(n *graph.Node) bool { return !keep(idx.crateModuleOf(n)) }); len(hits) > 1 && len(some) != 0 {
			hits = some
		}
	}
	narrow(func(cm rustCrateModule) bool { return cm.crate == at.crate })
	if written {
		// A module re-exports mostly what the modules below it have.
		narrow(func(cm rustCrateModule) bool { return cm.crate == at.crate && rustModuleContains(at.module, cm.module) })
	}
	if len(hits) != 1 {
		return nil
	}
	hit := hits[0]
	if written && idx.isMissing(caller.RepoPrefix, answer.lost, hit) {
		return nil // the type is gone, and a namesake elsewhere is another one
	}
	crate := idx.crateModuleOf(hit).crate
	if written && crate != at.crate && answer.outsideGlob || !written && !imported && idx.globMayGive(caller, crate == from.crate) {
		return nil
	}
	// Nothing outside a test, a binary or an example can name its types.
	if _, test := rustIntegrationTestRoot(hit.FilePath); (test || rustNamedTypeInBinary(rustCrateOf(hit.FilePath), hit.FilePath)) &&
		hit.FilePath != caller.FilePath && crate != from.crate {
		return nil
	}
	return hit
}

// The standard library's types that need no import.
var rustPreludeTypes = map[string]bool{"Box": true, "Option": true, "Result": true, "String": true, "Vec": true}

// ownsType reports whether a type of this name belongs to the repository. A
// macro can hold its declaration (`pin_project! { pub struct BufReader … }`),
// but only the crate of a type can write `impl BufReader` or implement a
// trait of another library for it.
func (idx *rustScopeIndex) ownsType(repo, owner string) bool {
	return len(idx.ownerDecls(repo, owner)) != 0 ||
		slices.ContainsFunc(idx.methodsByOwner[rustOwnerKey{repo: repo, owner: owner}], func(n *graph.Node) bool {
			trait, _ := n.Meta["rust_impl_trait"].(string)
			return trait == "" || !strings.Contains(trait, "<") && len(idx.ownerDecls(repo, rustBaseTypeName(trait))) == 0
		})
}

// onlyTraitMethodOn answers a call on a type of another library. It has
// methods in this repository only from traits that are declared here, and a
// name that the standard library's types lack is not one of its own.
func (idx *rustScopeIndex) onlyTraitMethodOn(caller *graph.Node, owner, name string) *graph.Node {
	if rustStdMethodNames[name] {
		return nil
	}
	var hit *graph.Node
	for _, n := range idx.methodsByOwner[rustOwnerKey{repo: caller.RepoPrefix, owner: owner}] {
		if n.Name != name {
			continue
		}
		if hit != nil && hit.ID != n.ID {
			return nil
		}
		hit = n
	}
	return hit
}

// globMayGive reports whether a bare name of the caller's module can come from
// a glob instead of the repository's declaration: from another library here,
// which competes with a type of the caller's own crate, or from outside when
// the module has no other glob. A glob that is known to lack it says the same.
func (idx *rustScopeIndex) globMayGive(caller *graph.Node, ownCrate bool) bool {
	aliases := idx.typeAliases
	if aliases == nil {
		return false
	}
	if idx.scopeGlobs == nil {
		idx.scopeGlobs = map[rustImportScope][]string{}
		for head, scopes := range aliases.bareGlobs {
			for _, scope := range scopes {
				idx.scopeGlobs[scope] = append(idx.scopeGlobs[scope], head)
			}
		}
	}
	scope := rustNodeImportScope(caller)
	from := idx.crateModuleOf(caller)
	use, inside := aliases.globs[scope]
	if inside && !use.ambiguous && len(idx.scopeGlobs[scope]) == 0 && idx.globsEndAt(caller, use.source) {
		return true
	}
	onlyOutside := !inside && len(idx.scopeGlobs[scope]) != 0
	for _, head := range idx.scopeGlobs[scope] {
		if _, library := idx.libraryCrate(caller.RepoPrefix, head); library {
			if ownCrate {
				return true
			}
			onlyOutside = false
		} else if idx.hasModule(caller.RepoPrefix, from.crate, joinRustUsePath(from.module, head)) {
			onlyOutside = false
		}
	}
	return onlyOutside
}

// globsEndAt reports whether the one glob of the caller's module leads to a
// module of its crate that has no glob of its own. A name that was not found
// there comes from a macro, or from nowhere while a type is being moved, and
// not from a type elsewhere.
func (idx *rustScopeIndex) globsEndAt(caller *graph.Node, source string) bool {
	if idx.globModules == nil {
		idx.globModules = map[rustCrateModule]bool{}
		add := func(scope rustImportScope) {
			cm := idx.fileCrateModule(scope.repo, scope.file)
			idx.globModules[rustCrateModule{crate: cm.crate, module: joinRustUsePath(cm.module, scope.inline)}] = true
		}
		for scope := range idx.typeAliases.globs {
			add(scope)
		}
		for scope := range idx.scopeGlobs {
			add(scope)
		}
	}
	at := idx.crateModuleOf(caller)
	if source == "super" {
		at.module = rustParentModule(at.module)
	} else if module, ok := strings.CutPrefix(source, "crate::"); ok {
		at.module = module
	} else {
		return false
	}
	return !idx.globModules[at]
}

// A named library can live under a directory unrelated to its Cargo name.
// Compare the entire module path; a single matching directory is not proof.
func (idx *rustScopeIndex) matchesLibrary(n *graph.Node, root, module, prefix string) bool {
	lib, rest, _ := strings.Cut(prefix, "::")
	if n.Meta["visibility"] != "public" || idx.store == nil || rustNamedTypeInBinary(root, n.FilePath) {
		return false
	}
	if module != rest {
		// A direct public re-export can expose a builder at the library
		// root while its impl lives in a private module. Match the entire
		// source path and still require Cargo library identity below.
		if rest != "" || idx.typeAliases == nil {
			return false
		}
		owner := rustBaseTypeName(nodeReceiverType(n))
		file := strings.TrimPrefix(root+"/src/lib.rs", "/")
		exported, ok := idx.typeAliases.publicUses[rustAliasKey{n.RepoPrefix, file, owner}]
		if !ok || exported.ambiguous || exported.source != "crate::"+module+"::"+owner {
			return false
		}
	}
	if idx.libraries == nil {
		idx.libraries = make(rustLibraryNames)
	}
	manifest := "Cargo.toml"
	if root != "" {
		manifest = root + "/Cargo.toml"
	}
	name, _ := idx.libraries.lookup(idx.store.GetNode, graph.NodePlacement{RepoPrefix: n.RepoPrefix, FilePath: manifest})
	return name != "" && name == lib
}

// Only anchored globs can prove a receiver. A bare glob can still compete,
// but its head may name an external crate. Defer that decision until all
// imports and declarations are available, regardless of import order.
func (idx *rustTypeAliasIndex) addReceiverGlob(scope rustImportScope, source string, edge *graph.Edge) {
	prefix, direct := strings.CutSuffix(source, "::*")
	if direct && isRustTypeName(rustUseBindingName(prefix)) {
		return // `Constraint::*` brings in variants, never a type
	}
	head, _, _ := strings.Cut(strings.TrimPrefix(prefix, "::"), "::")
	if direct && head != "" && head != "crate" && head != "self" && head != "super" &&
		!strings.ContainsAny(prefix, "/*{# \t\n\r") && !edge.CrossRepo &&
		(graph.IsUnresolvedTarget(edge.To) || strings.HasPrefix(edge.To, "external::")) {
		if idx.bareGlobs == nil {
			idx.bareGlobs = make(map[string][]rustImportScope)
		}
		idx.bareGlobs[head] = append(idx.bareGlobs[head], scope)
		return
	}
	if idx.globs == nil {
		idx.globs = make(map[rustImportScope]rustAliasEntry)
	}
	anchored := prefix == "super" && scope.inline != "" || strings.HasPrefix(prefix, "crate::")
	addRustAlias(idx.globs, scope, rustAliasEntry{source: prefix, ambiguous: !direct || !anchored})
}

// Traits, modules and ambiguous declarations shadow a glob but cannot prove
// a type. A competing module need not have any methods of its own.
func (idx *rustScopeIndex) indexGlobTypes(g graph.Store) {
	aliases := idx.typeAliases
	localHeads := make(map[rustExportAliasKey]bool)
	idx.globTypes = make(map[rustScopedOwner]string)
	for _, n := range nodesByKindsInLanguage(g, "rust", graph.KindType, graph.KindInterface, graph.KindPackage) {
		if len(aliases.bareGlobs[n.Name]) != 0 {
			localHeads[rustExportAliasKey{n.RepoPrefix, rustAliasCrate(n.FilePath), n.Name}] = true
		}
		if len(idx.methodsByOwner[rustOwnerKey{n.RepoPrefix, n.Name}]) == 0 {
			continue
		}
		key := rustScopedOwner{rustNodeImportScope(n), n.Name}
		visibility, _ := n.Meta["visibility"].(string)
		if _, duplicate := idx.globTypes[key]; duplicate || n.Kind != graph.KindType {
			visibility = ""
		}
		idx.globTypes[key] = visibility
	}

	// Do not treat an unqualified local module, alias or Cargo library as
	// external just because the generic resolver left its glob unresolved.
	for head, scopes := range aliases.bareGlobs {
		for _, scope := range scopes {
			if use, ok := aliases.globs[scope]; !ok || use.ambiguous {
				continue
			}
			_, named := aliases.inlineUses[rustScopedOwner{scope, head}]
			_, root := aliases.rootUses[rustAliasKey{scope.repo, scope.file, head}]
			if named || root || localHeads[rustExportAliasKey{scope.repo, rustAliasCrate(scope.file), head}] {
				delete(aliases.globs, scope)
			} else if _, library := idx.manifestLibraryIndex(scope.repo)[rustOwnerLibraryName(head)]; library {
				delete(aliases.globs, scope)
			}
		}
	}
}

// Apply only a single anchored module glob, below named imports and local
// declarations. Let the usual qualified-path lookup enforce crate boundaries.
func (idx *rustScopeIndex) globPrefix(caller *graph.Node, owner string) string {
	return idx.globPrefixIn(rustNodeImportScope(caller), owner)
}

func (idx *rustScopeIndex) globPrefixIn(scope rustImportScope, owner string) string {
	if idx.globTypes == nil {
		return ""
	}
	use, ok := idx.typeAliases.globs[scope]
	if !ok || use.ambiguous {
		return ""
	}
	if _, local := idx.globTypes[rustScopedOwner{scope, owner}]; local {
		return ""
	}
	return use.source
}

// uniqueMethod considers the named owner before choosing a method, even
// when there is only one method of that name in the whole repository.
// A UFCS call additionally requires the named trait's implementation.
func (idx *rustScopeIndex) uniqueMethod(caller *graph.Node, path, name, trait string, imported bool) *graph.Node {
	owner := rustUseBindingName(path)
	methods := idx.methodsByOwner[rustOwnerKey{repo: caller.RepoPrefix, owner: owner}]
	if owner == "" || len(methods) == 0 {
		return nil
	}
	// Canonical owner: resolve the spelled path through facade extern
	// aliases and module re-exports to a confirmed type declaration.
	// When confirmed, it replaces the textual module/library comparison
	// below (which cannot see through those hops, and wrongly rejects
	// split impl blocks in sibling modules of the same crate).
	canon, canonOK := idx.canonicalOwner(caller, path, owner, imported)
	crate, scope := rustFactoryModule(caller)
	prefix, qualified := strings.CutSuffix(path, "::"+owner)
	var glob string
	if !qualified && !imported {
		if glob = idx.globPrefix(caller, owner); glob != "" {
			prefix, qualified = glob, true
		}
	}
	module := scope
	var library, declaredRoot string
	if qualified {
		head, tail, _ := strings.Cut(prefix, "::")
		switch head {
		case "crate":
			if crate == "" && !strings.HasPrefix(caller.FilePath, "src/") && idx.store != nil {
				declaredRoot, scope = idx.declaredModule(caller)
				if declaredRoot == "" && !canonOK {
					return nil
				}
			}
			module = tail
		case "self":
			module = joinRustUsePath(scope, tail)
		case "super":
			for head == "super" {
				if module == "" {
					if !canonOK {
						return nil
					}
					break
				}
				module = strings.TrimSuffix(module, rustUseBindingName(module))
				module = strings.TrimSuffix(module, "::")
				prefix = tail
				head, tail, _ = strings.Cut(prefix, "::")
			}
			module = joinRustUsePath(module, prefix)
		default:
			library = prefix
			// A re-export's path starts at the exporting crate root;
			// a path written directly in a call is module relative.
			module = prefix
			if !imported {
				module = joinRustUsePath(scope, prefix)
			}
		}
	}
	_, integration := rustIntegrationTestRoot(caller.FilePath)
	var hit, traitHit *graph.Node
	var competingTraits bool
	for _, n := range methods {
		if n.Name != name {
			continue
		}
		if canonOK {
			if !idx.canonOwnerMatches(canon, n) {
				continue
			}
		} else if declaredRoot != "" {
			root, targetModule := idx.declaredModule(n)
			if root != declaredRoot || targetModule != module {
				continue
			}
		} else {
			targetCrate, targetModule := rustFactoryModule(n)
			_, targetTest := rustIntegrationTestRoot(n.FilePath)
			local := crate == targetCrate && (n.FilePath == caller.FilePath || !integration && !targetTest &&
				!rustNamedTypeInBinary(crate, caller.FilePath) && !rustNamedTypeInBinary(targetCrate, n.FilePath))
			if qualified || crate != "" || strings.HasPrefix(caller.FilePath, "src/") {
				local = local && module == targetModule
			}
			if !local && (library == "" || !idx.matchesLibrary(n, targetCrate, targetModule, library)) {
				continue
			}
		}
		if !canonOK {
			var visibility string
			if glob != "" {
				visibility = idx.globTypes[rustScopedOwner{rustNodeImportScope(n), owner}]
				if visibility == "" || glob == "super" && n.FilePath != caller.FilePath {
					continue
				}
			}
			if (glob != "" || declaredRoot != "") && (visibility == "private" || n.Meta["visibility"] == "private") &&
				module != "" && module != scope && !strings.HasPrefix(scope, module+"::") {
				continue
			}
		}
		if trait != "" && !idx.implementsTrait(caller, n, trait) {
			continue
		}
		// Prefer an inherent method regardless of iteration order. Multiple
		// trait candidates remain ambiguous unless UFCS selected one.
		if impl, _ := n.Meta["rust_impl_trait"].(string); trait == "" && impl != "" {
			competingTraits = competingTraits || traitHit != nil && traitHit.ID != n.ID
			traitHit = n
			continue
		}
		if hit != nil && hit.ID != n.ID {
			return nil
		}
		hit = n
	}
	if hit == nil && !competingTraits {
		return traitHit
	}
	return hit
}

func (idx *rustScopeIndex) implementsTrait(caller, method *graph.Node, trait string) bool {
	declared, _ := method.Meta["rust_impl_trait"].(string)
	got, _, ok := idx.ownerPath(method, rustBaseTypeName(declared))
	if !ok {
		return false
	}
	want, _, ok := idx.ownerPath(caller, trait)
	if !ok {
		return false
	}
	if id := idx.traitTargets.resolve(caller, want); id != "" {
		return id == idx.traitTargets.resolve(method, got)
	}
	return want == got && (strings.Contains(want, "::") || method.FilePath == caller.FilePath)
}

// fieldWalk resolves the type a self-rooted field-access receiver lands on.
// Given the enclosing impl type (`Searcher`) and a receiver expression
// (`self.config.line_term`), it walks each field via the field-type index —
// Searcher.config -> Config, Config.line_term -> LineTerminator — and
// returns the final type, or "" if any hop is unknown or ambiguous.
func (idx *rustScopeIndex) fieldWalk(caller *graph.Node, expr string) string {
	t := rustBaseTypeName(nodeReceiverType(caller))
	if t == "" {
		return ""
	}
	fields := strings.Split(strings.TrimPrefix(expr, "self."), ".")
	for _, f := range fields {
		if f == "" {
			return ""
		}
	}
	// Exact qualified identities first; the base index (which blanks
	// duplicates within a crate) remains the fallback.
	if got := idx.rustFieldWalkIdentity(caller, fields); got != "" {
		return got
	}
	for _, f := range fields {
		next := idx.fieldTypesByOwner[rustFieldKey{repo: caller.RepoPrefix, crate: rustCrateOf(caller.FilePath), owner: t, field: f}]
		if next == "" {
			return ""
		}
		t = next
	}
	return t
}

// rustCrateOf returns a stable identifier for the crate a Rust source file
// belongs to: the path up to (and excluding) the "/src/" segment that marks
// a cargo crate root (crates/regex/src/matcher.rs -> "crates/regex",
// myproj/src/lib.rs -> "myproj"). Files with no "/src/" segment — flat
// scripts, test-dir files, or synthetic fixtures — have no determinable
// crate and return "", so the same-crate tiebreaker stays conservative and
// never guesses across an unknown boundary.
func rustCrateOf(path string) string {
	if i := strings.Index(path, "/src/"); i >= 0 {
		return path[:i]
	}
	return ""
}

func (idx *rustScopeIndex) uniqueTraitMethod(caller *graph.Node, owner, name string) string {
	path, imported, ok := idx.ownerPath(caller, owner)
	if !ok {
		return ""
	}
	if idx.traitTargets != nil {
		id := idx.traitTargets.resolve(caller, path)
		if id == "" {
			if canon, ok := idx.canonicalOwner(caller, path, rustUseBindingName(path), true); ok {
				id = canon.declID
			}
		}
		var hit string
		for _, method := range idx.traitMethodsByID[id] {
			if method.Name == name {
				if hit != "" && hit != method.ID {
					return ""
				}
				hit = method.ID
			}
		}
		return hit
	}
	if method := idx.uniqueMethod(caller, path, name, "", imported); method != nil && method.Meta["trait_decl"] == "true" {
		return method.ID
	}
	return ""
}

// A unit struct has a constructor in the value namespace with the same
// name as its type. Do not interpret a constant as a type by spelling.
func (idx *rustScopeIndex) unitReceiverMethod(caller *graph.Node, spelling, name string) string {
	path, imported, ok := idx.ownerPath(caller, spelling)
	if !ok || idx.store == nil {
		return ""
	}
	owner, ok := idx.canonicalOwner(caller, path, rustUseBindingName(path), imported)
	if !ok {
		return ""
	}
	idx.receiver = spelling
	decl := idx.store.GetNode(owner.declID)
	if decl == nil || decl.Meta["rust_unit_struct"] != true || decl.Meta["rust_block_local"] == true {
		return ""
	}
	if id := idx.receiverMethod(caller, spelling, name); id != "" {
		return id
	}
	// A default has no concrete impl method node. Require an implemented
	// trait and the same method in the caller's trait scope.
	var hit string
	for _, e := range idx.store.GetOutEdges(decl.ID) {
		if e.Kind != graph.EdgeImplements {
			continue
		}
		id := e.To
		if unresolved := graph.UnresolvedName(id); unresolved != "" && idx.traitTargets != nil {
			id = idx.traitTargets.resolve(decl, unresolved)
		}
		for _, m := range idx.traitMethodsByID[id] {
			if m.Name != name || m.Meta["rust_trait_has_default"] != true || idx.uniqueTraitMethod(caller, nodeReceiverType(m), name) != m.ID {
				continue
			}
			if hit != "" && hit != m.ID {
				return ""
			}
			hit = m.ID
		}
	}
	if hit != "" {
		idx.set(graph.OriginASTResolved, 0.88, "trait_default")
	}
	return hit
}

func (idx *rustScopeIndex) receiverMethod(caller *graph.Node, rt, name string) string {
	// A generic parameter shadows a concrete type of the same name. A
	// trait object or impl Trait likewise names no concrete implementer.
	if strings.HasPrefix(rt, "dyn ") || strings.HasPrefix(rt, "impl ") ||
		caller.HasTypeParam(rt) {
		if id := idx.uniqueGenericBoundTraitMethod(caller.RepoPrefix, caller, rt, name); id != "" {
			idx.set(graph.OriginASTResolved, 0.86, "generic_trait_bound")
			return id
		}
		return ""
	}
	id, aliased := idx.ownerMethod(caller, rt, name)
	if id != "" {
		reason := "receiver_type"
		if aliased {
			reason = "receiver_type_alias"
		}
		idx.set(graph.OriginASTResolved, 0.88, reason)
	}
	return id
}

// uniqueGenericBoundTraitMethod returns the single trait declaration method
// named by all bounds on generic parameter param. It deliberately scans the raw
// candidate lists rather than composing uniqueTraitMethod calls: a duplicated
// declaration for one bound must keep the call unresolved even if another bound
// happens to have one unique declaration.
func (idx *rustScopeIndex) uniqueGenericBoundTraitMethod(repo string, caller *graph.Node, param, name string) string {
	if caller == nil || param == "" || name == "" {
		return ""
	}
	var owners []string
	if strings.HasPrefix(param, "dyn ") || strings.HasPrefix(param, "impl ") {
		_, bounds, _ := strings.Cut(param, " ")
		owners = parseRustTraitBoundNames(bounds)
	} else {
		owners = rustTypeParamTraitNames(caller.Meta["type_params"], param)
	}
	if len(owners) == 0 {
		return ""
	}
	var hit string
	for _, owner := range owners {
		var methods []*graph.Node
		resolvedOwner, _, ok := idx.ownerPath(caller, owner)
		if !ok {
			return ""
		}
		owner = resolvedOwner
		if idx.traitTargets != nil {
			traitID := idx.traitTargets.resolve(caller, owner)
			if traitID == "" {
				// An external trait path (`grep_matcher::Matcher`)
				// names no decl in the caller's crateRoot table, but
				// canonical resolution confirms the real declaration
				// through manifest and re-export proof. Never degrade
				// to a same-named local basename without that proof.
				if canon, ok := idx.canonicalOwner(caller, owner, rustUseBindingName(owner), true); ok {
					traitID = canon.declID
				}
			}
			if traitID == "" {
				continue
			}
			methods = idx.traitMethodsByID[traitID]
		} else {
			// Compatibility for small synthetic indexes that predate concrete
			// trait nodes: use only the exact parsed bound key. An explicit
			// crate:: root is proven local, so its crate-relative exact key is
			// also safe; arbitrary qualified paths never degrade to basename.
			methods = idx.methodsByOwner[rustOwnerKey{repo: repo, owner: owner}]
			if len(methods) == 0 && strings.HasPrefix(owner, "crate::") {
				crateRelative := strings.TrimPrefix(owner, "crate::")
				methods = idx.methodsByOwner[rustOwnerKey{repo: repo, owner: crateRelative}]
			}
		}
		for _, method := range methods {
			if method == nil || method.Name != name || method.Meta == nil {
				continue
			}
			if traitDecl, _ := method.Meta["trait_decl"].(string); traitDecl != "true" {
				continue
			}
			if hit != "" && hit != method.ID {
				return ""
			}
			hit = method.ID
		}
	}
	return hit
}

// callerShadows reports whether the calling function/method declares a
// parameter named `name` — a local binding that shadows an import of
// the same identifier under Rust's name-resolution rules.
func (idx *rustScopeIndex) callerShadows(callerID, name string) bool {
	set := idx.paramsByOwner[callerID]
	if set == nil {
		return false
	}
	_, ok := set[name]
	return ok
}

// selectorCallName extracts the method name from a selector-call
// placeholder, including self fields and selectors in macro token trees.
// graph.UnresolvedName also handles repo-prefixed placeholders.
func selectorCallName(to string) string {
	name := graph.UnresolvedName(to)
	if name == "" {
		return ""
	}
	name = strings.TrimPrefix(name, graph.RustOpaqueMacroSelectorPrefix)
	name = strings.TrimPrefix(name, "*.")
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// isRustTypeName reports whether s looks like a Rust type path qualifier
// (UpperCamelCase) rather than a module/path keyword. Crate-relative
// keywords (crate/super/self) and lowercase module names are not types.
func isRustTypeName(s string) bool {
	switch s {
	case "", "crate", "super", "self", "Self":
		return false
	}
	c := s[0]
	return c >= 'A' && c <= 'Z'
}

// rustOwnerLookupKeys returns the keys a method's verbatim owner type should
// be indexed under: the verbatim text plus a generics/lifetime/ref-stripped
// base (module path kept). "Candidate<'a>" -> ["Candidate<'a>", "Candidate"];
// "io::Error" -> ["io::Error"]; "Foo" -> ["Foo"].
func rustOwnerLookupKeys(owner string) []string {
	keys := []string{owner}
	if base := rustBaseTypeName(owner); base != "" && base != owner {
		keys = append(keys, base)
	}
	return keys
}

// rustBaseTypeName strips references, a leading lifetime and generic args from
// a verbatim Rust type, keeping the module path: "&'a mut Candidate<'a>" ->
// "Candidate", "io::Error" -> "io::Error".
func rustBaseTypeName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "&mut ")
	s = strings.TrimPrefix(s, "&")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "'") {
		if i := strings.IndexByte(s, ' '); i >= 0 {
			s = strings.TrimSpace(s[i+1:])
			s = strings.TrimPrefix(s, "mut ")
			s = strings.TrimSpace(s)
		}
	}
	if i := strings.Index(s, "<"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}
