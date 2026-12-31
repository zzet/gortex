package languages

import (
	"slices"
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

func (d cppDeclared) class(arrow bool) string {
	if arrow {
		return d.arrow
	}
	return d.dot
}

// cppVariables are the variables and parameters of a file by their name. The data members of the
// classes in it are there too, as `Rep/block`, and their methods with what they return, as
// `Iterator/key()`. `list[]` is an element of the array list, and the class around a test is
// there without a name.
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

// member returns the class that `.` or `->` behind a member of class looks in, and whether the file
// has the member.
func (v cppVariables) member(class string, m cppMember) (string, bool) {
	known := v[class+"/"+m.name]
	if list, element := strings.CutSuffix(m.name, "[]"); element && len(known) == 0 && !m.arrow {
		known, m.arrow = v[class+"/"+list], true // list is a pointer
	}
	if len(known) == 0 || slices.ContainsFunc(known, func(d cppDeclared) bool {
		return d.dot != known[0].dot || d.arrow != known[0].arrow
	}) {
		return "", false
	}
	return known[0].class(m.arrow), true
}

// collectCppVariables also returns the members of structs like Table::Rep that a file defines for a
// class of another one, as stampCppMemberTypes writes them with the name of the struct in front:
// `Rep/block.Block`.
func collectCppVariables(root *sitter.Node, src []byte) (cppVariables, []string) {
	found := cppVariables{}
	var nested []string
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
			if name := n.ChildByFieldName("name"); name != nil {
				if name.Type() == "qualified_identifier" { // it has no node of its own
					for _, member := range cppMemberTypes(n, src) {
						nested = append(nested, lastCppSegment(cppClassName(name.Content(src)))+"/"+member)
					}
				}
				cppMembers(n, src, func(member string, d cppDeclared) {
					d.end = root.EndByte()
					key := lastCppSegment(cppClassName(name.Content(src))) + "/" + member
					found[key] = append(found[key], d)
				})
			}
		case "function_definition", "lambda_expression", "compound_statement":
			end, inFunction = n.EndByte(), true
			if fixture := cppTestFixture(n, src); fixture != "" {
				found[""] = append(found[""], cppDeclared{dot: fixture, start: n.StartByte(), end: end})
			}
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
	return found, nested
}

// cppTestFixture returns DBTest for `TEST_F(DBTest, Empty) { ... }`, which GoogleTest makes a method
// of a class derived from it.
func cppTestFixture(function *sitter.Node, src []byte) string {
	d := function.ChildByFieldName("declarator")
	if d == nil || d.Type() != "function_declarator" || function.ChildByFieldName("type") != nil {
		return ""
	}
	macro, params := d.ChildByFieldName("declarator"), d.ChildByFieldName("parameters")
	if macro == nil || params == nil || params.NamedChildCount() != 2 {
		return ""
	}
	switch macro.Content(src) {
	case "TEST_F", "TEST_P", "TYPED_TEST", "TYPED_TEST_P":
		return cppClassName(params.NamedChild(0).Content(src))
	}
	return ""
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
		pointers, arrays, known := 0, 0, true
		for d != nil {
			switch d.Type() {
			case "identifier", "field_identifier":
				declared := cppDeclared{}
				if known && arrays == 0 {
					declared.dot, declared.arrow = cppReceiverTypes(typ.Content(src), pointers, value, src)
				}
				add(d.Content(src), declared)
				if known && arrays == 1 {
					element := cppDeclared{}
					element.dot, element.arrow = cppReceiverTypes(typ.Content(src), pointers, nil, src)
					add(d.Content(src)+"[]", element)
				}
				d = nil
			case "init_declarator":
				value = d.ChildByFieldName("value")
				d = d.ChildByFieldName("declarator")
			case "pointer_declarator":
				pointers++
				d = d.ChildByFieldName("declarator")
			case "function_declarator":
				// In a class, `Status error_ GUARDED_BY(mutex_);` reads like a method GUARDED_BY with
				// an error in front of it, which is the member.
				if before := d.PrevNamedSibling(); !inFunction && before != nil && before.IsError() && before.NamedChildCount() == 1 {
					d = before.NamedChild(0)
					continue
				}
				d = d.ChildByFieldName("declarator")
				// In a function, `Batch batch(options);` is a variable. Elsewhere it is a prototype.
				if !inFunction {
					if known && d != nil && d.Type() == "field_identifier" {
						declared := cppDeclared{}
						declared.dot, declared.arrow = cppReceiverTypes(typ.Content(src), pointers, nil, src)
						add(d.Content(src)+"()", declared)
					}
					d = nil
				}
			case "array_declarator":
				arrays++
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

// stampCppMemberTypes records the types of the data members of a class and what its methods return,
// as `batch_.WriteBatch,db_->DB,key().Slice`: the member, the operator, and the class where that
// one looks.
func stampCppMemberTypes(meta map[string]any, class *sitter.Node, src []byte) {
	if members := cppMemberTypes(class, src); len(members) > 0 {
		meta["cpp_member_types"] = strings.Join(members, ",")
	}
}

func cppMemberTypes(class *sitter.Node, src []byte) []string {
	var members []string
	record := func(declared string) {
		if !slices.Contains(members, declared) { // overloads mostly return the same
			members = append(members, declared)
		}
	}
	cppMembers(class, src, func(name string, d cppDeclared) {
		if d.dot != "" && !isCppPrimitive(d.dot) {
			record(name + "." + d.dot)
		}
		if d.arrow != "" && !isCppPrimitive(d.arrow) {
			record(name + "->" + d.arrow)
		}
	})
	return members
}

// cppMembers calls add with each data member and method that the body of a class declares.
func cppMembers(class *sitter.Node, src []byte, add func(string, cppDeclared)) {
	body := class.ChildByFieldName("body")
	if body == nil {
		return
	}
	// Other names that the class gives to classes: typedef SkipList<Key> Table;
	aliases := map[string]string{}
	for child := range body.NamedChildren() {
		var name *sitter.Node
		switch child.Type() {
		case "type_definition":
			name = child.ChildByFieldName("declarator")
		case "alias_declaration":
			name = child.ChildByFieldName("name")
		}
		if typ := child.ChildByFieldName("type"); name != nil && typ != nil && name.Type() == "type_identifier" {
			if of := typ.Content(src); !strings.HasSuffix(of, "*") && !strings.HasSuffix(of, "&") && !strings.HasSuffix(of, ")") {
				aliases[name.Content(src)] = cppClassName(of)
			}
		}
	}
	declared := func(name string, d cppDeclared) {
		if of := aliases[d.dot]; of != "" {
			d.dot = of
		}
		if of := aliases[d.arrow]; of != "" {
			d.arrow = of
		}
		add(name, d)
	}
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		for child := range n.NamedChildren() {
			switch child.Type() {
			case "preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif":
				walk(child)
			case "field_declaration", "function_definition":
				cppDeclare(child, cppDeclarators(child), src, false, declared)
			}
		}
	}
	walk(body)
}

// cppMember is a data member, an element of it as `list[]`, or a method as `key()` for what it
// returns, and the operator behind it.
type cppMember struct {
	name  string
	arrow bool
}

func (m cppMember) String() string {
	if m.arrow {
		return m.name + "->"
	}
	return m.name + "."
}

// cppReceiver is the object of a member call: a name, this, or a class for `Env::Default()`, and
// the members that lead from there to the object. Without any of them, the first member is one of
// the caller's own class.
type cppReceiver struct {
	name, class string
	arrow       bool // `->` behind name
	members     []cppMember
}

// maxCppReceiverMembers caps how far a receiver like `a.b().c` is followed.
const maxCppReceiverMembers = 8

func cppReceiverOf(call *sitter.Node, src []byte) cppReceiver {
	var members []cppMember
	access := call.ChildByFieldName("function")
	for access != nil && access.Type() == "field_expression" && len(members) <= maxCppReceiverMembers {
		object, arrow := cppObjectOf(access)
		if object == nil {
			break
		}
		called := ""
		if object.Type() == "call_expression" {
			called = "()"
			if object = object.ChildByFieldName("function"); object == nil {
				break
			}
		} else if object.Type() == "subscript_expression" {
			called = "[]"
			if object = object.ChildByFieldName("argument"); object == nil {
				break
			}
		}
		switch object.Type() {
		case "identifier", "this":
			if called != "()" {
				return cppReceiver{name: object.Content(src) + called, arrow: arrow, members: members}
			}
			return cppReceiver{members: append([]cppMember{{object.Content(src) + called, arrow}}, members...)}
		case "qualified_identifier":
			class, name := splitCppQualified(object.Content(src))
			if called != "()" || class == "" || strings.ContainsAny(name, "<( ") {
				return cppReceiver{}
			}
			return cppReceiver{class: cppClassName(class), members: append([]cppMember{{name + called, arrow}}, members...)}
		case "field_expression":
			field := object.ChildByFieldName("field")
			if field == nil || field.Type() != "field_identifier" {
				return cppReceiver{}
			}
			members = append([]cppMember{{field.Content(src) + called, arrow}}, members...)
			access = object
		default:
			return cppReceiver{}
		}
	}
	return cppReceiver{}
}

// splitCppQualified splits `a::B::c` into `a::B` and `c`.
func splitCppQualified(name string) (scope, last string) {
	if i := strings.LastIndex(name, "::"); i >= 0 {
		return strings.TrimSpace(name[:i]), strings.TrimSpace(name[i+2:])
	}
	return "", name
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
// the namespace or class written in front of it in receiver_scope. Where the declarations of the
// file end before that, it is the class known last and the members from there on, and the resolver
// looks up the rest: `Rep/block_.` for r->block_.m() with a Rep* r, `Iterator/key().` for
// it->key().m() with an Iterator* it, and `/block_.` for the block_ of the caller's own class. In a
// test that is no class the graph knows, so it is named with `::` behind it: `DBTest::/db_->`.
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
	owner, members := c.class, c.members
	around := "" // the class of a test, as the caller isn't in one
	if test, ok := variables.at("", pos); ok && class == "" {
		class, around = test.dot, test.dot
	}
	if c.name == "this" {
		if owner = around; len(members) == 0 {
			set("receiver_type", class)
		}
	} else if c.name == "" && owner == "" {
		owner = around
	} else if c.name != "" {
		if d, ok := variables.at(c.name, pos); !ok {
			if list, local := variables.at(strings.TrimSuffix(c.name, "[]"), pos); !local {
				owner, members = around, append([]cppMember{{c.name, c.arrow}}, members...)
			} else if owner = list.arrow; owner == "" || c.arrow {
				return // an element of something that is neither an array nor a pointer
			}
		} else if owner = d.class(c.arrow); owner == "" {
			return
		}
	}
	inTest := around != "" && owner == around && (c.name == "" || len(members) > len(c.members))
	for owner != "" && len(members) > 0 {
		class, ok := variables.member(lastCppSegment(owner), members[0])
		if !ok {
			break
		}
		if class == "" {
			return
		}
		owner, members, inTest = class, members[1:], false
	}
	if len(members) > 0 {
		path := owner
		if inTest {
			path += "::"
		}
		for _, m := range members {
			path += "/" + m.String()
		}
		set("cpp_receiver", path)
		return
	}
	scope, name := splitCppQualified(owner)
	set("receiver_scope", scope)
	set("receiver_type", name)
}
