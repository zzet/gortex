package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

const rustAssertArcBinding = "std-arc:"

type rustAssertArcSite struct {
	caller, receiver, method string
	line                     int
}

// Track immutable, simple lets and field operands of the standard assertions
// in a function's outer block. In particular, token trees inside other macros
// and formatting arguments do not prove a read by the test.
func emitRustAssertedFields(root *sitter.Node, ranges []funcRange, file string, src []byte, result *parser.ExtractionResult) map[rustAssertArcSite]string {
	var arcSites map[rustAssertArcSite]string
	m := rustAssertionModule{src: src, blocked: map[string]bool{}, funcs: map[string]*sitter.Node{}, arcNames: map[string]bool{}}
	for n := range root.NamedChildren() {
		name := m.text(n.ChildByFieldName("name"))
		switch n.Type() {
		case "use_declaration":
			m.markNames(m.blocked, n)
			m.recordArcImport(n.ChildByFieldName("argument"))
		case "function_item":
			if _, exists := m.funcs[name]; exists { // e.g. conditional overloads
				m.funcs[name] = nil
			} else {
				m.funcs[name] = n
			}
		case "macro_definition", "mod_item", "extern_crate_declaration":
			m.blocked[name] = true
			if name == "std" || m.text(n.ChildByFieldName("alias")) == "std" {
				m.stdShadowed = true
			}
		}
	}
	for fn := range root.NamedChildren() {
		if fn.Type() != "function_item" || !strings.Contains(m.text(fn.ChildByFieldName("body")), "!") {
			continue
		}
		body := fn.ChildByFieldName("body")
		caller := findEnclosingFunc(ranges, int(fn.StartPoint().Row)+1)
		if body == nil || caller == "" {
			continue
		}
		shadow := m.functionShadows(fn)
		locals := map[string]string{}
		for statement := range body.NamedChildren() {
			switch statement.Type() {
			case "let_declaration":
				pat := statement.ChildByFieldName("pattern")
				if pat == nil || pat.Type() != "identifier" {
					// Destructuring can introduce a shadow. Don't guess its owner.
					clear(locals)
					continue
				}
				name := m.text(pat)
				value := m.assertedFieldPath(statement.ChildByFieldName("value"), locals, shadow, 0)
				if typ := statement.ChildByFieldName("type"); typ != nil {
					value = rustAssertionType(m.text(typ), shadow)
				}
				for child := range statement.NamedChildren() {
					if child.Type() == "mutable_specifier" {
						value = ""
					}
				}
				locals[name] = value
				continue
			case "expression_statement":
				statement = statement.NamedChild(0)
			}
			if statement == nil || statement.Type() != "macro_invocation" || len(locals) == 0 {
				continue
			}
			macro := m.text(statement.ChildByFieldName("macro"))
			if head, _, _ := strings.Cut(macro, "::"); shadow[head] || shadow[""] || m.blocked[head] || m.blocked[""] {
				continue
			}
			args := 0
			switch strings.TrimPrefix(strings.TrimPrefix(macro, "std::"), "core::") {
			case "assert", "debug_assert":
				args = 1
			case "assert_eq", "assert_ne", "debug_assert_eq", "debug_assert_ne":
				args = 2
			}
			for tree := range statement.NamedChildren() {
				if args == 0 || tree.Type() != "token_tree" {
					continue
				}
				m.scanAssertedFields(tree, args, locals, func(path string, field *sitter.Node) {
					result.Edges = append(result.Edges, &graph.Edge{From: caller, To: "unresolved::rust_assert_field/" + path,
						Kind: graph.EdgeReferences, FilePath: file, Line: int(field.StartPoint().Row) + 1,
						Meta: map[string]any{"via": "rust_assert_field", "rust_field_path": path}})
				}, func(owner, receiver string, method *sitter.Node) {
					if arcSites == nil {
						arcSites = make(map[rustAssertArcSite]string)
					}
					arcSites[rustAssertArcSite{caller, receiver, m.text(method), int(method.StartPoint().Row) + 1}] = owner
				})
			}
		}
	}
	return arcSites
}

func rustAssertionType(raw string, shadow map[string]bool) string {
	// Strip only lifetime arguments. In particular, Foo<T> and wrappers
	// cannot establish the value type without substituting parameters.
	if head, args, generic := strings.Cut(raw, "<"); generic {
		arg, closing := strings.CutSuffix(args, ">")
		if !closing || !strings.HasPrefix(strings.TrimSpace(arg), "'") || strings.ContainsAny(arg, ",<>") {
			return ""
		}
		raw = strings.TrimSpace(head)
	}
	for _, part := range strings.Split(raw, "::") {
		if part == "" || strings.ContainsAny(part, " /<>!&#[](){}\t\r\n") {
			return ""
		}
	}
	if head, _, _ := strings.Cut(raw, "::"); shadow[head] || shadow[""] {
		return ""
	}
	return raw
}

