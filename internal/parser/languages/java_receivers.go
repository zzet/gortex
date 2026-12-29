package languages

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// javaScope is what a file says about where the names in it come from.
type javaScope struct {
	src         []byte
	pkg         string
	declared    paramTypeDecls      // the types of the file
	types       map[string]string   // an imported type's name -> its full name
	stars       []string            // the packages or types imported with *, each once
	statics     map[string][]string // a member's name -> the types it is imported from
	staticStars []string            // the types whose members are imported with *, as a.B.*
	fields      typeEnv             // the fields of the file, by name only
	guesses     typeEnv             // a type for each name of a variable, from anywhere in the file
	generics    map[string]bool     // the names of all type variables in the file

	supertypes map[string][]string          // a type's name -> each supertype by its names in full, or "?"
	constants  map[string][]string          // an interface's name -> its constants
	variables  map[uint32]map[string]string // the types of the ones a block or a class body declares, by its start
}

// javaStarLimit bounds what a call keeps of the imports with *. A file with more
// says nothing about its calls.
const javaStarLimit = 64

func newJavaScope(root *sitter.Node, src []byte, declared paramTypeDecls, fields, guesses typeEnv) *javaScope {
	s := &javaScope{src: src, pkg: javaPackageName(root, src), declared: declared, fields: fields, guesses: guesses, types: map[string]string{}, statics: map[string][]string{}, variables: map[uint32]map[string]string{}, supertypes: map[string][]string{}, constants: map[string][]string{}, generics: map[string]bool{}}
	for i, count := 0, int(root.NamedChildCount()); i < count; i++ {
		decl := root.NamedChild(i)
		if decl.Type() != "import_declaration" {
			continue
		}
		var path string
		var static, star bool
		for j, parts := 0, int(decl.ChildCount()); j < parts; j++ {
			switch part := decl.Child(j); part.Type() {
			case "static":
				static = true
			case "asterisk":
				star = true
			case "identifier", "scoped_identifier":
				path = strings.Join(strings.Fields(part.Content(src)), "")
			}
		}
		owner, name := javaSplitName(path)
		switch {
		case name == "":
		case star:
			// A static one also brings the types that are nested in this one.
			if !slices.Contains(s.stars, path) && len(s.stars) <= javaStarLimit {
				s.stars = append(s.stars, path)
			}
			if static && !slices.Contains(s.staticStars, path+".*") && len(s.staticStars) <= javaStarLimit {
				s.staticStars = append(s.staticStars, path+".*")
			}
		case static:
			s.statics[name] = append(s.statics[name], owner)
		default:
			s.types[name] = path
		}
	}
	return s
}

func javaSplitName(full string) (owner, name string) {
	if i := strings.LastIndexByte(full, '.'); i >= 0 {
		return full[:i], full[i+1:]
	}
	return "", full
}

// fullNames returns the names that a type written like this can have in full,
// the first one that exists being the right one. A type of the file counts as one
// of its package here, also if it is nested.
func (s *javaScope) fullNames(written string) []string {
	head, rest, nested := strings.Cut(written, ".")
	own := []string{strings.TrimPrefix(s.pkg+"."+written, ".")}
	if _, here := s.declared[head]; here {
		return own
	}
	if nested && (head == "" || !isUpperASCII(head[0])) {
		return []string{written}
	}
	if full := s.types[head]; full != "" {
		if nested {
			full += "." + rest
		}
		return []string{full}
	}
	if len(s.stars) > javaStarLimit {
		return nil
	}
	for _, star := range s.stars {
		own = append(own, star+"."+written)
	}
	return own
}

// stampType records the type of a call's receiver as it is written, or the bound
// of a type variable. If it is a guess, or one of several bounds, the call gets
// java_guess: the type can then lead to a method, but not rule one out.
func (s *javaScope) stampType(edge *graph.Edge, call *sitter.Node, written string, guess bool) {
	if bound, several, variable := s.typeVariable(call, written); variable {
		written, guess = bound, guess || several
	}
	_, name := javaSplitName(written)
	if name == "" {
		delete(edge.Meta, "receiver_type")
		return
	}
	s.stamp(edge, "receiver_type", name, written)
	if guess {
		edge.Meta["java_guess"] = true
	}
}

