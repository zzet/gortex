package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustVariantImported proves the variant leads the same-crate pass in
// rust_variant_uses.go cannot: bare variants brought in by a named,
// aliased or glob import, and qualified variants whose enum owner sits
// behind a super:: or absolute path, an import alias, or in another
// crate. It runs inside that pass, over the same census stream, and
// builds each index once for the pass rather than per edge.
//
// A named import shadows every glob for that name, and two different
// owners for one spelling prove nothing. Cross-crate owners must be
// public, reachable through a public module chain or a re-export on
// that path, and — when the caller's manifest is in the graph — named
// by an actual Cargo dependency of the caller's package.
type rustVariantImported struct {
	g         graph.Store
	aliases   *rustTypeAliasIndex
	providers rustCargoProviders
	files     map[string][]rustVariantBinding
	reexports map[string][]rustVariantBinding
	types     map[rustVariantTypeKey][]*graph.Node
}

type rustVariantTypeKey struct {
	repo string
	name string
}

func newRustVariantImported(g graph.Store, aliases *rustTypeAliasIndex) *rustVariantImported {
	return &rustVariantImported{g: g, aliases: aliases, files: map[string][]rustVariantBinding{}, reexports: map[string][]rustVariantBinding{}, types: map[rustVariantTypeKey][]*graph.Node{}}
}

