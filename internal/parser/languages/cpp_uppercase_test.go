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

	for _, path := range []string{"example.C", "example.H"} {
		t.Run(path+"_extract", func(t *testing.T) {
			src := []byte("// @interface is a comment, not an Objective-C declaration.\nnamespace Foam { int example() { return 42; } }\n")
			lang, ok := reg.DetectLanguageContent(path, src)
			require.True(t, ok)
			require.Equal(t, "cpp", lang)
			extractor, ok := reg.GetByLanguage(lang)
			require.True(t, ok)
			result, err := extractor.Extract(path, src)
			require.NoError(t, err)
			require.NotEmpty(t, nodesOfKind(result.Nodes, graph.KindFunction))
		})
	}
	lang, ok := reg.DetectLanguageContent("example.h", []byte("@interface View\n@end\n"))
	require.True(t, ok)
	require.Equal(t, "objc", lang)
}
