package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ResolveFactoryChains binds method calls on a static-factory / fluent-builder
// chain (`New().With(x).Build().Run()`) whose return types and methods live in
// different files — the cross-file completion the in-extractor (file-local)
// chain walk cannot do without a semantic provider.
//
// The extractor stamps the receiver expression on the call edge as
// Meta["receiver_expr"] when it could not type the chain itself. This pass
// re-walks that expression over the whole graph: the base segment's factory
// return type, then each hop's method return type, with a conformance walk to
// an implementor/subtype when a hop's method is declared on a supertype. The
// final method is bound on the resulting type, and the call edge re-targeted.
//
// It only ever touches edges still on an `unresolved::` placeholder, so an
// LSP-/compiler-resolved chain (already bound to a real node) is never
// overridden. Runs in the framework-synthesizer settle window, after the
// implements/extends edges exist, so the conformance walk sees them.
func ResolveFactoryChains(g graph.Store) int {
	return resolveFactoryChains(g, nil)
}

// resolveFactoryChains is the census-multiplexed form: cands, when non-nil,
// replaces the calls+references decode with the shared walk's pre-matched
// candidates (calls first, then references — each edge's resolution is
// independent, so the interleaving of the combined kind scan is not
// load-bearing).
func resolveFactoryChains(g graph.Store, cands *frameworkPassCandidates) int {
	if g == nil {
		return 0
	}
	// Scoped to the two kinds this pass ever acts on (below), instead of
	// AllEdges() decoding every kind in the graph — calls+references is a
	// fraction of the total edge count on a large multi-repo graph.
	stream := edgesByKinds(g, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences})
	if cands != nil {
		merged := append(append([]*graph.Edge(nil), cands.calls...), cands.refs...)
		stream = frameworkEdgeSeq(merged)
	}
	resolved := 0
	var batch []graph.EdgeReindex
	lookups := newFactoryChainLookups(g)
	for e := range stream {
		if e == nil || e.Meta == nil {
			continue
		}
		if !graph.IsUnresolvedTarget(e.To) {
			continue
		}
		expr, _ := e.Meta["receiver_expr"].(string)
		if expr == "" {
			continue
		}
		method := graph.UnresolvedName(e.To)
		if i := strings.LastIndexByte(method, '.'); i >= 0 {
			method = method[i+1:]
		}
		if method == "" {
			continue
		}
		recvType := lookups.exprType(expr)
		if recvType == "" {
			continue
		}
		target, conformanceWalked := lookups.memberTarget(recvType, method)
		if target == "" || target == e.From {
			continue
		}
		oldTo := e.To
		e.To = target
		e.Origin = graph.OriginASTInferred
		e.Meta["via"] = "factory_chain"
		if conformanceWalked {
			e.Meta["conformance_walked"] = true
		}
		batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
		resolved++
	}
	if len(batch) > 0 {
		g.ReindexEdges(batch)
	}
	return resolved
}

// factoryChainLookups answers one run's questions about declarations and reads
// each name, and the subtypes of each type, from the store once. Many chains
// repeat a few names (nushell's 1,967 chains use 62), and both reads can be
// large: a common name has hundreds of declarations, a common type thousands of
// incoming edges. The answers hold for the run, because it retargets its edges
// after the last chain and changes no declaration.
type factoryChainLookups struct {
	g        graph.Store
	decls    map[string][]factoryChainDecl
	subtypes map[string][]string
}

// factoryChainDecl is what a chain needs of a function, method, type or
// interface. The node itself is not kept: a name can match many.
type factoryChainDecl struct {
	id, receiver, returnType string
	kind                     graph.NodeKind
	hasReceiver              bool
}

func newFactoryChainLookups(g graph.Store) *factoryChainLookups {
	return &factoryChainLookups{g: g, decls: map[string][]factoryChainDecl{}, subtypes: map[string][]string{}}
}

// named returns the functions, methods, types and interfaces called name.
func (l *factoryChainLookups) named(name string) []factoryChainDecl {
	if decls, ok := l.decls[name]; ok {
		return decls
	}
	var decls []factoryChainDecl
	for _, n := range l.g.FindNodesByName(name) {
		if n == nil || (n.Kind != graph.KindFunction && n.Kind != graph.KindMethod && !isTypeNodeKind(n.Kind)) {
			continue
		}
		decl := factoryChainDecl{id: n.ID, kind: n.Kind}
		var receiver any
		receiver, decl.hasReceiver = n.Meta["receiver"]
		decl.receiver, _ = receiver.(string)
		decl.returnType, _ = n.Meta["return_type"].(string)
		decls = append(decls, decl)
	}
	l.decls[name] = decls
	return decls
}

