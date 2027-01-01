package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// kotlinScope holds the names one part of a Kotlin file declares. The
// file-wide type env can't hold parameters, because two functions in a file
// often use the same parameter name for different types.
type kotlinScope struct {
	parent     *kotlinScope
	vars       map[string]kotlinVar
	typeParams map[string]bool
	// ctorParams are the primary-constructor parameters of the class this
	// scope belongs to. Only its initializers see the ones without val/var.
	ctorParams map[string]kotlinVar
	// extends is the type an extension function extends. It is "" in a lambda
	// or an object expression, where `this` can be something else.
	extends string
	// members marks a class body, closed a class or object that can't reach
	// the instance around it.
	members, closed bool
	// inLambda is true inside a lambda, which can have a receiver of its own.
	inLambda bool
	// lambda is set on the scope of a lambda. It has no callee for one that isn't
	// passed directly, and for an object expression or anonymous function.
	lambda *kotlinLambdaUse
	// function marks the scope of a function declaration.
	function bool
}

// kotlinVar is a declared name. typ is "" when the declaration has no type
// worth recording. The caller must then not fall back to the type env, since
// an entry there belongs to another declaration.
type kotlinVar struct {
	typ   string
	inEnv bool   // a local variable or body property, which the type env covers
	from  uint32 // first byte that sees the name, 0 when all of the scope does
}

// collectKotlinCallScopes returns the scope of every call in the file, by node
// id. It walks the tree once from the top, because climbing from each call
// with Parent makes tree-sitter search down from the root at every step.
func collectKotlinCallScopes(root *sitter.Node, src []byte) map[uintptr]*kotlinScope {
	calls := map[uintptr]*kotlinScope{}
	root.WithScratch(func() { walkKotlinScopes(root, nil, src, calls, map[uintptr]kotlinLambdaUse{}) })
	return calls
}

func walkKotlinScopes(n *sitter.Node, s *kotlinScope, src []byte, calls map[uintptr]*kotlinScope, lambdas map[uintptr]kotlinLambdaUse) {
	if n.NamedChildCount() == 0 {
		return
	}
	typ := n.Type()
	switch typ {
	case "call_expression":
		calls[n.Id()] = s
		kotlinLambdaUses(n, src, s, lambdas)
	case "statements":
		s = s.nest()
		s.declareProperties(n, true, src)
	case "for_statement", "catch_block":
		s = s.nest()
		s.declareUntyped(n, 0, src)
	case "when_expression":
		if subject := n.NamedChild(0); subject != nil && subject.Type() == "when_subject" {
			s = s.nest()
			s.declareUntyped(subject, 0, src)
		}
	case "lambda_literal", "object_literal":
		s = s.nest()
		s.extends = ""
		s.inLambda = true
		use := lambdas[n.Id()]
		s.lambda = &use
	case "function_declaration", "anonymous_function", "secondary_constructor":
		s = s.nest()
		s.extends = ""
		s.typeParams = kotlinTypeParams(n, src)
		s.declareParameters(n, src)
		if s.function = typ != "anonymous_function"; !s.function {
			s.lambda = &kotlinLambdaUse{}
		}
		if recv := firstChildOfType(n, "receiver_type"); recv != nil && typ == "function_declaration" {
			s.extends = s.typeOf(recv, src)
		}
	case "property_declaration":
		if tps := kotlinTypeParams(n, src); tps != nil {
			s = s.nest()
			s.typeParams = tps
		}
	case "class_declaration":
		nested := s != nil && s.members
		s = s.nest()
		s.extends = ""
		s.typeParams = kotlinTypeParams(n, src)
		s.declareConstructor(n, src)
		s.closed = nested && !kotlinIsInnerClass(n, src)
	case "object_declaration", "companion_object":
		s = s.nest()
		s.extends = ""
		s.closed = true
	case "class_body", "enum_class_body":
		body := s.nest()
		body.members = true
		if s != nil {
			body.ctorParams = s.ctorParams
		}
		body.declareProperties(n, false, src)
		s = body
	}
	init := s
	if s != nil && s.ctorParams != nil {
		init = s.nest()
		init.vars = s.ctorParams
	}
	for c := range n.NamedChildren() {
		if kotlinRunsInConstructor(typ, c.Type()) {
			walkKotlinScopes(c, init, src, calls, lambdas)
		} else {
			walkKotlinScopes(c, s, src, calls, lambdas)
		}
	}
}

// kotlinRunsInConstructor reports whether child runs while the instance is
// built: a default value or superclass argument, an init block, or a property
// initializer. Getters and setters run later.
func kotlinRunsInConstructor(parent, child string) bool {
	switch parent {
	case "class_declaration":
		return child != "class_body" && child != "enum_class_body"
	case "property_declaration":
		return child != "getter" && child != "setter"
	}
	return parent == "anonymous_initializer"
}

func (s *kotlinScope) nest() *kotlinScope {
	inner := &kotlinScope{parent: s}
	if s != nil {
		inner.extends = s.extends
		inner.inLambda = s.inLambda
	}
	return inner
}

// lookup returns the declaration name refers to for a call that starts at the
// byte offset at.
//
// It doesn't see inherited properties, or members of the receiver inside apply
// or with. When one of them hides an outer property, it returns the outer one.
func (s *kotlinScope) lookup(name string, at uint32) (kotlinVar, bool) {
	for ; s != nil; s = s.parent {
		if v, ok := s.vars[name]; ok && v.from <= at {
			return v, true
		}
		if s.closed {
			break
		}
	}
	return kotlinVar{}, false
}

