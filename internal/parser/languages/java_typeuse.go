package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// emitJavaReferenceForms walks the parsed tree once and emits the
// expression-position type references that the declaration-position
// passes (param / return / field / local annotations in
// emitJavaFunctionShape + emitJavaTypeUseEdges) miss. Each of these is a
// genuine `find_usages(Type)` hit that, without an LSP, was previously
// edge-less:
//
//   - INSTANTIATION  `new Foo()`, `new Foo[3]`, `new Outer.Inner()` —
//     graph.EdgeInstantiates, ref_context=instantiate.
//   - GENERIC ARGS   the element types of every `type_arguments` node, in
//     any position (`Map<String, Foo>` field/param/return/local, plus
//     `new List<Foo>()`, `(List<Foo>) x`, `extends Base<Foo>`). The
//     declaration-position passes canonicalize an annotation to its
//     outer/wrapped type and drop the rest, so these element types were
//     otherwise edge-less. EdgeReferences, ref_context=generic_arg.
//     Nested generics (`Map<K, List<V>>`) are covered because the walker
//     descends into the inner type_arguments.
//   - INHERITANCE    `class X extends Foo implements Bar, Baz` — the base
//     extractor only stamps `scope_parent` meta (for the method-scope
//     resolver), so the type reference for find_usages was missing.
//     EdgeReferences, ref_context=inherit.
//   - CASTS / TYPE-TESTS  `(Foo) x`, `x instanceof Foo`, the pattern
//     `x instanceof Foo f` — EdgeReferences, ref_context=cast.
//   - STATIC / CONSTANT access  `Foo.CONST`, `Foo.staticMethod()`,
//     `Foo.class`, and `@Foo` annotation references whose scope is a
//     Capitalized type identifier — EdgeReferences, ref_context=static_access.
//
// The references are attributed to the enclosing method (falling back to
// the file node) via funcRanges. Every named type is canonicalized
// through canonicalizeJavaTypeRef (strip generics / arrays / varargs /
// package prefix, unwrap common containers) and primitives are dropped
// via isJavaPrimitive, exactly as the declaration-position passes do, so
// the graph isn't flooded with unresolved::int / unresolved::String.
//
// CRITICAL: the structural EdgeReferences forms (inherit / cast /
// static_access) carry a bare `unresolved::X` target. The
// cross-package call guard reverts weak-tier EdgeReferences edges with a
// bare-name target — so these are stamped OriginASTResolved (structural,
// compiler-grade evidence) to stay out of that guard's scope.
// EdgeInstantiates is not a call-like edge and is never policed, so the
// instantiation forms use OriginASTInferred like the other type-use
// edges.
func emitJavaReferenceForms(root *sitter.Node, src []byte, filePath, fileID string, funcRanges []funcRange, scope *javaScope, result *parser.ExtractionResult) {
	if root == nil {
		return
	}
	seen := make(map[string]bool)
	owner := func(line int) string {
		if id := findEnclosingFunc(funcRanges, line); id != "" {
			return id
		}
		return fileID
	}
	emitFrom := func(ownerID, rawType string, line int, useKind string, kind graph.EdgeKind, origin string) {
		t := canonicalizeJavaTypeRef(rawType)
		if t == "" || isJavaPrimitive(t) || !isJavaTypeName(t) {
			return
		}
		key := ownerID + "|" + t + "|" + strconv.Itoa(line) + "|" + useKind
		if seen[key] {
			return
		}
		seen[key] = true
		result.Edges = append(result.Edges, &graph.Edge{
			From:     ownerID,
			To:       "unresolved::" + t,
			Kind:     kind,
			FilePath: filePath,
			Line:     line,
			Origin:   origin,
			Meta:     map[string]any{"ref_context": useKind},
		})
	}

	emit := func(rawType string, line int, useKind string, kind graph.EdgeKind, origin string) {
		emitFrom(owner(line), rawType, line, useKind, kind, origin)
	}

	walkNodes(root, func(n *sitter.Node) {
		if n == nil {
			return
		}
		line := int(n.StartPoint().Row) + 1
		switch n.Type() {
		case "type_arguments":
			// `<Foo>` / `<String, Foo>` / `<String, List<Foo>>` — every named
			// element type is a genuine find_usages(Foo) hit. This single case
			// covers generic arguments in *all* positions the AST can place a
			// `type_arguments` node: field / parameter / return / local
			// declarations (`Map<String, Foo> m`, `Optional<Foo> getX()`),
			// as well as the expression positions (`new List<Foo>()`,
			// `(List<Foo>) x`, `extends Base<Foo>`). The declaration-position
			// passes (emitJavaFunctionShape / emitJavaTypeUseEdges) canonicalize
			// the annotation to its outer/wrapped type and drop the remaining
			// element types, so without this case `Foo` in `Map<String, Foo>`
			// was edge-less. Nested generics are handled because the walker
			// also descends into the inner `type_arguments` node and re-enters
			// this case for it. A `wildcard` element (`? extends Foo` /
			// `? super Foo`) carries its bound as a type-node child, so its
			// bound is emitted too. Each element is canonicalized +
			// primitive-gated by emit, so `<String, int>` contributes nothing.
			emitArg := func(c *sitter.Node) {
				if c == nil {
					return
				}
				if isJavaTypeNode(c.Type()) {
					emit(strings.TrimSpace(c.Content(src)), line, "generic_arg", graph.EdgeReferences, graph.OriginASTResolved)
					return
				}
				if c.Type() == "wildcard" {
					for j, _nc := 0, int(c.NamedChildCount()); j < _nc; j++ {
						if w := c.NamedChild(j); w != nil && isJavaTypeNode(w.Type()) {
							emit(strings.TrimSpace(w.Content(src)), line, "generic_arg", graph.EdgeReferences, graph.OriginASTResolved)
						}
					}
				}
			}
			for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
				emitArg(n.NamedChild(i))
			}

		case "object_creation_expression":
			// `new Foo(...)` / `new Outer.Inner(...)` / `new List<Req>()`. The
			// generic arguments of the created type (`new ArrayList<Request>()`
			// → Request) are emitted by the `type_arguments` case above, which
			// the walker reaches when it descends into this node.
			if ty := javaCreatedTypeText(n, src); ty != "" {
				emit(ty, line, "instantiate", graph.EdgeInstantiates, graph.OriginASTInferred)
				// A `new Foo(...)` inside a function is a call of Foo's
				// constructor. Emit a calls candidate targeting the flat
				// `<Class>.<init>` node name so find_usages / get_callers on the
				// constructor surface the instantiation site. The name is
				// class-qualified and unique, so resolution binds it to that
				// class's explicit constructor and to no other; a class with
				// only an implicit default constructor has no `<Class>.<init>`
				// node, so the edge stays unresolved and behaviour is unchanged.
				if ownerID := findEnclosingFunc(funcRanges, line); ownerID != "" {
					if cn := canonicalizeJavaTypeRef(ty); cn != "" && !isJavaPrimitive(cn) && isJavaTypeName(cn) {
						ckey := ownerID + "|ctorcall|" + cn + "|" + strconv.Itoa(line)
						if !seen[ckey] {
							seen[ckey] = true
							call := &graph.Edge{
								From:     ownerID,
								To:       "unresolved::*." + cn + ".<init>",
								Kind:     graph.EdgeCalls,
								FilePath: filePath,
								Line:     line,
								Meta:     map[string]any{"via": "constructor"},
							}
							written := javaWrittenType(ty)
							if _, name := javaSplitName(written); name != cn {
								written = cn
							}
							scope.stamp(call, "receiver_type", cn, written)
							result.Edges = append(result.Edges, call)
						}
					}
				}
			}

		case "array_creation_expression":
			// `new Foo[3]` — the element type child.
			if ty := javaFirstTypeChildText(n, src); ty != "" {
				emit(ty, line, "instantiate", graph.EdgeInstantiates, graph.OriginASTInferred)
			}

		case "cast_expression":
			// `(Foo) x` — every type child (an intersection cast
			// `(A & B) x` has several) plus their generic args.
			emitJavaTypeChildRefs(n, src, line, "cast", graph.EdgeReferences, graph.OriginASTResolved, emit)

		case "instanceof_expression":
			// `x instanceof Foo` and the pattern `x instanceof Foo f`.
			emitJavaTypeChildRefs(n, src, line, "cast", graph.EdgeReferences, graph.OriginASTResolved, emit)

		case "class_literal":
			// `Foo.class` — the type child.
			if ty := javaFirstTypeChildText(n, src); ty != "" {
				emit(ty, line, "static_access", graph.EdgeReferences, graph.OriginASTResolved)
			}

		case "field_access":
			// `Foo.CONST` — static field read off a Capitalized type
			// scope. `this.x`, `obj.x`, and chained `a.b.c` are excluded
			// because their object is not a bare Capitalized identifier.
			if ty := javaStaticScopeIdent(n, src); ty != "" {
				emit(ty, line, "static_access", graph.EdgeReferences, graph.OriginASTResolved)
			}

		case "method_invocation":
			// `Foo.staticMethod()` — static call off a Capitalized type
			// scope. `obj.method()` (lowercase scope) and bare `foo()`
			// (no scope) are excluded. The call edge itself is still
			// emitted by the existing call pass; this adds the type
			// reference for find_usages(Foo).
			if ty := javaStaticScopeIdent(n, src); ty != "" {
				emit(ty, line, "static_access", graph.EdgeReferences, graph.OriginASTResolved)
			}

		case "constant_declaration":
			scope.addConstants(n)

		case "type_parameter":
			if name := firstChildOfType(n, "type_identifier"); name != nil {
				scope.generics[name.Content(src)] = true
			}

		case "marker_annotation", "annotation":
			// `@Foo` / `@Foo(...)` — reference the annotation type. This
			// is complementary to the EdgeAnnotated edge the declaration
			// passes emit (which targets a synthetic annotation:: node):
			// here we link to the user's type def so find_usages(Foo)
			// surfaces the annotation site too.
			if nameNode := n.ChildByFieldName("name"); nameNode != nil {
				emit(nameNode.Content(src), line, "static_access", graph.EdgeReferences, graph.OriginASTResolved)
			}

		case "superclass", "super_interfaces", "extends_interfaces":
			// An extends/implements clause belongs to the class, record or interface,
			// even when its first method starts on the same line.
			declID := fileID
			if decl := n.Parent(); decl != nil && (decl.Type() == "class_declaration" || decl.Type() == "record_declaration" || decl.Type() == "interface_declaration") {
				if name := decl.ChildByFieldName("name"); name != nil {
					declID = filePath + "::" + name.Content(src)
				}
			}
			owner := n.Parent()
			if list := findChildByType(n, "type_list"); list != nil {
				n = list
			}
			scope.addSupertypes(owner, n)
			emitJavaTypeChildRefs(n, src, line, "inherit", graph.EdgeReferences, graph.OriginASTResolved,
				func(rawType string, line int, useKind string, kind graph.EdgeKind, origin string) {
					emitFrom(declID, rawType, line, useKind, kind, origin)
				})
		}
	})
}