// exprType returns the type a factory-chain receiver expression evaluates to:
// the base segment's factory return type (or the base itself when it names a
// known type), then each subsequent segment's method return type
// (conformance-aware). Returns "" on the first hop it cannot type.
func (l *factoryChainLookups) exprType(expr string) string {
	parts := strings.Split(stripChainArgs(strings.ReplaceAll(expr, "::", ".")), ".")
	base := strings.TrimSpace(parts[0])
	if base == "" {
		return ""
	}
	currentType := l.factoryReturnType(base)
	if currentType == "" {
		if !l.hasType(base) {
			return ""
		}
		currentType = base
	}
	for _, part := range parts[1:] {
		seg := strings.TrimSpace(part)
		if seg == "" {
			return ""
		}
		method, _ := l.conformantMethod(currentType, seg)
		if method == nil || method.returnType == "" {
			return ""
		}
		currentType = method.returnType
	}
	return currentType
}

// stripChainArgs removes call-argument groups from a chain expression so only
// the dotted segment names remain (`New().With(x).Build()` → `New.With.Build`).
func stripChainArgs(expr string) string {
	var b strings.Builder
	depth := 0
	for _, r := range expr {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// factoryReturnType returns the declared return type of a free function /
// constructor named name (the chain seed). A receiver-less declaration wins
// over a same-named method; ambiguity among free functions drops.
func (l *factoryChainLookups) factoryReturnType(name string) string {
	fnRT, methodRT := "", ""
	for _, decl := range l.named(name) {
		if isTypeNodeKind(decl.kind) || decl.returnType == "" {
			continue
		}
		if decl.hasReceiver {
			methodRT = decl.returnType
			continue
		}
		if fnRT != "" && fnRT != decl.returnType {
			return "" // ambiguous free function
		}
		fnRT = decl.returnType
	}
	if fnRT != "" {
		return fnRT
	}
	return methodRT
}

// hasType reports whether the graph holds a type/interface named name.
func (l *factoryChainLookups) hasType(name string) bool {
	for _, decl := range l.named(name) {
		if isTypeNodeKind(decl.kind) {
			return true
		}
	}
	return false
}

func isTypeNodeKind(k graph.NodeKind) bool {
	return k == graph.KindType || k == graph.KindInterface
}

// memberTarget binds member to typeName's method, or — when typeName declares
// it nowhere — to the method on a unique implementor/subtype of typeName (the
// conformance walk via implements/extends edges). The second return reports
// whether a conformance hop was needed.
func (l *factoryChainLookups) memberTarget(typeName, member string) (string, bool) {
	if direct := l.uniqueMember(typeName, member, false); direct != nil {
		return direct.id, false
	}
	if method, walked := l.conformantMethod(typeName, member); method != nil && walked {
		return method.id, true
	}
	return "", false
}

// conformantMethod returns the method named member on typeName, or — via the
// implements/extends conformance walk — on a unique subtype / implementor of
// typeName. The second return reports whether the conformance walk supplied the
// match.
func (l *factoryChainLookups) conformantMethod(typeName, member string) (*factoryChainDecl, bool) {
	if method := l.uniqueMember(typeName, member, true); method != nil {
		return method, false
	}
	var match *factoryChainDecl
	for _, subtype := range l.subtypesOf(typeName) {
		method := l.uniqueMember(subtype, member, true)
		if method == nil {
			continue
		}
		if match != nil && match.id != method.id {
			return nil, true // ambiguous across implementors — drop
		}
		match = method
	}
	return match, match != nil
}

// subtypesOf returns the names of the types that implement or extend a type
// named typeName.
func (l *factoryChainLookups) subtypesOf(typeName string) []string {
	if names, ok := l.subtypes[typeName]; ok {
		return names
	}
	var ids []string
	for _, decl := range l.named(typeName) {
		if !isTypeNodeKind(decl.kind) {
			continue
		}
		for _, e := range l.g.GetInEdges(decl.id) {
			if e != nil && (e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeExtends) {
				ids = append(ids, e.From)
			}
		}
	}
	var names []string
	if len(ids) > 0 {
		nodes := l.g.GetNodesByIDs(ids)
		seen := make(map[string]struct{}, len(nodes))
		for _, id := range ids {
			n := nodes[id]
			if n == nil || n.Name == "" {
				continue
			}
			if _, dup := seen[n.Name]; !dup {
				seen[n.Name] = struct{}{}
				names = append(names, n.Name)
			}
		}
	}
	l.subtypes[typeName] = names
	return names
}

// uniqueMember returns the sole method named member whose receiver is typeName,
// or nil when none or more than one exists. functions also admits a function
// that records a receiver.
func (l *factoryChainLookups) uniqueMember(typeName, member string, functions bool) *factoryChainDecl {
	decls := l.named(member)
	var match *factoryChainDecl
	for i := range decls {
		decl := &decls[i]
		if decl.receiver != typeName || decl.kind != graph.KindMethod && (!functions || decl.kind != graph.KindFunction) {
			continue
		}
		if match != nil && match.id != decl.id {
			return nil
		}
		match = decl
	}
	return match
}
