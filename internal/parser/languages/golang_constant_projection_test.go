package languages

import (
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/parser"
	"testing"
)

func TestGoConstantValuesFromASTMatchesExtraction(t *testing.T) {
	source := []byte("package app\nconst A = \"a\"\nconst ( B = 42; C = `raw` )\nconst Alias = A\nconst Computed = 1+2\nconst ( Enum = iota; Other )\ntype Receiver[T any] struct{}\nfunc Return() string { return \"return\" }\nfunc (*Receiver[T]) Method() string { return `method` }\nfunc NotLiteral() string { x := \"x\"; return x }\nfunc init() {}\nfunc init() {}\n")
	result, err := NewGoExtractor().Extract("a.go", source)
	require.NoError(t, err)
	defer result.ReleaseTree()
	projected, err := GoConstantValuesFromAST(result.Tree, result.Nodes)
	require.NoError(t, err)
	toMap := func(values []parser.ConstValue) map[string]string {
		out := make(map[string]string)
		for _, value := range values {
			out[value.NodeID] = value.Value
		}
		return out
	}
	require.Equal(t, toMap(result.ConstValues), toMap(projected))
	require.Len(t, projected, 5)
}