// javaTypeNodeTypes are the tree-sitter node types that name a type in
// expression / clause position.
func isJavaTypeNode(t string) bool {
	switch t {
	case "type_identifier", "scoped_type_identifier", "generic_type":
		return true
	}
	return false
}

// emitJavaTypeChildRefs emits a reference for every direct named type
// child of node. Used for cast / instanceof / extends / implements
// clauses, where the type(s) sit as direct children. The generic
// arguments those types carry (`extends Base<Foo>`) are emitted
// separately by the `type_arguments` case of the main walker, which the
// walk reaches when it descends into the child `generic_type` node — so
// this helper deliberately does not recurse into them.
func emitJavaTypeChildRefs(node *sitter.Node, src []byte, line int, useKind string, kind graph.EdgeKind, origin string, emit func(string, int, string, graph.EdgeKind, string)) {
	for i, _nc := 0, int(node.NamedChildCount()); i < _nc; i++ {
		c := node.NamedChild(i)
		if c == nil || !isJavaTypeNode(c.Type()) {
			continue
		}
		emit(strings.TrimSpace(c.Content(src)), line, useKind, kind, origin)
	}
}

// javaCreatedTypeText returns the raw type text of an
// object_creation_expression's instantiated type — the first named
// type child (`new Foo()` → "Foo", `new Outer.Inner()` → "Outer.Inner",
// `new List<Req>()` → "List<Req>").
func javaCreatedTypeText(node *sitter.Node, src []byte) string {
	return javaFirstTypeChildText(node, src)
}

