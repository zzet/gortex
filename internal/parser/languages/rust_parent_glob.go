package languages

import sitter "github.com/zzet/gortex/internal/parser/tsitter"

// A single root-level super glob is usable only when no other import could
// provide the name. Refuse group and wildcard competitors conservatively.
func rustParentGlobImports(root *sitter.Node, src []byte) (map[string]bool, bool) {
	var glob *sitter.Node
	for item := range root.NamedChildren() {
		if item.Type() == "use_declaration" {
			if arg := item.ChildByFieldName("argument"); arg != nil && arg.Content(src) == "super::*" {
				glob = item
				break
			}
		}
	}
	if glob == nil || len(rustCollectAttributes(glob)) != 0 {
		return nil, false
	}
	names := make(map[string]bool)
	valid := true
	walkRustNodes(root, func(n *sitter.Node) bool {
		if !valid || n.Type() == "macro_invocation" || n.Type() == "macro_definition" {
			return false
		}
		if n.Type() != "use_declaration" || n.Equal(glob) {
			return true
		}
		arg := n.ChildByFieldName("argument")
		var binding *sitter.Node
		if arg != nil {
			switch arg.Type() {
			case "identifier":
				binding = arg
			case "scoped_identifier":
				binding = arg.ChildByFieldName("name")
			case "use_as_clause":
				binding = arg.ChildByFieldName("alias")
			}
		}
		if binding == nil {
			valid = false
			return false
		}
		names[binding.Content(src)] = true
		return false
	})
	return names, valid
}

func rustUsesDefaultModuleFile(n *sitter.Node, src []byte) bool {
	parent := n.Parent()
	name := n.ChildByFieldName("name")
	if parent == nil || parent.Type() != "source_file" || name == nil {
		return false
	}
	for item := range parent.NamedChildren() {
		if item.Type() == "mod_item" && !item.Equal(n) {
			if other := item.ChildByFieldName("name"); other != nil && other.Content(src) == name.Content(src) {
				return false
			}
		}
	}
	for _, item := range rustCollectAttributes(n) {
		name, _ := rustAttributeNameAndArgs(item.NamedChild(0), src)
		switch name {
		case "cfg", "allow", "expect", "warn", "deny", "forbid", "macro_use", "doc", "deprecated":
		default:
			return false // path, cfg_attr and macros can redirect the module file
		}
	}
	return true
}
