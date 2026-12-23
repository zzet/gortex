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
// be an ordinary method call, so a slot needs the struct's body in this file.
func captureCFnPointerDispatch(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte, memberCallsAreIndirect bool) {
	if root == nil || result == nil {
		return
	}
	// Pass 1: fn-pointer typedefs.
	var typedefs map[string]bool
	root.WithScratch(func() { typedefs = cFnPtrTypedefs(root, src) })
	// Pass 2: struct fn-pointer fields (ordered fields + fn-ptr set).
	types := &cStructTypes{openStructs: memberCallsAreIndirect}
	root.WithScratch(func() { types.aliases = cStructAliases(root, src) })
	root.WithScratch(func() { types.fields = cStructFnPtrFields(root, src, typedefs) })
	if len(types.fields) == 0 && !types.openStructs {
		return
	}
	if types.openStructs {
		types.functions = cFunctionNames(result)
	}
	// Variable → struct type, for dispatch receiver inference.
	root.WithScratch(func() { types.vars = cVarStructTypes(root, src, types.aliases) })

	// Pass 3: registrations (initializers + assignments).
	root.WithScratch(func() {
		cEmitRegistrations(result, root, filePath, src, types)
	})
	// Pass 4: dispatch sites.
	root.WithScratch(func() {
		cEmitDispatch(result, root, filePath, src, types)
	})
}

// cStructTypes is what the passes know about the struct types of one file.
type cStructTypes struct {
	fields  map[string]*structFields // struct type → fields, for bodies in this file
	aliases map[string]string        // typedef name → tag of the struct it names
	vars    *cVarTypes
	// openStructs allows slots on a struct whose body is not in this file.
	openStructs bool
	functions   map[string]bool // functions this file defines or declares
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

// cStructAliases maps the name of `typedef struct TAG {...} NAME` or
// `typedef struct TAG NAME` to TAG, so both spellings share one slot. An
// untagged struct has only the typedef name, which is then its type name.
func cStructAliases(root *sitter.Node, src []byte) map[string]string {
	out := map[string]string{}
	cFnPtrWalk(root, func(n *sitter.Node) {
		if n.Type() != "type_definition" {
			return
		}
		t := n.ChildByFieldName("type")
		if t == nil || (t.Type() != "struct_specifier" && t.Type() != "union_specifier") {
			return
		}
		if tag := t.ChildByFieldName("name"); tag != nil {
			if name := cTypedefName(n, src); name != "" {
				out[name] = tag.Content(src)
			}
		}
	})
	return out
}

// cTypedefName returns NAME of `typedef TYPE NAME`, or "" when the first
// declarator is a pointer, array or function type.
func cTypedefName(def *sitter.Node, src []byte) string {
	if d := def.ChildByFieldName("declarator"); d != nil && d.Type() == "type_identifier" {
		return d.Content(src)
	}
	return ""
}

// structFields holds a struct's ordered field names and its fn-pointer set.
type structFields struct {
	order []string
	fnptr map[string]bool
}

// cFnPtrTypedefs collects the names of `typedef RET (*NAME)(...)` fn-pointer
// typedefs.
func cFnPtrTypedefs(root *sitter.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	cFnPtrWalk(root, func(n *sitter.Node) {
		if n.Type() != "type_definition" {
			return
		}
		decl := n.ChildByFieldName("declarator")
		if decl == nil || decl.Type() != "function_declarator" {
			return
		}
		inner := decl.ChildByFieldName("declarator")
		if inner == nil || inner.Type() != "parenthesized_declarator" {
			return
		}
		if name := cTypeIdentifierIn(inner, src); name != "" {
			out[name] = true
		}
	})
	return out
}

// cStructFnPtrFields maps a struct type name to its ordered fields and the
// subset that are function pointers.
func cStructFnPtrFields(root *sitter.Node, src []byte, typedefs map[string]bool) map[string]*structFields {
	out := map[string]*structFields{}
	cFnPtrWalk(root, func(n *sitter.Node) {
		if n.Type() != "struct_specifier" && n.Type() != "union_specifier" {
			return
		}
		nameNode := n.ChildByFieldName("name")
		body := n.ChildByFieldName("body")
		if body == nil {
			return
		}
		structName := ""
		if nameNode != nil {
			structName = nameNode.Content(src)
		} else if def := n.Parent(); def != nil && def.Type() == "type_definition" {
			structName = cTypedefName(def, src)
		}
		if structName == "" {
			return
		}
		sf := &structFields{fnptr: map[string]bool{}}
		for i, _nc := 0, int(body.NamedChildCount()); i < _nc; i++ {
			fd := body.NamedChild(i)
			if fd == nil || fd.Type() != "field_declaration" {
				continue
			}
			name := cFieldName(fd, src)
			if name == "" {
				continue
			}
			sf.order = append(sf.order, name)
			if cFieldIsFnPtr(fd, src, typedefs) {
				sf.fnptr[name] = true
			}
		}
		if len(sf.fnptr) > 0 {
			out[structName] = sf
		}
	})
	return out
}

// cVarTypes holds the struct type of the variables a file declares. A name
// declared in a function hides the file-scope one there, also when it has no
// struct type or two different ones, which is recorded as "".
type cVarTypes struct {
	file  map[string]string
	funcs map[uint32]map[string]string // by start byte of the function
}

// typeOf returns the struct type of the variable name at node, or "".
func (v *cVarTypes) typeOf(name string, at *sitter.Node) string {
	if fn := cEnclosingFunction(at); fn != nil {
		if st, ok := v.funcs[fn.StartByte()][name]; ok {
			return st
		}
	}
	return v.file[name]
}

func cEnclosingFunction(n *sitter.Node) *sitter.Node {
	for ; n != nil; n = n.Parent() {
		if n.Type() == "function_definition" {
			return n
		}
	}
	return nil
}

// cVarStructTypes records the struct type of each variable from declarations
// and parameters (`struct cmd cmds[]`, `struct cmd *c`, `cmd_t *c`).
func cVarStructTypes(root *sitter.Node, src []byte, aliases map[string]string) *cVarTypes {
	out := &cVarTypes{file: map[string]string{}, funcs: map[uint32]map[string]string{}}
	cFnPtrWalk(root, func(n *sitter.Node) {
		switch n.Type() {
		case "declaration", "parameter_declaration", "field_declaration":
		default:
			return
		}
		st := cStructTypeOf(n, src, aliases)
		fn := cEnclosingFunction(n)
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
				name := cDeclName(c, src)
				if name == "" {
					continue
				}
				if fn == nil {
					out.file[name] = st
					continue
				}
				vars := out.funcs[fn.StartByte()]
				if vars == nil {
					vars = map[string]string{}
					out.funcs[fn.StartByte()] = vars
				}
				if prev, ok := vars[name]; ok && prev != st {
					vars[name] = ""
				} else {
					vars[name] = st
				}
			}
		}
	})
	return out
}

