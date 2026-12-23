package languages

import (
	"strconv"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// C/C++ function-pointer dispatch binding. A command-table / ops-struct /
// vtable pattern registers concrete functions into a struct's
// function-pointer fields (`static struct cmd cmds[] = {{"add", cmd_add}}`)
// and dispatches them indirectly (`cmds[i].fn(argc, argv)`). The static
// call graph cannot connect the dispatch to the concrete function because
// the field holds a runtime pointer. This pass records the (struct, field)
// registrations and the dispatch sites; the resolver pairs them by slot and
// fans out a call edge to every registered function.

// fnPtrDispatchViaTag marks a dispatch placeholder; fnPtrRegViaTag marks a
// registration carrier. Both must match the resolver's constants.
const (
	fnPtrDispatchViaTag = "fn-pointer-dispatch"
	fnPtrRegViaTag      = "fn-pointer-reg"
)

// captureCFnPointerDispatch runs the extractor passes for the C/C++
// function-pointer dispatch synthesizer. Shared by the C and C++ extractors.
//
// memberCallsAreIndirect says that every member call in the language goes
// through a function pointer. That is so in C, which has no methods, and lets
// the passes work with a struct whose body is in a header: the slot follows
// from the receiver's type and the member name alone. In C++ the same call may
// be an ordinary method call, so a slot needs the struct's body in this file
// and a receiver spelled `struct X`.
func captureCFnPointerDispatch(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte, memberCallsAreIndirect bool) {
	if root == nil || result == nil {
		return
	}
	// Pass 1: struct bodies, typedefs and variable types.
	var types *cStructTypes
	root.WithScratch(func() { types = cCollectStructTypes(root, src, memberCallsAreIndirect) })
	if !types.hasSites || (len(types.fields) == 0 && !types.openStructs) {
		return
	}
	if types.openStructs {
		types.functions = cFunctionNames(result)
	}
	// Pass 2: registrations (initializers + assignments) and dispatch sites.
	root.WithScratch(func() { cEmitFnPointerSites(result, root, filePath, src, types) })
}

// cStructTypes is what the passes know about the struct types of one file.
type cStructTypes struct {
	fields  map[string]*structFields // struct type → fields, for bodies in this file
	aliases map[string]string        // typedef name → tag of the struct it names
	vars    cVarTypes
	// openStructs allows slots on a struct whose body is not in this file, or
	// whose field has a type this file doesn't declare.
	openStructs bool
	functions   map[string]bool // functions this file defines or declares
	// hasSites reports a member call, a field assignment or a braced
	// initializer: without one of them there is nothing to emit.
	hasSites bool
}

// structFields holds a struct's ordered field names and its fn-pointer set.
type structFields struct {
	order []string
	fnptr map[string]bool
}

// isFnPtr reports whether field of struct type st is declared as a function
// pointer in this file.
func (t *cStructTypes) isFnPtr(st, field string) bool {
	sf := t.fields[st]
	return sf != nil && sf.fnptr[field]
}

// cFunctionNames collects the functions a file defines or declares.
func cFunctionNames(result *parser.ExtractionResult) map[string]bool {
	out := map[string]bool{}
	for _, n := range result.Nodes {
		if n.Kind == graph.KindFunction {
			out[n.Name] = true
		}
	}
	return out
}

// cStructBody is a struct body whose fields wait for the file's typedefs.
type cStructBody struct {
	name   string
	fields []cStructField
}

type cStructField struct {
	name     string
	typeName string // type_identifier of the field, or ""
	fnptr    bool   // declared inline as a function pointer
}

// cCollectStructTypes gathers, in one walk, the function-pointer typedefs, the
// struct bodies, the typedef names of structs and the type of each variable.
func cCollectStructTypes(root *sitter.Node, src []byte, openStructs bool) *cStructTypes {
	types := &cStructTypes{
		fields:      map[string]*structFields{},
		aliases:     map[string]string{},
		vars:        cVarTypes{file: map[string]string{}, funcs: map[uint32]map[string]string{}},
		openStructs: openStructs,
	}
	fnTypedefs := map[string]bool{}
	var bodies []cStructBody

	cWalkFunctions(root, nil, func(n, fn *sitter.Node) {
		switch n.Type() {
		case "type_definition":
			if name := cFnPtrTypedefName(n, src); name != "" {
				fnTypedefs[name] = true
			}
			if openStructs {
				if name, tag := cStructAlias(n, src); name != "" {
					types.aliases[name] = tag
				}
			}
		case "struct_specifier", "union_specifier":
			if body, ok := cStructBodyOf(n, src, openStructs); ok {
				bodies = append(bodies, body)
			}
		case "declaration", "parameter_declaration", "field_declaration":
			types.vars.record(n, fn, src, openStructs)
		case "initializer_list":
			types.hasSites = true
		case "assignment_expression":
			if left := n.ChildByFieldName("left"); left != nil && left.Type() == "field_expression" {
				types.hasSites = true
			}
		case "call_expression":
			if callee := n.ChildByFieldName("function"); callee != nil && callee.Type() == "field_expression" {
				types.hasSites = true
			}
		}
	})

	for _, body := range bodies {
		sf := &structFields{fnptr: map[string]bool{}}
		for _, f := range body.fields {
			sf.order = append(sf.order, f.name)
			if f.fnptr || fnTypedefs[f.typeName] {
				sf.fnptr[f.name] = true
			}
		}
		if len(sf.fnptr) > 0 || openStructs {
			types.fields[types.tagOf(body.name)] = sf
		}
	}
	return types
}

// tagOf returns the struct tag a typedef name stands for, or name itself.
func (t *cStructTypes) tagOf(name string) string {
	if tag := t.aliases[name]; tag != "" {
		return tag
	}
	return name
}

// cFnPtrTypedefName returns NAME of `typedef RET (*NAME)(...)`, or "".
func cFnPtrTypedefName(def *sitter.Node, src []byte) string {
	decl := def.ChildByFieldName("declarator")
	if !cIsFnPtrDeclarator(decl) {
		return ""
	}
	return cTypeIdentifierIn(decl.ChildByFieldName("declarator"), src)
}

// cStructAlias returns NAME and TAG of `typedef struct TAG {...} NAME` or
// `typedef struct TAG NAME`, so both spellings can share one slot. An untagged
// struct has only the typedef name, which is then its type name.
func cStructAlias(def *sitter.Node, src []byte) (name, tag string) {
	t := def.ChildByFieldName("type")
	if t == nil || (t.Type() != "struct_specifier" && t.Type() != "union_specifier") {
		return "", ""
	}
	tagNode := t.ChildByFieldName("name")
	if tagNode == nil {
		return "", ""
	}
	return cTypedefName(def, src), tagNode.Content(src)
}

// cTypedefName returns NAME of `typedef TYPE NAME`, or "" when the first
// declarator is a pointer, array or function type.
func cTypedefName(def *sitter.Node, src []byte) string {
	if d := def.ChildByFieldName("declarator"); d != nil && d.Type() == "type_identifier" {
		return d.Content(src)
	}
	return ""
}

// cStructBodyOf reads the fields of a struct or union with a body. An untagged
// one is named by its typedef when typedefNames is set.
func cStructBodyOf(n *sitter.Node, src []byte, typedefNames bool) (cStructBody, bool) {
	body := n.ChildByFieldName("body")
	if body == nil {
		return cStructBody{}, false
	}
	out := cStructBody{}
	if nameNode := n.ChildByFieldName("name"); nameNode != nil {
		out.name = nameNode.Content(src)
	} else if def := n.Parent(); typedefNames && def != nil && def.Type() == "type_definition" {
		out.name = cTypedefName(def, src)
	}
	if out.name == "" {
		return cStructBody{}, false
	}
	for i, _nc := 0, int(body.NamedChildCount()); i < _nc; i++ {
		fd := body.NamedChild(i)
		if fd == nil || fd.Type() != "field_declaration" {
			continue
		}
		name := cFieldName(fd, src)
		if name == "" {
			continue
		}
		f := cStructField{name: name}
		if cIsFnPtrDeclarator(fd.ChildByFieldName("declarator")) {
			f.fnptr = true
		} else if t := fd.ChildByFieldName("type"); t != nil && t.Type() == "type_identifier" {
			f.typeName = t.Content(src)
		}
		out.fields = append(out.fields, f)
	}
	return out, true
}

// cIsFnPtrDeclarator reports whether decl is `(*f)(...)`. Without the
// parentheses it is `f(...)`, the declaration of a C++ method.
func cIsFnPtrDeclarator(decl *sitter.Node) bool {
	if decl == nil || decl.Type() != "function_declarator" {
		return false
	}
	inner := decl.ChildByFieldName("declarator")
	return inner != nil && inner.Type() == "parenthesized_declarator"
}

// cVarTypes holds the struct type of the variables a file declares
// (`struct cmd cmds[]`, `struct cmd *c`, and in C also `cmd_t *c`). A name
// declared in a function hides the file-scope one there, also when it has no
// struct type or two different ones, which is recorded as "".
type cVarTypes struct {
	file  map[string]string
	funcs map[uint32]map[string]string // by start byte of the function
}

// record stores the variables of a declaration, parameter or field node that
// is inside the function fn, or at file scope when fn is nil.
func (v *cVarTypes) record(n, fn *sitter.Node, src []byte, typedefNames bool) {
	st := cStructTypeOf(n, src, typedefNames)
	if fn == nil && st == "" {
		return
	}
	for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
		c := n.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "init_declarator", "array_declarator", "pointer_declarator", "identifier":
		default:
			continue
		}
		name := cDeclName(c, src)
		if name == "" {
			continue
		}
		if fn == nil {
			v.file[name] = st
			continue
		}
		vars := v.funcs[fn.StartByte()]
		if vars == nil {
			vars = map[string]string{}
			v.funcs[fn.StartByte()] = vars
		}
		if prev, ok := vars[name]; ok && prev != st {
			vars[name] = ""
		} else {
			vars[name] = st
		}
	}
}

