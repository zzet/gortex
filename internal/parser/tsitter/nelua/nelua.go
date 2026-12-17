// Package nelua binds the vendored tree-sitter-nelua grammar.
package nelua

// typedef struct TSLanguage TSLanguage;
// const TSLanguage *tree_sitter_nelua(void);
import "C"

import (
	"unsafe"

	"github.com/zzet/gortex/internal/parser/tsitter"
)

func GetLanguage() *tsitter.Language {
	return tsitter.NewLanguage(unsafe.Pointer(C.tree_sitter_nelua()))
}