func (m rustAssertionModule) assertedFieldPath(n *sitter.Node, locals map[string]string, shadow map[string]bool, depth int) string {
	if n == nil || depth >= 12 {
		return ""
	}
	appendOp := func(base *sitter.Node, op string) string {
		if path := m.assertedFieldPath(base, locals, shadow, depth+1); path != "" && !strings.HasPrefix(path, rustAssertArcBinding) && strings.Count(path, "/") < 12 {
			return path + "/" + op
		}
		return ""
	}
	switch n.Type() {
	case "identifier":
		return locals[m.text(n)]
	case "await_expression":
		return appendOp(n.NamedChild(0), "await")
	case "field_expression":
		if field := n.ChildByFieldName("field"); field != nil && field.Type() == "field_identifier" {
			return appendOp(n.ChildByFieldName("value"), "field:"+m.text(field))
		}
	case "call_expression":
		fn := n.ChildByFieldName("function")
		if fn == nil {
			return ""
		}
		if fn.Type() == "field_expression" {
			if method := fn.ChildByFieldName("field"); method != nil && method.Type() == "field_identifier" {
				return appendOp(fn.ChildByFieldName("value"), "method:"+m.text(method))
			}
		}
		if arc := m.assertedArcConstructor(n, shadow); arc != "" {
			return rustAssertArcBinding + arc
		}
		if local := m.funcs[m.text(fn)]; fn.Type() == "identifier" && local != nil && !shadow[m.text(fn)] && !shadow[""] && len(rustTypeParams(local, m.src)) == 0 {
			raw := rustAssertionType(rustRawReturnType(local, m.src), shadow)
			if raw != "" && rustFnQualifiers(local, m.src)["is_async"] == true {
				return raw + "/async"
			}
			return raw
		}
	}
	return ""
}

func (m rustAssertionModule) scanAssertedFields(tree *sitter.Node, args int, locals map[string]string, emit func(string, *sitter.Node), emitArc func(string, string, *sitter.Node)) {
	// Only inspect the assertion operands. Child token trees (including
	// closures, blocks and nested macros) need their own scope proof.
	end := 1
	for ; end < int(tree.ChildCount())-1; end++ {
		child := tree.Child(end)
		if child.Type() == "," {
			args--
			if args == 0 {
				break
			}
		}
		if child.Type() == "|" || child.Type() == "let" {
			return
		}
	}
	for i := 1; i+2 < end; i++ {
		root, dot, field := tree.Child(i), tree.Child(i+1), tree.Child(i+2)
		if root.Type() != "identifier" || dot.Type() != "." || field.Type() != "identifier" {
			continue
		}
		if prev := tree.Child(i - 1).Type(); prev == "." || prev == "::" {
			continue
		}
		receiver := m.text(root)
		path := locals[receiver]
		owner, isArc := strings.CutPrefix(path, rustAssertArcBinding)
		if i+3 < end {
			next := tree.Child(i + 3)
			if next.Type() == "token_tree" && strings.HasPrefix(m.text(next), "(") {
				if isArc {
					emitArc(owner, receiver, field)
				}
				continue
			}
			if next.Type() == "=" || next.Type() == "::" {
				continue // assignment or qualified method call, not a field read
			}
		}
		if path != "" && !isArc {
			emit(path+"/field:"+m.text(field), field)
		}
	}
}

type rustAssertionModule struct {
	src         []byte
	blocked     map[string]bool
	funcs       map[string]*sitter.Node
	arcNames    map[string]bool
	stdShadowed bool
}

func (m rustAssertionModule) text(n *sitter.Node) string {
	if n == nil {
		return ""
	}
	return strings.TrimSpace(n.Content(m.src))
}

func (m rustAssertionModule) markNames(names map[string]bool, node *sitter.Node) {
	walkRustNodes(node, func(n *sitter.Node) bool {
		switch n.Type() {
		case "identifier", "shorthand_field_identifier":
			names[m.text(n)] = true
		case "use_wildcard":
			names[""] = true
		}
		return true
	})
}

// Refuse possible lexical shadows rather than interpreting nested scopes.
func (m rustAssertionModule) functionShadows(fn *sitter.Node) map[string]bool {
	names := map[string]bool{}
	walkRustNodes(fn, func(n *sitter.Node) bool {
		switch n.Type() {
		case "parameter", "let_declaration", "let_condition", "for_expression", "match_arm":
			m.markNames(names, n.ChildByFieldName("pattern"))
		case "use_declaration":
			m.markNames(names, n)
			return false
		case "macro_definition", "mod_item", "struct_item", "type_item", "enum_item":
			names[m.text(n.ChildByFieldName("name"))] = true
			return false
		case "function_item":
			if !n.Equal(fn) {
				names[m.text(n.ChildByFieldName("name"))] = true
				return false
			}
		case "macro_invocation", "closure_expression":
			return false
		}
		return true
	})
	return names
}
