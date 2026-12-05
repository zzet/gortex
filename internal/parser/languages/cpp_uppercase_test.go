package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestCppExtractor_UppercaseExtensions(t *testing.T) {
	reg := parser.NewRegistry()
	RegisterAll(reg)

	for _, tc := range []struct {
		path string
		want string
	}{
		{"example.C", "cpp"},
		{"example.H", "cpp"},
		{"example.cpp", "cpp"},
		{"example.hpp", "cpp"},
		{"example.c", "c"},
		{"example.h", "c"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			lang, ok := reg.DetectLanguage(tc.path)
			require.True(t, ok)
			require.Equal(t, tc.want, lang)
		})
	}

	e := NewCppExtractor()
	for _, path := range []string{"example.C", "example.H"} {
		t.Run(path+"_extract", func(t *testing.T) {
			result, err := e.Extract(path, []byte("int example() { return 42; }"))
			require.NoError(t, err)
			require.NotEmpty(t, nodesOfKind(result.Nodes, graph.KindFunction))
		})
	}
}