// cEmitRegistrations records concrete functions bound to (struct, field)
// slots, from struct initializers and `x.field = fn` assignments.
func cEmitRegistrations(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte, types *cStructTypes) {
	cFnPtrWalk(root, func(n *sitter.Node) {
		switch n.Type() {
		case "declaration":
			st := cStructTypeOf(n, src, types.aliases)
			sf := types.fields[st]
			if st == "" || (sf == nil && !types.openStructs) {
				return
			}
			for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
				id := n.NamedChild(i)
				if id == nil || id.Type() != "init_declarator" {
					continue
				}
				val := id.ChildByFieldName("value")
				if val == nil || val.Type() != "initializer_list" {
					continue
				}
				declTy := id.ChildByFieldName("declarator")
				if declTy != nil && declTy.Type() == "array_declarator" {
					// Array of structs: each element is a struct initializer.
					for j, _nc := 0, int(val.NamedChildCount()); j < _nc; j++ {
						if el := val.NamedChild(j); el != nil && el.Type() == "initializer_list" {
							cEmitStructInit(result, filePath, src, st, types, el)
						}
					}
				} else {
					cEmitStructInit(result, filePath, src, st, types, val)
				}
			}
		case "assignment_expression":
			cEmitFieldAssignment(result, filePath, src, types, n)
		}
	})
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
			if sf.fnptr[field] {
				cEmitReg(result, filePath, src, st, field, el, init)
			}
		}
		pos++
	}
}

