package mcp

import (
	"strings"

	"github.com/alexaandru/go-sitter-forest/nu"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

var (
	nuTestGrammar    = sitter.NewLanguage(nu.GetLanguage())
	nuCommandHeads   = parser.MustPreparedQuery(`(command head: (cmd_identifier) @head)`, nuTestGrammar)
	rustHarnessCalls = parser.MustPreparedQuery(`(call_expression
		function: (field_expression value: (call_expression function: (identifier) @receiver arguments: (arguments) @ctor_args) field: (field_identifier) @method)
		arguments: (arguments . (_) @arg))`, rust.GetLanguage())
)

func rustField(n *sitter.Node, field string, src []byte) string {
	if v := n.ChildByFieldName(field); v != nil {
		return v.Content(src)
	}
	return ""
}

// Only plain and raw string literals. Don't reinterpret Rust escapes as Nu code.
func rustLiteral(n *sitter.Node, src []byte) string {
	if n == nil || (n.Type() != "string_literal" && n.Type() != "raw_string_literal") || n.NamedChildCount() != 1 {
		return ""
	}
	if content := n.NamedChild(0); content.Type() == "string_content" {
		return content.Content(src)
	}
	return ""
}

func rustCallerCommand(src []byte, caller *graph.Node) string {
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return ""
	}
	defer tree.Close()
	for impl := range tree.RootNode().NamedChildren() {
		if impl.Type() != "impl_item" || impl.HasError() || rustField(impl, "trait", src) != "Command" {
			continue
		}
		if receiver, _ := caller.Meta["receiver"].(string); receiver != "" && receiver != rustField(impl, "type", src) {
			continue
		}
		body := impl.ChildByFieldName("body")
		if body == nil {
			continue
		}
		var command string
		var run bool
		for method := range body.NamedChildren() {
			if method.Type() != "function_item" {
				continue
			}
			switch rustField(method, "name", src) {
			case "run":
				run = int(method.StartPoint().Row)+1 == caller.StartLine
			case "name":
				if block := method.ChildByFieldName("body"); block != nil && block.NamedChildCount() == 1 {
					command = rustLiteral(block.NamedChild(0), src)
				}
			}
		}
		if run && cargoIdent.MatchString(command) {
			return command
		}
	}
	return ""
}

// Walk only to the caller's enclosing statement; don't resolve names across
// blocks, closures, pattern bindings or mutable/shadowed locals.
func rustHarnessArgument(arg *sitter.Node, src []byte) string {
	if arg.Type() != "identifier" {
		return rustLiteral(arg, src)
	}
	name := arg.Content(src)
	stmt := arg
	for {
		parent := stmt.Parent()
		if parent == nil {
			return ""
		}
		switch parent.Type() {
		case "block":
			if owner := parent.Parent(); owner == nil || owner.Type() != "function_item" {
				return ""
			}
			for prev := stmt.PrevNamedSibling(); prev != nil; prev = prev.PrevNamedSibling() {
				if prev.Type() != "let_declaration" {
					continue
				}
				p := prev.ChildByFieldName("pattern")
				if p == nil || p.Type() != "identifier" {
					return ""
				}
				if p.Content(src) == name {
					for child := range prev.NamedChildren() {
						if child.Type() == "mutable_specifier" {
							return ""
						}
					}
					return rustLiteral(prev.ChildByFieldName("value"), src)
				}
			}
			return ""
		case "arguments", "call_expression", "field_expression", "try_expression", "let_declaration", "expression_statement":
			stmt = parent
		default:
			return ""
		}
	}
}

func rustPrecedingAttrs(n *sitter.Node, src []byte, visit func(string)) {
	for a := n.PrevNamedSibling(); a != nil; a = a.PrevNamedSibling() {
		switch a.Type() {
		case "attribute_item":
			visit(a.Content(src))
		case "line_comment", "block_comment":
		default:
			return
		}
	}
}

func rustUses(root *sitter.Node, src []byte, arg string) bool {
	for n := range root.NamedChildren() {
		if n.Type() == "use_declaration" && rustField(n, "argument", src) == arg {
			conditional := false
			rustPrecedingAttrs(n, src, func(string) { conditional = true })
			if !conditional {
				return true
			}
		}
	}
	return false
}

func rustHarnessInvokes(root *sitter.Node, src []byte, command string) bool {
	if !rustUses(root, src, "nu_test_support::prelude::*") {
		return false
	}
	for fn := range root.NamedChildren() {
		if fn.Type() != "function_item" {
			continue
		}
		test := false
		rustPrecedingAttrs(fn, src, func(attr string) { test = test || attr == "#[test]" || attr == "#[rstest]" })
		if !test {
			continue
		}
		found := false
		parser.EachMatch(rustHarnessCalls, fn, src, func(m parser.QueryResult) {
			c := m.Captures
			if found || c["receiver"].Text != "test" || c["ctor_args"].Node.NamedChildCount() != 0 {
				return
			}
			switch c["method"].Text {
			case "run", "run_with_data", "run_raw", "run_raw_with_data":
			default:
				return
			}
			code := rustHarnessArgument(c["arg"].Node, src)
			if !strings.Contains(code, command) {
				return
			}
			pipeline := []byte(code)
			tree, err := parser.ParseFile(pipeline, nuTestGrammar)
			if err != nil {
				return
			}
			defer tree.Close()
			if !tree.RootNode().HasError() {
				parser.EachMatch(nuCommandHeads, tree.RootNode(), pipeline, func(m parser.QueryResult) { found = found || m.Captures["head"].Text == command })
			}
		})
		if found {
			return true
		}
	}
	return false
}