// implicitReceiver returns the type a bare call inside an extension function
// runs on: `format(x)` in `fun PriceFormatter.print()` is `this.format(x)`. It
// is "" when the file declares another function called name, or when a
// variable of that name is what gets called.
func (s *kotlinScope) implicitReceiver(name string, at uint32, funcOwners map[string]string) string {
	if s == nil || s.extends == "" {
		return ""
	}
	if owner, ok := funcOwners[name]; ok && owner != s.extends {
		return ""
	}
	if _, ok := s.lookup(name, at); ok {
		return ""
	}
	return s.extends
}

// kotlinFuncOwners maps each function name the file declares to the type it is
// declared on. The type is "" for a top-level function, and when two types
// declare the name.
func kotlinFuncOwners(result *parser.ExtractionResult) map[string]string {
	owners := map[string]string{}
	for _, d := range result.Nodes {
		if d.Kind != graph.KindFunction && d.Kind != graph.KindMethod {
			continue
		}
		owner, _ := d.Meta["receiver"].(string)
		if prev, ok := owners[d.Name]; ok && prev != owner {
			owner = ""
		}
		owners[d.Name] = owner
	}
	return owners
}

func (s *kotlinScope) declare(id *sitter.Node, v kotlinVar, src []byte) {
	if id == nil {
		return
	}
	if s.vars == nil {
		s.vars = map[string]kotlinVar{}
	}
	s.vars[id.Content(src)] = v
}

// declareProperties adds the properties body directly declares. A local one
// is visible only after its declaration.
func (s *kotlinScope) declareProperties(body *sitter.Node, local bool, src []byte) {
	for c := range body.NamedChildren() {
		if c.Type() != "property_declaration" {
			continue
		}
		var from uint32
		if local {
			from = c.EndByte()
		}
		if v := firstChildOfType(c, "variable_declaration"); v != nil {
			s.declare(firstChildOfType(v, "simple_identifier"), kotlinVar{inEnv: true, from: from}, src)
		} else {
			// The type env skips a destructuring declaration.
			s.declareUntyped(c, from, src)
		}
	}
}

// declareUntyped adds the variables n introduces. Other identifiers in a for
// or when header are expressions, such as the iterated value.
func (s *kotlinScope) declareUntyped(n *sitter.Node, from uint32, src []byte) {
	for c := range n.NamedChildren() {
		switch c.Type() {
		case "variable_declaration":
			s.declare(firstChildOfType(c, "simple_identifier"), kotlinVar{from: from}, src)
		case "multi_variable_declaration":
			s.declareUntyped(c, from, src)
		case "simple_identifier":
			if n.Type() == "catch_block" {
				s.declare(c, kotlinVar{from: from}, src)
			}
		}
	}
}

// declareParameters adds fn's parameters. The grammar puts the modifiers in a
// sibling before the parameter, so vararg, which makes it an array, is read
// from there.
func (s *kotlinScope) declareParameters(fn *sitter.Node, src []byte) {
	params := firstChildOfType(fn, "function_value_parameters")
	if params == nil {
		return
	}
	vararg := false
	for c := range params.NamedChildren() {
		switch c.Type() {
		case "parameter_modifiers":
			vararg = strings.Contains(c.Content(src), "vararg")
		case "parameter":
			var v kotlinVar
			if !vararg {
				v.typ = s.typeOf(c, src)
			}
			s.declare(firstChildOfType(c, "simple_identifier"), v, src)
			vararg = false
		}
	}
}

// declareConstructor adds the primary constructor's val/var properties, and
// keeps all of its parameters for the initializers.
func (s *kotlinScope) declareConstructor(class *sitter.Node, src []byte) {
	pc := firstChildOfType(class, "primary_constructor")
	if pc == nil {
		return
	}
	params := &kotlinScope{parent: s}
	for c := range pc.NamedChildren() {
		if c.Type() != "class_parameter" {
			continue
		}
		id, v := firstChildOfType(c, "simple_identifier"), kotlinVar{typ: s.typeOf(c, src)}
		params.declare(id, v, src)
		if firstChildOfType(c, "binding_pattern_kind") != nil {
			s.declare(id, v, src)
		}
	}
	s.ctorParams = params.vars
}

// typeOf returns the declared type of a parameter, or of an extension
// function's receiver, without package, type arguments and nullable marker. It
// is "" for primitives, function types and type parameters. A type parameter
// names no class, and recording it would make the resolver treat the receiver
// as a type from outside the repository.
//
// It is also "" for a type qualified by its outer class. Methods carry only the
// simple name of their class, so the resolver would bind B.Builder to
// A.Builder when one directory holds both.
func (s *kotlinScope) typeOf(decl *sitter.Node, src []byte) string {
	outer, name := kotlinBareTypeName(decl, src)
	if isKotlinTypeName(outer) {
		return ""
	}
	for ; s != nil; s = s.parent {
		if s.typeParams[name] {
			return ""
		}
	}
	return normalizeKotlinTypeName(name)
}

func kotlinTypeParams(decl *sitter.Node, src []byte) map[string]bool {
	tps := firstChildOfType(decl, "type_parameters")
	if tps == nil {
		return nil
	}
	names := map[string]bool{}
	for tp := range tps.NamedChildren() {
		if id := firstChildOfType(tp, "type_identifier"); id != nil {
			names[id.Content(src)] = true
		}
	}
	return names
}

func kotlinIsInnerClass(class *sitter.Node, src []byte) bool {
	mods := firstChildOfType(class, "modifiers")
	if mods == nil {
		return false
	}
	for c := range mods.NamedChildren() {
		if strings.TrimSpace(c.Content(src)) == "inner" {
			return true
		}
	}
	return false
}
