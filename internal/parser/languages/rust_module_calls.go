package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// The canonical visibility (internal) doesn't distinguish pub(super) from
// pub(crate). Keep the restricting module for the path resolver.
func stampRustModuleRestriction(meta map[string]any, item *sitter.Node, src []byte) {
	for child := range item.NamedChildren() {
		if child.Type() != "visibility_modifier" {
			continue
		}
		text := child.Content(src)
		if _, rest, ok := strings.Cut(text, "("); ok {
			scope := strings.TrimSpace(strings.TrimSuffix(rest, ")"))
			scope = strings.TrimSpace(strings.TrimPrefix(scope, "in"))
			meta["rust_visibility_scope"] = strings.Join(strings.Fields(scope), "")
		}
		return
	}
}

type rustCallSite struct {
	line int
	name string
}

// The graph keys edges by target and line, not rust_path. Give qualified
// calls their full target when a second call shares the same line and name.
func rustSharedCallNames(calls []rustDeferredCall) map[rustCallSite]bool {
	var shared map[rustCallSite]bool
	for i := range calls {
		c := &calls[i]
		if c.isSelector || (i == 0 || calls[i-1].line != c.line) && (i+1 == len(calls) || calls[i+1].line != c.line) {
			continue
		}
		if shared == nil {
			shared = make(map[rustCallSite]bool)
		}
		key := rustCallSite{c.line, c.name}
		_, seen := shared[key]
		shared[key] = seen
	}
	return shared
}
