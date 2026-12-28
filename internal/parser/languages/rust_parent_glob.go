package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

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
	// The same module can be declared again for another platform, but not with
	// another file.
	for item := range parent.NamedChildren() {
		if item.Type() == "mod_item" {
			if other := item.ChildByFieldName("name"); other != nil && other.Content(src) == name.Content(src) && rustModuleMayMove(item, src) {
				return false
			}
		}
	}
	return true
}

// rustModuleMayMove reports whether an attribute can redirect the module's
// file: a path, or a macro.
func rustModuleMayMove(n *sitter.Node, src []byte) bool {
	for _, item := range rustCollectAttributes(n) {
		name, args := rustAttributeNameAndArgs(item.NamedChild(0), src)
		if !rustPlainModuleAttribute(name) && (name != "cfg_attr" || rustCfgAttrMayMoveModule(args)) {
			return true
		}
	}
	return false
}

// rustPlainModuleAttribute reports attributes that cannot change where a
// module's file is.
func rustPlainModuleAttribute(name string) bool {
	switch name {
	case "cfg", "allow", "expect", "warn", "deny", "forbid", "macro_use", "doc", "deprecated":
		return true
	}
	return false
}

// rustCfgAttrMayMoveModule reports whether a conditional attribute can set a
// module's path, as `cfg_attr(unix, path = "unix.rs")` does.
func rustCfgAttrMayMoveModule(args string) bool {
	parts := rustSplitTopLevel(args, ',')
	if len(parts) < 2 {
		return true
	}
	for _, part := range parts[1:] {
		name := strings.TrimSpace(part)
		if end := strings.IndexAny(name, "(= "); end >= 0 {
			name = name[:end]
		}
		if name != "" && !rustPlainModuleAttribute(name) {
			return true
		}
	}
	return false
}