// javaFirstTypeChildText returns the raw text of the first named child
// of node that names a type (type_identifier / scoped_type_identifier /
// generic_type), or "".
func javaFirstTypeChildText(node *sitter.Node, src []byte) string {
	for i, _nc := 0, int(node.NamedChildCount()); i < _nc; i++ {
		c := node.NamedChild(i)
		if c == nil || !isJavaTypeNode(c.Type()) {
			continue
		}
		return strings.TrimSpace(c.Content(src))
	}
	return ""
}

// javaStaticScopeIdent returns the scope identifier of a field_access /
// method_invocation when that scope is a bare Capitalized identifier —
// i.e. a static member access off a type (`Foo.CONST`, `Foo.method()`).
// Returns "" when the scope is `this`, a lowercase variable, a chained
// instance expression, or absent (a bare call), so instance accesses
// never produce a type reference.
func javaStaticScopeIdent(node *sitter.Node, src []byte) string {
	obj := node.ChildByFieldName("object")
	if obj == nil || obj.Type() != "identifier" {
		return ""
	}
	name := strings.TrimSpace(obj.Content(src))
	if !isJavaTypeName(name) {
		return ""
	}
	return name
}

// isJavaTypeName reports whether name reads like a Java type reference:
// a PascalCase identifier whose first rune is an uppercase ASCII letter.
// This is the capitalization gate that keeps the expression-position
// reference pass from binding lowercase method names, local variables,
// and package fragments as if they were types. It is intentionally
// conservative — a few SCREAMING_CASE constants used bare as a scope
// (rare in Java) are accepted, but those would have been dropped earlier
// by isJavaPrimitive / canonicalizeJavaTypeRef when they aren't a real
// type, and a stray false positive resolves to nothing harmlessly.
func isJavaTypeName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	// Strip any residual package prefix the caller didn't canonicalize.
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	// A leading underscore (`_Internal`) does not change the case test.
	name = strings.TrimLeft(name, "_")
	if name == "" {
		return false
	}
	c := name[0]
	return c >= 'A' && c <= 'Z'
}
