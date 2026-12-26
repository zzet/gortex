package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Async-chain receiver resolution.
//
// The extractor stamps Meta["rust_async_recv_expr"] with a syntactic
// descriptor (kind|owner|baseMethod|baseFlags|hops) for a selector call
// on a call chain carrying an await or a fallible transition, and
// stamps every function/method declaration with its AST-proven return
// shell (Meta["rust_return_shell"], Meta["rust_return_inner"]). This
// walk proves the descriptor against the graph hop by hop:
//
//   - each hop's declaration must be async exactly when the syntax
//     awaits it, and unique/inherent on the type the previous hop
//     produced;
//   - a bare return takes no transition; a stamped standard Result /
//     Option shell takes exactly one (?, unwrap or expect, matching
//     the syntax), and an unstamped (lookalike or unknown) shell
//     fails closed;
//   - a qualified produced type (crate::/self::/super::) continues
//     only on a method proven to live in that module anchored at the
//     declaring node — never by last-segment name fallback;
//   - the terminal selector must be a unique inherent method on the
//     final type.
//
// Lookups go through the scope index's owner maps only — no graph scan
// per edge. Any unknown, ambiguous, trait-declaration, wrong-crate or
// shell-mismatched hop fails closed.

// rustAsyncReceiverExpr reports an edge's async-chain descriptor.
func rustAsyncReceiverExpr(e *graph.Edge) (string, bool) {
	if e == nil || e.Meta == nil {
		return "", false
	}
	expr, _ := e.Meta["rust_async_recv_expr"].(string)
	return expr, expr != ""
}

type rustAsyncHopDesc struct {
	name  string
	flags string
}

type rustAsyncChainDesc struct {
	kind       string // scoped | self | var | free
	owner      string
	baseMethod string
	baseFlags  string
	hops       []rustAsyncHopDesc
}

// parseRustAsyncFlags parses descriptor flags: optional "a" (await)
// plus an optional transition ("?", "u" unwrap, "e" expect).
func parseRustAsyncFlags(flags string) (await bool, trans string, ok bool) {
	rest := flags
	if strings.HasPrefix(rest, "a") {
		await = true
		rest = rest[1:]
	}
	switch rest {
	case "":
		return await, "", true
	case "?", "u", "e":
		return await, rest, true
	}
	return false, "", false
}

func parseRustAsyncChainDesc(expr string) (rustAsyncChainDesc, bool) {
	var desc rustAsyncChainDesc
	fields := strings.Split(expr, "|")
	if len(fields) != 5 {
		return desc, false
	}
	desc.kind, desc.owner, desc.baseMethod, desc.baseFlags = fields[0], fields[1], fields[2], fields[3]
	switch desc.kind {
	case "scoped", "self", "var", "free":
	default:
		return desc, false
	}
	if desc.baseMethod == "" || strings.ContainsAny(desc.baseMethod, " \t\n|,.:") {
		return desc, false
	}
	if desc.kind != "free" && desc.owner == "" {
		return desc, false
	}
	if _, _, ok := parseRustAsyncFlags(desc.baseFlags); !ok {
		return desc, false
	}
	if fields[4] != "" {
		tokens := strings.Split(fields[4], ",")
		if len(tokens) > 7 {
			return desc, false
		}
		for _, tok := range tokens {
			name, flags, found := strings.Cut(tok, ":")
			if !found || name == "" || strings.ContainsAny(name, " \t\n|,.:") {
				return desc, false
			}
			if _, _, ok := parseRustAsyncFlags(flags); !ok {
				return desc, false
			}
			desc.hops = append(desc.hops, rustAsyncHopDesc{name, flags})
		}
	}
	return desc, true
}

func (idx *rustScopeIndex) rustAsyncGlobOpaque(caller *graph.Node) bool {
	return idx.typeAliases != nil &&
		idx.typeAliases.opaqueUses[rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath}]
}

