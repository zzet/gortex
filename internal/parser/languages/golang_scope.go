package languages

import (
	"bytes"
	"sort"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// goScopes tells which variable a name means at a position of one Go file, by
// Go's scope rules: the innermost declaration in effect there, then the
// package variables the file declares.
//
// A function's declarations are read when the first name inside it is looked
// up. A declaration whose type is not inferred is kept too, since it hides the
// variables outside it.
type goScopes struct {
	src []byte
	// pkg holds the types of the file's package variables.
	pkg typeEnv
	// funcs are the file's functions, whose declared results type the
	// variables that take them.
	funcs map[string]*sitter.Node
	// regions are the functions, and the package variable declarations that
	// can hold function literals.
	regions []goScopeRegion
	sorted  bool
}

type goScopeRegion struct {
	node       *sitter.Node
	start, end uint32
	read       bool
	vars       map[string][]goScopedVar
}

// goScopedVar is one declaration in a function: the name means it from `from`
// to `end`, except where a later declaration covers the position too.
type goScopedVar struct {
	typ string // "" when not inferred
	// grpcService is the service the variable is a generated client stub of.
	grpcService string
	from, end   uint32
	block       int
}

func (s *goScopes) addRegion(n *sitter.Node) {
	if n != nil {
		s.regions = append(s.regions, goScopeRegion{node: n, start: n.StartByte(), end: n.EndByte()})
		s.sorted = false
	}
}

// local returns the declaration inside a function that name means at pos.
func (s *goScopes) local(name string, pos uint32) (goScopedVar, bool) {
	if !s.sorted {
		sort.Slice(s.regions, func(i, j int) bool { return s.regions[i].start < s.regions[j].start })
		s.sorted = true
	}
	i := sort.Search(len(s.regions), func(i int) bool { return s.regions[i].start > pos }) - 1
	if i < 0 || pos >= s.regions[i].end {
		return goScopedVar{}, false
	}
	r := &s.regions[i]
	if !r.read {
		r.read = true
		reader := goScopeReader{src: s.src, funcs: s.funcs, vars: map[string][]goScopedVar{}}
		r.node.WithScratch(func() { reader.region(r.node) })
		r.vars = reader.vars
	}
	return goVarInScope(r.vars[name], pos)
}

// goVarInScope returns the innermost of one name's declarations at pos.
func goVarInScope(vars []goScopedVar, pos uint32) (best goScopedVar, found bool) {
	for _, v := range vars {
		if v.from <= pos && pos < v.end && (!found || v.from >= best.from) {
			best, found = v, true
		}
	}
	return best, found
}

// typeAt returns the type of the variable name means at pos, "" when it is not
// known. hidden reports a variable declared in a function, which hides every
// package-level or imported name, whether or not its type is known.
func (s *goScopes) typeAt(name string, pos uint32) (typ string, hidden bool) {
	if v, ok := s.local(name, pos); ok {
		return v.typ, true
	}
	return s.pkg[name], false
}

// goScopeReader collects the declarations of one region.
type goScopeReader struct {
	src    []byte
	funcs  map[string]*sitter.Node
	vars   map[string][]goScopedVar
	blocks int
}

// goScopeBlock is one block of a function; id 0 is the package block.
type goScopeBlock struct {
	id  int
	end uint32
}

func (r *goScopeReader) open(n *sitter.Node) goScopeBlock {
	r.blocks++
	return goScopeBlock{id: r.blocks, end: n.EndByte()}
}

func (r *goScopeReader) declare(name *sitter.Node, v goScopedVar, from uint32, in goScopeBlock) {
	text := name.Content(r.src)
	if in.id == 0 || text == "_" {
		return
	}
	for _, prev := range r.vars[text] {
		if prev.block == in.id {
			return // := assigns to a variable its own block already declares
		}
	}
	v.from, v.end, v.block = from, in.end, in.id
	r.vars[text] = append(r.vars[text], v)
}

func (r *goScopeReader) region(n *sitter.Node) {
	switch n.Type() {
	case "function_declaration", "method_declaration":
		r.function(n)
	default:
		r.statement(n, goScopeBlock{})
	}
}

// function reads a declared function or a function literal. Its receiver,
// parameters and named results share the block of its body.
func (r *goScopeReader) function(n *sitter.Node) {
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	in, from := r.open(n), body.StartByte()
	if recv := n.ChildByFieldName("receiver"); recv != nil {
		_, typ := goReceiver(recv, r.src)
		r.params(recv, stripTypeArgs(typ), from, in)
	}
	r.params(n.ChildByFieldName("parameters"), "", from, in)
	if result := n.ChildByFieldName("result"); result != nil && result.Type() == "parameter_list" {
		r.params(result, "", from, in)
	}
	r.children(body, in)
}

// params declares the names of a parameter list, with typ or, when that is "",
// with the type each declaration gives.
func (r *goScopeReader) params(list *sitter.Node, typ string, from uint32, in goScopeBlock) {
	if list == nil {
		return
	}
	for i, count := 0, int(list.NamedChildCount()); i < count; i++ {
		decl := list.NamedChild(i)
		if decl == nil || decl.Type() != "parameter_declaration" && decl.Type() != "variadic_parameter_declaration" {
			continue
		}
		typeNode := decl.ChildByFieldName("type")
		if typeNode == nil {
			continue
		}
		v := goScopedVar{typ: typ}
		for j, names := 0, int(decl.NamedChildCount()); j < names; j++ {
			name := decl.NamedChild(j)
			if name == nil || name.Type() != "identifier" {
				continue
			}
			if v.typ == "" {
				v.typ = goVarTypeName(typeNode, r.src)
			}
			r.declare(name, v, from, in)
		}
	}
}

func (r *goScopeReader) children(n *sitter.Node, in goScopeBlock) {
	for i, count := 0, int(n.NamedChildCount()); i < count; i++ {
		if c := n.NamedChild(i); c != nil {
			r.statement(c, in)
		}
	}
}

// statement reads n, which runs in block in. Only nodes that can declare a
// name or hold statements are entered, and any other one just for the function
// literals it holds.
func (r *goScopeReader) statement(n *sitter.Node, in goScopeBlock) {
	switch n.Type() {
	case "statement_list", "for_clause", "labeled_statement", "var_declaration", "var_spec_list", "const_declaration", "type_declaration":
		r.children(n, in)
	case "block", "if_statement", "for_statement", "expression_switch_statement", "select_statement",
		"expression_case", "default_case", "communication_case":
		r.children(n, r.open(n))
	case "type_switch_statement":
		r.typeSwitch(n, r.open(n))
	case "short_var_declaration":
		right := n.ChildByFieldName("right")
		r.literals(right)
		r.names(n.ChildByFieldName("left"), "", right, n.EndByte(), in)
	case "var_spec":
		value := n.ChildByFieldName("value")
		r.literals(value)
		if in.id != 0 {
			typ := ""
			if t := n.ChildByFieldName("type"); t != nil {
				typ, value = goVarTypeName(t, r.src), nil
			}
			r.names(n, typ, value, n.EndByte(), in)
		}
	case "const_spec":
		r.names(n, "", nil, n.EndByte(), in)
	case "type_spec", "type_alias":
		if name := n.ChildByFieldName("name"); name != nil {
			r.declare(name, goScopedVar{}, name.StartByte(), in)
		}
	case "range_clause", "receive_statement":
		left, right := n.ChildByFieldName("left"), n.ChildByFieldName("right")
		r.literals(right)
		if left != nil && right != nil && bytes.Contains(r.src[left.EndByte():right.StartByte()], []byte(":=")) {
			r.names(left, "", nil, n.EndByte(), in)
		}
	default:
		r.literals(n)
	}
}

// names declares the identifiers directly in n. Each takes typ or, when that
// is "", the type of its value.
func (r *goScopeReader) names(n *sitter.Node, typ string, values *sitter.Node, from uint32, in goScopeBlock) {
	if n == nil {
		return
	}
	var names []*sitter.Node
	for i, count := 0, int(n.NamedChildCount()); i < count; i++ {
		if c := n.NamedChild(i); c != nil && c.Type() == "identifier" {
			names = append(names, c)
		}
	}
	valueCount := 0
	if values != nil {
		valueCount = int(values.NamedChildCount())
	}
	for i, name := range names {
		v := goScopedVar{typ: typ}
		switch {
		case valueCount == len(names):
			v.typ, v.grpcService = r.valueType(values.NamedChild(i), 0, 1)
		case valueCount == 1:
			v.typ, v.grpcService = r.valueType(values.NamedChild(0), i, len(names))
		}
		r.declare(name, v, from, in)
	}
}

// valueType infers the type of the i-th of the count values an expression
// yields, and the service when it makes a gRPC client stub.
func (r *goScopeReader) valueType(value *sitter.Node, i, count int) (typ, grpcService string) {
	if value == nil {
		return "", ""
	}
	if value.Type() == "call_expression" {
		if fn := value.ChildByFieldName("function"); fn != nil && fn.Type() == "identifier" {
			name := fn.Content(r.src)
			if _, local := goVarInScope(r.vars[name], value.StartByte()); local {
				return "", ""
			}
			if def := r.funcs[name]; def != nil {
				if results := goResultTypes(def, r.src); len(results) == count {
					return results[i], ""
				}
				return "", ""
			}
		}
	}
	if i > 0 {
		return "", ""
	}
	if value.Type() == "type_assertion_expression" {
		return goVarTypeName(value.ChildByFieldName("type"), r.src), ""
	}
	grpcService, _ = goGRPCServiceFromConstructor(value, r.src)
	return inferTypeFromGoExpr(value, r.src), grpcService
}

// goResultTypes returns the type name of each result a function declares. A
// generic function's results can depend on the call, so it has none.
func goResultTypes(def *sitter.Node, src []byte) []string {
	result := def.ChildByFieldName("result")
	if result == nil || def.ChildByFieldName("type_parameters") != nil {
		return nil
	}
	if result.Type() != "parameter_list" {
		return []string{goVarTypeName(result, src)}
	}
	var types []string
	for i, count := 0, int(result.NamedChildCount()); i < count; i++ {
		decl := result.NamedChild(i)
		if decl == nil || decl.Type() != "parameter_declaration" {
			continue
		}
		typ, names := goVarTypeName(decl.ChildByFieldName("type"), src), 0
		for j, children := 0, int(decl.NamedChildCount()); j < children; j++ {
			if c := decl.NamedChild(j); c != nil && c.Type() == "identifier" {
				names++
			}
		}
		for range max(names, 1) {
			types = append(types, typ)
		}
	}
	return types
}

// goVarTypeName returns the name of the type a variable of the written type
// calls methods on: without pointer, package and type arguments, and "" for
// a type without a name or a predeclared one.
func goVarTypeName(n *sitter.Node, src []byte) string {
	for n != nil {
		switch n.Type() {
		case "pointer_type", "parenthesized_type":
			n = firstNonCommentNamedChild(n)
		case "generic_type":
			n = n.ChildByFieldName("type")
		case "qualified_type":
			n = n.ChildByFieldName("name")
		case "type_identifier":
			return normalizeGoTypeName(n.Content(src))
		default:
			return ""
		}
	}
	return ""
}

// typeSwitch reads `switch x := v.(type)`. Each clause declares its own x: of
// the clause's type when it names one, of v's type otherwise.
func (r *goScopeReader) typeSwitch(n *sitter.Node, in goScopeBlock) {
	alias := n.ChildByFieldName("alias")
	for i, count := 0, int(n.NamedChildCount()); i < count; i++ {
		c := n.NamedChild(i)
		if c == nil || alias != nil && c.Equal(alias) {
			continue
		}
		kind := c.Type()
		if kind != "type_case" && kind != "default_case" {
			r.statement(c, in)
			continue
		}
		clause := r.open(c)
		if alias != nil {
			typ := ""
			if kind == "type_case" {
				typ = r.clauseType(c)
			}
			r.names(alias, typ, nil, c.StartByte(), clause)
		}
		r.children(c, clause)
	}
}

// clauseType returns the type a type switch clause names, "" for several.
func (r *goScopeReader) clauseType(clause *sitter.Node) string {
	var typ *sitter.Node
	for i, count := 0, int(clause.ChildCount()); i < count; i++ {
		if clause.FieldNameForChild(i) != "type" {
			continue
		}
		c := clause.Child(i)
		if c == nil || !c.IsNamed() {
			continue
		}
		if typ != nil {
			return ""
		}
		typ = c
	}
	if typ == nil || typ.Content(r.src) == "nil" {
		return ""
	}
	return goVarTypeName(typ, r.src)
}

// literals reads the function literals inside n.
func (r *goScopeReader) literals(n *sitter.Node) {
	if n == nil || !bytes.Contains(r.src[n.StartByte():n.EndByte()], []byte("func")) {
		return
	}
	r.findLiterals(n)
}

func (r *goScopeReader) findLiterals(n *sitter.Node) {
	if n.Type() == "func_literal" {
		r.function(n)
		return
	}
	for i, count := 0, int(n.NamedChildCount()); i < count; i++ {
		if c := n.NamedChild(i); c != nil {
			r.findLiterals(c)
		}
	}
}
