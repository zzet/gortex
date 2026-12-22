package languages

import (
	"bytes"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Without the build's preprocessor definitions, tree-sitter reads an export
// macro as a type name. Its class body then looks like a function body with
// a bare identifier as declarator, or a braced initializer.
const qCppExportMacros = `
[
  (function_definition
    type: [(class_specifier !body name: (type_identifier) @name)
           (struct_specifier !body name: (type_identifier) @name)]
    declarator: (identifier)
    body: (compound_statement))
  (declaration
    type: [(class_specifier !body name: (type_identifier) @name)
           (struct_specifier !body name: (type_identifier) @name)]
    declarator: (init_declarator value: (initializer_list) @initializer)) @decl
  (ERROR
    [(class_specifier !body name: (type_identifier) @name)
     (struct_specifier !body name: (type_identifier) @name)] . (identifier) . (ERROR)? . "{")
]
`

// parseWithExportMacros parses src with known annotation and export macros
// blanked (see scanCppMacros), then recovers any export macro the textual
// rules left in a class head the grammar could not read. It returns the
// delegate types the scan found, which have no node in the tree.
func (e *CppExtractor) parseWithExportMacros(src []byte) (*sitter.Tree, []cppDelegateDecl, error) {
	scan := scanCppMacros(src)
	if scan.masked != nil {
		src = scan.masked
	}
	tree, err := e.recoverExportMacros(src)
	return tree, scan.delegates, err
}

// recoverExportMacros parses src and, when a class or struct head still reads
// an export macro as the type name, parses again with that macro blanked.
func (e *CppExtractor) recoverExportMacros(src []byte) (*sitter.Tree, error) {
	tree, err := parser.ParseFile(src, e.lang)
	if err != nil || !bytes.Contains(src, []byte("_API")) {
		return tree, err
	}

	var masked []byte
	root := tree.RootNode()
	root.WithScratch(func() {
		parser.EachMatch(e.qExportMacros, root, src, func(m parser.QueryResult) {
			name := m.Captures["name"]
			if !strings.HasSuffix(name.Text, "_API") || len(name.Text) == len("_API") || strings.ToUpper(name.Text) != name.Text {
				return
			}
			if decl := m.Captures["decl"]; decl != nil {
				// Even empty braces can initialize a variable: class TYPE_API x{}.
				// Recover only when the grammar rejected the declaration's head.
				if !decl.Node.HasError() || m.Captures["initializer"].Node.HasError() {
					return
				}
			}
			if masked == nil {
				masked = bytes.Clone(src)
			}
			for i := name.Node.StartByte(); i < name.Node.EndByte(); i++ {
				masked[i] = ' '
			}
		})
	})
	if masked == nil {
		return tree, nil
	}
	// Only the parse input changes. All captures still slice the caller's
	// original bytes.
	recovered, err := parser.ParseFile(masked, e.lang)
	if err != nil {
		return tree, nil
	}
	tree.Close()
	return recovered, nil
}
