package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

type rustMacroModule struct {
	name       string
	line, end  int
	declOnly   bool
	visibility string
	atRoot     bool
}

// emitRustMacroModules mints module nodes for `mod` items spliced in by a
// macro invocation in item position (`feature! { mod task; }`). The
// token tree is opaque to the query pass, so without this the module
// never reaches the graph and every `crate::task::…` value path through
// it fails to resolve. Only an item-position invocation counts: a macro
// in expression position cannot declare a module, whatever tokens it
// carries, and a `mod` token inside an inline macro module's body
// belongs to that (opaque) body, not to this file's surface.
func emitRustMacroModules(root *sitter.Node, filePath, fileID string, src []byte, result *parser.ExtractionResult, seen map[string]bool) {
	walkRustNodes(root, func(n *sitter.Node) bool {
		if n.Type() != "macro_invocation" {
			return true
		}
		parent := n.Parent()
		if parent == nil || (parent.Type() != "source_file" && parent.Type() != "declaration_list") {
			return true
		}
		if mn := n.ChildByFieldName("macro"); mn != nil && rustMacroNeverDeclaresModule(mn.Content(src)) {
			return true // stringify!/quote! carry tokens as data, not items
		}
		var mods []rustMacroModule
		for i := 0; i < int(n.ChildCount()); i++ {
			if c := n.Child(i); c != nil && c.Type() == "token_tree" {
				scanRustMacroModuleTree(c, src, parent.Type() == "source_file", &mods)
			}
		}
		for _, mod := range mods {
			id, ok := disambiguateID(seen, filePath+"::"+mod.name, mod.line)
			if !ok {
				continue
			}
			meta := map[string]any{
				"visibility":  mod.visibility,
				"type_flavor": "module",
			}
			if mod.declOnly {
				meta["declaration_only"] = true
				if mod.atRoot {
					meta["rust_default_module_file"] = true
				}
			}
			if scope := rustEnclosingModulePath(n, src); scope != "" {
				meta["scope_mod"] = scope
			}
			result.Nodes = append(result.Nodes, &graph.Node{
				ID: id, Kind: graph.KindPackage, Name: mod.name,
				FilePath: filePath, StartLine: mod.line, EndLine: mod.end,
				Language: "rust", Meta: meta,
			})
			result.Edges = append(result.Edges, &graph.Edge{
				From: fileID, To: id, Kind: graph.EdgeDefines,
				FilePath: filePath, Line: mod.line,
			})
		}
		return true
	})
}

// rustMacroNeverDeclaresModule reports macros whose token trees are data
// (stringify!, quote!, cfg!, …) rather than spliced items.
func rustMacroNeverDeclaresModule(name string) bool {
	last := rustLastPathSegment(name)
	return rustPatternMacros[last] || last == "quote"
}

func isRustMacroTokenLeaf(c *sitter.Node) bool {
	if c == nil || c.Type() == "token_tree" {
		return false
	}
	switch c.Type() {
	case "string_literal", "character_literal", "comment", "integer_literal", "float_literal":
		return false
	}
	return c.NamedChildCount() == 0
}

func scanRustMacroModuleTree(tt *sitter.Node, src []byte, atRoot bool, out *[]rustMacroModule) {
	for i := 0; i < int(tt.ChildCount()); i++ {
		c := tt.Child(i)
		if c == nil {
			continue
		}
		if c.Type() == "token_tree" {
			scanRustMacroModuleTree(c, src, atRoot, out)
			continue
		}
		// A nested data macro's body is not an item surface either.
		if isRustMacroTokenLeaf(c) && rustMacroNeverDeclaresModule(c.Content(src)) {
			if bang, body := tt.Child(i+1), tt.Child(i+2); bang != nil && bang.Content(src) == "!" && body != nil && body.Type() == "token_tree" {
				i += 2
				continue
			}
		}
		// Keywords such as `mod`/`pub` arrive as anonymous tokens in a
		// token tree, not as identifier nodes.
		if !isRustMacroTokenLeaf(c) || c.Content(src) != "mod" {
			continue
		}
		nameNode := tt.Child(i + 1)
		if !isRustMacroTokenLeaf(nameNode) || !isRustModuleName(nameNode.Content(src)) {
			continue
		}
		after := tt.Child(i + 2)
		if after == nil {
			continue
		}
		declOnly := after.Content(src) == ";"
		inline := after.Type() == "token_tree" && strings.HasPrefix(after.Content(src), "{")
		if !declOnly && !inline {
			continue
		}
		mod := rustMacroModule{
			name:       nameNode.Content(src),
			line:       int(c.StartPoint().Row) + 1,
			end:        int(after.EndPoint().Row) + 1,
			declOnly:   declOnly,
			visibility: VisibilityPrivate,
			atRoot:     atRoot,
		}
		if i > 0 {
			prev := tt.Child(i - 1)
			switch {
			case prev == nil:
			case prev.Content(src) == "pub":
				mod.visibility = VisibilityPublic
			case prev.Type() == "token_tree" && i > 1 && tt.Child(i-2) != nil && tt.Child(i-2).Content(src) == "pub":
				text := prev.Content(src)
				if strings.HasPrefix(text, "(crate)") || strings.HasPrefix(text, "(super") || strings.HasPrefix(text, "(in") {
					mod.visibility = VisibilityInternal
				} else {
					mod.visibility = VisibilityPublic
				}
			case prev.Type() == "token_tree":
				mod.atRoot = false // an attribute or grouping may redirect the file
			case prev.Content(src) == ";" || prev.Content(src) == "{" || prev.Content(src) == "}":
			default:
				continue
			}
		}
		*out = append(*out, mod)
		if inline {
			i += 2 // the inline body is opaque; its inner items are not this surface
		}
	}
}

func isRustModuleName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || i > 0 && '0' <= r && r <= '9' {
			continue
		}
		return false
	}
	return true
}
