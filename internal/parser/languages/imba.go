package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/imba"
)

// ImbaExtractor reads Imba's indentation-sensitive declarations and calls.
type ImbaExtractor struct{ lang *sitter.Language }

func NewImbaExtractor() *ImbaExtractor      { return &ImbaExtractor{lang: imba.GetLanguage()} }
func (*ImbaExtractor) Language() string     { return "imba" }
func (*ImbaExtractor) Extensions() []string { return []string{".imba", ".imba2"} }

func (e *ImbaExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	tree, err := parser.ParseFile(src, e.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	root := tree.RootNode()
	s := imbaSymbols{symbolEmitter: newSymbolEmitter(path, e.Language(), src, root, DocLangHash)}
	s.file.Meta = make(map[string]any)
	recordJSExports(root, src, s.file)
	// A lowercase tag can be referenced before its declaration.
	for child := range root.NamedChildren() {
		if child.Type() == "export_statement" {
			child = child.ChildByFieldName("declaration")
		}
		if child != nil && child.Type() == "tag_declaration" {
			if name := imba.Name(child.ChildByFieldName("name"), src); name != "" {
				if s.tags == nil {
					s.tags = make(map[string]bool)
				}
				s.tags[name] = true
			}
		}
	}
	s.scopes.imba = true
	s.walk(root, path, "")
	clearCollapsedJSShadows(s.result.Edges)
	if runner := DetectJSTSTestRunner(path, src, s.imports); runner != "" {
		s.file.Meta["test_runner"] = runner
	}
	return s.result, nil
}

type imbaSymbols struct {
	*symbolEmitter
	imports []string
	tags    map[string]bool
	scopes  jsScopeCache
}

// Tokens directly following a tag may include leading whitespace.
func (s *imbaSymbols) text(n *sitter.Node) string {
	return strings.TrimSpace(n.Content(s.src))
}

func (s *imbaSymbols) walk(n *sitter.Node, caller, receiver string) {
	switch n.Type() {
	case "import_statement", "export_statement":
		if spec := jsSingleStringContent(n.ChildByFieldName("source"), s.src); spec != "" {
			line := int(n.StartPoint().Row) + 1
			if n.Type() == "import_statement" {
				s.imports = append(s.imports, spec)
				emitJSImports(n, spec, s.file.ID, s.file.ID, line, s.src, s.result)
			} else {
				emitJSReExport(n, spec, s.file.ID, s.file.ID, s.file.Language, s.src, s.result)
			}
		}
	case "class_declaration", "tag_declaration", "mixin_declaration":
		if node := s.declaration(n, n, graph.KindType, "", "name"); node != nil {
			node.Meta["type_kind"] = strings.TrimSuffix(n.Type(), "_declaration")
			if base := firstChildOfType(n, "class_heritage"); base != nil {
				for t := range base.NamedChildren() {
					if t.Type() == "type_reference" && !t.IsMissing() {
						s.edge(node.ID, "unresolved::"+s.text(t), graph.EdgeExtends, int(t.StartPoint().Row)+1)
					}
				}
			}
			receiver = node.Name
		}
	case "function_declaration", "method_definition", "getter", "setter":
		kind := graph.KindFunction
		if receiver != "" {
			kind = graph.KindMethod
		}
		if fn := s.declaration(n, n, kind, receiver, "name"); fn != nil {
			s.signature(fn, n, n.ChildByFieldName("body"))
			caller, receiver = fn.ID, ""
		}
	case "field_definition", "leading_decorated_field_definition":
		if receiver != "" {
			if field := s.declaration(n, n, graph.KindField, receiver, "property"); field != nil {
				if t := n.ChildByFieldName("type"); t != nil {
					field.Meta["field_type"] = s.text(t)
				}
			}
		}
	case "variable_declarator":
		decl := n.Parent()
		if decl == nil {
			break
		}
		if value := n.ChildByFieldName("value"); value != nil && value.Type() == "arrow_function" {
			if fn := s.declaration(decl, n, graph.KindFunction, "", "name"); fn != nil {
				s.signature(fn, decl, value.ChildByFieldName("body"))
				caller = fn.ID
			}
		} else if caller == s.file.ID && receiver == "" {
			kind := graph.KindVariable
			if k := decl.ChildByFieldName("kind"); k != nil && k.Type() == "const" {
				kind = graph.KindConstant
			}
			s.declaration(decl, n, kind, "", "name")
		}
	case "call_expression", "bang_expression", "pad_call_expression", "parenless_call_expression",
		"parenless_call_statement", "parenless_do_statement", "parenless_member_call_expression", "parenless_named_call_expression":
		s.callExpression(n, caller)
	case "new_expression":
		if ctor := n.ChildByFieldName("constructor"); ctor != nil && ctor.Type() == "identifier" && !ctor.IsMissing() {
			s.edge(caller, "unresolved::"+s.text(ctor), graph.EdgeInstantiates, int(n.StartPoint().Row)+1)
		}
	case "tag_element":
		// HTML literals and <self> are not references to custom tags.
		if tag := n.ChildByFieldName("head"); tag != nil && tag.Type() == "tag_name" {
			name := s.text(tag)
			if s.tags[name] || strings.Contains(name, "-") || (len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z') {
				s.edge(caller, "unresolved::"+name, graph.EdgeInstantiates, int(n.StartPoint().Row)+1)
			}
		}
	}
	for child := range n.NamedChildren() {
		s.walk(child, caller, receiver)
	}
}

func (s *imbaSymbols) declaration(decl, binding *sitter.Node, kind graph.NodeKind, recv, field string) *graph.Node {
	name := imba.Name(binding.ChildByFieldName(field), s.src)
	node := s.define(decl, kind, recv, name)
	if node != nil {
		if p := decl.Parent(); p != nil && p.Type() == "export_statement" {
			node.Meta["exported"] = true
			node.Meta["visibility"] = "public"
			// Imba puts default declarations in the value field.
			if findChildByType(p, "default") != nil {
				s.file.Meta[graph.DefaultExportMeta] = node.Name
			}
		}
	}
	return node
}

func (s *imbaSymbols) callExpression(n *sitter.Node, caller string) {
	fn := n.ChildByFieldName("function")
	if fn == nil || fn.IsMissing() {
		return
	}
	line := int(n.StartPoint().Row) + 1
	switch fn.Type() {
	case "identifier":
		if spec := s.scopes.staticRequireSpec(n, s.src); spec != "" {
			s.edge(s.file.ID, "unresolved::import::"+spec, graph.EdgeImports, line)
			return
		}
		name := s.text(fn)
		edge := s.edge(caller, "unresolved::"+name, graph.EdgeCalls, line)
		s.scopes.stamp(edge, n, name, s.src)
	case "at_property_identifier":
		s.call(caller, "self", strings.TrimLeft(s.text(fn), "@"), line)
	case "member_expression":
		prop := fn.ChildByFieldName("property")
		if prop == nil || prop.Type() != "property_identifier" {
			return
		}
		recv := "*"
		if obj := fn.ChildByFieldName("object"); obj != nil && obj.EndByte()-obj.StartByte() <= 512 {
			recv = s.text(obj)
		}
		s.call(caller, recv, s.text(prop), line)
	}
}
