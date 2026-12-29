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
		case graph.KindType, graph.KindInterface:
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

// A chain of globs needs a first prefix that can be entered without a
// glob. Otherwise trying every ordering of N unknown imports would still
// visit N! paths before all the cycles closed. Check all globs, even private
// ones: a public glob's own prefix is looked up inside this module.
func (idx *rustMountIndex) hasGlobAnchor(m *rustTestModule, src *rustMountSource) bool {
	for _, glob := range src.globs {
		head, _, _ := strings.Cut(strings.Trim(strings.TrimSpace(glob), ":"), "::")
		if rustCrateKeyword(head) || head == m.root.libName {
			return true
		}
		if _, ok := idx.decls[m.rustMountSite][head]; ok {
			return true
		}
		if _, ok := src.items[head]; ok {
			return true
		}
		if _, ok := src.imports[head]; ok {
			return true
		}
	}
	return false
}

// Glob expansion prepends to the path. Tracking whole paths would never
// see a cycle such as a::b::a::b::missing. Keep this chain local to one
// lookup: another branch may still supply a competing definition.
type rustMountGlob struct {
	parent    *rustMountGlob
	caller, m *rustTestModule
	head      string
	qualified bool
	path      string
}

func (idx *rustMountIndex) lookup(m *rustTestModule, p string) (*graph.Node, bool) {
	return idx.lookupPath(m, m, p, 0, nil)
}

// The bool is "proven": this context was fully understood, so absence
// can refuse other edges. False is "unknown here" (unattributed use,
// competing decl, unexpandable wildcard, depth limit), never "absent".
func (idx *rustMountIndex) lookupPath(caller, m *rustTestModule, p string, depth int, open *rustMountGlob) (*graph.Node, bool) {
	if m == nil || depth >= rustAliasDepthLimit {
		return nil, false
	}
	if p == "" {
		return nil, true
	}
	head, tail, qualified := strings.Cut(p, "::")
	if unit, ok := strings.CutSuffix(head, "#unit"); ok {
		decl, known := idx.lookupPath(caller, m, unit, depth+1, open)
		if decl == nil || decl.Meta["rust_unit_struct"] != true {
			return nil, known
		}
		head = unit
	}
	switch head {
	case "crate":
		return idx.lookupPath(caller, m.root, tail, depth+1, open)
	case "self":
		return idx.lookupPath(caller, m, tail, depth+1, open)
	case "super":
		return idx.lookupPath(caller, m.parent, tail, depth+1, open)
	}
	if m.lazyDir != "" {
		idx.expand(m, m.lazyDir, true)
		m.lazyDir = ""
	}
	// A path that ends here means an item. `mod timeout; pub use timeout::timeout;`
	// has a module of the same name, and that one is not what is called.
	if decl, declared := idx.decls[m.rustMountSite][head]; declared && qualified {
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
		return idx.lookupPath(caller, child, tail, depth+1, open)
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
		item, anchored := idx.lookupPath(m, m, joinRustUsePath(binding.source, tail), depth+1, open)
		if item != nil && caller.root != m.root && item.Meta["visibility"] != "public" {
			return nil, true
		}
		return item, anchored
	}
	if head != "" && head == m.root.libName {
		return idx.lookupPath(caller, m.root.library, tail, depth+1, open)
	}
	if len(src.globs) != 0 && idx.hasGlobAnchor(m, src) {
		for prior := open; prior != nil; prior = prior.parent {
			if prior.m != m || prior.caller != caller || prior.head != head || prior.qualified != qualified {
				continue
			}
			// A shorter path can legitimately revisit this module. Only
			// cut a branch that still owes the entire earlier lookup.
			if prefix, ok := strings.CutSuffix(p, prior.path); ok && (prefix == "" || strings.HasSuffix(prefix, "::")) {
				return nil, false
			}
		}
		current := rustMountGlob{open, caller, m, head, qualified, p}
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
			item, known := idx.lookupPath(m, m, joinRustUsePath(glob, p), depth+1, &current)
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
		var defaults []*graph.Node
		for _, n := range idx.g.FindNodesByNameInRepo(step, owner.RepoPrefix) {
			if n == nil || n.Kind != graph.KindMethod || n.Language != "rust" {
				continue
			}
			receiver, _ := n.Meta["receiver"].(string)
			if n.Meta["trait_decl"] == "true" {
				if n.Meta["rust_trait_has_default"] == true {
					defaults = append(defaults, n)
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
			resolved, known := idx.lookup(from, binding.source)
			if !known {
				plausible = true
			} else if resolved != nil && resolved.ID == owner.ID {
				consider(n)
			}
		}
		// A concrete impl takes precedence over every trait default.
		if match == nil && !ambiguous && len(defaults) != 0 {
			traits := idx.g.GetOutEdges(owner.ID)
			for _, candidate := range defaults {
				name := nodeReceiverType(candidate)
				id := candidate.FilePath + "::" + name
				direct := false
				for _, edge := range traits {
					if edge.Kind == graph.EdgeImplements {
						direct = direct || edge.To == id
						plausible = plausible || graph.UnresolvedName(edge.To) == name
					}
				}
				if direct {
					consider(candidate)
					continue
				}
				owners := idx.traitImplsFor(ownerModule.root, id)
				if owners[owner.ID] {
					consider(candidate)
				} else if owners[owner.Name] {
					plausible = true
				}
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

// Empty split impls have no owner node in their source file. Resolve
// their file-owned inheritance references once per trait and crate root.
// A bare name in the result marks inconclusive evidence, never a match.
func (idx *rustMountIndex) traitImplsFor(root *rustTestModule, id string) map[string]bool {
	key := root.file + "\x00" + id
	if known, ok := idx.traitImpls[key]; ok {
		return known
	}
	owners := make(map[string]bool)
	idx.traitImpls[key] = owners
	trait := idx.g.GetNode(id)
	if trait == nil || trait.Kind != graph.KindInterface {
		return owners
	}
	ids := append(graph.UnresolvedNameCandidateIDs(trait), id)
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(idx.g, ids, []graph.EdgeKind{graph.EdgeReferences}) {
		for _, e := range edges {
			paths, _ := e.Meta["rust_impl_owner"].(string)
			if paths == "" || rustCrateOf(e.FilePath) != rustCrateOf(root.file) {
				continue
			}
			traitPath, _ := e.Meta["rust_impl_trait"].(string)
			modules := idx.libraryModules(root, rustMountSite{file: e.FilePath})
			for _, m := range modules {
				decl, known := idx.lookup(m, traitPath)
				if known && (decl == nil || decl.ID != id) {
					continue
				}
				for path := range strings.SplitSeq(paths, "\n") {
					owner, resolved := idx.lookup(m, path)
					if !known || !resolved || len(modules) != 1 {
						owners[rustUseBindingName(path)] = true
					} else if owner != nil && owner.Kind == graph.KindType {
						owners[owner.ID] = true
					}
				}
			}
		}
	}
	return owners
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
