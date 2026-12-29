package languages

import (
	"strconv"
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
	path       string
	blocked    bool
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
		if n.Type() == "attribute_item" && strings.Contains(n.Content(src), "proc_macro") {
			noteRustHiddenNames(result)
		}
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
		if outer := parent.Parent(); outer == nil || outer.Type() == "mod_item" {
			noteRustHiddenNames(result)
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
				switch {
				case mod.blocked:
					meta["rust_mount_blocked"] = true
				case mod.path != "":
					meta["rust_module_path"] = mod.path
				case mod.atRoot:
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

// noteRustHiddenNames records on the file node that a type which the file does not
// show may still be meant by a path into it: a macro stands where items do and can
// declare or re-export any name, or the file declares procedural macros, and those
// have the names of traits elsewhere. In any other file the name is missing.
func noteRustHiddenNames(result *parser.ExtractionResult) {
	for _, n := range result.Nodes {
		if n.Kind == graph.KindFile {
			if n.Meta == nil {
				n.Meta = map[string]any{}
			}
			n.Meta["rust_hidden_names"] = true
			return
		}
	}
}

// rustMacroNeverDeclaresModule reports macros whose token trees are data
// (stringify!, quote!, cfg!, …) rather than spliced items.
func rustMacroNeverDeclaresModule(name string) bool {
	last := rustLastPathSegment(name)
	// Unlike a cfg! predicate, cfg_if! has item-bearing branches.
	return last == "quote" || last != "cfg_if" && rustPatternMacros[last]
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
		if !isRustMacroTokenLeaf(nameNode) {
			continue
		}
		// A raw identifier name (mod r#type;) loses its r# prefix.
		modName := strings.TrimPrefix(nameNode.Content(src), "r#")
		if !isRustModuleName(modName) {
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
			name:       modName,
			line:       int(c.StartPoint().Row) + 1,
			end:        int(after.EndPoint().Row) + 1,
			declOnly:   declOnly,
			visibility: VisibilityPrivate,
			atRoot:     atRoot,
		}
		// Scan backwards over the tokens that can precede `mod` in an
		// item: comments, attributes and visibility, stacked in any of
		// the orders a macro token tree may carry. Only a #[path]
		// attribute (or an unrecognized grouping) moves the module file;
		// #[cfg] and friends leave the default location. Anything else
		// is not this item's prefix, so the tokens are not a declaration
		// spliced at item position here.
		skip := false
		for j := i - 1; j >= 0 && !skip; {
			prev := tt.Child(j)
			if prev == nil {
				break
			}
			text := prev.Content(src)
			switch {
			case isRustCommentToken(prev):
				j--
			case prev.Type() == "token_tree" && strings.HasPrefix(text, "#["):
				mod.attribute(text[1:])
				j--
			case prev.Type() == "token_tree" && strings.HasPrefix(text, "["):
				// An attribute body: in a token tree the `#` (and the
				// inner-attribute `!`) are separate raw tokens just
				// before the bracket tree, not part of it.
				k := j - 1
				for k >= 0 && isRustCommentToken(tt.Child(k)) {
					k--
				}
				if k >= 0 && tt.Child(k) != nil && tt.Child(k).Content(src) == "!" {
					k--
					for k >= 0 && isRustCommentToken(tt.Child(k)) {
						k--
					}
				}
				if k < 0 || tt.Child(k) == nil || tt.Child(k).Content(src) != "#" {
					mod.atRoot = false // a bracket grouping may redirect the file
					j = -1
					break
				}
				mod.attribute(text)
				j = k - 1
			case prev.Type() == "token_tree" && strings.HasPrefix(text, "("):
				// pub(crate)/pub(super)/pub(in …) visibility grouping.
				k := j - 1
				for k >= 0 && isRustCommentToken(tt.Child(k)) {
					k--
				}
				if k < 0 || tt.Child(k).Content(src) != "pub" {
					mod.atRoot = false // a grouping may redirect the file
					j = -1
					break
				}
				if strings.HasPrefix(text, "(crate)") || strings.HasPrefix(text, "(super") || strings.HasPrefix(text, "(in") {
					mod.visibility = VisibilityInternal
				} else {
					mod.visibility = VisibilityPublic
				}
				j = k - 1
			case text == "pub":
				mod.visibility = VisibilityPublic
				j--
			case prev.Type() == "token_tree" && strings.HasPrefix(text, "{"):
				j = -1 // a braced body ends the previous item; it is not a prefix
			case prev.Type() == "token_tree":
				mod.atRoot = false // an unrecognized grouping may redirect the file
				j = -1
			case text == ";" || text == "{" || text == "}":
				j = -1 // previous item boundary
			default:
				skip = true
			}
		}
		if skip {
			continue
		}
		*out = append(*out, mod)
		if inline {
			i += 2 // the inline body is opaque; its inner items are not this surface
		}
	}
}

func isRustCommentToken(n *sitter.Node) bool {
	if n == nil {
		return false
	}
	switch n.Type() {
	case "comment", "line_comment", "block_comment":
		return true
	}
	return false
}

// A macro token tree retains the literal spelling of #[path]. Keep it
// for module resolution; in particular, spaces inside the path matter.
func (m *rustMacroModule) attribute(text string) {
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, "["), "]"))
	if strings.HasPrefix(body, "cfg_attr") {
		m.blocked = true
		return
	}
	name, value, ok := strings.Cut(body, "=")
	if !ok || strings.TrimSpace(name) != "path" {
		return
	}
	if m.path != "" {
		m.blocked = true
		return
	}
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "r") {
		first, last := strings.IndexByte(value, '"'), strings.LastIndexByte(value, '"')
		if first >= 1 && last > first && value[1:first] == value[last+1:] {
			m.path = value[first+1 : last]
		}
	} else if strings.HasPrefix(value, "\"") {
		m.path, _ = strconv.Unquote(value)
	}
	if m.path == "" {
		m.blocked = true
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
