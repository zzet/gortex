package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A member call in C++ goes to the class of its object. The extractor records that class for a
// variable or parameter, and names the member for `block_.Add()` (cpp_receiver.go there). Without
// either, a name that several classes have says nothing, wherever they are.

// resolveCppMemberCall links a member call in C++ by the class of its object, or leaves it open if
// that class rules the candidates out or isn't known and there are several to choose from. It
// returns false where it has nothing to say.
func (r *Resolver) resolveCppMemberCall(e *graph.Edge, candidates []*graph.Node, stats *ResolveStats) bool {
	if e.Kind != graph.EdgeCalls {
		return false
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "cpp" {
		return false
	}
	class := cppClassRef{edgeReceiverType(e), scopeMetaString(e.Meta, "receiver_scope")}
	if owner, member, ok := strings.Cut(scopeMetaString(e.Meta, "cpp_receiver"), "/"); ok && class.name == "" {
		if owner == "" {
			owner = callerEnclosingClass(caller)
		}
		class = r.cppMemberType(e, caller, cppClassRefOf(owner), member)
	}
	if class.name != "" {
		if class.ns == "std" || strings.HasPrefix(class.ns, "std::") {
			stats.Unresolved++
			return true
		}
		if node, known := r.cppClassMeant(e, caller, class); known {
			// Without a target the method is pure virtual or comes from outside, or several classes
			// can be meant.
			if target := r.cppMethodOf(e, caller, node, candidates); target != nil {
				e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.95
				stats.Resolved++
			} else {
				stats.Unresolved++
			}
			return true
		}
		if target := r.cppMethodOfLostClass(e, class.name, candidates); target != nil {
			e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.9
			stats.Resolved++
			return true
		}
		// Another name for a class, or one that isn't here.
	}
	first := ""
	for _, c := range candidates {
		if c.Kind != graph.KindMethod {
			continue
		}
		if of := nodeReceiverType(c); first == "" {
			first = of
		} else if of != first {
			stats.Unresolved++
			return true
		}
	}
	return false
}

func cppClassRefOf(written string) cppClassRef {
	if i := strings.LastIndex(written, "::"); i >= 0 {
		return cppClassRef{written[i+2:], written[:i]}
	}
	return cppClassRef{written, ""}
}

// cppClassMeant returns the class that ref means in the file of e. ref.ns is what is written in
// front of the name, a namespace or a class. The result is nil if there are several, and known is
// false if there is none.
func (r *Resolver) cppClassMeant(e *graph.Edge, caller *graph.Node, ref cppClassRef) (class *graph.Node, known bool) {
	var classes []*graph.Node
	narrow := func(keep func(n *graph.Node) bool) {
		if kept := selectNodes(classes, keep); len(kept) > 0 {
			classes = kept
		}
	}
	outer := func(n *graph.Node) string { return scopeMetaString(n.Meta, "scope_outer") }
	around := ref.ns[strings.LastIndex(ref.ns, ":")+1:]
	ns := scopeMetaString(caller.Meta, MetaScopeNamespace)
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(ref.name, r.callerRepoPrefix(e), e) {
		if n.Kind != graph.KindType || n.Language != "cpp" || scopeMetaBool(n.Meta, "declaration_only") ||
			n.FilePath != e.FilePath && isCppSourceFile(n.FilePath) {
			continue
		}
		within := cppMayShareNamespace(n, ns)
		if ref.ns != "" {
			within = outer(n) == around || cppMayShareNamespace(n, ref.ns)
		}
		if within {
			classes = append(classes, n)
		}
	}
	if len(classes) == 0 {
		return nil, false
	}
	if around == "" {
		around = callerEnclosingClass(caller)
	}
	if around != "" && slices.ContainsFunc(classes, func(n *graph.Node) bool { return outer(n) == around }) {
		narrow(func(n *graph.Node) bool { return outer(n) == around })
	} else {
		narrow(func(n *graph.Node) bool { return outer(n) == "" })
	}
	narrow(func(n *graph.Node) bool { return n.FilePath == e.FilePath })
	if included := r.includedBy(e.FilePath); len(classes) > 1 {
		narrow(func(n *graph.Node) bool { return included.sees(n.FilePath) })
	}
	if len(classes) > 1 {
		return nil, true
	}
	return classes[0], true
}

// cppMethodOf returns the method among candidates that the class declares, or else the one of its
// nearest base that has it.
func (r *Resolver) cppMethodOf(e *graph.Edge, caller, class *graph.Node, candidates []*graph.Node) *graph.Node {
	if class == nil {
		return nil
	}
	ns := scopeMetaString(class.Meta, MetaScopeNamespace)
	others := map[string]bool{} // files with another class of the name
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(class.Name, r.callerRepoPrefix(e), e) {
		if n.Kind == graph.KindType && n.FilePath != class.FilePath && !scopeMetaBool(n.Meta, "declaration_only") {
			others[n.FilePath] = true
		}
	}
	methods := selectNodes(candidates, func(c *graph.Node) bool {
		return receiverEquals(c, class.Name) && !others[c.FilePath] && cppMayShareNamespace(c, ns)
	})
	for _, base := range cppBases(class) {
		if len(methods) > 0 && nodeReceiverType(methods[0]) == class.Name {
			break
		}
		methods = append(methods, r.cppClassMethods(e, base.name, base.ns, candidates)...)
	}
	if len(methods) == 0 {
		return nil
	}
	for _, m := range methods {
		if nodeReceiverType(m) != nodeReceiverType(methods[0]) {
			return nil // two bases have it
		}
	}
	if best := ResolveCppOverload(scopePositionalArgHints(e.Meta), methods); best != nil {
		return best
	}
	if len(methods) > 1 {
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		e.Meta["resolution"] = graph.ResolutionFirstOverload
	}
	return methods[0]
}

// cppMethodOfLostClass returns the method of a class that the parser couldn't read, as with some
// macros in its body. Its methods are plain functions then, and so are its constructors, which tell
// the file it is in. The result is nil if there is no such file or are several.
func (r *Resolver) cppMethodOfLostClass(e *graph.Edge, class string, candidates []*graph.Node) *graph.Node {
	lost := func(n *graph.Node) bool {
		return n.Kind == graph.KindFunction && n.Language == "cpp" && nodeReceiverType(n) == ""
	}
	methods := selectNodes(candidates, lost)
	if len(methods) == 0 {
		return nil
	}
	files := map[string]bool{}
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(class, r.callerRepoPrefix(e), e) {
		if lost(n) && (n.FilePath == e.FilePath || !isCppSourceFile(n.FilePath)) {
			files[n.FilePath] = true
		}
	}
	if len(files) != 1 {
		return nil
	}
	methods = selectNodes(methods, func(c *graph.Node) bool { return files[c.FilePath] })
	if len(methods) == 0 {
		return nil
	}
	if best := ResolveCppOverload(scopePositionalArgHints(e.Meta), methods); best != nil {
		return best
	}
	return methods[0]
}

// cppMemberType returns the class of a data member, written with the operator behind it as in
// `block_.` or `db_->`, of a class or of its nearest base that has it.
func (r *Resolver) cppMemberType(e *graph.Edge, caller *graph.Node, class cppClassRef, member string) cppClassRef {
	level := []cppClassRef{class}
	for hops := 0; hops < 8 && len(level) > 0; hops++ {
		var bases []cppClassRef
		var found []string
		for _, ref := range level {
			n, _ := r.cppClassMeant(e, caller, ref)
			if n == nil {
				continue
			}
			for _, declared := range strings.Split(scopeMetaString(n.Meta, "cpp_member_types"), ",") {
				if typ, ok := strings.CutPrefix(declared, member); ok {
					found = append(found, typ)
				}
			}
			bases = append(bases, cppBases(n)...)
		}
		switch len(found) {
		case 0:
		case 1:
			return cppClassRefOf(found[0])
		default:
			return cppClassRef{}
		}
		level = bases
	}
	return cppClassRef{}
}
