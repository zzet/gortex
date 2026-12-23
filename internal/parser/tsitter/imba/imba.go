// Package imba exposes the Tree-sitter grammar for Imba.
package imba

import (
	tree_sitter_imba "github.com/gortexhq/tree-sitter-imba/bindings/go"
	"github.com/zzet/gortex/internal/parser/tsitter"
)

// GetLanguage returns the compiled Imba language.
func GetLanguage() *tsitter.Language {
	return tsitter.NewLanguage(tree_sitter_imba.Language())
}