// typeOf returns the struct type of the variable name inside the function fn,
// or "".
func (v *cVarTypes) typeOf(name string, fn *sitter.Node) string {
	if fn != nil {
		if st, ok := v.funcs[fn.StartByte()][name]; ok {
			return st
		}
	}
	return v.file[name]
}

// cEmitFnPointerSites records the concrete functions bound to (struct, field)
// slots, from struct initializers and `x.field = fn` assignments, and stamps a
// placeholder per indirect dispatch through a slot.
func cEmitFnPointerSites(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte, types *cStructTypes) {
	funcRanges := buildFuncRanges(result)
	seen := map[string]bool{}
	var dispatches []*graph.Edge
	cWalkFunctions(root, nil, func(n, fn *sitter.Node) {
		switch n.Type() {
		case "declaration":
			cEmitDeclInits(result, filePath, src, types, n)
		case "assignment_expression":
			cEmitFieldAssignment(result, filePath, src, types, n, fn)
		case "call_expression":
			callee := n.ChildByFieldName("function")
			if callee == nil || callee.Type() != "field_expression" {
				return
			}
			st, field := cFieldExprSlot(callee, src, types, fn)
			if st == "" || field == "" {
				return
			}
			line := int(n.StartPoint().Row) + 1
			from := findEnclosingFunc(funcRanges, line)
			if from == "" {
				return
			}
			k := from + "\x00" + st + "\x00" + field + "\x00" + strconv.Itoa(line)
			if seen[k] {
				return
			}
			seen[k] = true
			dispatches = append(dispatches, &graph.Edge{
				From: from, To: "unresolved::*." + field, Kind: graph.EdgeCalls,
				FilePath: filePath, Line: line,
				Meta: map[string]any{"via": fnPtrDispatchViaTag, "fnptr_struct": st, "fnptr_field": field},
			})
		}
	})
	result.Edges = append(result.Edges, dispatches...)
}

