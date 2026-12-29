package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// javaNames answers what a Java call's names mean. The resolver of one repository
// and the one across repositories each look in their own scope.
type javaNames struct {
	graph  graph.Store
	caller *graph.Node
	named  func(name string) []*graph.Node
	near   func(name string, from *graph.Node) *graph.Node
}

func (r *Resolver) javaNamesFor(e *graph.Edge) javaNames {
	repo := r.callerRepoPrefix(e)
	return javaNames{
		graph:  r.graph,
		caller: r.cachedGetNode(e.From),
		named:  func(name string) []*graph.Node { return r.cachedFindNodesByNameInRepoForEdge(name, repo, e) },
		near:   func(name string, from *graph.Node) *graph.Node { return r.typeNear(e, name, from.FilePath) },
	}
}

func (cr *CrossRepoResolver) javaNamesFor(e *graph.Edge) javaNames {
	repo, reachable := cr.callerRepoPrefix(e), cr.reachabilityChecker(e)
	return javaNames{
		graph:  cr.graph,
		caller: cr.cachedGetNode(e.From),
		named: func(name string) []*graph.Node {
			return slices.DeleteFunc(slices.Clone(cr.scopedCandidates(e, name)), func(n *graph.Node) bool {
				return n.RepoPrefix != repo && !reachable(n.RepoPrefix)
			})
		},
		near: cr.typeNear,
	}
}

// candidates keeps the methods that a Java call can mean by what its file says
// about the type of the receiver, or by its static imports. It returns none for a
// call that belongs to a type from outside, and all of them if the file doesn't
// tell. target is set instead if that leaves one method and its overloads.
func (j javaNames) candidates(e *graph.Edge, methods []*graph.Node) (kept []*graph.Node, target *graph.Node) {
	if j.caller == nil || j.caller.Language != "java" || e.Kind != graph.EdgeCalls {
		return methods, nil
	}
	if owners, _ := e.Meta["java_static"].(string); owners != "" {
		around, _ := e.Meta["java_around"].(string)
		return j.staticallyImported(strings.Split(owners, "\n"), strings.Split(around, "\n"), methods)
	}
	full, _ := e.Meta["java_type"].(string)
	if full == "" {
		return methods, nil
	}
	name := edgeReceiverType(e)
	if name == "" {
		written, _ := e.Meta["receiver_name"].(string)
		return j.calledOnName(written, full, methods)
	}
	types, known := j.typesCalled(name, full)
	target, open := j.memberOf(types, methods)
	if target != nil || e.Meta["java_guess"] != true && (open || known && len(types) == 0) {
		return nil, target
	}
	return methods, nil
}

// calledOnName is candidates for a receiver that is written like a type.
func (j javaNames) calledOnName(written, full string, methods []*graph.Node) (kept []*graph.Node, target *graph.Node) {
	name := written[strings.LastIndexByte(written, '.')+1:]
	types, known := j.typesCalled(name, full)
	if target, open := j.memberOf(types, methods); target != nil || open {
		return nil, target
	}
	if file, ok := strings.CutSuffix(name, "Kt"); ok {
		if target = methodOfOneType(kotlinFileFunctions(file, full, methods)); target != nil {
			return nil, target
		}
	}
	if len(types) > 0 || !known {
		return methods, nil
	}
	if name != written && slices.ContainsFunc(strings.Split(full, "\n"), func(one string) bool { return j.ownType(strings.TrimSuffix(one, "."+name)) }) {
		return methods, nil // a constant of an own type, as in Registry.INSTANCE
	}
	// A constant can have the name too, unless an import says it is a type.
	if name == written && !strings.Contains(full, "\n") {
		if full != strings.TrimPrefix(scopePkgOf(j.caller)+"."+name, ".") {
			return nil, nil
		}
		if strings.ToUpper(name) == name {
			return methods, nil // reads like a constant, and no import with * could bring a type
		}
	}
	if j.inheritsConstant(name) {
		return methods, nil
	}
	if slices.ContainsFunc(j.named(name), func(n *graph.Node) bool {
		return n.Kind == graph.KindField || n.Kind == graph.KindConstant || n.Kind == graph.KindVariable || n.Kind == graph.KindEnumMember
	}) {
		return methods, nil
	}
	return nil, nil
}

// kotlinFileFunctions returns the methods that are functions of the Kotlin file
// which Java calls by one of the names in full: own.UtilsKt is Utils.kt in the
// package own. A function that extends a type is one of them.
func kotlinFileFunctions(file, full string, methods []*graph.Node) []*graph.Node {
	names := strings.Split(full, "\n")
	var found []*graph.Node
	for _, m := range methods {
		base, isKotlin := strings.CutSuffix(path.Base(m.FilePath), ".kt")
		if (m.Kind == graph.KindFunction || !kotlinMember(m)) && isKotlin && strings.EqualFold(base, file) &&
			slices.Contains(names, strings.TrimPrefix(scopePkgOf(m)+"."+file+"Kt", ".")) {
			found = append(found, m)
		}
	}
	return found
}