// resolveRustImportedVariantReferences is the dedicated pass for the
// rust_variant leads the shape pass above cannot prove: bare imported
// variants and qualified variants whose owner sits behind an alias, a
// super::/absolute path or another crate. It runs after that pass over
// the same census stream (or the same edge kind in legacy calls), only
// ever rewrites edges still carrying the rust_variant:: placeholder,
// and folds batch updates through the shape-site merge so a resolved
// imported variant keeps its parser shape metadata. rust_struct::
// leads and the rust_variant_enum:: family are not its business.
func resolveRustImportedVariantReferences(g graph.Store, cands *frameworkPassCandidates) int {
	stream := g.EdgesByKind(graph.EdgeReferences)
	if cands != nil {
		stream = frameworkEdgeSeq(cands.refs)
	}
	var batch []graph.EdgeReindex
	var imported *rustVariantImported
	for e := range stream {
		if e == nil {
			continue
		}
		name := graph.UnresolvedName(e.To)
		rest, ok := strings.CutPrefix(name, rustVariantPrefix)
		if !ok || rest == "" {
			continue
		}
		caller := g.GetNode(e.From)
		if caller == nil || caller.Language != "rust" {
			continue
		}
		if imported == nil {
			imported = newRustVariantImported(g, newRustTypeAliasIndexWithPath(g, rustVariantImportEvidence))
		}
		target := imported.targetFor(caller, rest)
		if target == nil {
			continue
		}
		oldTo := e.To
		e.To = target.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.9
		e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(batch) > 0 {
		g.ReindexEdges(withRustShapeSiteUpdates(g, batch))
	}
	return len(batch)
}

// targetFor resolves one unresolved rust_variant lead (the part after
// the prefix) to the variant or payload-field node, or nil.
func (r *rustVariantImported) targetFor(caller *graph.Node, rest string) *graph.Node {
	pathPart, field, _ := strings.Cut(rest, ".")
	var vn *graph.Node
	if strings.Contains(pathPart, "::") {
		enumPath, variant, ok := splitRustVariantPath(pathPart)
		if !ok {
			return nil
		}
		owner := r.enumOwner(caller, enumPath, strings.HasPrefix(pathPart, "::"), rustFactoryModuleOf(caller), 0)
		if owner == nil {
			return nil
		}
		vn = rustVariantNode(r.g, owner, variant)
	} else {
		vn = r.bareVariant(caller, pathPart)
	}
	if vn == nil {
		return nil
	}
	if field != "" {
		target := r.g.GetNode(vn.ID + "." + field)
		if target == nil || target.Kind != graph.KindField {
			return nil
		}
		return target
	}
	return vn
}

func splitRustVariantPath(p string) (enumPath, variant string, ok bool) {
	i := strings.LastIndex(p, "::")
	if i < 0 {
		return "", "", false
	}
	return p[:i], p[i+2:], true
}

func rustVariantNode(g graph.Store, owner *graph.Node, variant string) *graph.Node {
	n := g.GetNode(owner.ID + "." + variant)
	if n == nil || n.Kind != graph.KindVariable || n.Meta["kind"] != "enum_variant" {
		return nil
	}
	return n
}

func rustFactoryModuleOf(n *graph.Node) string {
	_, module := rustFactoryModule(n)
	return module
}

type rustVariantBinding struct {
	source     string // named import: full source path, cleaned
	local      string
	glob       string // glob import: source prefix
	absolute   bool
	root       bool
	line       int
	scopeKind  string
	scopeName  string
	scopeStart int
}

// typesNamedInRepo is an exact-name type lookup in one repository,
// cached per pass for both hits and misses. It reads the store's
// by-name index rather than the pass census: on a scoped save the
// census holds only the changed files (plus name-seeded rows), so an
// enum declared in an unchanged file would otherwise stay invisible
// until the next full resolve.
func (r *rustVariantImported) typesNamedInRepo(repo, name string) []*graph.Node {
	key := rustVariantTypeKey{repo: repo, name: name}
	if nodes, ok := r.types[key]; ok {
		return nodes
	}
	var out []*graph.Node
	for _, n := range r.g.FindNodesByNameInRepo(name, repo) {
		if n != nil && n.Language == "rust" && n.Kind == graph.KindType {
			out = append(out, n)
		}
	}
	r.types[key] = out
	return out
}

func (r *rustVariantImported) fileBindings(file string) []rustVariantBinding {
	if bindings, ok := r.files[file]; ok {
		return bindings
	}
	var bindings []rustVariantBinding
	for _, e := range r.g.GetOutEdges(file) {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		root := e.Meta["rust_use_non_root"] != true
		raw := ""
		if root {
			raw = rustVariantImportEvidence(e)
		}
		if raw == "" {
			raw, _ = e.Meta["rust_source_use_path"].(string)
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		absolute := strings.Contains(raw, rustAbsoluteImport) || strings.HasPrefix(strings.TrimSpace(raw), "::")
		cleaned := strings.ReplaceAll(raw, rustAbsoluteImport+"::", "::")
		scopeKind, _ := e.Meta["rust_use_scope_kind"].(string)
		scopeName, _ := e.Meta["rust_use_scope_name"].(string)
		scopeStart, _ := e.Meta["rust_use_scope_start"].(int)
		for _, b := range parseRustUseBindings(cleaned) {
			bindings = append(bindings, rustVariantBinding{source: b.source, local: b.local, absolute: absolute, root: root, line: e.Line, scopeKind: scopeKind, scopeName: scopeName, scopeStart: scopeStart})
		}
		for _, prefix := range rustVariantGlobPrefixes(cleaned) {
			bindings = append(bindings, rustVariantBinding{glob: prefix, absolute: absolute, root: root, line: e.Line, scopeKind: scopeKind, scopeName: scopeName, scopeStart: scopeStart})
		}
	}
	r.files[file] = bindings
	return bindings
}

// rustVariantGlobPrefixes reads glob prefixes out of a use tree with
// the ordinary use-tree expander: a wildcard leaf becomes a sentinel
// segment whose source is the glob prefix.
func rustVariantGlobPrefixes(raw string) []string {
	tree := normalizeRustUsePath(strings.ReplaceAll(raw, rustAbsoluteImport+"::", "::"))
	var out []string
	for _, b := range expandRustUseTree("", strings.ReplaceAll(tree, "*", "__glob__")) {
		if b.local != "__glob__" {
			continue
		}
		out = append(out, strings.TrimSuffix(strings.TrimSuffix(b.source, "::__glob__"), "__glob__"))
	}
	return out
}

func (r *rustVariantImported) inScopeBindings(caller *graph.Node) []rustVariantBinding {
	depth := len(splitRustModulePath(rustScopeModOf(caller)))
	var out []rustVariantBinding
	for _, b := range r.fileBindings(caller.FilePath) {
		switch {
		case b.root:
			if depth == 0 {
				out = append(out, b)
			}
		case caller.Kind == graph.KindFile:
			// A file-level site sees no function-local import.
		case rustVariantUseInScope(r.g, caller, b):
			out = append(out, b)
		}
	}
	return out
}

// rustVariantUseInScope mirrors the call pass's scope test: the
// extractor's identity stamp (enclosing function name and start line,
// or enclosing module path) when present, else the line range. The
// stamp is what tells same-line siblings apart, which line ranges
// cannot.
func rustVariantUseInScope(g graph.Store, caller *graph.Node, b rustVariantBinding) bool {
	switch b.scopeKind {
	case "fn":
		return caller.Name == b.scopeName && caller.StartLine == b.scopeStart
	case "mod":
		return rustScopeModOf(caller) == b.scopeName
	}
	return rustVariantLineInScope(g, caller, b.line)
}

func rustScopeModOf(n *graph.Node) string {
	scope, _ := n.Meta["scope_mod"].(string)
	return scope
}

func rustVariantLineInScope(g graph.Store, n *graph.Node, line int) bool {
	within := func(node *graph.Node) bool { return node.StartLine <= line && line <= node.EndLine }
	if within(n) {
		return true
	}
	scope := rustScopeModOf(n)
	if scope == "" {
		return false
	}
	module := g.GetNode(n.FilePath + "::" + rustUseBindingName(scope))
	if module == nil || module.Kind != graph.KindPackage {
		return false
	}
	outer, _ := module.Meta["scope_mod"].(string)
	return joinRustUsePath(outer, module.Name) == scope && within(module)
}

func (r *rustVariantImported) bareVariant(caller *graph.Node, spelled string) *graph.Node {
	bindings := r.inScopeBindings(caller)
	var named []rustVariantBinding
	for _, b := range bindings {
		if b.glob == "" && b.local == spelled {
			named = append(named, b)
		}
	}
	if len(named) > 0 {
		key := named[0].source + "\x00" + rustVariantBaseOf(named[0], caller)
		for _, b := range named[1:] {
			if b.source+"\x00"+rustVariantBaseOf(b, caller) != key {
				return nil // competing named imports prove nothing
			}
		}
		b := named[0]
		enumPath, variant, ok := splitRustVariantPath(b.source)
		if !ok || enumPath == "" {
			return nil
		}
		owner := r.enumOwner(caller, enumPath, b.absolute, rustVariantBaseOf(b, caller), 0)
		if owner == nil {
			return nil // a named import shadows every glob, even a useless one
		}
		return rustVariantNode(r.g, owner, variant)
	}
	var found *graph.Node
	for _, b := range bindings {
		if b.glob == "" {
			continue
		}
		enumPath, variant, ok := splitRustVariantPath(b.glob + "::" + spelled)
		if !ok {
			continue
		}
		owner := r.enumOwner(caller, enumPath, b.absolute, rustVariantBaseOf(b, caller), 0)
		if owner == nil {
			continue
		}
		vn := rustVariantNode(r.g, owner, variant)
		if vn == nil {
			continue
		}
		if found != nil && found.ID != vn.ID {
			return nil // two globs disagree on the spelling
		}
		found = vn
	}
	return found
}

func rustVariantBaseOf(b rustVariantBinding, caller *graph.Node) string {
	if b.root {
		return rustVariantFileModule(caller.FilePath)
	}
	return rustFactoryModuleOf(caller)
}

func rustVariantFileModule(file string) string {
	if _, integration := rustIntegrationTestRoot(file); integration {
		return ""
	}
	_, module := rustTraitCrateAndModule(file)
	return module
}

func rustVariantCallerCrate(file string) string {
	root, _ := rustTraitCrateAndModule(file)
	if testRoot, integration := rustIntegrationTestRoot(file); integration {
		return testRoot
	}
	return root
}

// enumOwner resolves an enum path written at a variant site or carried
// by an import binding to the enum declaration node, or nil.
func (r *rustVariantImported) enumOwner(caller *graph.Node, enumPath string, absolute bool, baseModule string, depth int) *graph.Node {
	if depth > 4 {
		return nil
	}
	segs := rustVariantPathSegments(enumPath)
	if len(segs) == 0 {
		return nil
	}
	enumName := segs[len(segs)-1]
	rest := segs[:len(segs)-1]
	if absolute {
		// A leading :: path names the extern prelude, never a module
		// of the caller's own crate: a same-named local module or
		// relative path must not claim it.
		switch segs[0] {
		case "crate", "self", "super", "std", "core", "alloc":
			return nil
		}
		return r.externOwner(caller, segs)
	}
	crateRoot := rustVariantCallerCrate(caller.FilePath)
	origRoot, _ := rustTraitCrateAndModule(caller.FilePath)
	if rustNamedTypeInBinary(origRoot, caller.FilePath) {
		return nil
	}
	switch segs[0] {
	case "crate", "self", "super":
		modSegs := rustVariantRelative(append([]string(nil), rest...), baseModule)
		if modSegs == nil {
			return nil
		}
		if n := r.typeInCrate(caller.RepoPrefix, crateRoot, strings.Join(modSegs, "::"), enumName); n != nil {
			return n
		}
		return r.reexportedInCrate(caller.RepoPrefix, crateRoot, strings.Join(modSegs, "::"), enumName, true)
	}
	// A path relative to the module the spelling was written in.
	if n := r.typeInCrate(caller.RepoPrefix, crateRoot, joinRustUsePath(baseModule, strings.Join(rest, "::")), enumName); n != nil {
		return n
	}
	if !absolute {
		if n := rustNamedTypeInScope(r.g, r.aliases, caller, enumPath); n != nil {
			return n
		}
	}
	// An imported alias as the head: expand it once and retry. A
	// competing alias for the head proves nothing and blocks the
	// extern reading of the same spelling.
	if expanded, ambiguous := r.expandHead(caller, segs); ambiguous {
		return nil
	} else if expanded != nil {
		return r.enumOwner(caller, expanded.path, expanded.binding.absolute, rustVariantBaseOf(expanded.binding, caller), depth+1)
	}
	if segs[0] == "std" || segs[0] == "core" || segs[0] == "alloc" {
		return nil
	}
	if rustScopeModOf(caller) == "" {
		if decl := r.g.GetNode(caller.FilePath + "::" + segs[0]); decl != nil && decl.Kind == graph.KindPackage {
			return nil // a local module shadows the extern prelude
		}
	}
	return r.externOwner(caller, segs)
}

type rustVariantExpansion struct {
	path    string
	binding rustVariantBinding
}

func (r *rustVariantImported) expandHead(caller *graph.Node, segs []string) (*rustVariantExpansion, bool) {
	var found *rustVariantBinding
	for _, b := range r.inScopeBindings(caller) {
		if b.glob != "" || b.local != segs[0] {
			continue
		}
		if found != nil && found.source != b.source {
			return nil, true
		}
		copied := b
		found = &copied
	}
	if found == nil {
		return nil, false
	}
	p := found.source
	if len(segs) > 1 {
		p += "::" + strings.Join(segs[1:], "::")
	}
	if p == strings.Join(segs, "::") {
		return nil, false
	}
	return &rustVariantExpansion{path: p, binding: *found}, false
}

func rustVariantPathSegments(p string) []string {
	var out []string
	for _, seg := range strings.Split(p, "::") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if strings.ContainsAny(seg, "<>[](){} ") {
			return nil
		}
		out = append(out, seg)
	}
	return out
}

// rustVariantRelative resolves crate/self/super headed segments
// (all but the enum name) against the module they were written in.
func rustVariantRelative(segs []string, baseModule string) []string {
	out := splitRustModulePath(baseModule)
	for len(segs) > 0 {
		switch segs[0] {
		case "crate":
			out = nil
		case "self":
		case "super":
			if len(out) == 0 {
				return nil
			}
			out = out[:len(out)-1]
		default:
			return append(out, segs...)
		}
		segs = segs[1:]
	}
	return out
}

func (r *rustVariantImported) typeInCrate(repo, crateRoot, modulePath, name string) *graph.Node {
	var found *graph.Node
	for _, n := range r.typesNamedInRepo(repo, name) {
		root, _ := rustTraitCrateAndModule(n.FilePath)
		if root != crateRoot || rustFactoryModuleOf(n) != modulePath {
			continue
		}
		if found != nil && found.ID != n.ID {
			return nil
		}
		found = n
	}
	return found
}

func rustVariantPublicEnum(n *graph.Node) bool {
	if n == nil || n.Meta["visibility"] != "public" {
		return false
	}
	flavor, _ := n.Meta["type_flavor"].(string)
	return flavor == "" || flavor == "enum"
}

func (r *rustVariantImported) externOwner(caller *graph.Node, segs []string) *graph.Node {
	if len(segs) < 2 {
		// A one-segment enum path names a type in scope, not an
		// extern crate: `foreign::Ok` from a module glob has enum
		// path `foreign`, and only a local enum of that name could
		// own the variant (tried by the caller before reaching here).
		return nil
	}
	// Cargo proof first: when the caller's package manifest is in the
	// graph, its dependency tables decide which library the extern
	// name is, and an undeclared name decides nothing.
	providerFile, scoped := r.providers.lookup(r.g.GetNode, caller.RepoPrefix, caller.FilePath, segs[0])
	if scoped {
		if providerFile == "" {
			return nil
		}
		return r.ownerInProvider(caller, providerFile, segs[1:])
	}
	// No manifest for the caller: fall back to the library-name
	// matching the call resolver already uses for other crates.
	enumName := segs[len(segs)-1]
	rest := segs[1 : len(segs)-1]
	var found *graph.Node
	for _, n := range r.typesNamedInRepo(caller.RepoPrefix, enumName) {
		if !rustVariantPublicEnum(n) {
			continue
		}
		root, _ := rustTraitCrateAndModule(n.FilePath)
		if !rustNamesCrate(segs[0], root, r.libraryName(root, n)) {
			continue
		}
		if rustFactoryModuleOf(n) == strings.Join(rest, "::") {
			rootFile := r.crateModuleFile(root, "", false)
			if rootFile == "" || !r.moduleChainPublic(rootFile, rest) {
				continue
			}
		} else if !r.reexportReaches(root, rest, n) {
			continue
		}
		if found != nil && found.ID != n.ID {
			return nil
		}
		found = n
	}
	return found
}

func (r *rustVariantImported) libraryName(root string, n *graph.Node) string {
	manifestID := "Cargo.toml"
	if root != "" {
		manifestID = path.Join(root, "Cargo.toml")
	}
	manifest := r.g.GetNode(manifestID)
	if manifest == nil || manifest.RepoPrefix != n.RepoPrefix {
		return ""
	}
	name, _ := manifest.Meta["cargo_library_name"].(string)
	return name
}

// ownerInProvider resolves rest (module…::Enum, the spelling after the
// extern name) inside the one library Cargo proved for the caller.
func (r *rustVariantImported) ownerInProvider(caller *graph.Node, providerFile string, rest []string) *graph.Node {
	if len(rest) == 0 {
		return nil
	}
	enumName := rest[len(rest)-1]
	modSegs := rest[:len(rest)-1]
	if !r.moduleChainPublic(providerFile, modSegs) {
		return nil
	}
	modFile := r.moduleFileIn(providerFile, modSegs)
	if modFile == "" {
		return nil
	}
	modPath := strings.Join(modSegs, "::")
	var found *graph.Node
	consider := func(n *graph.Node) bool {
		if found != nil && found.ID != n.ID {
			return false
		}
		found = n
		return true
	}
	for _, n := range r.typesNamedInRepo(caller.RepoPrefix, enumName) {
		if !rustVariantPublicEnum(n) || !r.inProvider(n, providerFile) {
			continue
		}
		if rustFactoryModuleOf(n) == modPath || r.reexportReachesFile(modFile, modPath, n) {
			if !consider(n) {
				return nil
			}
		}
	}
	if found != nil {
		return found
	}
	// The spelled name may be a re-export alias at that module.
	for _, b := range r.reexportBindings(modFile) {
		if b.glob != "" || b.local != enumName {
			continue
		}
		resolved := r.resolveInCratePath(b.source, b.absolute, modPath)
		if resolved == "" {
			continue
		}
		candModule, candName := "", resolved
		if i := strings.LastIndex(resolved, "::"); i >= 0 {
			candModule, candName = resolved[:i], resolved[i+2:]
		}
		for _, n := range r.typesNamedInRepo(caller.RepoPrefix, candName) {
			if rustVariantPublicEnum(n) && r.inProvider(n, providerFile) &&
				rustFactoryModuleOf(n) == candModule {
				if !consider(n) {
					return nil
				}
			}
		}
	}
	return found
}

func (r *rustVariantImported) inProvider(n *graph.Node, providerFile string) bool {
	pc, cc := rustCrateOf(providerFile), rustCrateOf(n.FilePath)
	if pc != "" || cc != "" {
		return pc == cc
	}
	dir := path.Dir(providerFile)
	return n.FilePath == providerFile || strings.HasPrefix(n.FilePath, dir+"/")
}

func (r *rustVariantImported) moduleChainPublic(rootFile string, modSegs []string) bool {
	file := rootFile
	for _, seg := range modSegs {
		mod := r.g.GetNode(file + "::" + seg)
		if mod == nil || mod.Kind != graph.KindPackage || mod.Meta["visibility"] != "public" {
			return false
		}
		if mod.Meta["declaration_only"] == true {
			next := r.childModuleFile(file, seg)
			if next == "" {
				return false
			}
			file = next
		}
	}
	return true
}

func (r *rustVariantImported) moduleFileIn(rootFile string, modSegs []string) string {
	file := rootFile
	for _, seg := range modSegs {
		mod := r.g.GetNode(file + "::" + seg)
		if mod != nil && mod.Meta["declaration_only"] != true {
			continue // an inline module stays in its file
		}
		next := r.childModuleFile(file, seg)
		if next == "" {
			return ""
		}
		file = next
	}
	return file
}

func (r *rustVariantImported) childModuleFile(file, seg string) string {
	dir := path.Dir(file)
	stem := path.Join(dir, seg)
	if base := path.Base(file); base != "lib.rs" && base != "main.rs" && base != "mod.rs" {
		stem = path.Join(dir, strings.TrimSuffix(base, ".rs"), seg)
	}
	for _, cand := range []string{stem + ".rs", stem + "/mod.rs"} {
		if r.g.GetNode(cand) != nil {
			return cand
		}
	}
	return ""
}

func (r *rustVariantImported) crateModuleFile(crateRoot, modPath string, allowMain bool) string {
	prefix := ""
	if crateRoot != "" && crateRoot != "." {
		prefix = crateRoot + "/"
	}
	if modPath == "" {
		candidates := []string{prefix + "src/lib.rs"}
		if allowMain {
			candidates = append(candidates, prefix+"src/main.rs")
		}
		for _, cand := range candidates {
			if r.g.GetNode(cand) != nil {
				return cand
			}
		}
		return ""
	}
	under := strings.ReplaceAll(modPath, "::", "/")
	for _, cand := range []string{prefix + "src/" + under + ".rs", prefix + "src/" + under + "/mod.rs"} {
		if r.g.GetNode(cand) != nil {
			return cand
		}
	}
	return ""
}

// reexportReaches reports whether rest (module…::Enum) reaches n
// through a re-export in the file of that module, in n's crate.
func (r *rustVariantImported) reexportReaches(crateRoot string, rest []string, n *graph.Node) bool {
	file := r.crateModuleFile(crateRoot, strings.Join(rest, "::"), false)
	if file == "" {
		return false
	}
	if rootFile := r.crateModuleFile(crateRoot, "", false); rootFile == "" || !r.moduleChainPublic(rootFile, rest) {
		return false
	}
	return r.reexportReachesFile(file, strings.Join(rest, "::"), n)
}

func (r *rustVariantImported) reexportReachesFile(file, modPath string, n *graph.Node) bool {
	nodePath := joinRustUsePath(rustFactoryModuleOf(n), n.Name)
	for _, b := range r.reexportBindings(file) {
		if b.glob != "" {
			if r.resolveInCratePath(b.glob, b.absolute, modPath) == rustFactoryModuleOf(n) {
				return true
			}
			continue
		}
		if b.local == n.Name && r.resolveInCratePath(b.source, b.absolute, modPath) == nodePath {
			return true
		}
	}
	return false
}

func (r *rustVariantImported) reexportedInCrate(repo, crateRoot, modPath, enumName string, allowMain bool) *graph.Node {
	file := r.crateModuleFile(crateRoot, modPath, allowMain)
	if file == "" {
		return nil
	}
	var found *graph.Node
	for _, b := range r.reexportBindings(file) {
		var candModule, candName string
		if b.glob != "" {
			resolved := r.resolveInCratePath(b.glob, b.absolute, modPath)
			if resolved == "" {
				continue
			}
			candModule, candName = resolved, enumName
		} else {
			if b.local != enumName {
				continue
			}
			resolved := r.resolveInCratePath(b.source, b.absolute, modPath)
			if resolved == "" {
				continue
			}
			if i := strings.LastIndex(resolved, "::"); i >= 0 {
				candModule, candName = resolved[:i], resolved[i+2:]
			} else {
				candName = resolved
			}
		}
		n := r.typeInCrate(repo, crateRoot, candModule, candName)
		if n == nil {
			continue
		}
		if found != nil && found.ID != n.ID {
			return nil
		}
		found = n
	}
	return found
}

func (r *rustVariantImported) reexportBindings(file string) []rustVariantBinding {
	if bindings, ok := r.reexports[file]; ok {
		return bindings
	}
	var out []rustVariantBinding
	for _, e := range r.g.GetOutEdges(file) {
		if e == nil || e.Kind != graph.EdgeImports || e.Meta["reexport"] != true {
			continue
		}
		raw, _ := e.Meta["rust_source_use_path"].(string)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		absolute := strings.HasPrefix(strings.TrimSpace(raw), "::")
		for _, b := range parseRustUseBindings(raw) {
			out = append(out, rustVariantBinding{source: b.source, local: b.local, absolute: absolute, root: true, line: e.Line})
		}
		for _, prefix := range rustVariantGlobPrefixes(raw) {
			out = append(out, rustVariantBinding{glob: prefix, absolute: absolute, root: true, line: e.Line})
		}
	}
	r.reexports[file] = out
	return out
}

// resolveInCratePath turns a re-export source written in module
// baseModule into the module::Enum path it names inside its crate.
func (r *rustVariantImported) resolveInCratePath(source string, absolute bool, baseModule string) string {
	segs := rustVariantPathSegments(source)
	if len(segs) == 0 {
		return ""
	}
	switch segs[0] {
	case "crate", "self", "super":
		rel := rustVariantRelative(segs, baseModule)
		if rel == nil {
			return ""
		}
		return strings.Join(rel, "::")
	}
	if absolute {
		return "" // an absolute path through a foreign crate head reaches nothing here
	}
	return joinRustUsePath(baseModule, strings.Join(segs, "::"))
}
