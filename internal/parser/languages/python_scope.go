package languages

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// pyScope holds the names one module, class, function, lambda or
// comprehension binds. What a name means at a call is decided here, by
// Python's own rule: the innermost scope that binds it, passing over the
// classes around a function. A file-wide table gives another function's
// import or value to a parameter of the same name.
type pyScope struct {
	parent *pyScope
	kind   pyScopeKind
	names  map[string]*pyName
	// outer sends a name declared `global` or `nonlocal` to its scope.
	outer map[string]*pyScope
	// modules holds the dotted modules the file imports, with or without an alias,
	// parent packages included: `import a.b.c` adds `a.b` and `a.b.c`. All
	// scopes of a file share it.
	modules map[string]bool
}

type pyScopeKind int

const (
	pyFunctionScope pyScopeKind = iota // also module and lambda
	pyClassScope
	pyComprehensionScope
)

// pyName is everything one scope binds a name to. The scope is read without
// following the control flow, so an import wins over other bindings beside it
// (`try: import x` / `except ImportError: x = None`).
type pyName struct {
	importPath string // dotted path an absolute import binds
	relative   *pyRelativeBinding
	values     []pyValue
	builtin    *string // cached builtinType
	// classAfterImport is set while a class statement that always runs, below the
	// imports of the name in its scope, is what the name means.
	classAfterImport bool
}

// A relative import keeps the module (including leading dots) separate
// from the original name, even when the local binding is an alias.
type pyRelativeBinding struct {
	module, name string
}

// pyValue is one binding that isn't an import. With neither a type nor a
// value that says more, the name can hold any object.
type pyValue struct {
	scope    *pyScope
	typ      *sitter.Node // written annotation
	value    *sitter.Node // assigned expression
	builtin  string       // type the syntax fixes: *args, **kwargs
	class    bool         // a class definition
	function bool         // a function definition
}

// pyScopes tells the scope each call and decorator of a file runs in.
type pyScopes struct {
	module  *pyScope
	calls   map[uintptr]*pyScope // by node ID
	bodies  map[uintptr]*pyScope // of functions, lambdas, classes and comprehensions, by node ID
	classes map[string]int       // class definitions per name, nested ones too
}

func buildPyScopes(root *sitter.Node, src []byte, parents map[uintptr][]*graph.Edge) *pyScopes {
	scopes := &pyScopes{module: newPyScope(nil, pyFunctionScope), calls: map[uintptr]*pyScope{}, bodies: map[uintptr]*pyScope{}, classes: map[string]int{}}
	if root != nil {
		(&pyScopeWalk{src: src, calls: scopes.calls, bodies: scopes.bodies, classes: scopes.classes, parents: parents}).children(root, scopes.module)
	}
	return scopes
}

// of returns the scope of a call. One the walk didn't reach, in code with a
// syntax error, sees the names of the module.
func (p *pyScopes) of(call *sitter.Node) *pyScope {
	if s := p.calls[call.Id()]; s != nil {
		return s
	}
	return p.module
}

// around returns the scope in which a name is read. Defaults, annotations and base
// classes belong to the scope around the function or class.
func (p *pyScopes) around(name *sitter.Node) *pyScope {
	for n, up := name, name.Parent(); up != nil; n, up = up, up.Parent() {
		body := p.bodies[up.Id()]
		if body == nil {
			continue
		}
		if part := up.ChildByFieldName("body"); body.kind == pyComprehensionScope || part != nil && part.Equal(n) {
			return body
		}
	}
	return p.module
}

// meansNoFunction reports whether an identifier can't mean a function: the name of
// a keyword argument or of a parameter, or a name that the innermost scope binding
// it gives only to something else, such as a parameter or a variable. A member can't
// either where it is an object of the program (isPyObjectMember).
func (p *pyScopes) meansNoFunction(n *sitter.Node, src []byte) bool {
	if n.Type() == "attribute" {
		return isPyObjectMember(n, src)
	}
	if n.Type() != "identifier" {
		return false
	}
	if up := n.Parent(); up != nil {
		is := func(field string) bool {
			part := up.ChildByFieldName(field)
			return part != nil && part.Equal(n)
		}
		switch up.Type() {
		case "attribute":
			if is("attribute") {
				return isPyObjectMember(up, src)
			}
		case "keyword_argument", "default_parameter", "typed_default_parameter":
			if is("name") {
				return true
			}
		case "parameters", "lambda_parameters", "typed_parameter":
			return true
		}
	}
	bound := p.around(n).lookup(n.Content(src))
	return bound != nil && !slices.ContainsFunc(bound.values, func(v pyValue) bool { return v.function })
}