func (s *javaScope) stamp(edge *graph.Edge, key, name, written string) {
	if edge.Meta == nil {
		edge.Meta = map[string]any{}
	}
	edge.Meta[key] = name
	if full := s.fullNames(written); full != nil {
		edge.Meta["java_type"] = strings.Join(full, "\n")
	}
}

// addSupertypes notes the types that list, a clause of the declaration decl, names.
// The superclass comes before the interfaces.
func (s *javaScope) addSupertypes(decl, list *sitter.Node) {
	name := javaIdentifierName(decl, s.src)
	for i, count := 0, int(list.NamedChildCount()); i < count; i++ {
		typ := list.NamedChild(i)
		full := []string{"?"}
		if isJavaTypeNode(typ.Type()) {
			written, _, _ := strings.Cut(typ.Content(s.src), "<")
			if names := s.fullNames(strings.Join(strings.Fields(written), "")); names != nil {
				full = names
			}
		}
		s.supertypes[name] = append(s.supertypes[name], strings.Join(full, "\n"))
	}
}

// addConstants notes the names that an interface's constant declaration declares.
func (s *javaScope) addConstants(decl *sitter.Node) {
	body := decl.Parent()
	if body == nil || body.Parent() == nil {
		return
	}
	name := javaIdentifierName(body.Parent(), s.src)
	for i, count := 0, int(decl.NamedChildCount()); i < count; i++ {
		if v := decl.NamedChild(i); v.Type() == "variable_declarator" {
			s.constants[name] = append(s.constants[name], javaIdentifierName(v, s.src))
		}
	}
}

// stampTypes puts the supertypes and the constants on the nodes of the types. An
// interface's constants have no nodes of their own.
func (s *javaScope) stampTypes(nodes []*graph.Node) {
	for _, n := range nodes {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		for key, value := range map[string]string{
			"java_supers":    strings.Join(s.supertypes[n.Name], "\n\n"),
			"java_constants": strings.Join(s.constants[n.Name], "\n"),
		} {
			if value == "" {
				continue
			}
			if n.Meta == nil {
				n.Meta = map[string]any{}
			}
			n.Meta[key] = value
		}
	}
}

// typeVariable returns the bound of the type variable called name, or the first of
// several, if there is one where call stands. Without a bound it has the methods
// of Object only.
func (s *javaScope) typeVariable(call *sitter.Node, name string) (bound string, several, ok bool) {
	for scope := call; scope != nil; scope = scope.Parent() {
		list := scope.ChildByFieldName("type_parameters")
		if list == nil && scope.Type() == "method_declaration" {
			list = firstChildOfType(scope, "type_parameters")
		}
		if list == nil {
			continue
		}
		for i, count := 0, int(list.NamedChildCount()); i < count; i++ {
			param := list.NamedChild(i)
			if id := firstChildOfType(param, "type_identifier"); id == nil || id.Content(s.src) != name {
				continue
			}
			limits := firstChildOfType(param, "type_bound")
			if limits == nil {
				return "java.lang.Object", false, true
			}
			if limits.NamedChildCount() > 0 {
				bound = javaWrittenType(limits.NamedChild(0).Content(s.src))
			}
			return bound, limits.NamedChildCount() > 1, true
		}
	}
	return "", false, false
}

