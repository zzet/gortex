package languages

import (
	"strconv"
	"strings"
	"unicode/utf8"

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
		recv, name := nelua.Name(target, s.src)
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
			// [size]T and array(T, size) put the element on opposite sides.
			if typ.Type() == "array_type" && firstChildOfType(typ, "array") != nil {
				typ = firstNonCommentNamedChild(typ)
			} else {
				typ = typ.NamedChild(int(typ.NamedChildCount()) - 1)
			}
		case "identifier", "declaration_name":
			_, name := nelua.Name(typ, s.src)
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
	names, values := nelua.Bindings(n)
	for i, binding := range names {
		var value *sitter.Node
		if i < len(values) {
			value = values[i]
		}
		recv, name := nelua.Name(binding, s.src)
		owner := caller
		switch {
		case value != nil && (value.Type() == "function_expression" || value.Type() == "lambda_expression"):
			// A nested assignment to self.x or obj.cb installs a callback
			// on a value. Walk its body under the enclosing caller below.
			if parent := n.Parent(); recv != "" && (parent == nil || parent.Type() != "source_file") {
				break
			}
			body := value
			if value.Type() == "function_expression" {
				body = firstChildOfType(value, "function_body")
			}
			if fn := s.function(value, body, recv, name); fn != nil {
				owner = fn.ID
				s.boundSignature(fn, n, binding)
			}
		case value != nil && value.Type() == "type_expression":
			decl := n
			if len(names) > 1 {
				decl = value // Keep the type's own fields within its range.
			}
			s.declareType(decl, firstNonCommentNamedChild(value), recv, name)
		case binding.Type() == "parameter" && caller == s.file.ID:
			decl := n
			if len(names) > 1 {
				// A single initializer may supply several values.
				decl = binding
			}
			if firstChildOfType(binding, "function_type") != nil && value == nil {
				s.function(decl, nil, recv, name)
			} else {
				kind := graph.KindVariable
				if s.constant(binding) {
					kind = graph.KindConstant
				}
				if node := s.define(decl, kind, recv, name); node != nil {
					s.typeRef(node, paramTypeNode(binding), graph.EdgeTypedAs)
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

// In a parallel assignment the binding and initializer are not contiguous.
// Keep the initializer's range and prepend only its own binding to the header.
func (s neluaSymbols) boundSignature(fn *graph.Node, stmt, binding *sitter.Node) {
	header, _ := fn.Meta["signature"].(string)
	if header == "" || binding.EndByte()-binding.StartByte() > 1024 {
		return
	}
	prefix := ""
	if stmt.Type() == "variable_declaration" {
		prefix = stmt.Child(0).Type() + " "
	}
	sig := prefix + binding.Content(s.src) + " = " + header
	if len(sig) <= 1024 {
		fn.Meta["signature"] = sig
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
			return neluaModuleString(raw[1 : len(raw)-1])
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

// neluaModuleString decodes a quoted require argument without evaluating code.
// Nelua uses decimal byte escapes, braced Unicode and \z whitespace removal.
// An invalid escape or a NUL byte cannot name a module.
func neluaModuleString(s string) string {
	if !strings.Contains(s, "\\") {
		if strings.IndexByte(s, 0) >= 0 {
			return ""
		}
		return s
	}
	var out strings.Builder
	for {
		head, tail, escaped := strings.Cut(s, "\\")
		out.WriteString(head)
		if !escaped {
			break
		}
		if len(tail) == 0 {
			return ""
		}
		c := tail[0]
		switch c {
		case 'z':
			s = strings.TrimLeft(tail[1:], " \t\r\n\v\f")
		case '\r', '\n':
			out.WriteByte('\n')
			s = tail[1:]
			if len(s) > 0 && s[0] != c && (s[0] == '\n' || s[0] == '\r') {
				s = s[1:]
			}
		case 'u':
			digits, rest, ok := strings.Cut(tail[1:], "}")
			if !ok || !strings.HasPrefix(digits, "{") {
				return ""
			}
			value, err := strconv.ParseUint(digits[1:], 16, 32)
			if err != nil || !utf8.ValidRune(rune(value)) {
				return ""
			}
			out.WriteRune(rune(value))
			s = rest
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			n := 1
			for n < 3 && n < len(tail) && tail[n] >= '0' && tail[n] <= '9' {
				n++
			}
			value, err := strconv.ParseUint(tail[:n], 10, 8)
			if err != nil {
				return ""
			}
			out.WriteByte(byte(value))
			s = tail[n:]
		case '\'', '"':
			out.WriteByte(c)
			s = tail[1:]
		case 'a', 'b', 'f', 'n', 'r', 't', 'v', '\\', 'x':
			// For the common byte escapes the Go and Nelua rules agree.
			value, _, rest, err := strconv.UnquoteChar(s[len(head):], 0)
			if err != nil {
				return ""
			}
			out.WriteByte(byte(value))
			s = rest
		default:
			return ""
		}
	}
	if strings.IndexByte(out.String(), 0) != -1 {
		return ""
	}
	return out.String()
}