// isPyObjectMember reports whether a member is read off an object that another
// expression gives, as in `self.parent.command`, or is itself read further, as in
// `ctx.command.name`. Such a member is data of the object, not a method of that name
// in this file. For `x.cb` alone, whose cb it is stays unknown.
func isPyObjectMember(member *sitter.Node, src []byte) bool {
	if up := member.Parent(); up != nil && up.Type() == "attribute" {
		if object := up.ChildByFieldName("object"); object != nil && object.Equal(member) {
			return true
		}
	}
	object := member.ChildByFieldName("object")
	return object != nil && object.Type() != "identifier" && object.Content(src) != "super()"
}

// isModuleClass reports whether name, where scope s runs, can only be a class
// that the module defines. Method IDs don't tell a nested class from it, so a
// second class of that name anywhere in the file makes the answer no.
func (p *pyScopes) isModuleClass(s *pyScope, name string) bool {
	n := s.lookup(name)
	return n != nil && n == p.module.names[name] && n.importPath == "" && n.relative == nil &&
		len(n.values) == 1 && n.values[0].class && p.classes[name] == 1
}

func newPyScope(parent *pyScope, kind pyScopeKind) *pyScope {
	s := &pyScope{parent: parent, kind: kind, names: map[string]*pyName{}}
	if parent != nil {
		s.modules = parent.modules
	} else {
		s.modules = map[string]bool{}
	}
	return s
}

// lookup returns what name is bound to where scope s runs, nil for a built-in
// name and for one the file doesn't bind.
func (s *pyScope) lookup(name string) *pyName {
	for cur := s; cur != nil; cur = cur.parent {
		if cur != s && cur.kind == pyClassScope {
			continue
		}
		if o := cur.outer[name]; o != nil {
			return o.lookup(name)
		}
		if n := cur.names[name]; n != nil {
			return n
		}
	}
	return nil
}

// lookupImport returns the module path behind a call's receiver or name. Only
// the first part of a dotted receiver (`os.path`) is a name; the parts after
// it count as far as the file imports them as a module.
func (s *pyScope) lookupImport(receiver string) (string, bool) {
	head, _, _ := strings.Cut(receiver, ".")
	n := s.lookup(head)
	if n == nil || n.importPath == "" {
		return "", false
	}
	if n.importPath == head {
		for m := receiver; len(m) > len(head); m = m[:strings.LastIndexByte(m, '.')] {
			if s.modules[m] {
				return m, true
			}
		}
	}
	return n.importPath, true
}

// isRelativeImport reports whether a relative import binds the receiver.
func (s *pyScope) isRelativeImport(receiver string) bool {
	head, _, _ := strings.Cut(receiver, ".")
	n := s.lookup(head)
	return n != nil && n.relative != nil
}

// relativeCall maps a call through a relative import to a module stem and
// symbol. In `from . import m; m.f()` the imported name is itself a module.
func (s *pyScope) relativeCall(filePath string, c *pyDeferredCall) (stem, name string) {
	local := c.name
	if c.isAttr {
		local = c.receiver
	}
	n := s.lookup(local)
	if n == nil || n.relative == nil {
		return "", ""
	}
	b := n.relative
	module := strings.TrimLeft(b.module, ".")
	// Only `from . import m` names a module here. A name imported
	// from a module may be a class or object (`User.create()`), so
	// keep those calls on the ordinary member path.
	if c.isAttr && module != "" {
		return "", ""
	}
	// An optional extension can have a local Python fallback under
	// except ImportError. Leave the call available to that definition.
	for _, v := range n.values {
		if v.function {
			return "", ""
		}
	}
	stem = pyResolveRelativeStem(filePath, len(b.module)-len(module), module)
	if c.isAttr && stem != "" {
		return stem + "/" + b.name, c.name
	}
	return stem, b.name
}

func (s *pyScope) name(name string) *pyName {
	if o := s.outer[name]; o != nil {
		s = o
	}
	n := s.names[name]
	if n == nil {
		n = &pyName{}
		s.names[name] = n
	}
	return n
}

func (s *pyScope) bind(name string, v pyValue) {
	if name == "" {
		return
	}
	v.scope = s
	n := s.name(name)
	n.values = append(n.values, v)
}

type pyScopeWalk struct {
	src     []byte
	calls   map[uintptr]*pyScope
	bodies  map[uintptr]*pyScope
	classes map[string]int
	parents map[uintptr][]*graph.Edge
}

func (w *pyScopeWalk) children(n *sitter.Node, s *pyScope) {
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		w.visit(n.NamedChild(i), s)
	}
}

