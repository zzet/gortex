package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// The declared type of the object that a C++ member call is made on. It is read from the
// declarations of the file alone: a variable or parameter has its type on the call itself, a
// member is named there with the class that has it, because that is often in another file.

// cppDeclared is the declared type of a name, or no type if it isn't known, as for most of auto.
type cppDeclared struct {
	dot, arrow string // the class that name.m() and name->m() look in
	start, end uint32 // where the name means this
}

// cppVariables are the variables and parameters of a file by their name. The data members of the
// classes in it are there too, as `Rep/block`.
type cppVariables map[string][]cppDeclared

// at returns what name means at pos: the innermost declaration of it there.
func (v cppVariables) at(name string, pos uint32) (cppDeclared, bool) {
	var found cppDeclared
	ok := false
	for _, d := range v[name] {
		if d.start <= pos && pos < d.end && (!ok || d.start >= found.start) {
			found, ok = d, true
		}
	}
	return found, ok
}

func collectCppVariables(root *sitter.Node, src []byte) cppVariables {
	found := cppVariables{}
	var walk func(n *sitter.Node, end uint32, inFunction bool)
	walk = func(n *sitter.Node, end uint32, inFunction bool) {
		declare := func(declarators ...*sitter.Node) {
			cppDeclare(n, declarators, src, inFunction, func(name string, d cppDeclared) {
				d.start, d.end = n.StartByte(), end
				found[name] = append(found[name], d)
			})
		}
		switch n.Type() {
		case "class_specifier", "struct_specifier":
			// Also struct Table::Rep { ... }, which has no node of its own.
			if name := n.ChildByFieldName("name"); name != nil {
				cppMembers(n, src, func(member string, d cppDeclared) {
					d.end = root.EndByte()
					key := lastCppSegment(cppClassName(name.Content(src))) + "/" + member
					found[key] = append(found[key], d)
				})
			}
		case "function_definition", "lambda_expression", "compound_statement":
			end, inFunction = n.EndByte(), true
		case "for_range_loop":
			end = n.EndByte()
			declare(n.ChildByFieldName("declarator"))
		case "for_statement", "if_statement", "while_statement", "switch_statement", "catch_clause":
			end = n.EndByte()
		case "declaration":
			declare(cppDeclarators(n)...)
			end = n.EndByte() // of the parameters of a prototype
		case "parameter_declaration", "optional_parameter_declaration":
			declare(n.ChildByFieldName("declarator"))
			end = n.EndByte()
		case "field_declaration":
			end = n.EndByte()
		}
		for child := range n.NamedChildren() {
			walk(child, end, inFunction)
		}
	}
	walk(root, root.EndByte(), false)
	return found
}

// cppDeclarators returns the nodes behind the type of a declaration, which declare its names.
func cppDeclarators(n *sitter.Node) []*sitter.Node {
	typ := n.ChildByFieldName("type")
	if typ == nil {
		return nil
	}
	var out []*sitter.Node
	for child := range n.NamedChildren() {
		if child.StartByte() >= typ.EndByte() {
			out = append(out, child)
		}
	}
	return out
}

// cppDeclare calls add with each name that the declarators of a declaration declare.
func cppDeclare(n *sitter.Node, declarators []*sitter.Node, src []byte, inFunction bool, add func(string, cppDeclared)) {
	typ := n.ChildByFieldName("type")
	if typ == nil {
		return
	}
	for _, d := range declarators {
		var value *sitter.Node
		pointers, known := 0, true
		for d != nil {
			switch d.Type() {
			case "identifier", "field_identifier":
				declared := cppDeclared{}
				if known {
					declared.dot, declared.arrow = cppReceiverTypes(typ.Content(src), pointers, value, src)
				}
				add(d.Content(src), declared)
				d = nil
			case "init_declarator":
				value = d.ChildByFieldName("value")
				d = d.ChildByFieldName("declarator")
			case "pointer_declarator":
				pointers++
				d = d.ChildByFieldName("declarator")
			case "function_declarator":
				// In a function, `Batch batch(options);` is a variable. Elsewhere it is a prototype.
				if !inFunction {
					d = nil
					continue
				}
				d = d.ChildByFieldName("declarator")
			case "array_declarator":
				known = false
				d = d.ChildByFieldName("declarator")
			case "reference_declarator", "parenthesized_declarator":
				known = known && d.Type() == "reference_declarator"
				d = d.NamedChild(int(d.NamedChildCount()) - 1)
			case "structured_binding_declarator":
				for name := range d.NamedChildren() {
					if name.Type() == "identifier" {
						add(name.Content(src), cppDeclared{})
					}
				}
				d = nil
			default:
				d = nil
			}
		}
	}
}

// cppReceiverTypes returns the class in which `.` and `->` look for a member of a name with this
// type and that many `*`. value is what the name is initialized with, if anything.
func cppReceiverTypes(typ string, pointers int, value *sitter.Node, src []byte) (dot, arrow string) {
	typ = strings.TrimSpace(typ)
	if typ == "auto" {
		if value == nil || value.Type() != "new_expression" {
			return "", ""
		}
		created := value.ChildByFieldName("type")
		if created == nil {
			return "", ""
		}
		typ, pointers = created.Content(src), 1
	}
	switch pointers {
	case 0:
		if pointee := graph.UnwrapCppSmartPointer(typ); pointee != typ {
			arrow = cppClassName(pointee)
		}
		return cppClassName(typ), arrow
	case 1:
		return "", cppClassName(typ)
	}
	return "", ""
}

