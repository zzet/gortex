package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestGoConstantProjectionDeclarationIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		expected     map[string]string
	}{
		{"same_line", "const A=1; const B=2", map[string]string{"A": "1", "B": "2"}},
		{"grouped", "const (A=1; B=2)", map[string]string{"A": "1", "B": "2"}},
		{"iota_neighbor", "const A=1; const (B=iota; C)", map[string]string{"A": "1"}},
		{"alias_computed", "const A=1; const Alias=A; const Computed=1+2", map[string]string{"A": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NewGoExtractor().Extract("a.go", []byte("package app\n"+tc.source+"\n"))
			require.NoError(t, err)
			defer result.ReleaseTree()
			values, err := GoConstantValuesFromAST(result.Tree, result.Nodes)
			require.NoError(t, err)
			got := make(map[string]string)
			for _, value := range values {
				for _, node := range result.Nodes {
					if node.ID == value.NodeID {
						got[node.Name] = value.Value
					}
				}
			}
			require.Equal(t, tc.expected, got)
			// A same-line, same-kind persisted identity is not evidence that the
			// requested declaration exists (the literal helper has a lone-spec fallback).
			missing := &graph.Node{ID: "a.go::Absent", Name: "Absent", FilePath: "a.go", Language: "go", Kind: graph.KindConstant, StartLine: 2}
			_, err = GoConstantValuesFromAST(result.Tree, []*graph.Node{missing})
			require.ErrorContains(t, err, "missing declaration a.go::Absent")
		})
	}
}