func (w *pyScopeWalk) visit(n *sitter.Node, s *pyScope) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "call", "decorator":
		w.calls[n.Id()] = s
	case "function_definition":
		w.targets(n.ChildByFieldName("name"), s, pyValue{function: true})
		s = w.typeParams(n, s)
		inner := newPyScope(s, pyFunctionScope)
		w.bodies[n.Id()] = inner
		w.params(n.ChildByFieldName("parameters"), s, inner)
		w.visit(n.ChildByFieldName("return_type"), s)
		w.visit(n.ChildByFieldName("body"), inner)
		return
	case "lambda":
		inner := newPyScope(s, pyFunctionScope)
		w.bodies[n.Id()] = inner
		w.params(n.ChildByFieldName("parameters"), s, inner)
		w.visit(n.ChildByFieldName("body"), inner)
		return
	case "class_definition":
		stampPythonParentImports(w.parents[n.Id()], s)
		if name := n.ChildByFieldName("name"); name != nil {
			w.classes[name.Content(w.src)]++
			w.targets(name, s, pyValue{class: true})
			s.name(name.Content(w.src)).classAfterImport = pyAlwaysRuns(n)
		}
		s = w.typeParams(n, s)
		w.visit(n.ChildByFieldName("superclasses"), s)
		inner := newPyScope(s, pyClassScope)
		w.bodies[n.Id()] = inner
		w.visit(n.ChildByFieldName("body"), inner)
		return
	case "list_comprehension", "set_comprehension", "dictionary_comprehension", "generator_expression":
		w.comprehension(n, s)
		return
	case "assignment":
		left := n.ChildByFieldName("left")
		w.targets(left, s, pyValue{typ: n.ChildByFieldName("type"), value: n.ChildByFieldName("right")})
	case "named_expression":
		// A walrus in a comprehension binds in the function around it.
		owner := s
		for owner.kind == pyComprehensionScope {
			owner = owner.parent
		}
		w.targets(n.ChildByFieldName("name"), owner, pyValue{value: n.ChildByFieldName("value")})
	case "for_statement":
		w.targets(n.ChildByFieldName("left"), s, pyValue{})
	case "as_pattern", "except_clause":
		w.targets(n.ChildByFieldName("alias"), s, pyValue{})
	case "case_pattern", "keyword_pattern", "splat_pattern":
		// A bare name in a pattern captures; a dotted one is a constant.
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			c := n.NamedChild(i)
			if c == nil || (c.Type() != "dotted_name" && (c.Type() != "identifier" || n.Type() == "keyword_pattern")) {
				continue
			}
			if name := c.Content(w.src); !strings.Contains(name, ".") {
				s.bind(name, pyValue{})
			}
		}
	case "type_alias_statement":
		// `type A[T] = ...` binds A here; its parameters are types only.
		w.firstName(n.ChildByFieldName("left"), s)
	case "global_statement", "nonlocal_statement":
		w.declareOuter(n, s)
		return
	case "import_statement", "import_from_statement":
		w.imports(n, s)
		return
	}
	w.children(n, s)
}

// isClassOfFile reports that the name means a class statement of the file where the walk is.
func (n *pyName) isClassOfFile() bool {
	return len(n.values) > 0 && n.values[len(n.values)-1].class &&
		(n.classAfterImport || n.importPath == "" && n.relative == nil)
}

// pyAlwaysRuns reports a class statement directly in the body of a module, a
// function or a class. One below `if`, `try` or `except` may be what stands in
// for an import that failed.
func pyAlwaysRuns(class *sitter.Node) bool {
	parent := class.Parent()
	if parent != nil && parent.Type() == "decorated_definition" {
		parent = parent.Parent()
	}
	if parent != nil && parent.Type() == "block" {
		parent = parent.Parent()
	}
	if parent == nil {
		return false
	}
	switch parent.Type() {
	case "module", "function_definition", "class_definition":
		return true
	}
	return false
}

// typeParams returns the scope that holds the type parameters of a function or
// class (`def f[T]`), s if it has none.
func (w *pyScopeWalk) typeParams(def *sitter.Node, s *pyScope) *pyScope {
	params := def.ChildByFieldName("type_parameters")
	if params == nil {
		return s
	}
	inner := newPyScope(s, pyFunctionScope)
	for i, nc := 0, int(params.NamedChildCount()); i < nc; i++ {
		w.firstName(params.NamedChild(i), inner)
	}
	return inner
}