func rustAsyncInherentMethod(n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindMethod {
		return false
	}
	if n.Meta != nil {
		if decl, _ := n.Meta["trait_decl"].(string); decl == "true" {
			return false
		}
	}
	return true
}

func rustAsyncIsAsync(n *graph.Node) bool {
	return n != nil && n.Meta != nil && n.Meta["is_async"] == true
}

// rustAsyncOwnerMethod finds the unique inherent method name on owner,
// refusing an ambiguous or aliased-but-unproven owner.
func (idx *rustScopeIndex) rustAsyncOwnerMethod(g graph.Reader, caller *graph.Node, owner, name string) *graph.Node {
	id, _, valid := idx.ownerMethod(caller, owner, name)
	if !valid || id == "" {
		return nil
	}
	node := g.GetNode(id)
	if !rustAsyncInherentMethod(node) {
		return nil
	}
	return node
}

// rustAsyncTypeRef is a type produced by one hop: its stamped path
// ("Self" already resolved to the declaring method's owner), with the
// declaring node as anchor for module-relative (crate::/self::/super::)
// paths.
type rustAsyncTypeRef struct {
	path   string
	anchor *graph.Node
}

// rustAsyncProducedType validates a hop method's stamped return shell
// against the transition the syntax applies after it and returns the
// type produced. Unstamped declarations (lookalike Result/Option,
// unknown shapes) never produce a type.
func rustAsyncProducedType(method *graph.Node, trans string) (rustAsyncTypeRef, bool) {
	if method == nil || method.Meta == nil {
		return rustAsyncTypeRef{}, false
	}
	shell, _ := method.Meta["rust_return_shell"].(string)
	inner, _ := method.Meta["rust_return_inner"].(string)
	if shell == "" || inner == "" {
		return rustAsyncTypeRef{}, false
	}
	if shell == "bare" && trans != "" {
		return rustAsyncTypeRef{}, false
	}
	if shell != "bare" && trans == "" {
		return rustAsyncTypeRef{}, false
	}
	if inner == "Self" {
		owner := rustBaseTypeName(nodeReceiverType(method))
		if owner == "" {
			return rustAsyncTypeRef{}, false
		}
		return rustAsyncTypeRef{path: owner, anchor: method}, true
	}
	return rustAsyncTypeRef{path: inner, anchor: method}, true
}

// rustAsyncNextMethod finds the unique inherent method name on a
// produced type. A qualified produced type is proven by module
// anchored at its declaring node; any other qualified head (relative
// or foreign paths) fails closed instead of falling back to the last
// segment.
func (idx *rustScopeIndex) rustAsyncNextMethod(g graph.Reader, caller *graph.Node, typ rustAsyncTypeRef, name string) *graph.Node {
	if !strings.Contains(typ.path, "::") {
		return idx.rustAsyncOwnerMethod(g, caller, typ.path, name)
	}
	head, _, _ := strings.Cut(typ.path, "::")
	switch head {
	case "crate", "self":
		node := idx.qualifiedFactoryMethod(typ.anchor, typ.path, name)
		if !rustAsyncInherentMethod(node) {
			return nil
		}
		return node
	case "super":
		return idx.rustAsyncSuperMethod(typ.anchor, typ.path, name)
	}
	// A Self produced by an impl written with a qualified type
	// (`impl io::Error`) keeps its full owner path, which the owner
	// index keys verbatim; anything else qualified is unproven.
	if typ.anchor != nil && typ.path == rustBaseTypeName(nodeReceiverType(typ.anchor)) {
		return idx.rustAsyncOwnerMethod(g, caller, typ.path, name)
	}
	return nil
}

