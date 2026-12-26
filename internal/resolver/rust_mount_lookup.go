package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Declarations are shared between mounts; the results of following a use
// (particularly crate:: and super::) are not.
type rustMountSource struct {
	items   map[string]*graph.Node
	methods map[string]*graph.Node // by type and name; nil if there are several
	imports map[string]rustAliasEntry
	exports map[string]bool
	glob    string
}

func (idx *rustMountIndex) source(site rustMountSite) *rustMountSource {
	if src := idx.sources[site]; src != nil {
		return src
	}
	src := &rustMountSource{items: make(map[string]*graph.Node), methods: make(map[string]*graph.Node)}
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
		case graph.KindMethod:
			key := rustBaseTypeName(nodeReceiverType(n)) + "::" + n.Name
			if _, conflict := src.methods[key]; conflict {
				n = nil
			}
			src.methods[key] = n
			continue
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
			if prefix, ok := strings.CutSuffix(raw, "::*"); ok && src.glob == "" && !strings.ContainsAny(prefix, "{},") {
				src.glob = prefix
			} else {
				src.glob = "-" // competing or non-simple wildcard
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

// The bool distinguishes a path anchored in this target (including a
// missing/ambiguous member) from one for a different resolver, e.g. std.
func (idx *rustMountIndex) lookup(caller, m *rustTestModule, p string, depth int) (*graph.Node, bool) {
	if m == nil || depth >= rustAliasDepthLimit || p == "" {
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
		if decl == nil || !m.visible(caller, decl) {
			return nil, true
		}
		return idx.lookup(caller, m.children[head], tail, depth+1)
	}
	src := idx.source(m.rustMountSite)
	if item, found := src.items[head]; found {
		if item == nil || !m.visible(caller, item) {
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
			// All mounts of a file share its concrete impl membership. Cache
			// both hits and misses instead of walking every method per call.
			key := head + "." + step
			var cached bool
			method, cached = src.items[key]
			if !cached {
				method = rustAssertedFieldMethod(idx.g, item, step)
				src.items[key] = method
			}
			if method == nil || !m.visible(caller, method) || rustNodeSite(method) != m.rustMountSite {
				return nil, true
			}
		}
		return method, true
	}
	if binding, found := src.imports[head]; found {
		if binding.ambiguous || (caller.root != m.root && !src.exports[head]) {
			return nil, true
		}
		// A re-export can name a public item inside a private module.
		item, anchored := idx.lookup(m, m, joinRustUsePath(binding.source, tail), depth+1)
		if item != nil && caller.root != m.root && item.Meta["visibility"] != "public" {
			return nil, true
		}
		return item, anchored
	}
	// A type that a macro declares, as in pin_project! { pub struct Reader {} }, has no
	// node of its own. Its methods in the file still show that it is declared here.
	if method, found := src.methods[p]; found {
		if method == nil || !m.visible(caller, method) {
			return nil, true
		}
		return method, true
	}
	if head != "" && head == m.root.libName {
		return idx.lookup(caller, m.root.library, tail, depth+1)
	}
	if src.glob != "" && src.glob != "-" && caller.root == m.root {
		return idx.lookup(caller, m, joinRustUsePath(src.glob, p), depth+1)
	}
	return nil, false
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
