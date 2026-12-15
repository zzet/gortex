// Package imba binds the vendored tree-sitter-imba grammar.
package imba

// typedef struct TSLanguage TSLanguage;
// const TSLanguage *tree_sitter_imba(void);
import "C"

import (
	"unsafe"

	"github.com/zzet/gortex/internal/parser/tsitter"
)

func GetLanguage() *tsitter.Language {
	return tsitter.NewLanguage(unsafe.Pointer(C.tree_sitter_imba()))
}
