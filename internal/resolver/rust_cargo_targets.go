package resolver

import (
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// A Cargo example is its own crate: examples/foo.rs, examples/foo/main.rs
// and the modules they mount compile together and nowhere else. The
// library, other examples, tests and benches cannot name their items by
// name, and an example cannot name another example's. Call resolution is
// mostly by name, so without this identity an example-only helper is a
// candidate for every same-named call in the repository and collects
// their impact. An unmounted file under examples/ (auto-discovery off, no
// [[example]] declaration, no mod mounting it) is invisible everywhere
// except itself: it is not a target, but it is still not a library module.
//
// rustExampleMismatch is the guard. A candidate is blocked when its file
// is in the example area (below a package's examples/ directory, or a
// declared [[example]] root anywhere) and the caller is neither in the
// same target nor mounts the file:
//
//   - same target: the stem key agrees (examples/foo for both foo.rs and
//     foo/main.rs, and for modules below examples/foo/);
//   - mounted: the caller's file (transitively) declares a `mod` for the
//     file — a sibling for a foo.rs root (examples/helpers.rs), a child
//     for a foo/main.rs root, or a #[path]-mounted file. Mount evidence
//     is the extractor's declaration-only module node in the mounting
//     file: resolved with resolveRustUseFile for a default-location
//     module, or by resolving the #[path] literal
//     (Meta["rust_module_path"]) relative to the declaring file.
//     Redirects marked Meta["rust_mount_blocked"], and redirects with no
//     recorded destination, prove nothing.
//
// src/examples/ is a library module tree, never the example area.
type rustExampleCache struct {
	pkgs   sync.Map // exact manifest ID -> *graph.Node, including typed nil for misses
	roots  sync.Map // rustRootKey -> target key ("" when the file is no example target)
	mounts sync.Map // rustRootKey (caller file) -> map[string]struct{} of files it mounts, transitively
}

type rustRootKey struct {
	repo, file string
}

// rustScopeStore shares exact manifest reads between Cargo dependency,
// library and example lookup during a single scope pass. Do not cache a
// nearest ancestor here: a path dependency names one specific directory.
type rustScopeStore struct {
	graph.Store
	cache *rustExampleCache
}

func (s *rustScopeStore) GetNode(id string) *graph.Node {
	if strings.HasSuffix(id, "Cargo.toml::[package]") {
		return s.cache.manifest(id, s.Store.GetNode)
	}
	return s.Store.GetNode(id)
}

func (c *rustExampleCache) manifest(id string, get func(string) *graph.Node) *graph.Node {
	if value, ok := c.pkgs.Load(id); ok {
		return value.(*graph.Node)
	}
	value, _ := c.pkgs.LoadOrStore(id, get(id))
	return value.(*graph.Node)
}

func (c *rustExampleCache) Clear() {
	c.pkgs.Clear()
	c.roots.Clear()
	c.mounts.Clear()
}

// root returns the file's example target key, or "" when it is in no
// example target (library/bin/test/module files, and orphan files under
// examples/ with auto-discovery off and no declaration).
func (c *rustExampleCache) root(repo, file string, get func(string) *graph.Node) string {
	file = strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")
	if file == "" {
		return ""
	}
	key := rustRootKey{repo: repo, file: file}
	if v, ok := c.roots.Load(key); ok {
		return v.(string)
	}
	root := rustConventionalExampleRoot(file)
	if get != nil {
		if pkg, pkgRoot := c.packageAt(repo, file, get); pkg != nil {
			root = rustExampleRootInPackage(pkg, pkgRoot, file)
		}
	}
	actual, _ := c.roots.LoadOrStore(key, root)
	return actual.(string)
}

// inArea reports whether file is below its package's examples/ directory,
// whether or not it is a compilable target there. Pure path shape when no
// package is known.
func (c *rustExampleCache) inArea(repo, file string, get func(string) *graph.Node) bool {
	file = strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")
	if get != nil {
		if pkg, pkgRoot := c.packageAt(repo, file, get); pkg != nil {
			rel := file
			if pkgRoot != "." && pkgRoot != "/" {
				rel = strings.TrimPrefix(file, pkgRoot+"/")
			}
			return rel == "examples" || strings.HasPrefix(rel, "examples/")
		}
	}
	return rustConventionalExampleRoot(file) != ""
}

// packageAt returns the nearest [package] manifest node at or above file's
// directory and that directory. A manifest of another repository is
// authoritative for its tree: the walk stops there and reports no package.
func (c *rustExampleCache) packageAt(repo, file string, get func(string) *graph.Node) (*graph.Node, string) {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if pkg := c.manifest(path.Join(dir, "Cargo.toml::[package]"), get); pkg != nil {
			if repo != "" && pkg.RepoPrefix != repo {
				return nil, ""
			}
			return pkg, dir
		}
		if dir == "." || dir == "/" || dir == path.Dir(dir) {
			return nil, ""
		}
	}
}

