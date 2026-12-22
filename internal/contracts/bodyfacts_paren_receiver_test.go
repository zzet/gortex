package contracts

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	gosrc "github.com/zzet/gortex/internal/parser/tsitter/golang"
)

// TestGoBodyFactsForFileParenthesizedReceiver feeds the extractor's own nodes
// to the body-facts pass: the two must agree on the receiver of `*(T)`, or the
// method has no body facts.
func TestGoBodyFactsForFileParenthesizedReceiver(t *testing.T) {
	src := []byte("package p\n\ntype T struct{}\n\nfunc (t *(T)) M() { WriteJSON(w, 200, map[string]any{\"m\": 1}) }\n\nfunc (t (T)) N() {}\n")
	result, err := languages.NewGoExtractor().Extract("p/file.go", src)
	require.NoError(t, err)
	var methods []*graph.Node
	for _, n := range result.Nodes {
		if n.Kind == graph.KindMethod {
			methods = append(methods, n)
		}
	}
	require.Len(t, methods, 2)

	tree, err := parser.ParseFile(src, gosrc.GetLanguage())
	require.NoError(t, err)
	parsed := parser.NewParseTree(tree, src, "go")
	defer parsed.Release()
	facts, unmatched, err := GoBodyFactsForFile(context.Background(), parsed, methods)
	require.NoError(t, err)
	require.Empty(t, unmatched)
	require.Contains(t, facts, "p/file.go::T.N")
	require.Contains(t, facts, "p/file.go::T.M")
	require.Len(t, facts["p/file.go::T.M"].ResponseCalls(), 1)
}
