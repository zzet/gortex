package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/nelua"
)

// NeluaExtractor indexes Nelua source without executing its preprocessor.
type NeluaExtractor struct{ lang *sitter.Language }

func NewNeluaExtractor() *NeluaExtractor     { return &NeluaExtractor{lang: nelua.GetLanguage()} }
func (*NeluaExtractor) Language() string     { return "nelua" }
func (*NeluaExtractor) Extensions() []string { return []string{".nelua"} }

func (e *NeluaExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	tree, err := parser.ParseFile(src, e.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	root := tree.RootNode()
	s := neluaSymbols{newSymbolEmitter(path, e.Language(), src, root, DocLangDashDash)}
	s.walk(root, path)
	return s.result, nil
}

type neluaSymbols struct{ *symbolEmitter }

func (s neluaSymbols) walk(n *sitter.Node, caller string) {
	switch n.Type() {
	case "preprocess_expression", "preprocess_name", "preprocessor":
		// The compiler runs these as Lua. They are not runtime calls.
		return
	case "function_declaration":
		recv, name := nelua.FunctionName(n, s.src)
		if fn := s.function(n, firstChildOfType(n, "function_body"), recv, name); fn != nil {
			caller = fn.ID
		}
	case "variable_declaration", "assignment_statement":
		s.bindings(n, caller)
		return
	case "call_expression":
		target := firstNonCommentNamedChild(n)
		recv, name := s.name(target)
		line := int(n.StartPoint().Row) + 1
		if recv == "" && name == "require" {
			if mod := s.module(n); mod != "" {
				edge := s.edge(s.file.ID, "unresolved::import::"+mod, graph.EdgeImports, line)
				if !strings.HasSuffix(s.file.ID, ".nelua") {
					edge.Meta = map[string]any{"nelua_require": true}
				}
			}
		} else {
			s.call(caller, recv, name, line)
		}
	}
	for child := range n.NamedChildren() {
		s.walk(child, caller)
	}
}

func (s neluaSymbols) name(n *sitter.Node) (receiver, name string) {
	if n == nil || n.IsMissing() {
		return "", ""
	}
	switch n.Type() {
	case "identifier":
		return "", n.Content(s.src)
	case "declaration_name", "member_expression":
		if n.Type() == "declaration_name" && strings.Contains(n.Content(s.src), "#|") {
			return "", ""
		}
		last := n.NamedChild(int(n.NamedChildCount()) - 1)
		if last == nil || last.Type() != "identifier" || last.IsMissing() {
			return "", ""
		}
		// Avoid retaining a whole expression for a call through e.g.
		// make_widget(...):show(). Its method name is still known.
		if n.EndByte()-n.StartByte() > 512 {
			return "*", last.Content(s.src)
		}
		text := string(s.src[n.StartByte():last.StartByte()])
		if i := strings.LastIndexAny(text, ".:"); i > 0 {
			return strings.TrimSpace(text[:i]), last.Content(s.src)
		}
	}
	return "", ""
}

func (s neluaSymbols) function(decl, body *sitter.Node, recv, name string) *graph.Node {
	kind := graph.KindFunction
	if recv != "" {
		kind = graph.KindMethod
	}
	fn := s.define(decl, kind, recv, name)
	if fn == nil {
		return nil
	}
	if body != nil {
		block := firstChildOfType(body, "block")
		if body.Type() == "lambda_expression" {
			block = firstChildOfType(body, "=>")
		} else if block == nil {
			block = firstChildOfType(body, "end")
		}
		s.signature(fn, decl, block)
		for c := range body.NamedChildren() {
			if block != nil && c.StartByte() >= block.StartByte() {
				break
			}
			switch c.Type() {
			case "parameter":
				s.typeRef(fn, paramTypeNode(c), graph.EdgeTypedAs)
			case "identifier", "declaration_name", "pointer_type", "array_type", "optional_type":
				s.typeRef(fn, c, graph.EdgeReferences)
			}
		}
	} else {
		s.signature(fn, decl, nil)
	}
	return fn
}

func (s neluaSymbols) typeRef(owner *graph.Node, typ *sitter.Node, kind graph.EdgeKind) {
	for typ != nil {
		switch typ.Type() {
		case "pointer_type", "array_type", "optional_type":
			typ = typ.NamedChild(int(typ.NamedChildCount()) - 1)
		case "identifier", "declaration_name":
			_, name := s.name(typ)
			switch name {
			case "", "boolean", "string", "number", "any", "auto", "void", "niltype", "nilptr", "pointer", "type", "integer", "uinteger", "isize", "usize",
				"int8", "int16", "int32", "int64", "int128", "uint8", "uint16", "uint32", "uint64", "uint128", "byte", "float32", "float64", "float128", "cstring":
				return
			default:
				s.edge(owner.ID, "unresolved::"+name, kind, int(typ.StartPoint().Row)+1)
			}
			return
		default:
			return
		}
	}
}

// Both declarations and assignments can introduce named functions or types.
// Pair each left-hand side with its own initializer before visiting the body.
func (s neluaSymbols) bindings(n *sitter.Node, caller string) {
	var names, values []*sitter.Node
	eq := firstChildOfType(n, "=")
	for child := range n.NamedChildren() {
		if child.Type() == "comment" {
			continue
		}
		if eq == nil || child.StartByte() < eq.StartByte() {
			names = append(names, child)
		} else {
			values = append(values, child)
		}
	}
	for i, binding := range names {
		var value *sitter.Node
		if i < len(values) {
			value = values[i]
		}
		id := binding
		if binding.Type() == "parameter" {
			id = binding.ChildByFieldName("name")
		}
		recv, name := s.name(id)
		owner := caller
		switch {
		case value != nil && value.Type() == "function_expression":
			if fn := s.function(n, firstChildOfType(value, "function_body"), recv, name); fn != nil {
				owner = fn.ID
			}
		case value != nil && value.Type() == "lambda_expression":
			if fn := s.function(n, value, recv, name); fn != nil {
				owner = fn.ID
			}
		case value != nil && value.Type() == "type_expression":
			s.declareType(n, firstNonCommentNamedChild(value), recv, name)
		case binding.Type() == "parameter" && caller == s.file.ID:
			if firstChildOfType(binding, "function_type") != nil && value == nil {
				s.function(n, nil, recv, name)
			} else {
				kind := graph.KindVariable
				if s.constant(binding) {
					kind = graph.KindConstant
				}
				if decl := s.define(n, kind, recv, name); decl != nil {
					s.typeRef(decl, paramTypeNode(binding), graph.EdgeTypedAs)
				}
			}
		}
		s.walk(binding, caller)
		if value != nil {
			s.walk(value, owner)
		}
	}
	for i := len(names); i < len(values); i++ {
		s.walk(values[i], caller)
	}
}

func (s neluaSymbols) constant(binding *sitter.Node) bool {
	if attrs := firstChildOfType(binding, "annotations"); attrs != nil {
		for attr := range attrs.NamedChildren() {
			if key := firstNonCommentNamedChild(attr); key != nil {
				switch key.Content(s.src) {
				case "const", "comptime":
					return true
				}
			}
		}
	}
	return false
}

func (s neluaSymbols) declareType(decl, typ *sitter.Node, recv, name string) {
	node := s.define(decl, graph.KindType, recv, name)
	if node == nil || typ == nil {
		return
	}
	node.Meta["type_kind"] = strings.TrimSuffix(typ.Type(), "_type")
	for member := range typ.NamedChildren() {
		var kind graph.NodeKind
		switch member.Type() {
		case "type_field":
			kind = graph.KindField
		case "enum_field":
			kind = graph.KindEnumMember
		default:
			continue
		}
		id := firstNonCommentNamedChild(member)
		if id == nil || id.Type() != "identifier" {
			continue
		}
		field := s.define(member, kind, node.QualName, id.Content(s.src))
		if field != nil && kind == graph.KindField {
			if t := paramTypeNode(member); t != nil {
				field.Meta["field_type"] = t.Content(s.src)
				s.typeRef(field, t, graph.EdgeTypedAs)
			}
		}
	}
}

// A literal string is a module dependency. Dynamic values, concatenations
// and preprocessor expressions cannot be resolved without running user code.
func (s neluaSymbols) module(call *sitter.Node) string {
	arg := call.NamedChild(int(call.NamedChildCount()) - 1)
	if arg != nil && arg.Type() == "arguments" {
		arg = firstNonCommentNamedChild(arg)
	}
	if arg == nil || arg.HasError() {
		return ""
	}
	switch arg.Type() {
	case "string":
		raw := arg.Content(s.src)
		if len(raw) >= 2 && raw[0] == raw[len(raw)-1] && (raw[0] == '\'' || raw[0] == '"') {
			return raw[1 : len(raw)-1]
		}
	case "long_string":
		raw := arg.Content(s.src)
		if len(raw) < 4 {
			return ""
		}
		if i := strings.IndexByte(raw[1:], '['); i >= 0 && len(raw) >= 2*(i+2) {
			return raw[i+2 : len(raw)-i-2]
		}
	}
	return ""
}