// rustAsyncSuperMethod finds name on the owner named by a super:: path
// produced in anchor's module, proving the candidate lives in exactly
// that parent-relative module.
func (idx *rustScopeIndex) rustAsyncSuperMethod(anchor *graph.Node, path, name string) *graph.Node {
	if anchor == nil {
		return nil
	}
	segments := strings.Split(path, "::")
	if len(segments) < 2 {
		return nil
	}
	owner := segments[len(segments)-1]
	crate, module := rustFactoryModule(anchor)
	parent := module
	if i := strings.LastIndex(module, "::"); i >= 0 {
		parent = module[:i]
	} else {
		parent = ""
	}
	parts := make([]string, 0, len(segments))
	if parent != "" {
		parts = append(parts, parent)
	}
	parts = append(parts, segments[1:len(segments)-1]...)
	desired := strings.Join(parts, "::")
	var match *graph.Node
	for _, n := range idx.methodsByOwner[rustOwnerKey{repo: anchor.RepoPrefix, owner: owner}] {
		if n.Name != name || !rustAsyncInherentMethod(n) || rustBinTargetFile(n.FilePath) {
			continue
		}
		targetCrate, targetModule := rustFactoryModule(n)
		if targetCrate != crate || targetModule != desired {
			continue
		}
		if match != nil && match.ID != n.ID {
			return nil
		}
		match = n
	}
	return match
}

func (idx *rustScopeIndex) resolveRustAsyncChain(g graph.Reader, e *graph.Edge, caller *graph.Node, expr string) string {
	desc, ok := parseRustAsyncChainDesc(expr)
	if !ok {
		return ""
	}
	terminal := selectorCallName(e.To)
	if terminal == "" {
		return ""
	}
	awaitBase, transBase, _ := parseRustAsyncFlags(desc.baseFlags)

	var base *graph.Node
	switch desc.kind {
	case "scoped":
		if strings.Contains(desc.owner, "::") {
			head, _, _ := strings.Cut(desc.owner, "::")
			if head == "super" {
				base = idx.rustAsyncSuperMethod(caller, desc.owner, desc.baseMethod)
			} else if head == "crate" || head == "self" {
				base = idx.qualifiedFactoryMethod(caller, desc.owner, desc.baseMethod)
				if !rustAsyncInherentMethod(base) {
					return ""
				}
			} else {
				return "" // foreign-crate qualifiers stay unproven
			}
		} else {
			base = idx.rustAsyncOwnerMethod(g, caller, desc.owner, desc.baseMethod)
			if base == nil {
				return ""
			}
			if idx.rustAsyncGlobOpaque(caller) && base.FilePath != caller.FilePath {
				return "" // a glob import does not prove this owner
			}
		}
	case "self", "var":
		base = idx.rustAsyncOwnerMethod(g, caller, desc.owner, desc.baseMethod)
		if base == nil {
			return ""
		}
		if desc.kind == "var" && idx.rustAsyncGlobOpaque(caller) && base.FilePath != caller.FilePath {
			return ""
		}
	case "free":
		id := idx.uniqueFreeFunc(caller.RepoPrefix, desc.baseMethod, "")
		if id == "" {
			return ""
		}
		base = g.GetNode(id)
		if base == nil || base.Kind != graph.KindFunction {
			return ""
		}
	}
	if base == nil || rustAsyncIsAsync(base) != awaitBase {
		return "" // await syntax and declaration disagree
	}
	current, ok := rustAsyncProducedType(base, transBase)
	if !ok {
		return ""
	}
	for _, hop := range desc.hops {
		awaitHop, transHop, _ := parseRustAsyncFlags(hop.flags)
		method := idx.rustAsyncNextMethod(g, caller, current, hop.name)
		if method == nil {
			return ""
		}
		if rustAsyncIsAsync(method) != awaitHop {
			return ""
		}
		next, ok := rustAsyncProducedType(method, transHop)
		if !ok {
			return ""
		}
		current = next
	}
	target := idx.rustAsyncNextMethod(g, caller, current, terminal)
	if target == nil {
		return ""
	}
	idx.set(graph.OriginASTResolved, 0.9, "async_chain")
	return target.ID
}
