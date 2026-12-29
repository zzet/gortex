// Package elixir re-exports tree-sitter-elixir.
package elixir

import (
	tree_sitter_elixir "github.com/elixir-lang/tree-sitter-elixir/bindings/go"
	"github.com/zzet/gortex/internal/parser/tsitter"
)

func GetLanguage() *tsitter.Language {
	return tsitter.NewLanguage(tree_sitter_elixir.Language())
}
