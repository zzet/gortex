package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser/tsitter/golang"
)

// TestEachMatchWithManyOpenMatches pins that a query keeps running when more
// matches are open at once than tree-sitter can number: each pattern stays open
// on every level of the chain until the right side of that level is read.
func TestEachMatchWithManyOpenMatches(t *testing.T) {
	const levels, patterns = 450, 150
	src := []byte("package p\nvar x = " + strings.Repeat("a+", levels) + "a\n")
	tree, err := ParseFile(src, golang.GetLanguage())
	require.NoError(t, err)
	defer tree.Close()
	q, err := NewPreparedQuery(strings.Repeat("(binary_expression left: (_) @l right: (_) @r)\n", patterns), golang.GetLanguage())
	require.NoError(t, err)
	matches := 0
	EachMatch(q, tree.RootNode(), src, func(QueryResult) { matches++ })
	require.Greater(t, matches, levels*patterns*9/10)
}
