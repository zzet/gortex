package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Declarations are shared between mounts; the results of following a use
// (particularly crate:: and super::) are not.
type rustMountSource struct {
	items   map[string]*graph.Node
	imports map[string]rustAliasEntry
	exports map[string]bool
	// Simple globs kept as a list: a name from exactly one glob is
	// decidable, from several it is not. Non-simple wildcard blocks.
	globs       []string
	globPub     map[string]bool // glob prefixes from pub use: visible cross-crate
	globBlocked bool
}

func (idx *rustMountIndex) source(site rustMountSite) *rustMountSource {
	if src := idx.sources[site]; src != nil {
		return src
	}
	src := &rustMountSource{items: make(map[string]*graph.Node)}
	idx.sources[site] = src
	nodes, loaded := idx.nodes[site.file]
	if !loaded {
		nodes = idx.g.GetFileNodes(site.file)
	}
	for _, n := range nodes {
		if n.Language != "rust" || rustNodeSite(n) != site {
			continue
		}
		switch n.Kind {
		case graph.KindFunction:
			if site.scope == "" && n.Meta["rust_root_function"] != true {
				continue
			}
		case graph.KindType:
		default:
			continue
		}
		if _, conflict := src.items[n.Name]; conflict {
			src.items[n.Name] = nil
		} else {
			src.items[n.Name] = n
		}
	}
	if site.scope != "" {
		return src // never apply a file-root import to a nested inline scope
	}
	for _, e := range idx.g.GetOutEdges(site.file) {
		if e.Kind != graph.EdgeImports || e.Meta["rust_use_non_root"] == true {
			continue
		}
		raw, _ := e.Meta["rust_source_use_path"].(string)
		if strings.Contains(raw, "*") {
			if prefix, ok := strings.CutSuffix(raw, "::*"); ok && prefix != "" && !strings.ContainsAny(prefix, "{},*") {
				seen := false
				for _, g := range src.globs {
					seen = seen || g == prefix
				}
				if !seen {
					src.globs = append(src.globs, prefix)
				}
				if e.Meta["reexport"] == true {
					if src.globPub == nil {
						src.globPub = make(map[string]bool)
					}
					src.globPub[prefix] = true
				}
			} else {
				src.globBlocked = true // non-simple wildcard
			}
		}
		if src.imports == nil {
			src.imports = make(map[string]rustAliasEntry)
			src.exports = make(map[string]bool)
		}
		for _, binding := range parseRustUseBindings(raw) {
			addRustAlias(src.imports, binding.local, rustAliasEntry{source: binding.source})
			src.exports[binding.local] = e.Meta["reexport"] == true
		}
	}
	return src
}

