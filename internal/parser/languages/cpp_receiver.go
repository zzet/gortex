package languages

import (
	"cmp"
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
	dot, arrow string       // the class that name.m() and name->m() look in
	start, end uint32       // where the name means this
	entry      *cppReceiver // for auto: the object that it is made from, or an entry of the list in a loop
	address    bool         // it points to entry, as in `auto* p = &entry`
}

func (d cppDeclared) class(arrow bool) string {
	if arrow {
		return d.arrow
	}
	return d.dot
}

// cppVariables are the variables and parameters of a file by their name. The data members of the
// classes in it are there too, as `Rep/block`, and their methods with what they return, as
// `Iterator/key()`. `list[]` is an element of the array or container list, as in graph.CppMember, and
// the class around a test is there without a name.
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
func (v cppVariables) member(class string, m graph.CppMember) (string, bool) {
	known := v[class+"/"+m.Name]
	if list, element := strings.CutSuffix(m.Name, "[]"); element && len(known) == 0 && !m.Arrow {
		if known = v[class+"/"+list]; len(known) > 0 && known[0].arrow == "" {
			return "", false
		}
		m.Arrow = true // list is a pointer
	}
	if len(known) == 0 || slices.ContainsFunc(known, func(d cppDeclared) bool {
		return d.dot != known[0].dot || d.arrow != known[0].arrow
	}) {
		return "", false
	}
	return known[0].class(m.Arrow), true
}