// variableType returns the type of the variable called name that call sees, as it
// is written: a local one, a parameter or a field. known is false if the file has
// no such variable around the call. The type is empty if it isn't written.
func (s *javaScope) variableType(call *sitter.Node, name string) (typ string, known bool) {
	for scope := call.Parent(); scope != nil; scope = scope.Parent() {
		switch scope.Type() {
		case "block", "constructor_body", "switch_block_statement_group", "for_statement",
			"class_body", "interface_body", "enum_body_declarations":
			if typ, ok := s.declaredIn(scope)[name]; ok {
				return typ, true
			}
		case "enhanced_for_statement":
			if s.named(scope, name) {
				return s.typeOf(scope), true
			}
		case "catch_clause":
			if param := firstChildOfType(scope, "catch_formal_parameter"); param != nil && s.named(param, name) {
				if typ := firstChildOfType(param, "catch_type"); typ != nil {
					return javaWrittenType(typ.Content(s.src)), true
				}
				return "", true
			}
		case "try_with_resources_statement":
			resources := scope.ChildByFieldName("resources")
			if resources == nil || resources.StartByte() > call.StartByte() {
				continue
			}
			for i, count := 0, int(resources.NamedChildCount()); i < count; i++ {
				if resource := resources.NamedChild(i); s.named(resource, name) {
					return s.typeOf(resource), true
				}
			}
		case "lambda_expression", "method_declaration", "constructor_declaration", "record_declaration":
			params := scope.ChildByFieldName("parameters")
			if params == nil {
				continue
			}
			if params.Type() != "formal_parameters" {
				// The parameters of a lambda, without their types.
				if slices.Contains(strings.FieldsFunc(params.Content(s.src), func(r rune) bool { return strings.ContainsRune("(), \t\r\n", r) }), name) {
					return "", true
				}
				continue
			}
			for i, count := 0, int(params.NamedChildCount()); i < count; i++ {
				if param := params.NamedChild(i); s.named(param, name) {
					return s.typeOf(param), true
				}
			}
		}
	}
	return "", false
}

func (s *javaScope) named(decl *sitter.Node, name string) bool {
	id := decl.ChildByFieldName("name")
	return id != nil && id.Content(s.src) == name
}

func (s *javaScope) typeOf(decl *sitter.Node) string {
	if typ := decl.ChildByFieldName("type"); typ != nil && typ.Content(s.src) != "var" {
		return javaWrittenType(typ.Content(s.src))
	}
	return ""
}

// declaredIn returns the types of the variables that scope itself declares.
func (s *javaScope) declaredIn(scope *sitter.Node) map[string]string {
	if known, ok := s.variables[scope.StartByte()]; ok {
		return known
	}
	declared := map[string]string{}
	for i, count := 0, int(scope.NamedChildCount()); i < count; i++ {
		decl := scope.NamedChild(i)
		switch decl.Type() {
		case "local_variable_declaration", "field_declaration", "constant_declaration":
		default:
			continue
		}
		for j, parts := 0, int(decl.NamedChildCount()); j < parts; j++ {
			v := decl.NamedChild(j)
			if v.Type() != "variable_declarator" {
				continue
			}
			id := v.ChildByFieldName("name")
			if id == nil {
				continue
			}
			typ := s.typeOf(decl)
			if value := v.ChildByFieldName("value"); typ == "" && value != nil && value.Type() == "object_creation_expression" {
				typ = s.typeOf(value) // var x = new Foo()
			}
			declared[id.Content(s.src)] = typ
		}
	}
	s.variables[scope.StartByte()] = declared
	return declared
}

// javaWrittenType is a type without its type arguments and array brackets. Unlike
// normalizeJavaTypeName it keeps a package in front of the name.
func javaWrittenType(text string) string {
	text, _, _ = strings.Cut(text, "<")
	text = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(text), "[] "))
	if _, name := javaSplitName(text); name == "" || !isUpperASCII(name[0]) || strings.ContainsAny(text, " \t\r\n@") {
		return ""
	}
	return text
}

// fieldType is variableType for a field of the types around the call only.
func (s *javaScope) fieldType(call *sitter.Node, name string) (typ string, known bool) {
	for scope := call.Parent(); scope != nil; scope = scope.Parent() {
		switch scope.Type() {
		case "class_body", "interface_body", "enum_body_declarations":
			if typ, known = s.declaredIn(scope)[name]; known {
				return typ, true
			}
		}
	}
	return "", false
}