// The bool is "proven": this context was fully understood, so absence
// can refuse other edges. False is "unknown here" (unattributed use,
// competing decl, unexpandable wildcard, depth limit), never "absent".
func (idx *rustMountIndex) lookup(caller, m *rustTestModule, p string, depth int) (*graph.Node, bool) {
	if m == nil || depth >= rustAliasDepthLimit {
		return nil, false
	}
	if p == "" {
		return nil, true
	}
	head, tail, qualified := strings.Cut(p, "::")
	switch head {
	case "crate":
		return idx.lookup(caller, m.root, tail, depth+1)
	case "self":
		return idx.lookup(caller, m, tail, depth+1)
	case "super":
		return idx.lookup(caller, m.parent, tail, depth+1)
	}
	if m.lazyDir != "" {
		idx.expand(m, m.lazyDir, true)
		m.lazyDir = ""
	}
	if decl, declared := idx.decls[m.rustMountSite][head]; declared {
		if idx.isAmbiguous(m.rustMountSite, head) || decl == nil || decl.Meta["rust_mount_blocked"] == true {
			return nil, false // present but not understood in this context
		}
		if rustDeclCfgExcluded(decl, m.root) {
			return nil, true // compiled out in this context
		}
		if !m.visible(caller, decl) {
			return nil, true
		}
		child := m.children[head]
		if child == nil {
			return nil, false // file missing/cyclic in this mount: undecidable
		}
		return idx.lookup(caller, child, tail, depth+1)
	}
	src := idx.source(m.rustMountSite)
	if item, found := src.items[head]; found {
		if item == nil {
			return nil, false // conflicting items share this name here
		}
		if !m.visible(caller, item) {
			return nil, true
		}
		if !qualified {
			return item, true
		}
		if item.Kind != graph.KindType {
			return nil, true
		}
		var method *graph.Node
		for step := range strings.SplitSeq(tail, ".") {
			if method != nil && (method.Meta["rust_returns_self"] != true || method.Meta["is_async"] == true) {
				return nil, true
			}
			cand, state := idx.typeMethod(item, step)
			if state == rustMethodUnknown {
				return nil, false
			}
			if cand == nil {
				return nil, true
			}
			if !m.visible(caller, cand) {
				return nil, true
			}
			method = cand
		}
		return method, true
	}
	if binding, found := src.imports[head]; found {
		if binding.ambiguous {
			return nil, false
		}
		if caller.root != m.root && !src.exports[head] {
			return nil, true
		}
		// A re-export can name a public item inside a private module.
		item, anchored := idx.lookup(m, m, joinRustUsePath(binding.source, tail), depth+1)
		if item != nil && caller.root != m.root && item.Meta["visibility"] != "public" {
			return nil, true
		}
		return item, anchored
	}
	if head != "" && head == m.root.libName {
		return idx.lookup(caller, m.root.library, tail, depth+1)
	}
	if len(src.globs) != 0 || src.globBlocked {
		var found *graph.Node
		ambiguous, allKnown, eligible := false, !src.globBlocked, false
		for _, glob := range src.globs {
			if caller.root != m.root && !src.globPub[glob] {
				continue // a private glob does not re-export across crates
			}
			eligible = true
			// Enter through the glob's own module (like named imports):
			// the glob's module may be private while its pub use
			// re-exports the item. The item itself must be public
			// when viewed from another crate.
			item, known := idx.lookup(m, m, joinRustUsePath(glob, p), depth+1)
			if item != nil && caller.root != m.root && item.Meta["visibility"] != "public" {
				item, known = nil, true
			}
			allKnown = allKnown && known
			if item != nil && found == nil {
				found = item
			} else if item != nil && item.ID != found.ID {
				ambiguous = true
			}
		}
		if ambiguous {
			return nil, false
		}
		if found != nil {
			return found, true
		}
		if eligible {
			return nil, allKnown
		}
		if src.globBlocked && caller.root == m.root {
			return nil, false
		}
	}
	return nil, false
}

type rustMethodState int

const (
	rustMethodFound rustMethodState = iota
	rustMethodMiss
	rustMethodUnknown
)

type rustMethodResult struct {
	node  *graph.Node
	state rustMethodState
}

type rustFileUses struct {
	bindings []rustUseBinding
	globs    []string // simple glob prefixes, without trailing ::*
}

// typeMethod: the single concrete impl method for a type (split or
// trait impl). MemberOf to the owner is exact; the name fallback
// requires methodProof. Several candidates is unknown, not absent.
func (idx *rustMountIndex) typeMethod(owner *graph.Node, step string) (*graph.Node, rustMethodState) {
	key := owner.ID + "\x00" + step
	if idx.methodCache == nil {
		idx.methodCache = make(map[string]rustMethodResult)
	} else if result, ok := idx.methodCache[key]; ok {
		return result.node, result.state
	}
	var match *graph.Node
	ambiguous := false
	consider := func(method *graph.Node) {
		if method == nil || method.Kind != graph.KindMethod || method.Name != step || method.Language != "rust" {
			return
		}
		if match != nil && match.ID != method.ID {
			ambiguous = true
			return
		}
		match = method
	}
	var memberIDs []string
	for _, e := range graph.InEdgesByNodeIDsOfKinds(idx.g, []string{owner.ID}, []graph.EdgeKind{graph.EdgeMemberOf})[owner.ID] {
		if e != nil {
			memberIDs = append(memberIDs, e.From)
		}
	}
	for _, n := range idx.g.GetNodesByIDs(memberIDs) {
		consider(n)
	}
	if match == nil && !ambiguous {
		for _, n := range idx.g.FindNodesByNameInRepo(step, owner.RepoPrefix) {
			if n == nil || rustCrateOf(n.FilePath) != rustCrateOf(owner.FilePath) {
				continue
			}
			receiver, _ := n.Meta["receiver"].(string)
			if receiver != owner.Name && !strings.HasPrefix(receiver, owner.Name+"<") &&
				!strings.HasSuffix(receiver, "::"+owner.Name) {
				continue
			}
			if idx.methodProof(n, owner) {
				consider(n)
			}
		}
	}
	result := rustMethodResult{state: rustMethodMiss}
	switch {
	case ambiguous:
		result.state = rustMethodUnknown
	case match != nil:
		result.node, result.state = match, rustMethodFound
	}
	idx.methodCache[key] = result
	return result.node, result.state
}