// cppClassName returns the name of a class as it is written, without template arguments.
func cppClassName(typ string) string {
	var plain strings.Builder
	depth := 0
	for _, c := range typ {
		switch {
		case c == '<':
			depth++
		case c == '>':
			depth--
		case depth == 0:
			plain.WriteRune(c)
		}
	}
	name := canonicalizeCppTypeRef(plain.String())
	words := strings.Fields(strings.Trim(plain.String(), " *&"))
	if name == "" || len(words) == 0 {
		return name
	}
	if qualified := strings.TrimPrefix(words[len(words)-1], "::"); strings.HasSuffix(qualified, "::"+name) {
		return qualified
	}
	return name
}

// stampCppOuterClass records the class around a class: its name means nothing outside of that.
func stampCppOuterClass(meta map[string]any, class *sitter.Node, src []byte) {
	for n := class.Parent(); n != nil; n = n.Parent() {
		if n.Type() == "class_specifier" || n.Type() == "struct_specifier" {
			if name := n.ChildByFieldName("name"); name != nil {
				meta["scope_outer"] = lastCppSegment(cppClassName(name.Content(src)))
			}
			return
		}
	}
}

// stampCppMemberTypes records the types of the data members of a class, as
// `batch_.WriteBatch,db_->DB`: the member, the operator, and the class where that one looks.
func stampCppMemberTypes(meta map[string]any, class *sitter.Node, src []byte) {
	var members []string
	cppMembers(class, src, func(name string, d cppDeclared) {
		if d.dot != "" && !isCppPrimitive(d.dot) {
			members = append(members, name+"."+d.dot)
		}
		if d.arrow != "" && !isCppPrimitive(d.arrow) {
			members = append(members, name+"->"+d.arrow)
		}
	})
	if len(members) > 0 {
		meta["cpp_member_types"] = strings.Join(members, ",")
	}
}

// cppMembers calls add with each data member that the body of a class declares.
func cppMembers(class *sitter.Node, src []byte, add func(string, cppDeclared)) {
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		for child := range n.NamedChildren() {
			switch child.Type() {
			case "preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif":
				walk(child)
			case "field_declaration":
				cppDeclare(child, cppDeclarators(child), src, false, add)
			}
		}
	}
	if body := class.ChildByFieldName("body"); body != nil {
		walk(body)
	}
}

// cppReceiver is the object of a member call, if it is a name or a member of one.
type cppReceiver struct {
	owner, name            string // owner.name.m(), or name.m() without an owner
	ownerArrow, arrow, own bool   // `->` behind owner and name; own is for this->name.m()
}

func cppReceiverOf(call *sitter.Node, src []byte) cppReceiver {
	fn := call.ChildByFieldName("function")
	if fn == nil || fn.Type() != "field_expression" {
		return cppReceiver{}
	}
	object, arrow := cppObjectOf(fn)
	if object == nil {
		return cppReceiver{}
	}
	switch object.Type() {
	case "identifier", "this":
		return cppReceiver{name: object.Content(src), arrow: arrow}
	case "field_expression":
		owner, ownerArrow := cppObjectOf(object)
		field := object.ChildByFieldName("field")
		if owner == nil || field == nil || field.Type() != "field_identifier" {
			return cppReceiver{}
		}
		switch owner.Type() {
		case "this":
			return cppReceiver{name: field.Content(src), arrow: arrow, own: true}
		case "identifier":
			return cppReceiver{owner: owner.Content(src), ownerArrow: ownerArrow, name: field.Content(src), arrow: arrow}
		}
	}
	return cppReceiver{}
}

// cppObjectOf returns the object of a.b or a->b, and whether it is a pointer: also in (*a).b.
func cppObjectOf(access *sitter.Node) (*sitter.Node, bool) {
	object, operator := access.ChildByFieldName("argument"), access.ChildByFieldName("operator")
	if object == nil || operator == nil {
		return nil, false
	}
	if object.Type() == "parenthesized_expression" && operator.Type() == "." && object.NamedChildCount() == 1 {
		if star := object.NamedChild(0); star.Type() == "pointer_expression" {
			if op := star.ChildByFieldName("operator"); op != nil && op.Type() == "*" {
				return star.ChildByFieldName("argument"), true
			}
		}
	}
	return object, operator.Type() == "->"
}

// stampCppReceiver records on a member call the class of its object: the name in receiver_type, and
// the namespace or class written in front of it in receiver_scope. For a member that is the
// class that has it, and the resolver looks up the rest: `Rep/block_.` for r->block_.m() with a
// Rep* r, and `/block_.` for the block_ of the caller's own class.
func stampCppReceiver(edge *graph.Edge, c cppReceiver, pos uint32, class string, variables cppVariables) {
	set := func(key, value string) {
		if value == "" {
			return
		}
		if edge.Meta == nil {
			edge.Meta = map[string]any{}
		}
		edge.Meta[key] = value
	}
	setType := func(class string) {
		if i := strings.LastIndex(class, "::"); i >= 0 {
			set("receiver_scope", class[:i])
			class = class[i+2:]
		}
		set("receiver_type", class)
	}
	pick := func(d cppDeclared, arrow bool) string {
		if arrow {
			return d.arrow
		}
		return d.dot
	}
	member := func(owner string) {
		operator := "."
		if c.arrow {
			operator = "->"
		}
		set("cpp_receiver", owner+"/"+c.name+operator)
	}
	switch {
	case c.name == "":
	case c.name == "this":
		set("receiver_type", class)
	case c.own:
		member("")
	case c.owner != "":
		if d, ok := variables.at(c.owner, pos); ok {
			owner := pick(d, c.ownerArrow)
			if known := variables[lastCppSegment(owner)+"/"+c.name]; len(known) == 1 {
				setType(pick(known[0], c.arrow))
			} else if owner != "" {
				member(owner)
			}
		}
	default:
		if d, ok := variables.at(c.name, pos); ok {
			setType(pick(d, c.arrow))
		} else {
			member("")
		}
	}
}