func rustExampleRootInPackage(pkg *graph.Node, pkgRoot, file string) string {
	rel := file
	if pkgRoot != "." && pkgRoot != "/" {
		rel = strings.TrimPrefix(file, pkgRoot+"/")
	}
	if root := rustDeclaredExampleRoot(pkg, pkgRoot, rel); root != "" {
		return root
	}
	rest, isExamples := strings.CutPrefix(rel, "examples/")
	if !isExamples {
		return ""
	}
	if auto, ok := pkg.Meta["cargo_autoexamples"].(bool); ok && !auto {
		return ""
	}
	stem, _, _ := strings.Cut(rest, "/")
	stem = strings.TrimSuffix(stem, ".rs")
	if stem == "" {
		return ""
	}
	return path.Join(pkgRoot, "examples", stem)
}

// rustDeclaredExampleRoot maps a file declared by [[example]] (or a module
// under its stem directory) to the target key, "" otherwise.
func rustDeclaredExampleRoot(pkg *graph.Node, pkgRoot, rel string) string {
	for _, p := range cargoExamplePaths(pkg) {
		switch {
		case rel == p:
			return declaredExampleKey(pkgRoot, p)
		case strings.HasSuffix(p, "/main.rs"):
			if dir := strings.TrimSuffix(p, "/main.rs"); strings.HasPrefix(rel, dir+"/") {
				return path.Join(pkgRoot, dir)
			}
		case strings.HasSuffix(p, ".rs"):
			if stem := strings.TrimSuffix(p, ".rs"); strings.HasPrefix(rel, stem+"/") {
				return path.Join(pkgRoot, stem)
			}
		}
	}
	return ""
}

func declaredExampleKey(pkgRoot, p string) string {
	if strings.HasSuffix(p, "/main.rs") {
		return path.Join(pkgRoot, strings.TrimSuffix(p, "/main.rs"))
	}
	return path.Join(pkgRoot, strings.TrimSuffix(p, ".rs"))
}

