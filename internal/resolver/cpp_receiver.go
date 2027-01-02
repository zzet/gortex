package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A member call in C++ goes to the class of its object. The extractor records that class for a
// variable or parameter, and names the members for `block_.Add()` or `it->key().size()`
// (cpp_receiver.go there). Without either, a name that several classes have says nothing, wherever they are.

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
		owner, within := strings.CutSuffix(owner, "::")
		if owner == "" {
			owner, within = callerEnclosingClass(caller), true
		}
		class = cppClassRefOf(owner)
		var path []graph.CppMember
		for step := range strings.SplitSeq(member, "/") {
			path = append(path, graph.ParseCppMember(step))
		}
		for first := true; len(path) > 0; first = false {
			next, taken := cppClassRef{}, 1
			for _, step := range graph.CppSteps(path) {
				if next = r.cppMemberType(e, caller, class, step.String()); next.name != "" {
					taken = step.Taken
					break
				}
			}
			if first && within && next.name == "" {
				next = r.cppReturnedBy(e, path[0].String())
			}
			if class, path = next, path[taken:]; class.name == "" || class.std() {
				break
			}
		}
	}
	if class.name != "" {
		class = r.cppAliased(e, caller, class)
		if class.std() {
			stats.Unresolved++
			return true
		}
		if node, known := r.cppClassMeant(e, caller, class); known {
			// Without a target the method is pure virtual or comes from outside, or several classes
			// can be meant.
			if target := r.cppMethodOf(e, caller, node, candidates); target != nil {
				e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.95
				stats.Resolved++
			} else if target := r.cppMethodOfCutClass(e, caller, node, candidates); target != nil {
				e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.9
				stats.Resolved++
			} else {
				stats.Unresolved++
			}
			return true
		}
		if target := r.cppMethodOfLostClass(e, class, candidates); target != nil {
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

// std reports a class of the standard library.
func (c cppClassRef) std() bool {
	return c.ns == "std" || strings.HasPrefix(c.ns, "std::")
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

// cppAlias is another name for a type, in the namespace ns as far as the file shows it.
type cppAlias struct {
	ns     string
	target cppClassRef
}

// cppAliasesOf returns the aliases that a file has outside of its classes, by their name.
func (r *Resolver) cppAliasesOf(file string) map[string][]cppAlias {
	if known, ok := r.cppAliasMemo.Load(file); ok {
		return known.(map[string][]cppAlias)
	}
	var found map[string][]cppAlias
	if n := r.cachedGetNode(file); n != nil {
		if aliases := scopeMetaString(n.Meta, "cpp_aliases"); aliases != "" {
			found = map[string][]cppAlias{}
			for alias := range strings.SplitSeq(aliases, ",") {
				written, target, _ := strings.Cut(alias, "=")
				name := cppClassRefOf(written)
				found[name.name] = append(found[name.name], cppAlias{name.ns, cppClassRefOf(target)})
			}
		}
	}
	r.cppAliasMemo.Store(file, found)
	return found
}

// cppAliased returns what ref stands for if it is another name for a type that the file of e or a
// file that it includes has, as `using format_args = basic_format_args<context>;`. It returns ref if
// it is a class that they have, and if there are several such aliases.
func (r *Resolver) cppAliased(e *graph.Edge, caller *graph.Node, ref cppClassRef) cppClassRef {
	included := r.includedBy(e.FilePath)
	if included == nil {
		return ref
	}
	for range 4 { // an alias of an alias
		if ref.name == "" || ref.std() {
			return ref
		}
		if class, known := r.cppClassMeant(e, caller, ref); known && (class == nil || class.FilePath == e.FilePath || included.sees(class.FilePath)) {
			return ref
		}
		ns := ref.ns
		if ns == "" {
			ns = scopeMetaString(caller.Meta, MetaScopeNamespace)
		} else if _, inClass := r.cppClassMeant(e, caller, cppClassRefOf(ns)); inClass {
			return ref
		}
		found := cppClassRef{}
		several := false
		look := func(file string) {
			for _, alias := range r.cppAliasesOf(file)[ref.name] {
				if !cppNamespacesAgree(alias.ns, ns) {
					continue
				}
				meant := alias.target
				if meant.ns == "" {
					meant.ns = alias.ns
				}
				several = several || found.name != "" && found != meant
				found = meant
			}
		}
		look(e.FilePath)
		if found.name == "" {
			for file := range included.files {
				look(file)
			}
		}
		if found.name == "" || several || found == ref {
			return ref
		}
		ref = found
	}
	return ref
}

// cppAliasIn returns what ref stands for if it is an alias in another class, written as the base
// `Find<int>::type` of user. It returns ref if it is none.
func (r *Resolver) cppAliasIn(e *graph.Edge, user *graph.Node, ref cppClassRef) cppClassRef {
	outer := cppClassRefOf(ref.ns)
	if outer.ns == "" {
		outer.ns = scopeMetaString(user.Meta, MetaScopeNamespace)
	}
	found := cppClassRef{}
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(outer.name, r.callerRepoPrefix(e), e) {
		if n.Kind != graph.KindType || n.Language != "cpp" || !cppMayShareNamespace(n, outer.ns) ||
			n.FilePath != user.FilePath && isCppSourceFile(n.FilePath) {
			continue
		}
		for alias := range strings.SplitSeq(scopeMetaString(n.Meta, "cpp_type_aliases"), ",") {
			target, ok := strings.CutPrefix(alias, ref.name+"=")
			if !ok {
				continue
			}
			meant := cppClassRefOf(target)
			if meant.ns == "" {
				meant.ns = scopeMetaString(n.Meta, MetaScopeNamespace)
			}
			if found.name != "" && found != meant {
				return ref
			}
			found = meant
		}
	}
	if found.name == "" {
		return ref
	}
	return found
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
	// What the class has in lower case, as `file::read()` defined in another file than the class, is a
	// function of a namespace `file` there. That of a template in a source file is one of a
	// specialization, which the class isn't.
	outOfLine := func(c *graph.Node) bool {
		within := cppClassRefOf(scopeMetaString(c.Meta, MetaScopeNamespace))
		if scopeMetaBool(c.Meta, "cpp_template_scope") && isCppSourceFile(c.FilePath) {
			return false
		}
		return isLostCppMethod(c) && within.name == class.Name && cppNamespacesAgree(within.ns, ns)
	}
	receiver := func(c *graph.Node) string {
		if outOfLine(c) {
			return class.Name
		}
		return nodeReceiverType(c)
	}
	methods := selectNodes(candidates, func(c *graph.Node) bool {
		return (receiverEquals(c, class.Name) && cppMayShareNamespace(c, ns) || outOfLine(c)) && !others[c.FilePath]
	})
	for _, base := range r.cppBases(e, class) {
		if len(methods) > 0 && receiver(methods[0]) == class.Name {
			break
		}
		methods = append(methods, r.cppClassMethods(e, base.name, base.ns, candidates)...)
	}
	if len(methods) == 0 {
		return nil
	}
	for _, m := range methods {
		if receiver(m) != receiver(methods[0]) {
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

// cppMethodOfCutClass returns the method of a class, or else of a base, that the parser read only the
// start of. The methods behind that are plain functions in or below the class. A base can be lost as a
// whole, as with one that only has specializations. With a base from outside, the method can be from
// there, and the result is nil.
func (r *Resolver) cppMethodOfCutClass(e *graph.Edge, caller, class *graph.Node, candidates []*graph.Node) *graph.Node {
	if class == nil {
		return nil
	}
	classes := []*graph.Node{class}
	var lost *graph.Node
	for i := 0; i < len(classes); i++ {
		for _, ref := range r.cppBases(e, classes[i]) {
			if ref.name == "" {
				continue
			}
			base, known := r.cppClassMeant(e, caller, ref)
			if base == nil {
				if lost = r.cppMethodOfLostClass(e, ref, candidates); known || lost == nil {
					return nil
				}
				continue
			}
			if !slices.Contains(classes, base) {
				classes = append(classes, base)
			}
		}
	}
	for _, c := range classes {
		methods := selectNodes(candidates, func(n *graph.Node) bool {
			return isLostCppMethod(n) && n.FilePath == c.FilePath && n.StartLine > c.StartLine
		})
		if len(methods) == 0 {
			continue
		}
		if best := ResolveCppOverload(scopePositionalArgHints(e.Meta), methods); best != nil {
			return best
		}
		return methods[0]
	}
	return lost
}

// isLostCppMethod reports whether n can be a method whose class the parser lost.
func isLostCppMethod(n *graph.Node) bool {
	return n.Kind == graph.KindFunction && n.Language == "cpp" && nodeReceiverType(n) == ""
}

// cppMethodOfLostClass returns the method of a class that the parser couldn't read, as with some
// macros in its body. A method that is defined outside of that, as `StatusOr<T>::status()`, still has
// its name. The others are plain functions then, and so are its constructors, which tell the file it
// is in. The result is nil if there is no such file or are several.
func (r *Resolver) cppMethodOfLostClass(e *graph.Edge, class cppClassRef, candidates []*graph.Node) *graph.Node {
	named := r.cachedFindNodesByNameInRepoForEdge(class.name, r.callerRepoPrefix(e), e)
	seen := func(n *graph.Node) bool { return n.FilePath == e.FilePath || !isCppSourceFile(n.FilePath) }
	read := map[string]bool{} // the files with a class of this name that the parser could read
	for _, n := range named {
		if n.Kind == graph.KindType && n.Language == "cpp" && !scopeMetaBool(n.Meta, "declaration_only") {
			read[n.FilePath] = true
		}
	}
	outside := selectNodes(candidates, func(n *graph.Node) bool {
		return n.Language == "cpp" && receiverEquals(n, class.name) && cppMayShareNamespace(n, class.ns) &&
			!read[n.FilePath] && seen(n)
	})
	if len(outside) > 0 && !slices.ContainsFunc(outside, func(n *graph.Node) bool { return n.FilePath != outside[0].FilePath }) {
		if best := ResolveCppOverload(scopePositionalArgHints(e.Meta), outside); best != nil {
			return best
		}
		return outside[0]
	}
	methods := selectNodes(candidates, isLostCppMethod)
	if len(methods) == 0 {
		return nil
	}
	files := map[string]bool{}
	for _, n := range named {
		if isLostCppMethod(n) && seen(n) {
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

// cppReturnedBy returns the class that a function returns, written as in `Open().`: one of the file
// of e or of what it includes.
func (r *Resolver) cppReturnedBy(e *graph.Edge, call string) cppClassRef {
	name, rest, ok := strings.Cut(call, "()")
	if !ok || rest != "." && rest != "->" {
		return cppClassRef{}
	}
	returned, included := "", r.includedBy(e.FilePath)
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e) {
		if n.Kind != graph.KindFunction || n.Language != "cpp" || n.FilePath != e.FilePath && !included.sees(n.FilePath) {
			continue
		}
		class := scopeMetaString(n.Meta, "return_type")
		if class == "" || returned != "" && returned != class {
			return cppClassRef{}
		}
		returned = class
	}
	return cppClassRefOf(returned)
}

// cppMemberType returns the class of a data member, written with the operator behind it as in
// `block_.` or `db_->`, or the one that a method returns, as in `key().`. The member is one of class
// or of its nearest base that has it.
func (r *Resolver) cppMemberType(e *graph.Edge, caller *graph.Node, class cppClassRef, member string) cppClassRef {
	if ref := r.cppNestedMemberType(e, class.name, member); ref.name != "" {
		return ref
	}
	level := []cppClassRef{class}
	for hops := 0; hops < 8 && len(level) > 0; hops++ {
		var bases []cppClassRef
		var found []cppClassRef
		for _, ref := range level {
			n, _ := r.cppClassMeant(e, caller, r.cppAliased(e, caller, ref))
			if n == nil {
				continue
			}
			for declared := range strings.SplitSeq(scopeMetaString(n.Meta, "cpp_member_types"), ",") {
				typ, ok := strings.CutPrefix(declared, member)
				if list, element := strings.CutSuffix(member, "[]."); element && !ok {
					typ, ok = strings.CutPrefix(declared, list+"->") // a pointer
				}
				if ok {
					meant := cppClassRefOf(typ)
					if _, known := r.cppClassMeant(e, caller, meant); !known && meant.ns == "" {
						// It is written for the namespace of the class, not for the caller's.
						meant.ns = scopeMetaString(n.Meta, MetaScopeNamespace)
					}
					if !slices.Contains(found, meant) {
						found = append(found, meant)
					}
				}
			}
			bases = append(bases, r.cppBases(e, n)...)
		}
		switch len(found) {
		case 0:
		case 1:
			return found[0]
		default:
			return cppClassRef{}
		}
		level = bases
	}
	return cppClassRef{}
}

// cppNestedMemberType is cppMemberType for a struct like Table::Rep that the file of e defines, but
// a class in another file declares.
func (r *Resolver) cppNestedMemberType(e *graph.Edge, class, member string) cppClassRef {
	file := r.cachedGetNode(e.FilePath)
	if file == nil || class == "" {
		return cppClassRef{}
	}
	found := cppClassRef{}
	for declared := range strings.SplitSeq(scopeMetaString(file.Meta, "cpp_nested_members"), ",") {
		if typ, ok := strings.CutPrefix(declared, class+"/"+member); ok {
			ref := cppClassRefOf(typ)
			if found.name != "" && found != ref {
				return cppClassRef{}
			}
			found = ref
		}
	}
	return found
}