// inheritsConstant reports whether the caller's class gets a constant of this name
// from an interface.
func (j javaNames) inheritsConstant(name string) bool {
	start := j.near(callerEnclosingClass(j.caller), j.caller)
	if start == nil {
		return false
	}
	found := false
	jvmMemberWalk(j.graph, start, jvmParents{near: j.near, named: func(full string, from *graph.Node) *graph.Node {
		parent, _ := j.supertype(full, from)
		return parent
	}}, func(parent *graph.Node) bool {
		constants, _ := parent.Meta["java_constants"].(string)
		found = slices.Contains(strings.Split(constants, "\n"), name)
		return found
	})
	return found
}

// memberOf returns the one of methods that these types have, their own or an
// inherited one. open is true if they have none and all their supertypes are
// known: the method then comes from a type outside, or a tool generates it.
func (j javaNames) memberOf(types, methods []*graph.Node) (target *graph.Node, open bool) {
	var found []*graph.Node
	complete := len(types) > 0
	parents := jvmParents{
		near: func(name string, from *graph.Node) *graph.Node {
			n := j.near(name, from)
			if n == nil && slices.ContainsFunc(j.named(name), isJVMType) {
				complete = false // several types have the name
			}
			return n
		},
		named: func(full string, from *graph.Node) *graph.Node {
			parent, known := j.supertype(full, from)
			complete = complete && known
			return parent
		},
	}
	for _, t := range types {
		if m := jvmMember(j.graph, t, methods, parents); m != nil {
			for _, c := range methods {
				if c.Kind == m.Kind && c.FilePath == m.FilePath && nodeReceiverType(c) == nodeReceiverType(m) {
					found = append(found, c) // with its overloads
				}
			}
		}
	}
	return methodOfOneType(found), complete && len(found) == 0
}

// supertype returns the type that from means by one of these names in full. known
// is false if several types have the name, or if it may be a nested one.
func (j javaNames) supertype(full string, from *graph.Node) (parent *graph.Node, known bool) {
	j.caller = from
	if full == "?" {
		return nil, false
	}
	first, _, _ := strings.Cut(full, "\n")
	types, known := j.typesCalled(first[strings.LastIndexByte(first, '.')+1:], full)
	switch len(types) {
	case 0:
		return nil, known
	case 1:
		return types[0], true
	}
	return nil, false
}

func isJVMType(n *graph.Node) bool { return n.Kind == graph.KindType || n.Kind == graph.KindInterface }

// typesCalled returns the declared types that a simple name means in the caller's
// file. full lists the names it can have in full, in the order in which Java looks
// for them. known is false if there is none but the name may be that of a type which
// is nested in a supertype.
func (j javaNames) typesCalled(name, full string) (types []*graph.Node, known bool) {
	var declared []*graph.Node
	nested := false
	for _, n := range j.named(name) {
		if !isJVMType(n) {
			continue
		}
		if n.Language != "java" && scopePkgOf(n) == "" {
			return nil, false // Scala, for one, doesn't record the package
		}
		declared = append(declared, n)
		nested = nested || n.Language == "java" && n.Meta[graph.MetaFileScopeType] != true
	}
	names := strings.Split(full, "\n")
	inPackage := names[0] == strings.TrimPrefix(scopePkgOf(j.caller)+"."+name, ".")
	if inPackage {
		for _, n := range declared {
			if n.FilePath == j.caller.FilePath {
				return []*graph.Node{n}, true
			}
		}
		names = append(names, "java.lang."+name)
	}
	for _, one := range names {
		for _, n := range declared {
			if j.hasFullName(n, one) {
				types = append(types, n)
			}
		}
		if len(types) > 0 {
			return types, true
		}
	}
	if nested && slices.ContainsFunc(names, func(one string) bool { return j.ownType(strings.TrimSuffix(one, "."+name)) }) {
		return nil, false
	}
	return nil, !inPackage || !nested
}

// ownType reports whether the repository declares the type with this full name.
func (j javaNames) ownType(full string) bool {
	return slices.ContainsFunc(j.named(full[strings.LastIndexByte(full, '.')+1:]), func(n *graph.Node) bool {
		return isJVMType(n) && j.hasFullName(n, full)
	})
}

// hasFullName reports whether full is the package of the type n, the types around
// it and its name.
func (j javaNames) hasFullName(n *graph.Node, full string) bool {
	rest := full
	if pkg := scopePkgOf(n); pkg != "" {
		var ok bool
		if rest, ok = strings.CutPrefix(full, pkg+"."); !ok {
			return false
		}
	}
	outer, _, nested := strings.Cut(rest, ".")
	return rest == n.Name || nested && strings.HasSuffix(rest, "."+n.Name) && j.graph.GetNode(n.FilePath+"::"+outer) != nil
}