// firstName binds the first identifier of a subtree.
func (w *pyScopeWalk) firstName(n *sitter.Node, s *pyScope) bool {
	if n == nil {
		return false
	}
	if n.Type() == "identifier" {
		s.bind(n.Content(w.src), pyValue{})
		return true
	}
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		if w.firstName(n.NamedChild(i), s) {
			return true
		}
	}
	return false
}

func (w *pyScopeWalk) comprehension(n *sitter.Node, s *pyScope) {
	inner := newPyScope(s, pyComprehensionScope)
	w.bodies[n.Id()] = inner
	first := true
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		c := n.NamedChild(i)
		if c == nil {
			continue
		}
		if c.Type() != "for_in_clause" {
			w.visit(c, inner)
			continue
		}
		w.targets(c.ChildByFieldName("left"), inner, pyValue{})
		// The first iterable is evaluated outside the comprehension.
		in := inner
		if first {
			in, first = s, false
		}
		w.visit(c.ChildByFieldName("right"), in)
	}
}

// params binds a parameter list in inner. Defaults and annotations are
// evaluated in the scope around the function.
func (w *pyScopeWalk) params(params *sitter.Node, s, inner *pyScope) {
	if params == nil {
		return
	}
	for i, nc := 0, int(params.NamedChildCount()); i < nc; i++ {
		p := params.NamedChild(i)
		if p == nil {
			continue
		}
		target, v := p, pyValue{typ: p.ChildByFieldName("type")}
		switch p.Type() {
		case "default_parameter", "typed_default_parameter":
			target = p.ChildByFieldName("name")
		case "typed_parameter":
			target = p.NamedChild(0)
		}
		if target == nil {
			continue
		}
		switch target.Type() {
		case "list_splat_pattern":
			// The annotation is the type of one argument.
			target, v = target.NamedChild(0), pyValue{builtin: "tuple"}
		case "dictionary_splat_pattern":
			target, v = target.NamedChild(0), pyValue{builtin: "dict"}
		}
		w.targets(target, inner, v)
		w.visit(p.ChildByFieldName("type"), s)
		w.visit(p.ChildByFieldName("value"), s)
	}
}

// targets binds the names of an assignment target. Only a single name takes
// the value as it is; unpacking hands out parts nobody knows the type of.
func (w *pyScopeWalk) targets(n *sitter.Node, s *pyScope, v pyValue) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "identifier":
		s.bind(n.Content(w.src), v)
	case "pattern_list", "tuple_pattern", "list_pattern", "tuple", "list", "expression_list",
		"parenthesized_expression", "list_splat_pattern", "as_pattern_target":
		for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
			w.targets(n.NamedChild(i), s, pyValue{})
		}
	}
}

func (w *pyScopeWalk) declareOuter(n *sitter.Node, s *pyScope) {
	owner := s.parent
	if n.Type() == "global_statement" {
		for owner != nil && owner.parent != nil {
			owner = owner.parent
		}
	} else {
		for owner != nil && owner.kind == pyClassScope {
			owner = owner.parent
		}
	}
	if owner == nil {
		return
	}
	if s.outer == nil {
		s.outer = map[string]*pyScope{}
	}
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		if c := n.NamedChild(i); c != nil && c.Type() == "identifier" {
			s.outer[c.Content(w.src)] = owner
		}
	}
}

func (w *pyScopeWalk) imports(n *sitter.Node, s *pyScope) {
	module := n.ChildByFieldName("module_name")
	prefix, relative := "", false
	if module != nil {
		relative = module.Type() == "relative_import"
		prefix = module.Content(w.src)
		if !relative {
			prefix += "."
		}
	}
	for i, nc := 0, int(n.NamedChildCount()); i < nc; i++ {
		c := n.NamedChild(i)
		if c == nil || (module != nil && c.Equal(module)) {
			continue
		}
		var path, name string
		switch c.Type() {
		case "dotted_name":
			path = c.Content(w.src)
			name, _, _ = strings.Cut(path, ".")
			// `import os.path` binds `os`, the package.
			for m := path; len(m) > len(name); m = m[:strings.LastIndexByte(m, '.')] {
				s.modules[m] = true
			}
			path = name
		case "aliased_import":
			if p, a := c.ChildByFieldName("name"), c.ChildByFieldName("alias"); p != nil && a != nil {
				path, name = p.Content(w.src), a.Content(w.src)
				// `import a.b as c` loads a.b too, though it binds only c.
				head, _, _ := strings.Cut(path, ".")
				for m := path; len(m) > len(head); m = m[:strings.LastIndexByte(m, '.')] {
					s.modules[m] = true
				}
			}
		}
		if name == "" {
			continue
		}
		b := s.name(name)
		b.classAfterImport = false
		if relative {
			b.importPath = ""
			b.relative = &pyRelativeBinding{module: prefix, name: path}
		} else {
			b.relative = nil
			b.importPath = prefix + path
		}
	}
}