// registers reports whether giving field of struct type st the value val binds
// a function. Without the struct's body the field's type is unknown, so val has
// to name a function of this file.
func (t *cStructTypes) registers(st, field string, val *sitter.Node, src []byte) bool {
	if field == "" {
		return false
	}
	if sf := t.fields[st]; sf != nil {
		return sf.fnptr[field]
	}
	return t.openStructs && t.functions[cFnValueName(val, src)]
}

// cEmitFieldAssignment handles `recv.field = fn` / `recv->field = fn` and
// the field-copy `a.field = b.field`.
func cEmitFieldAssignment(result *parser.ExtractionResult, filePath string, src []byte, types *cStructTypes, assign *sitter.Node) {
	left := assign.ChildByFieldName("left")
	right := assign.ChildByFieldName("right")
	if left == nil || right == nil || left.Type() != "field_expression" {
		return
	}
	st, field := cFieldExprSlot(left, src, types)
	if st == "" || field == "" {
		return
	}
	if right.Type() == "field_expression" {
		// Field copy: a.field ← b.field.
		// The copied field must be a known function pointer on one side.
		fromSt, fromField := cFieldExprSlot(right, src, types)
		if fromSt == "" || fromField == "" || (types.fields[st] == nil && types.fields[fromSt] == nil) {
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

// cEmitDispatch stamps a placeholder per indirect dispatch through a known
// fn-pointer field.
func cEmitDispatch(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte, types *cStructTypes) {
	funcRanges := buildFuncRanges(result)
	seen := map[string]bool{}
	cFnPtrWalk(root, func(call *sitter.Node) {
		if call.Type() != "call_expression" {
			return
		}
		fn := call.ChildByFieldName("function")
		if fn == nil || fn.Type() != "field_expression" {
			return
		}
		st, field := cFieldExprSlot(fn, src, types)
		if st == "" || field == "" {
			return
		}
		line := int(call.StartPoint().Row) + 1
		from := findEnclosingFunc(funcRanges, line)
		if from == "" {
			return
		}
		k := from + "\x00" + st + "\x00" + field + "\x00" + strconv.Itoa(line)
		if seen[k] {
			return
		}
		seen[k] = true
		result.Edges = append(result.Edges, &graph.Edge{
			From: from, To: "unresolved::*." + field, Kind: graph.EdgeCalls,
			FilePath: filePath, Line: line,
			Meta: map[string]any{"via": fnPtrDispatchViaTag, "fnptr_struct": st, "fnptr_field": field},
		})
	})
}

// cFieldExprSlot resolves a field_expression (`recv.field` / `recv->field` /
// `table[i].field`) to a (struct type, field) slot when field is a known
// fn-pointer field of recv's struct type. With openStructs a struct whose body
// is not in this file has every field as a slot, but only for a receiver that
// is itself a variable: the type of `a->b` in `a->b->field` is not known.
func cFieldExprSlot(fe *sitter.Node, src []byte, types *cStructTypes) (string, string) {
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
	st := types.vars.typeOf(base, fe)
	if st == "" {
		return "", ""
	}
	if sf := types.fields[st]; sf != nil {
		if !sf.fnptr[field] {
			return "", ""
		}
		return st, field
	}
	if !types.openStructs || cHasFieldAccess(recv) {
		return "", ""
	}
	return st, field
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
// field node: X for `struct X`, and for a typedef name the tag it stands for
// or, when this file doesn't show one, the name itself. Otherwise "".
func cStructTypeOf(n *sitter.Node, src []byte, aliases map[string]string) string {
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
	if t.Type() == "type_identifier" {
		name := t.Content(src)
		if tag := aliases[name]; tag != "" {
			return tag
		}
		return name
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

// cFieldIsFnPtr reports whether a field_declaration declares a function
// pointer — inline `RET (*f)(...)` or a fn-pointer typedef'd type.
func cFieldIsFnPtr(fd *sitter.Node, src []byte, typedefs map[string]bool) bool {
	if d := fd.ChildByFieldName("declarator"); d != nil && d.Type() == "function_declarator" {
		return true
	}
	if t := fd.ChildByFieldName("type"); t != nil && t.Type() == "type_identifier" && typedefs[t.Content(src)] {
		return true
	}
	return false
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

// cFnPtrWalk visits n and all its named descendants.
func cFnPtrWalk(n *sitter.Node, fn func(*sitter.Node)) {
	if n == nil {
		return
	}
	fn(n)
	for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
		cFnPtrWalk(n.NamedChild(i), fn)
	}
}
