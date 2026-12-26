package resolver

import (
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
	imports, loaded := idx.imports[site.file]
	if !loaded {
		imports = idx.g.GetOutEdges(site.file)
	}
	for _, e := range imports {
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
			cand, state := idx.typeMethod(item, step, m)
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

// A method that could belong to the owner but lacks an exact import
// path is unknown, not evidence that an existing binding is wrong.
func (idx *rustMountIndex) typeMethod(owner *graph.Node, step string, ownerModule *rustTestModule) (*graph.Node, rustMethodState) {
	key := ownerModule.root.file + "\x00" + owner.ID + "\x00" + step
	if idx.methodCache == nil {
		idx.methodCache = make(map[string]rustMethodResult)
	} else if result, ok := idx.methodCache[key]; ok {
		return result.node, result.state
	}
	// A cyclic import can lead back through the same associated name.
	idx.methodCache[key] = rustMethodResult{state: rustMethodUnknown}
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
	members := idx.g.GetNodesByIDs(memberIDs)
	for _, n := range members {
		consider(n)
	}
	if match == nil && !ambiguous {
		plausible := false
		var traits map[string]bool
		for _, n := range idx.g.FindNodesByNameInRepo(step, owner.RepoPrefix) {
			if n == nil || n.Kind != graph.KindMethod || n.Language != "rust" {
				continue
			}
			receiver, _ := n.Meta["receiver"].(string)
			if n.Meta["trait_decl"] == "true" {
				if traits == nil {
					traits = make(map[string]bool)
					for _, e := range idx.g.GetOutEdges(owner.ID) {
						if e.Kind == graph.EdgeImplements {
							traits[e.To] = true
						}
					}
				}
				// Only the trait's identity can establish a default. A
				// name-only implements edge cannot disprove one either.
				if traits[n.FilePath+"::"+receiver] {
					consider(n)
				} else if traits[graph.UnresolvedMarker+receiver] {
					plausible = true
				}
				continue
			}
			if rustCrateOf(n.FilePath) != rustCrateOf(owner.FilePath) {
				continue
			}
			if receiver != owner.Name && !strings.HasPrefix(receiver, owner.Name+"<") &&
				!strings.HasSuffix(receiver, "::"+owner.Name) {
				continue
			}
			if rustNodeSite(n) == rustNodeSite(owner) {
				consider(n)
				continue
			}
			// Resolve the impl's import with the normal module lookup. In
			// particular a re-export need not end in the declaring file's name.
			site := rustNodeSite(n)
			binding, ok := idx.source(site).imports[owner.Name]
			if !ok || binding.ambiguous {
				plausible = true
				continue
			}
			from := ownerModule.root
			if strings.HasPrefix(binding.source, "super::") || strings.HasPrefix(binding.source, "self::") {
				modules := idx.libraryModules(from, site)
				if len(modules) != 1 {
					plausible = true
					continue
				}
				from = modules[0]
			}
			resolved, known := idx.lookup(from, from, binding.source, 0)
			if !known {
				plausible = true
			} else if resolved != nil && resolved.ID == owner.ID {
				consider(n)
			}
		}
		ambiguous = ambiguous || match == nil && plausible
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