// cEmitDeclInits emits the registrations of a declaration's braced
// initializers.
func cEmitDeclInits(result *parser.ExtractionResult, filePath string, src []byte, types *cStructTypes, decl *sitter.Node) {
	st := types.tagOf(cStructTypeOf(decl, src, types.openStructs))
	if st == "" || (types.fields[st] == nil && !types.openStructs) {
		return
	}
	for i, _nc := 0, int(decl.NamedChildCount()); i < _nc; i++ {
		id := decl.NamedChild(i)
		if id == nil || id.Type() != "init_declarator" {
			continue
		}
		val := id.ChildByFieldName("value")
		if val == nil || val.Type() != "initializer_list" {
			continue
		}
		declTy := id.ChildByFieldName("declarator")
		if declTy == nil || declTy.Type() != "array_declarator" {
			cEmitStructInit(result, filePath, src, st, types, val)
			continue
		}
		// Array of structs: each element is a struct initializer.
		for j, _nc := 0, int(val.NamedChildCount()); j < _nc; j++ {
			if el := val.NamedChild(j); el != nil && el.Type() == "initializer_list" {
				cEmitStructInit(result, filePath, src, st, types, el)
			}
		}
	}
}

// cEmitStructInit emits registrations for one struct initializer, mapping
// positional values by field order and designated values by field name. Field
// order needs the struct's body, so without it only designated values count.
func cEmitStructInit(result *parser.ExtractionResult, filePath string, src []byte, st string, types *cStructTypes, init *sitter.Node) {
	sf := types.fields[st]
	pos := 0
	for i, _nc := 0, int(init.NamedChildCount()); i < _nc; i++ {
		el := init.NamedChild(i)
		if el == nil {
			continue
		}
		if el.Type() == "initializer_pair" {
			field := cDesignatorField(el, src)
			val := el.ChildByFieldName("value")
			if types.registers(st, field, val, src) {
				cEmitReg(result, filePath, src, st, field, val, init)
			}
			continue
		}
		// Positional element → the field at this position.
		if sf != nil && pos < len(sf.order) {
			field := sf.order[pos]
			if types.registers(st, field, el, src) {
				cEmitReg(result, filePath, src, st, field, el, init)
			}
		}
		pos++
	}
}