// collectCppVariables also returns the members of structs like Table::Rep that a file defines for a
// class of another one, as stampCppMemberTypes writes them with the name of the struct in front:
// `Rep/block.Block`.
func collectCppVariables(root *sitter.Node, src []byte) (cppVariables, []string) {
	found := cppVariables{}
	types := cppVariables{} // the classes in the file, and other names for a type with that type
	var nested []string
	namespace := uint32(0) // where the body of a lost one starts
	var walk func(n *sitter.Node, end uint32, inFunction bool)
	walk = func(n *sitter.Node, end uint32, inFunction bool) {
		var entry func(name string) *cppReceiver
		typeOf := func(name string) string {
			d, _ := types.at(name, n.StartByte())
			return d.dot
		}
		declare := func(declarators ...*sitter.Node) {
			cppDeclare(n, declarators, src, inFunction, typeOf, func(name string, d cppDeclared) {
				d.start, d.end = n.StartByte(), end
				if entry != nil {
					d.entry = entry(name)
				}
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
				class := name.Content(src)
				types[class] = append(types[class], cppDeclared{dot: class, start: n.StartByte(), end: root.EndByte()})
				for alias, of := range cppAliases(n, src) { // in the whole class, also above it
					types[alias] = append(types[alias], cppDeclared{dot: of, start: n.StartByte(), end: n.EndByte()})
				}
			}
		case "function_definition", "lambda_expression", "compound_statement":
			if body := cppLostNamespace(n, src); body != nil {
				namespace = body.StartByte()
				break
			}
			if n.StartByte() == namespace && n.Type() == "compound_statement" {
				break
			}
			end, inFunction = n.EndByte(), true
			if fixture := cppTestFixture(n, src); fixture != "" {
				found[""] = append(found[""], cppDeclared{dot: fixture, start: n.StartByte(), end: end})
			}
		case "for_range_loop":
			end = n.EndByte()
			entry = cppLoopEntry(n, src)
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
		case "type_definition", "alias_declaration":
			if alias, of := cppAlias(n, src); alias != "" {
				types[alias] = append(types[alias], cppDeclared{dot: of, start: n.StartByte(), end: end})
			}
		}
		for child := range n.NamedChildren() {
			walk(child, end, inFunction)
		}
	}
	walk(root, root.EndByte(), false)
	return found, nested
}

// cppLostNamespace returns the body of a namespace that the parser reads as a function, as it can do
// behind a macro: `BEGIN_NAMESPACE namespace detail { ... }`.
func cppLostNamespace(function *sitter.Node, src []byte) *sitter.Node {
	if function.Type() != "function_definition" {
		return nil
	}
	for _, field := range []string{"type", "declarator"} {
		if n := function.ChildByFieldName(field); n != nil && n.Content(src) == "namespace" {
			return function.ChildByFieldName("body")
		}
	}
	return nil
}

// cppLoopEntry returns what the names of `for (auto& entry : list)` or `for (auto& [key, value] : list)`
// mean, or nil if they have a type of their own.
func cppLoopEntry(loop *sitter.Node, src []byte) func(name string) *cppReceiver {
	typ, names, list := loop.ChildByFieldName("type"), loop.ChildByFieldName("declarator"), loop.ChildByFieldName("right")
	if typ == nil || names == nil || list == nil || typ.Content(src) != "auto" {
		return nil
	}
	parts := strings.HasPrefix(strings.TrimLeft(names.Content(src), "& "), "[")
	count := 0
	return func(string) *cppReceiver {
		suffix := "{}"
		if count++; parts && count <= 2 {
			suffix += [...]string{":first", ":second"}[count-1]
		} else if parts {
			return nil
		}
		if entry := cppReceiverAt(list, false, suffix, src); entry.name != "" || len(entry.members) > 0 {
			return &entry
		}
		return nil
	}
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

// cppAliases returns the other names that the body of a class gives to types.
func cppAliases(class *sitter.Node, src []byte) map[string]string {
	aliases := map[string]string{}
	if body := class.ChildByFieldName("body"); body != nil {
		for child := range body.NamedChildren() {
			if name, of := cppAlias(child, src); name != "" {
				aliases[name] = of
			}
		}
	}
	return aliases
}

// cppAlias reads `typedef SkipList<Key> Table;` or `using Table = SkipList<Key>;`.
func cppAlias(n *sitter.Node, src []byte) (name, of string) {
	var alias *sitter.Node
	switch n.Type() {
	case "type_definition":
		alias = n.ChildByFieldName("declarator")
	case "alias_declaration":
		alias = n.ChildByFieldName("name")
	}
	typ := n.ChildByFieldName("type")
	if alias == nil || typ == nil || alias.Type() != "type_identifier" {
		return "", ""
	}
	if of = typ.Content(src); strings.HasSuffix(of, "*") || strings.HasSuffix(of, "&") || strings.HasSuffix(of, ")") {
		return "", ""
	}
	return alias.Content(src), of
}

// cppConstructed returns the type of the object that `Table(key)` or `Table{key}` makes, if Table is
// one that the file has. Table(key) can be a call of a function too.
func cppConstructed(value *sitter.Node, src []byte, typeOf func(name string) string) string {
	if value == nil {
		return ""
	}
	var written *sitter.Node
	switch value.Type() {
	case "call_expression":
		written = value.ChildByFieldName("function")
	case "compound_literal_expression":
		written = value.ChildByFieldName("type")
	}
	if written == nil {
		return ""
	}
	switch written.Type() {
	case "identifier", "type_identifier", "template_function", "template_type", "qualified_identifier":
	default:
		return ""
	}
	name := lastCppSegment(cppClassName(written.Content(src)))
	of := typeOf(name)
	if of == name {
		return written.Content(src)
	}
	return of
}

// cppDeclare calls add with each name that the declarators of a declaration declare. typeOf returns
// what another name for a type stands for.
func cppDeclare(n *sitter.Node, declarators []*sitter.Node, src []byte, inFunction bool, typeOf func(name string) string, add func(string, cppDeclared)) {
	written := n.ChildByFieldName("type")
	if written == nil {
		return
	}
	typ := written.Content(src)
	if written.Type() == "placeholder_type_specifier" && strings.HasSuffix(typ, "auto") {
		typ = "auto" // also in `EXPORT auto`
	}
	// The parser reads `EXPORT constexpr Data data = {};` like a type EXPORT with an error behind it.
	for _, d := range declarators {
		if d == nil || !d.IsError() || d.NamedChildCount() != 1 {
			continue
		}
		if next := d.NextNamedSibling(); next != nil && next.Type() != "function_declarator" {
			typ = d.NamedChild(0).Content(src)
		}
	}
	if of := typeOf(typ); of != "" {
		typ = of
	}
	for _, d := range declarators {
		var value *sitter.Node
		pointers, arrays, known := 0, 0, true
		for d != nil {
			switch d.Type() {
			case "identifier", "field_identifier":
				name := d.Content(src)
				if !known || arrays > 0 {
					add(name, cppDeclared{})
				}
				if known {
					of := typ
					if typ == "auto" {
						of = cmp.Or(cppConstructed(value, src, typeOf), typ)
					}
					object, address := value, false
					if value != nil && value.Type() == "pointer_expression" {
						if op := value.ChildByFieldName("operator"); op != nil && op.Type() == "&" {
							object, address = value.ChildByFieldName("argument"), true
						}
					}
					if from := cppReceiverAt(object, false, "", src); of == "auto" && pointers < 2 && arrays == 0 && (from.name != "" || len(from.members) > 0) {
						add(name, cppDeclared{entry: &from, address: address})
						d = nil
						continue
					}
					cppDeclareName(name+strings.Repeat("[]", arrays), of, pointers, value, src, typeOf, add)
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
				of, returned := typ, pointers
				if behind, stars := cppTrailingReturn(d, src); behind != "" {
					of, returned = cmp.Or(typeOf(behind), behind), stars
				}
				d = d.ChildByFieldName("declarator")
				// In a function, `Batch batch(options);` is a variable. Elsewhere it is a prototype.
				if !inFunction {
					if known && d != nil && (d.Type() == "field_identifier" || d.Type() == "operator_name") {
						cppDeclareName(d.Content(src)+"()", of, returned, nil, src, typeOf, add)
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

// cppTrailingReturn returns the type and the number of `*` behind it in `auto Find(int key) -> Batch*`.
func cppTrailingReturn(function *sitter.Node, src []byte) (typ string, pointers int) {
	for child := range function.NamedChildren() {
		if child.Type() != "trailing_return_type" || child.NamedChildCount() == 0 {
			continue
		}
		typ = strings.TrimRight(child.NamedChild(0).Content(src), "& ")
		for {
			typ = strings.TrimSpace(strings.TrimSuffix(typ, " const"))
			pointee, ok := strings.CutSuffix(typ, "*")
			if !ok {
				break
			}
			typ, pointers = pointee, pointers+1
		}
		if strings.HasSuffix(typ, ")") { // decltype(...), or a function
			return "", 0
		}
		return strings.TrimSpace(strings.TrimPrefix(typ, "const ")), pointers
	}
	return "", 0
}

// cppDeclareName calls add with name, and with what is in it if it is a container, a pair or a
// pointer to one of them.
func cppDeclareName(name, typ string, pointers int, value *sitter.Node, src []byte, typeOf func(name string) string, add func(string, cppDeclared)) {
	declared := cppDeclared{}
	declared.dot, declared.arrow = cppReceiverTypes(typ, pointers, value, src)
	add(name, declared)
	switch pointers {
	case 0:
	case 1:
		name = "(*" + name + ")"
	case 2:
		add("(*"+name+")", cppDeclared{arrow: cppClassName(typ)})
		return
	default:
		return
	}
	if strings.Count(name, "[]")+strings.Count(name, ":") > maxCppContainers {
		return
	}
	inside := func(part, typ string) {
		pointers := 0
		for {
			typ = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(typ), "const"))
			pointee, ok := strings.CutSuffix(typ, "*")
			if !ok {
				break
			}
			typ, pointers = pointee, pointers+1
		}
		typ = strings.TrimSpace(strings.TrimPrefix(typ, "const "))
		if of := typeOf(typ); of != "" {
			typ = of
		}
		cppDeclareName(name+part, typ, pointers, nil, src, typeOf, add)
	}
	container, args := cppTemplate(typ)
	switch kind := cppContainers[container]; {
	case kind == cppList && len(args) > 0:
		inside("[]", args[0])
	case kind == cppMap && len(args) > 1:
		inside("[]", args[1])
		inside("{}:first", args[0])
		inside("{}:second", args[1])
	case kind == cppPair && len(args) == 2:
		inside(":first", args[0])
		inside(":second", args[1])
	}
}

// maxCppContainers caps how deep a container of containers is read.
const maxCppContainers = 3

type cppContainer int

const (
	cppList cppContainer = iota + 1
	cppMap
	cppPair
)

// The templates of std and absl that hold objects of their arguments. A set has no `[]`, but a loop
// goes over its elements.
var cppContainers = map[string]cppContainer{
	"vector": cppList, "deque": cppList, "array": cppList, "list": cppList, "forward_list": cppList,
	"stack": cppList, "queue": cppList, "priority_queue": cppList, "span": cppList,
	"set": cppList, "multiset": cppList, "unordered_set": cppList, "unordered_multiset": cppList,
	"InlinedVector": cppList, "FixedArray": cppList, "Span": cppList,
	"flat_hash_set": cppList, "node_hash_set": cppList, "btree_set": cppList,
	"map": cppMap, "multimap": cppMap, "unordered_map": cppMap, "unordered_multimap": cppMap,
	"flat_hash_map": cppMap, "node_hash_map": cppMap, "btree_map": cppMap,
	"pair": cppPair,
}

// cppTemplate splits a type like `std::map<int, Batch*>` into `map` and its arguments, if it is one
// of std or absl, or written without a namespace.
func cppTemplate(typ string) (name string, args []string) {
	open := strings.IndexByte(typ, '<')
	if open < 0 || !strings.HasSuffix(typ, ">") {
		return "", nil
	}
	scope, name := splitCppQualified(strings.TrimPrefix(strings.TrimSpace(typ[:open]), "::"))
	if scope != "" && scope != "std" && scope != "absl" {
		return "", nil
	}
	inner := typ[open+1 : len(typ)-1]
	depth, start := 0, 0
	for i, c := range inner {
		switch c {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth--; depth < 0 {
				return "", nil
			}
		case ',':
			if depth == 0 {
				args = append(args, inner[start:i])
				start = i + 1
			}
		}
	}
	return name, append(args, inner[start:])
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

// stampCppTypeAliases records what the aliases in a class stand for, as `type=Table,Base=ns::List`:
// a class in another file can have `Find<int>::type` as its base.
func stampCppTypeAliases(meta map[string]any, class *sitter.Node, src []byte, aliases cppScopeAliases) {
	body := class.ChildByFieldName("body")
	if body == nil {
		return
	}
	var found []string
	for child := range body.NamedChildren() {
		name, _ := cppAlias(child, src)
		if name == "" {
			continue
		}
		target := child.ChildByFieldName("type")
		scopes := cppAliasTarget(target, src)
		if len(scopes) == 0 {
			scopes = aliases.appliedTemplate(target, src)
		}
		if len(scopes) == 0 || len(scopes) == 1 && isCppPrimitive(scopes[0]) {
			continue
		}
		found = append(found, name+"="+strings.Join(aliases.expandType(scopes, child.StartByte()), "::"))
	}
	if len(found) > 0 {
		meta["cpp_type_aliases"] = strings.Join(found, ",")
	}
}

// appliedTemplate returns Table for `typename Apply<Table, List<A, B>>::type`: a class template that
// is handed over without arguments is there to get them. The result is nil if there are several.
func (a cppScopeAliases) appliedTemplate(target *sitter.Node, src []byte) []string {
	for target != nil && target.Type() != "qualified_identifier" {
		switch target.Type() {
		case "type_descriptor":
			if target.ChildByFieldName("declarator") != nil {
				return nil
			}
			target = target.ChildByFieldName("type")
		case "dependent_type":
			target = target.NamedChild(0)
		default:
			return nil
		}
	}
	if target == nil {
		return nil
	}
	var found []string
	for target != nil && target.Type() == "qualified_identifier" {
		if scope := target.ChildByFieldName("scope"); scope != nil && scope.Type() == "template_type" {
			if args := scope.ChildByFieldName("arguments"); args != nil {
				for arg := range args.NamedChildren() {
					if name := strings.TrimSpace(arg.Content(src)); a.templates[name] {
						found = append(found, name)
					}
				}
			}
		}
		target = target.ChildByFieldName("name")
	}
	if len(found) != 1 {
		return nil
	}
	return found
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
	aliases := cppAliases(class, src)
	typeOf := func(name string) string { return aliases[name] }
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		for child := range n.NamedChildren() {
			switch child.Type() {
			case "preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif":
				walk(child)
			case "field_declaration", "function_definition":
				cppDeclare(child, cppDeclarators(child), src, false, typeOf, func(name string, d cppDeclared) {
					if !strings.HasPrefix(name, "operator") || cppJoins(child, name, "", src) {
						add(name, d)
					}
				})
			case "friend_declaration":
				name := class.ChildByFieldName("name")
				if child = child.NamedChild(0); child == nil || name == nil {
					continue
				}
				cppDeclare(child, cppDeclarators(child), src, false, typeOf, func(operator string, d cppDeclared) {
					if cppJoins(child, operator, lastCppSegment(cppClassName(name.Content(src))), src) {
						add(operator, d)
					}
				})
			}
		}
	}
	walk(body)
}

// The operators that mostly make an object of two others, as in `(bold | red).Show()`.
var cppJoiningOperators = []string{"|", "&", "^", "+", "-"}

// cppJoins reports whether a function of a class is such an operator with an object of the class on
// its left. A friend has that as its first parameter, which is of the class friendOf.
func cppJoins(function *sitter.Node, name, friendOf string, src []byte) bool {
	operator, ok := strings.CutPrefix(name, "operator")
	if !ok || !slices.Contains(cppJoiningOperators, strings.TrimSpace(strings.TrimSuffix(operator, "()"))) {
		return false
	}
	d := function.ChildByFieldName("declarator")
	for d != nil && d.Type() != "function_declarator" {
		d = d.NamedChild(int(d.NamedChildCount()) - 1)
	}
	if d == nil {
		return false
	}
	params := d.ChildByFieldName("parameters")
	if params == nil || friendOf == "" {
		return params != nil && params.NamedChildCount() == 1
	}
	if params.NamedChildCount() != 2 {
		return false
	}
	typ := params.NamedChild(0).ChildByFieldName("type")
	return typ != nil && lastCppSegment(cppClassName(typ.Content(src))) == friendOf
}

// cppReceiver is the object of a member call: a name, this, or a class for `Env::Default()`, and
// the members that lead from there to the object. Without any of them, the first member is one of
// the caller's own class.
type cppReceiver struct {
	name, class string
	arrow       bool // `->` behind name
	members     []graph.CppMember
}

// maxCppReceiverMembers caps how far a receiver like `a.b().c` is followed.
const maxCppReceiverMembers = 8

func cppReceiverOf(call *sitter.Node, src []byte) cppReceiver {
	access := call.ChildByFieldName("function")
	if access == nil || access.Type() != "field_expression" {
		return cppReceiver{}
	}
	object, arrow := cppObjectOf(access)
	return cppReceiverAt(object, arrow, "", src)
}

// cppReceiverAt reads an object, with the operator behind it, and suffix behind its name.
func cppReceiverAt(object *sitter.Node, arrow bool, suffix string, src []byte) cppReceiver {
	var members []graph.CppMember
	for object != nil && len(members) <= maxCppReceiverMembers {
		prefix := ""
	outside:
		for object != nil {
			switch object.Type() {
			case "call_expression":
				if to := cppCastType(object, src); to != "" {
					class, pointer := strings.CutSuffix(to, "*")
					if suffix != "" || pointer != arrow || strings.HasSuffix(class, "*") {
						return cppReceiver{}
					}
					return cppReceiver{class: cppClassName(class), members: members}
				}
				object, suffix = object.ChildByFieldName("function"), "()"+suffix
			case "subscript_expression":
				object, suffix = object.ChildByFieldName("argument"), "[]"+suffix
			case "parenthesized_expression":
				object = object.NamedChild(0)
			case "pointer_expression":
				if op := object.ChildByFieldName("operator"); op == nil || op.Type() != "*" {
					return cppReceiver{}
				}
				object, prefix, suffix = object.ChildByFieldName("argument"), "(*", ")"+suffix
				break outside
			default:
				break outside
			}
		}
		if object == nil {
			break
		}
		member := func(name string) []graph.CppMember {
			return append([]graph.CppMember{{Name: prefix + name + suffix, Arrow: arrow}}, members...)
		}
		switch object.Type() {
		case "identifier", "this":
			if strings.HasPrefix(suffix, "()") {
				return cppReceiver{members: member(object.Content(src))}
			}
			return cppReceiver{name: prefix + object.Content(src) + suffix, arrow: arrow, members: members}
		case "qualified_identifier":
			class, name := splitCppQualified(object.Content(src))
			if !strings.HasPrefix(suffix, "()") || class == "" || strings.ContainsAny(name, "<( ") {
				return cppReceiver{}
			}
			return cppReceiver{class: cppClassName(class), members: member(name)}
		case "field_expression":
			field := object.ChildByFieldName("field")
			if field == nil || field.Type() != "field_identifier" {
				return cppReceiver{}
			}
			members = member(field.Content(src))
			object, arrow = cppObjectOf(object)
			suffix = ""
		case "binary_expression": // what the operator of the left one returns
			operator := object.ChildByFieldName("operator")
			if operator == nil || prefix+suffix != "" || !slices.Contains(cppJoiningOperators, operator.Type()) {
				return cppReceiver{}
			}
			members = member("operator" + operator.Type() + "()")
			object, arrow = object.ChildByFieldName("left"), false
		default:
			return cppReceiver{}
		}
	}
	return cppReceiver{}
}

// cppCastType returns the type behind a cast like `static_cast<Buffer&>(out)`, or "" for other calls.
func cppCastType(call *sitter.Node, src []byte) string {
	cast := call.ChildByFieldName("function")
	if cast == nil || cast.Type() != "template_function" {
		return ""
	}
	name, args := cast.ChildByFieldName("name"), cast.ChildByFieldName("arguments")
	if name == nil || args == nil || args.NamedChildCount() != 1 {
		return ""
	}
	switch name.Content(src) {
	case "static_cast", "dynamic_cast", "const_cast", "reinterpret_cast":
		return strings.TrimSpace(strings.TrimRight(args.NamedChild(0).Content(src), "& "))
	}
	return ""
}

// then returns the receiver that c, an entry of what a loop goes over, is the start of.
func (c cppReceiver) then(arrow bool, members []graph.CppMember) cppReceiver {
	if len(c.members) == 0 {
		c.arrow, c.members = arrow, members
		return c
	}
	c.members = slices.Concat(c.members, members)
	c.members[len(c.members)-len(members)-1].Arrow = arrow
	return c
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

// cppBaseName returns the name in `(*list)[]` or `map{}:first`.
func cppBaseName(name string) string {
	name = strings.TrimPrefix(name, "(*")
	if i := strings.IndexAny(name, ")[{:("); i >= 0 {
		return name[:i]
	}
	return name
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
	around := "" // the class of a test, as the caller isn't in one
	if test, ok := variables.at("", pos); ok && class == "" {
		class, around = test.dot, test.dot
	}
	for hops := 0; c.name != ""; hops++ {
		d, ok := variables.at(c.name, pos)
		if !ok || d.entry == nil {
			break
		}
		if hops == maxCppReceiverMembers || d.start == 0 {
			return
		}
		if d.address && !c.arrow {
			return
		}
		c, pos = d.entry.then(c.arrow && !d.address, c.members), d.start-1
	}
	owner, members := c.class, c.members
	if c.name == "this" {
		if owner = around; len(members) == 0 {
			set("receiver_type", class)
		}
	} else if c.name == "" && owner == "" {
		owner = around
	} else if c.name != "" {
		path := append([]graph.CppMember{{Name: c.name, Arrow: c.arrow}}, members...)
		local := false
		for _, step := range graph.CppSteps(path) {
			if d, ok := variables.at(step.Name, pos); ok {
				if owner = d.class(step.Arrow); owner == "" {
					return
				}
				members, local = path[step.Taken:], true
				break
			}
		}
		if !local {
			list, _ := variables.at(strings.TrimSuffix(c.name, "[]"), pos)
			if _, known := variables.at(cppBaseName(c.name), pos); !known {
				owner, members = around, path
			} else if owner = list.arrow; owner == "" || c.arrow || !strings.HasSuffix(c.name, "[]") {
				return // an element of something that is neither a list nor a pointer
			}
		}
	}
	inTest := around != "" && owner == around && (c.name == "" || len(members) > len(c.members))
	for owner != "" && len(members) > 0 {
		taken := 0
		for _, step := range graph.CppSteps(members) {
			if class, ok := variables.member(lastCppSegment(owner), step.CppMember); ok {
				if class == "" {
					return
				}
				owner, taken, inTest = class, step.Taken, false
				break
			}
		}
		if taken == 0 {
			break
		}
		members = members[taken:]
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

// separateCppMemberCalls keeps apart the calls of one name on one line that have different objects, as
// in `v.size() == span.size()`. Unresolved they would be the same link, of which one would be kept.
// Those on a second object are spelled without the `*.`, unless a plain call on the line is. The
// declared objects go first, and the calls that are left over are dropped.
func separateCppMemberCalls(calls []*graph.Edge) []*graph.Edge {
	type site struct {
		from, name string
		line       int
	}
	members, plain := map[site][]*graph.Edge{}, map[site]bool{}
	for _, e := range calls {
		name := graph.UnresolvedName(e.To)
		if member, ok := strings.CutPrefix(name, "*."); ok {
			at := site{e.From, member, e.Line}
			members[at] = append(members[at], e)
		} else {
			plain[site{e.From, name, e.Line}] = true
		}
	}
	object := func(e *graph.Edge) string {
		of := ""
		for _, key := range []string{"receiver_type", "receiver_scope", "cpp_receiver", "scope_temporary"} {
			value, _ := e.Meta[key].(string)
			of += value + "\x1f"
		}
		return strings.Trim(of, "\x1f")
	}
	rank := func(e *graph.Edge) int {
		switch {
		case e.Meta["receiver_type"] != nil:
			return 0
		case object(e) != "":
			return 1
		}
		return 2
	}
	dropped := map[*graph.Edge]bool{}
	for at, edges := range members {
		if len(edges) < 2 {
			continue
		}
		slices.SortStableFunc(edges, func(a, b *graph.Edge) int { return rank(a) - rank(b) })
		first := object(edges[0])
		second := slices.IndexFunc(edges, func(e *graph.Edge) bool { return object(e) != first })
		for _, e := range edges {
			switch {
			case object(e) == first:
			case plain[at] || object(e) != object(edges[second]):
				dropped[e] = true
			default:
				if e.Meta == nil {
					e.Meta = map[string]any{}
				}
				e.To = graph.UnresolvedMarker + at.name
				e.Meta[graph.CppMemberCallMeta] = true
			}
		}
	}
	return slices.DeleteFunc(calls, func(e *graph.Edge) bool { return dropped[e] })
}