func (idx *rustMountIndex) fileUsesOf(file string) rustFileUses {
	if idx.fileUses == nil {
		idx.fileUses = make(map[string]rustFileUses)
	} else if uses, ok := idx.fileUses[file]; ok {
		return uses
	}
	var uses rustFileUses
	for _, e := range idx.g.GetOutEdges(file) {
		if e.Kind != graph.EdgeImports || e.Meta["rust_use_non_root"] == true {
			continue
		}
		raw, _ := e.Meta["rust_source_use_path"].(string)
		if prefix, ok := strings.CutSuffix(raw, "::*"); ok && prefix != "" && !strings.ContainsAny(prefix, "{},*") {
			uses.globs = append(uses.globs, prefix)
		}
		uses.bindings = append(uses.bindings, parseRustUseBindings(raw)...)
	}
	idx.fileUses[file] = uses
	return uses
}

// methodProof: the candidate impl's file is the owner's declaring
// file, or it imports the owner type by a path ending at the owner's
// declaring module (crate::book::Book for book.rs), possibly through
// a crate-root re-export (use super::Book where lib.rs re-exports it).
func (idx *rustMountIndex) methodProof(candidate, owner *graph.Node) bool {
	if candidate.FilePath == owner.FilePath {
		return true
	}
	fileMod := idx.ownerFileModule(owner)
	uses := idx.fileUsesOf(candidate.FilePath)
	for _, b := range uses.bindings {
		if b.local == owner.Name && idx.useSourceProves(b.source, owner, fileMod) {
			return true
		}
	}
	for _, glob := range uses.globs {
		if idx.useSourceProves(joinRustUsePath(glob, owner.Name), owner, fileMod) {
			return true
		}
	}
	return false
}

// ownerFileModule is the module segment naming the owner's file:
// "book" for book.rs, "foo" for foo/mod.rs, "" for a crate-root file
// (lib.rs/main.rs or a registered test root) that defines the type.
func (idx *rustMountIndex) ownerFileModule(owner *graph.Node) string {
	switch base := path.Base(owner.FilePath); base {
	case "lib.rs", "main.rs":
		return ""
	case "mod.rs":
		return path.Base(path.Dir(owner.FilePath))
	default:
		if idx.rootFiles[owner.FilePath] {
			return ""
		}
		return strings.TrimSuffix(base, ".rs")
	}
}

func (idx *rustMountIndex) useSourceProves(source string, owner *graph.Node, fileMod string) bool {
	segs := strings.Split(source, "::")
	if segs[len(segs)-1] != owner.Name {
		return false
	}
	rest := segs[:len(segs)-1]
	if len(rest) > 0 && rest[0] == "crate" {
		rest = rest[1:]
		if len(rest) == 0 {
			return fileMod == "" || idx.crateRootProves(owner, fileMod)
		}
		return fileMod != "" && rest[len(rest)-1] == fileMod
	}
	for len(rest) > 0 && rest[0] == "super" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return idx.crateRootProves(owner, fileMod)
	}
	return fileMod != "" && rest[len(rest)-1] == fileMod
}

// crateRootProves: the owner's crate root defines the type or
// re-exports it from the owner's declaring module.
func (idx *rustMountIndex) crateRootProves(owner *graph.Node, fileMod string) bool {
	var roots []string
	if crate := rustCrateOf(owner.FilePath); crate != "" {
		roots = append(roots, path.Join(crate, "src/lib.rs"), path.Join(crate, "src/main.rs"))
	}
	if idx.rootFiles[owner.FilePath] {
		roots = append(roots, owner.FilePath)
	}
	for _, root := range roots {
		if root == owner.FilePath {
			return true
		}
		for _, b := range idx.fileUsesOf(root).bindings {
			if b.local != owner.Name {
				continue
			}
			segs := strings.Split(b.source, "::")
			if segs[len(segs)-1] != owner.Name {
				continue
			}
			mid := segs[:len(segs)-1]
			if len(mid) > 0 && mid[0] == "crate" {
				mid = mid[1:]
			}
			if fileMod == "" && len(mid) == 0 || fileMod != "" && len(mid) > 0 && mid[len(mid)-1] == fileMod {
				return true
			}
		}
	}
	return false
}

func (m *rustTestModule) visible(caller *rustTestModule, item *graph.Node) bool {
	if item.Meta["visibility"] == "public" {
		return true
	}
	if m.root != caller.root {
		return false
	}
	if item.Meta["visibility"] == "internal" {
		return true
	}
	for ; caller != nil; caller = caller.parent {
		if caller == m {
			return true
		}
	}
	return false
}