func cargoExamplePaths(pkg *graph.Node) []string {
	if pkg == nil || pkg.Meta == nil {
		return nil
	}
	switch v := pkg.Meta["cargo_example_paths"].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// rustConventionalExampleRoot is the manifest-free shape: the first
// examples segment not preceded by a src segment names the stem, and every
// file below it shares that stem's key.
func rustConventionalExampleRoot(file string) string {
	file = strings.Trim(strings.ReplaceAll(file, "\\", "/"), "/")
	parts := strings.Split(file, "/")
	for i, seg := range parts {
		if seg != "examples" || slices.Contains(parts[:i], "src") {
			continue
		}
		if i+1 >= len(parts) {
			return ""
		}
		stem := strings.TrimSuffix(parts[i+1], ".rs")
		if stem == "" {
			return ""
		}
		return strings.Join(append(slices.Clone(parts[:i+1]), stem), "/")
	}
	return ""
}

// rustExampleEvidence carries the graph reads a mount proof needs.
// modules(file) lists the names of declaration-only modules declared in
// file. Either may be nil, in which case no mount is proven.
type rustExampleEvidence struct {
	get     func(string) *graph.Node
	modules func(file string) []string
}

// mountedBy reports whether callerFile mounts targetFile through a chain
// of `mod` declarations. The reachable set is computed once per caller
// (visited-set BFS over the module chain, no depth cutoff) and cached, so
// repeated candidate checks do not re-walk the module graph.
//
// A declaration proves a mount only when its destination is known
// exactly: a default-location module resolved with resolveRustUseFile
// against files the graph knows, or a #[path] literal
// (Meta["rust_module_path"]) resolved relative to the declaring file.
// A redirect the parser marked ambiguous (Meta["rust_mount_blocked"]) or
// left unexplained proves nothing — in particular a same-stem file the
// literal does not name is an impostor, never a mount.
func (c *rustExampleCache) mountedBy(repo, callerFile, targetFile string, ev rustExampleEvidence) bool {
	if ev.get == nil || ev.modules == nil {
		return false
	}
	_, ok := c.mountedFiles(repo, callerFile, ev)[targetFile]
	return ok
}

func (c *rustExampleCache) mountedFiles(repo, callerFile string, ev rustExampleEvidence) map[string]struct{} {
	key := rustRootKey{repo: repo, file: callerFile}
	if v, ok := c.mounts.Load(key); ok {
		return v.(map[string]struct{})
	}
	reached := map[string]struct{}{callerFile: {}}
	frontier := []string{callerFile}
	for len(frontier) > 0 {
		var next []string
		for _, file := range frontier {
			next = append(next, c.mountedFrom(file, ev, reached)...)
		}
		frontier = next
	}
	actual, _ := c.mounts.LoadOrStore(key, reached)
	return actual.(map[string]struct{})
}

func (c *rustExampleCache) mountedFrom(file string, ev rustExampleEvidence, reached map[string]struct{}) []string {
	var next []string
	for _, name := range ev.modules(file) {
		node := ev.get(file + "::" + name)
		if node == nil || node.Kind != graph.KindPackage || node.Meta == nil || node.Meta["declaration_only"] != true {
			continue
		}
		if rustMetaTrue(node.Meta["rust_mount_blocked"]) {
			continue // ambiguous cfg redirect: no proven destination
		}
		var cand string
		if lit, ok := node.Meta["rust_module_path"].(string); ok && lit != "" {
			cand = rustResolveModulePath(file, lit)
		} else if node.Meta["rust_default_module_file"] == true {
			cand = resolveRustUseFile(file, []string{"self", name}, func(id string) bool {
				return ev.get(id) != nil
			})
		} else {
			continue // redirected by an unknown mechanism: no proven destination
		}
		if cand == "" || cand == file {
			continue
		}
		if _, dup := reached[cand]; !dup {
			reached[cand] = struct{}{}
			next = append(next, cand)
		}
	}
	return next
}

func rustMetaTrue(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	s, _ := v.(string)
	return s == "true"
}

// rustResolveModulePath resolves a #[path] literal exactly as Rust does:
// relative to the directory of the file declaring the module.
func rustResolveModulePath(declaringFile, lit string) string {
	lit = strings.ReplaceAll(strings.TrimSpace(lit), "\\", "/")
	if lit == "" || strings.HasPrefix(lit, "/") {
		return ""
	}
	cand := path.Join(path.Dir(declaringFile), lit)
	if cand == "." {
		return ""
	}
	return cand
}

// rustExampleMismatch reports whether a by-name binding from callerFile
// into targetFile must be refused: the target is in the example area and
// the caller is neither in its target nor mounts it. A nil cache falls
// back to the conventional path shape (no mount proof available).
func rustExampleMismatch(cache *rustExampleCache, ev rustExampleEvidence, repo, callerFile, targetFile string) bool {
	if callerFile == "" || targetFile == "" || callerFile == targetFile {
		return false
	}
	if cache == nil {
		root := rustConventionalExampleRoot(targetFile)
		return root != "" && root != rustConventionalExampleRoot(callerFile)
	}
	root := cache.root(repo, targetFile, ev.get)
	if root == "" && !cache.inArea(repo, targetFile, ev.get) {
		return false
	}
	if root != "" && cache.root(repo, callerFile, ev.get) == root {
		return false
	}
	return !cache.mountedBy(repo, callerFile, targetFile, ev)
}

func (r *Resolver) rustExampleEvidence() rustExampleEvidence {
	return rustExampleEvidence{
		get: r.cachedGetNode,
		modules: func(file string) []string {
			var names []string
			for _, e := range r.callerOutEdges(file) {
				if e.Kind != graph.EdgeDefines {
					continue
				}
				if n := r.cachedGetNode(e.To); n != nil && n.Kind == graph.KindPackage &&
					n.Meta != nil && n.Meta["declaration_only"] == true {
					names = append(names, n.Name)
				}
			}
			return names
		},
	}
}

// exampleEvidence is the mount-proof reader for this index.
func (idx *rustScopeIndex) exampleEvidence() rustExampleEvidence {
	if idx == nil {
		return rustExampleEvidence{}
	}
	return rustExampleEvidence{get: idx.getNode, modules: idx.modules}
}

// blockedFor reports whether a candidate declared in targetFile is in an
// example target the caller cannot reach.
func (idx *rustScopeIndex) blockedFor(caller *graph.Node, targetFile string) bool {
	if idx == nil || caller == nil {
		return false
	}
	return rustExampleMismatch(idx.examples, idx.exampleEvidence(), caller.RepoPrefix, caller.FilePath, targetFile)
}

// exampleBlocked reports whether targetID lives in an example target other
// than the caller's. The ID shape (`<file>::<name>`) carries the file, so
// no per-function map is kept for this.
func (idx *rustScopeIndex) exampleBlocked(caller *graph.Node, targetID string) bool {
	if idx == nil || caller == nil || targetID == "" {
		return false
	}
	file, _, _ := strings.Cut(targetID, "::")
	if !strings.HasSuffix(file, ".rs") && idx.getNode != nil {
		if n := idx.getNode(targetID); n != nil {
			file = n.FilePath
		}
	}
	return idx.blockedFor(caller, file)
}

// recoverExampleAmbiguity is the narrow positive-selection step behind
// resolve: it fires only when the plain rules found no method and the
// failure is solely ambiguity with an unreachable example declaration —
// exactly one reachable candidate, at least one blocked one. It covers
// the method branches (self/Self, typed receiver, Type::method); the
// module-path free-function branch keeps its own module-declaration
// resolution elsewhere and is not second-guessed by name. No alias
// fail-closed is bypassed: recovery requires the owner qualifier to
// resolve to itself without aliasing.
func (idx *rustScopeIndex) recoverExampleAmbiguity(e *graph.Edge, caller *graph.Node) string {
	if idx == nil || e == nil || caller == nil {
		return ""
	}
	repo := caller.RepoPrefix
	hit := func(id string, conf float64, reason string) string {
		if id != "" {
			idx.set(graph.OriginASTResolved, conf, reason)
		}
		return id
	}
	if recv, _ := e.Meta["rust_recv"].(string); recv == "self" || recv == "Self" {
		owner, name := nodeReceiverType(caller), selectorCallName(e.To)
		if owner != "" && name != "" {
			return hit(idx.reachableMethod(caller, repo, owner, name), 0.92, "self_receiver")
		}
		return ""
	}
	if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
		if name := selectorCallName(e.To); name != "" && idx.aliasIsIdentity(caller, rustBaseTypeName(rt)) {
			return hit(idx.reachableMethod(caller, repo, rustBaseTypeName(rt), name), 0.88, "receiver_type")
		}
	}
	pathStr, _ := e.Meta["rust_path"].(string)
	if !strings.Contains(pathStr, "::") || strings.HasPrefix(pathStr, "<") {
		return ""
	}
	segments := strings.Split(pathStr, "::")
	last, qualifier := segments[len(segments)-1], segments[len(segments)-2]
	switch {
	case qualifier == "Self":
		owner := nodeReceiverType(caller)
		if owner == "" {
			return ""
		}
		return hit(idx.reachableMethod(caller, repo, owner, last), 0.92, "self_path")
	case isRustTypeName(qualifier):
		if !idx.aliasIsIdentity(caller, rustBaseTypeName(qualifier)) {
			return ""
		}
		return hit(idx.reachableMethod(caller, repo, qualifier, last), 0.9, "impl_owner")
	}
	return ""
}