// registers reports whether giving field of struct type st the value val binds
// a function. When this file doesn't show that field is a function pointer,
// val has to name a function of this file.
func (t *cStructTypes) registers(st, field string, val *sitter.Node, src []byte) bool {
	if field == "" {
		return false
	}
	return t.isFnPtr(st, field) || (t.openStructs && t.functions[cFnValueName(val, src)])
}

// cEmitFieldAssignment handles `recv.field = fn` / `recv->field = fn` and
// the field-copy `a.field = b.field`.
func cEmitFieldAssignment(result *parser.ExtractionResult, filePath string, src []byte, types *cStructTypes, assign, fn *sitter.Node) {
	left := assign.ChildByFieldName("left")
	right := assign.ChildByFieldName("right")
	if left == nil || right == nil || left.Type() != "field_expression" {
		return
	}
	st, field := cFieldExprSlot(left, src, types, fn)
	if st == "" || field == "" {
		return
	}
	if right.Type() == "field_expression" {
		// Field copy: a.field ← b.field.
		// The copied field must be a known function pointer on one side.
		fromSt, fromField := cFieldExprSlot(right, src, types, fn)
		if fromSt == "" || fromField == "" || (!types.isFnPtr(st, field) && !types.isFnPtr(fromSt, fromField)) {
			return
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath, To: "unresolved::*." + fromField, Kind: graph.EdgeReferences,
			FilePath: filePath, Line: int(assign.StartPoint().Row) + 1,
			Meta: map[string]any{
				"via": fnPtrRegViaTag, "fnptr_struct": st, "fnptr_field": field,
				"fnptr_copy_struct": fromSt, "fnptr_copy_field": fromField,
			},
		})
		return
	}
	if types.registers(st, field, right, src) {
		cEmitReg(result, filePath, src, st, field, right, assign)
	}
}

// cEmitReg emits a registration carrier edge for a concrete function value
// bound to a (struct, field) slot.
func cEmitReg(result *parser.ExtractionResult, filePath string, src []byte, st, field string, val, site *sitter.Node) {
	fn := cFnValueName(val, src)
	if fn == "" {
		return
	}
	result.Edges = append(result.Edges, &graph.Edge{
		From: filePath, To: "unresolved::*." + fn, Kind: graph.EdgeReferences,
		FilePath: filePath, Line: int(site.StartPoint().Row) + 1,
		Meta: map[string]any{"via": fnPtrRegViaTag, "fnptr_struct": st, "fnptr_field": field, "fnptr_fn": fn},
	})
}

// cFieldExprSlot resolves a field_expression (`recv.field` / `recv->field` /
// `table[i].field`) to a (struct type, field) slot when field is a known
// fn-pointer field of recv's struct type. fn is the enclosing function. With
// openStructs any other field is a slot too, but only for a receiver that is
// itself a variable: the type of `a->b` in `a->b->field` is not known.
func cFieldExprSlot(fe *sitter.Node, src []byte, types *cStructTypes, fn *sitter.Node) (string, string) {
	fieldNode := fe.ChildByFieldName("field")
	if fieldNode == nil {
		return "", ""
	}
	field := fieldNode.Content(src)
	recv := fe.ChildByFieldName("argument")
	base := cBaseVar(recv, src)
	if base == "" {
		return "", ""
	}
	st := types.tagOf(types.vars.typeOf(base, fn))
	if st == "" {
		return "", ""
	}
	if types.isFnPtr(st, field) || (types.openStructs && !cHasFieldAccess(recv)) {
		return st, field
	}
	return "", ""
}

