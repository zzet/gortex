// Package nelua exposes the Tree-sitter grammar for Nelua.
package nelua

import (
	tree_sitter_nelua "github.com/gortexhq/tree-sitter-nelua/bindings/go"
	"github.com/zzet/gortex/internal/parser/tsitter"
)

// GetLanguage returns the compiled Nelua language.
func GetLanguage() *tsitter.Language {
	return tsitter.NewLanguage(tree_sitter_nelua.Language())
}
