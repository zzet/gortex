package languages

import (
	"strconv"
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Keep the literal, not a path guessed from the current file. An inline
// module's directory depends on how its containing file was mounted.
func recordRustModulePath(meta map[string]any, def *sitter.Node, src []byte) {
	parent := def.Parent()
	if parent == nil || (parent.Type() != "source_file" && parent.Type() != "declaration_list") {
		meta["rust_mount_blocked"] = true
		return
	}
	var file string
	for _, item := range rustCollectAttributes(def) {
		attr := item.NamedChild(0)
		name, args := rustAttributeNameAndArgs(attr, src)
		switch name {
		case "cfg":
			if strings.Join(strings.Fields(args), "") == "not(test)" {
				meta["rust_mount_blocked"] = true
				return
			}
		case "cfg_attr":
			// The active path cannot be inferred without the build configuration.
			meta["rust_mount_blocked"] = true
			return
		case "path":
			if file != "" {
				meta["rust_mount_blocked"] = true
				return
			}
			for child := range attr.NamedChildren() {
				switch child.Type() {
				case "string_literal":
					file, _ = strconv.Unquote(child.Content(src))
				case "raw_string_literal":
					literal := child.Content(src)
					start, end := strings.IndexByte(literal, '"'), strings.LastIndexByte(literal, '"')
					if start >= 0 && end > start {
						file = literal[start+1 : end]
					}
				}
			}
			if file == "" {
				meta["rust_mount_blocked"] = true
				return
			}
		}
	}
	if file != "" {
		meta["rust_module_path"] = file
	}
}