// reachableMethod returns the single reachable method named `name` owned
// by owner, but only when at least one same-named candidate was blocked
// as an unreachable example declaration — proof the plain uniqueness
// failure was example ambiguity, not a genuine local ambiguity.
func (idx *rustScopeIndex) reachableMethod(caller *graph.Node, repo, owner, name string) string {
	var hit string
	blocked := 0
	for _, m := range idx.methodsByOwner[rustOwnerKey{repo: repo, owner: owner}] {
		if m.Name != name {
			continue
		}
		if idx.blockedFor(caller, m.FilePath) {
			blocked++
			continue
		}
		if hit != "" && hit != m.ID {
			return ""
		}
		hit = m.ID
	}
	if blocked == 0 {
		return ""
	}
	return hit
}

func (idx *rustScopeIndex) aliasIsIdentity(caller *graph.Node, owner string) bool {
	if idx.typeAliases == nil {
		return true
	}
	resolved, aliased, ok := idx.typeAliases.resolve(caller, owner)
	return ok && !aliased && resolved == owner
}

func (r *Resolver) rustExampleMismatch(repo, callerFile, targetFile string) bool {
	return rustExampleMismatch(&r.rustExamples, r.rustExampleEvidence(), repo, callerFile, targetFile)
}

// dropRustExampleCandidates removes Rust candidates that live in an example
// target the caller cannot reach. The input may be a shared cached slice,
// so it is returned unchanged unless a candidate is dropped.
func (r *Resolver) dropRustExampleCandidates(repo, callerFile string, candidates []*graph.Node) []*graph.Node {
	if !strings.HasSuffix(callerFile, ".rs") {
		return candidates
	}
	dropped := false
	for _, n := range candidates {
		if n != nil && n.Language == "rust" && r.rustExampleMismatch(repo, callerFile, n.FilePath) {
			dropped = true
			break
		}
	}
	if !dropped {
		return candidates
	}
	out := make([]*graph.Node, 0, len(candidates))
	for _, n := range candidates {
		if n == nil {
			continue
		}
		if n.Language == "rust" && r.rustExampleMismatch(repo, callerFile, n.FilePath) {
			continue
		}
		out = append(out, n)
	}
	return out
}