// staticallyImported decides a call without a receiver in a file that may import
// the method from one of owners. Java looks in this order: the types around the
// call with what they inherit, an import of the name, the imports with *.
func (j javaNames) staticallyImported(owners, around []string, methods []*graph.Node) (kept []*graph.Node, target *graph.Node) {
	for _, name := range around {
		if start := j.near(name, j.caller); start != nil {
			if target, _ = j.memberOf([]*graph.Node{start}, methods); target != nil {
				return nil, target
			}
		}
	}
	for _, star := range []bool{false, true} {
		var members []*graph.Node
		outside := false
		for _, owner := range owners {
			owner, all := strings.CutSuffix(owner, ".*")
			if all != star {
				continue
			}
			name := owner[strings.LastIndexByte(owner, '.')+1:]
			if file, ok := strings.CutSuffix(name, "Kt"); ok {
				if functions := kotlinFileFunctions(file, owner, methods); len(functions) > 0 {
					members = append(members, functions...)
					continue
				}
			}
			own, _ := j.typesCalled(name, owner)
			outside = outside || len(own) == 0
			for _, t := range own {
				if m, _ := j.memberOf([]*graph.Node{t}, methods); m != nil {
					members = append(members, m)
				}
			}
		}
		// If several have it, nothing tells which one the call means.
		if len(members) > 0 || outside {
			return nil, methodOfOneType(members)
		}
	}
	return methods, nil
}

// resolveJavaCall decides a Java call by what its file says about the type of the
// receiver or about static imports. It returns the methods that are left if that
// doesn't decide the call.
func (r *Resolver) resolveJavaCall(e *graph.Edge, methodName string, methods []*graph.Node, stats *ResolveStats) (left []*graph.Node, decided bool) {
	left, target := r.javaNamesFor(e).candidates(e, methods)
	switch {
	case target != nil:
		e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.95
		if e.Meta["java_static"] != nil {
			e.Confidence = 0.92
			e.Meta["resolution"] = "scope"
		}
		stats.Resolved++
	case len(left) > 0:
		return left, false
	case !r.applyBuiltinIfKnown(e, methodName, stats):
		stats.Unresolved++
	}
	return nil, true
}

// JavaBindingShape is what a Java call keeps from the imports of its file: two
// calls of one name in a function can mean different types.
func JavaBindingShape(e *graph.Edge) string {
	shape := ""
	for _, key := range [...]string{"java_type", "java_static", "java_around"} {
		if value, _ := e.Meta[key].(string); value != "" {
			shape += "\x1f" + key + ":" + value
		}
	}
	if e.Meta["java_guess"] == true {
		shape += "\x1fguess"
	}
	return shape
}

// javaInheritedKeys returns the keys under which open calls wait for the methods
// that a type of these files inherits, if the save added the type or changed what
// is known about it. `Widget.make()` can mean Base.make as soon as Widget extends Base.
func (r *Resolver) javaInheritedKeys(paths []string, nodesByFile map[string][]*graph.Node) []string {
	var inherited []*graph.Node
	for _, path := range paths {
		surface, known := r.priorDeclarations[path]
		if !known || !strings.HasSuffix(path, ".java") {
			continue
		}
		for _, n := range nodesByFile[path] {
			if n == nil || !isJVMType(n) {
				continue
			}
			digest := declarationDigest(n)
			if slices.ContainsFunc(graph.UnresolvedNameCandidateIDs(n), func(key string) bool {
				return !slices.Contains(strings.Split(surface[key], "\x1e"), digest)
			}) {
				inherited = append(inherited, JavaInheritedMethods(r.graph, n)...)
			}
		}
	}
	return incomingStubKeys(slices.Values(inherited), nil)
}

// JavaInheritedMethods returns the methods of the superclasses and interfaces of a
// Java type that the repository declares.
func JavaInheritedMethods(g graph.Store, start *graph.Node) []*graph.Node {
	var inherited []*graph.Node
	j := javaNames{graph: g, named: func(name string) []*graph.Node { return g.FindNodesByNameInRepo(name, start.RepoPrefix) }}
	jvmMemberWalk(g, start, jvmParents{
		near: func(name string, from *graph.Node) *graph.Node {
			return nearestType(j.named(name), from.FilePath, path.Dir)
		},
		named: func(full string, from *graph.Node) *graph.Node {
			parent, _ := j.supertype(full, from)
			return parent
		},
	}, func(parent *graph.Node) bool {
		for _, n := range g.GetFileNodes(parent.FilePath) {
			if n.Kind == graph.KindMethod && nodeReceiverType(n) == parent.Name {
				inherited = append(inherited, n)
			}
		}
		return false
	})
	return inherited
}