// cHasFieldAccess reports whether a receiver that cBaseVar unwraps reads a
// field on the way to its base variable.
func cHasFieldAccess(recv *sitter.Node) bool {
	for recv != nil {
		switch recv.Type() {
		case "field_expression":
			return true
		case "subscript_expression":
			recv = recv.ChildByFieldName("argument")
		case "parenthesized_expression", "pointer_expression":
			recv = recv.NamedChild(0)
		default:
			return false
		}
	}
	return false
}

// cBaseVar returns the base variable name of a receiver expression:
// `cmds` for `cmds[i]`, `c` for `c`, unwrapping `(*c)` and subscripts.
func cBaseVar(recv *sitter.Node, src []byte) string {
	for recv != nil {
		switch recv.Type() {
		case "identifier":
			return recv.Content(src)
		case "subscript_expression":
			arg := recv.ChildByFieldName("argument")
			if arg == nil && recv.NamedChildCount() > 0 {
				arg = recv.NamedChild(0)
			}
			recv = arg
		case "parenthesized_expression", "pointer_expression":
			if recv.NamedChildCount() == 0 {
				return ""
			}
			recv = recv.NamedChild(0)
		case "field_expression":
			recv = recv.ChildByFieldName("argument")
		default:
			return ""
		}
	}
	return ""
}

// cFnValueName returns the function name of a value identifier (`cmd_add`),
// unwrapping a leading `&`.
func cFnValueName(val *sitter.Node, src []byte) string {
	if val == nil {
		return ""
	}
	if val.Type() == "pointer_expression" && val.NamedChildCount() > 0 {
		val = val.NamedChild(0)
	}
	if val.Type() == "identifier" {
		return val.Content(src)
	}
	return ""
}

// cDesignatorField returns the field name of an `initializer_pair`'s
// `.field =` designator.
func cDesignatorField(pair *sitter.Node, src []byte) string {
	for i, _nc := 0, int(pair.NamedChildCount()); i < _nc; i++ {
		d := pair.NamedChild(i)
		if d != nil && d.Type() == "field_designator" && d.NamedChildCount() > 0 {
			return d.NamedChild(0).Content(src)
		}
	}
	return ""
}

// cStructTypeOf returns the type name declared by a declaration / parameter /
// field node: X for `struct X`, and with typedefNames also T for `T x`.
// Otherwise "".
func cStructTypeOf(n *sitter.Node, src []byte, typedefNames bool) string {
	t := n.ChildByFieldName("type")
	if t == nil {
		for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
			if c := n.NamedChild(i); c != nil && (c.Type() == "struct_specifier" || c.Type() == "union_specifier") {
				t = c
				break
			}
		}
	}
	if t == nil {
		return ""
	}
	if t.Type() == "struct_specifier" || t.Type() == "union_specifier" {
		if nm := t.ChildByFieldName("name"); nm != nil {
			return nm.Content(src)
		}
	}
	if typedefNames && t.Type() == "type_identifier" {
		return t.Content(src)
	}
	return ""
}

// cFieldName returns the declared field name of a field_declaration.
func cFieldName(fd *sitter.Node, src []byte) string {
	d := fd.ChildByFieldName("declarator")
	if d == nil {
		return ""
	}
	return cDeclName(d, src)
}

// cDeclName walks a declarator chain to its innermost identifier name.
func cDeclName(decl *sitter.Node, src []byte) string {
	for decl != nil {
		switch decl.Type() {
		case "identifier", "field_identifier":
			return decl.Content(src)
		case "function_declarator", "array_declarator", "pointer_declarator", "init_declarator":
			decl = decl.ChildByFieldName("declarator")
		case "parenthesized_declarator":
			if decl.NamedChildCount() == 0 {
				return ""
			}
			decl = decl.NamedChild(0)
		default:
			return ""
		}
	}
	return ""
}

// cTypeIdentifierIn returns the first type_identifier descendant of n.
func cTypeIdentifierIn(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	if n.Type() == "type_identifier" {
		return n.Content(src)
	}
	for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
		if x := cTypeIdentifierIn(n.NamedChild(i), src); x != "" {
			return x
		}
	}
	return ""
}

// cWalkFunctions visits n and all its named descendants, passing along the
// function_definition each one is in, or nil at file scope.
func cWalkFunctions(n, fn *sitter.Node, visit func(n, fn *sitter.Node)) {
	if n == nil {
		return
	}
	if n.Type() == "function_definition" {
		fn = n
	}
	visit(n, fn)
	for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
		cWalkFunctions(n.NamedChild(i), fn, visit)
	}
}
