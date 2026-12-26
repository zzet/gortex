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

// The graph's edge identity includes the target and line but not rust_path.
// Keep distinct paths on one line apart without changing ordinary stubs.
func rustPathSharesCallName(calls []rustDeferredCall, i int) bool {
	c := &calls[i]
	for _, step := range []int{-1, 1} {
		for j := i + step; j >= 0 && j < len(calls) && calls[j].line == c.line; j += step {
			other := &calls[j]
			if !other.isSelector && other.name == c.name && other.path != c.path {
				return true
			}
		}
	}
	return false
}