// pyBuiltinTypes are the built-in types whose methods a project can't define.
var pyBuiltinTypes = map[string]bool{
	"dict": true, "list": true, "set": true, "frozenset": true, "tuple": true,
	"str": true, "bytes": true, "bytearray": true,
	"int": true, "float": true, "complex": true, "bool": true,
}

// pyTypingBuiltins are the names typing gives to some of them. Mapping,
// Sequence and the like stay out: a class of the project can be one.
var pyTypingBuiltins = map[string]string{
	"typing.Dict": "dict", "typing.List": "list", "typing.Set": "set",
	"typing.FrozenSet": "frozenset", "typing.Tuple": "tuple",
}

// receiverBuiltin returns the built-in type a call's receiver certainly has,
// or "": a literal, or a name that the file declares as one or only ever
// gives such values.
func (s *pyScope) receiverBuiltin(receiver *sitter.Node, src []byte) string {
	if receiver == nil {
		return ""
	}
	if receiver.Type() != "identifier" {
		return s.valueBuiltin(receiver, src)
	}
	n := s.lookup(receiver.Content(src))
	if n == nil || n.importPath != "" || n.relative != nil {
		return ""
	}
	if n.builtin == nil {
		t := n.builtinType(src)
		n.builtin = &t
	}
	return *n.builtin
}

func (n *pyName) builtinType(src []byte) string {
	var declared, assigned []string
	for _, v := range n.values {
		switch {
		case v.typ != nil:
			declared = append(declared, v.scope.annotationBuiltin(v.typ.Content(src)))
		case v.builtin != "":
			assigned = append(assigned, v.builtin)
		default:
			assigned = append(assigned, v.scope.valueBuiltin(v.value, src))
		}
	}
	// A declaration says what every value is.
	if len(declared) > 0 {
		return pySameType(declared)
	}
	return pySameType(assigned)
}

func pySameType(types []string) string {
	if len(types) == 0 {
		return ""
	}
	for _, t := range types[1:] {
		if t != types[0] {
			return ""
		}
	}
	return types[0]
}

func (s *pyScope) valueBuiltin(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type() {
	case "dictionary", "dictionary_comprehension":
		return "dict"
	case "list", "list_comprehension":
		return "list"
	case "set", "set_comprehension":
		return "set"
	case "tuple":
		return "tuple"
	case "string", "concatenated_string":
		text := n.Content(src)
		if i := strings.IndexAny(text, `"'`); i > 0 && strings.ContainsAny(text[:i], "bB") {
			return "bytes"
		}
		return "str"
	case "call":
		if fn := n.ChildByFieldName("function"); fn != nil && fn.Type() == "identifier" {
			return s.builtinNamed(fn.Content(src))
		}
	}
	return ""
}

// annotationBuiltin reads a written type. Optional and `| None` keep the
// type of the value; a union of two types has no single one.
func (s *pyScope) annotationBuiltin(t string) string {
	t = strings.TrimSpace(t)
	if len(t) >= 2 && (t[0] == '"' || t[0] == '\'') && t[len(t)-1] == t[0] {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	union := splitPyTopLevel(t, '|')
	if len(union) == 1 {
		open := strings.IndexByte(t, '[')
		if open < 0 || !strings.HasSuffix(t, "]") {
			return s.builtinNamed(t)
		}
		args := splitPyTopLevel(t[open+1:len(t)-1], ',')
		switch pyUnqualified(strings.TrimSpace(t[:open])) {
		case "Optional", "Final", "ClassVar", "Annotated":
			return s.annotationBuiltin(args[0])
		case "Union":
			union = args
		default:
			return s.builtinNamed(strings.TrimSpace(t[:open]))
		}
	}
	var types []string
	for _, part := range union {
		if part = strings.TrimSpace(part); part != "" && part != "None" {
			types = append(types, s.annotationBuiltin(part))
		}
	}
	return pySameType(types)
}

// builtinNamed returns the built-in type a type name stands for in scope s. A
// class or import of the same name takes its place.
func (s *pyScope) builtinNamed(name string) string {
	head, rest, dotted := strings.Cut(name, ".")
	n := s.lookup(head)
	switch {
	case n == nil && !dotted && pyBuiltinTypes[name]:
		return name
	case n == nil || n.importPath == "":
		return ""
	case dotted:
		return pyTypingBuiltins[n.importPath+"."+rest]
	}
	return pyTypingBuiltins[n.importPath]
}