// stampTypeName records a receiver that reads like a type instead of a value:
// `Math`, `Map.Entry` or `java.lang.Math`. It can also be a constant of another
// file, so the resolver looks for both.
func (s *javaScope) stampTypeName(edge *graph.Edge, receiver string, isValue func(string) bool) {
	head, _, _ := strings.Cut(receiver, ".")
	_, name := javaSplitName(receiver)
	if head == "" || name == "" || head == "this" || head == "super" || strings.ContainsAny(receiver, "()[]<> \t\r\n\"'") || isValue(head) || !isUpperASCII(name[0]) {
		return
	}
	if len(s.statics[head]) > 0 {
		return // a constant that is imported by name
	}
	s.stamp(edge, "receiver_name", receiver, receiver)
}

// stampStaticImports records which types a call without a receiver may get its
// method from by a static import, and the types around the call, whose own
// methods go first. The type of an anonymous class counts as one around it.
func (s *javaScope) stampStaticImports(edge *graph.Edge, call *sitter.Node, name string) {
	owners := slices.Concat(s.statics[name], s.staticStars)
	if len(owners) == 0 || len(owners) > javaStarLimit {
		return
	}
	var around []string
	for scope := call.Parent(); scope != nil; scope = scope.Parent() {
		switch scope.Type() {
		case "class_declaration", "interface_declaration", "enum_declaration", "record_declaration":
			around = append(around, javaIdentifierName(scope, s.src))
		case "class_body":
			if created := scope.Parent(); created != nil && created.Type() == "object_creation_expression" {
				if typ := created.ChildByFieldName("type"); typ != nil {
					if _, base := javaSplitName(javaWrittenType(typ.Content(s.src))); base != "" {
						around = append(around, base)
					}
				}
			}
		}
	}
	edge.Meta = map[string]any{"java_static": strings.Join(owners, "\n"), "java_around": strings.Join(around, "\n")}
}

// stampReceiver records what the file says about the type that a call's method
// belongs to.
func (s *javaScope) stampReceiver(edge *graph.Edge, c javaDeferredCall, result *parser.ExtractionResult) {
	if !c.isSelector {
		s.stampStaticImports(edge, c.callNode, c.name)
		return
	}
	if object := c.callNode.ChildByFieldName("object"); object != nil && object.Type() == "class_literal" {
		s.stamp(edge, "receiver_type", "Class", "java.lang.Class")
		return
	}
	// `this.<field>` receivers resolve through the enclosing class's field types
	// exactly like the bare `<field>` spelling, so a DI-injected repository called
	// as `this.owners.x()` and `owners.x()` both stamp the field's declared type.
	recv := c.receiver
	head := strings.TrimSpace(recv[:strings.IndexAny(recv+".", ".([")])
	typ, known := s.variableType(c.callNode, head)
	if field, ok := strings.CutPrefix(recv, "this."); ok && field != "" && !strings.ContainsAny(field, ".([") {
		recv, head = field, field
		typ, known = s.fieldType(c.callNode, field)
	}
	// Without a variable around the call, one of that name elsewhere in the file is
	// a guess: a field that the class inherits can be there.
	vars, guess := s.fields, true
	switch {
	case known && typ != "":
		vars, guess = typeEnv{head: typ}, false
	case known: // its type isn't written
		vars = s.guesses
	}
	if strings.HasPrefix(strings.TrimSpace(recv[len(head):]), "(") {
		vars, guess = typeEnv{}, false // a method, which can have the name of a field
	}
	if typ, ok := vars[recv]; ok {
		s.stampType(edge, c.callNode, typ, guess)
		return
	}
	if strings.ContainsAny(c.receiver, ".(") {
		stampFactoryChainReceiver(edge, c.receiver, resolveChainType(c.receiver, vars, result))
		if typ, _ := edge.Meta["receiver_type"].(string); typ != "" {
			if _, _, here := s.typeVariable(c.callNode, typ); s.generics[typ] && !here {
				delete(edge.Meta, "receiver_type") // the T of another class
				return
			}
			s.stampType(edge, c.callNode, typ, guess && known)
			return
		}
	}
	s.stampTypeName(edge, c.receiver, func(name string) bool {
		_, elsewhere := vars[name]
		return known || elsewhere
	})
}
