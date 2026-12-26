package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func javaScriptInitIDs(t *testing.T, e parser.Extractor, path, src string, kind graph.NodeKind) []string {
	t.Helper()
	result, err := e.Extract(path, []byte(src))
	require.NoError(t, err)
	var ids []string
	for _, n := range result.Nodes {
		if n.Kind == kind && n.Name == "init" {
			ids = append(ids, n.ID)
		}
	}
	return ids
}

func TestJavaScriptExtractorKeepsConstantBesideNestedArrow(t *testing.T) {
	const script = "const init = 42;\n\nfunction setup() {\n  const init = () => 1;\n  return init();\n}\n"
	for _, tc := range []struct {
		path, scope, src string
		extractor        parser.Extractor
		line             string
	}{
		{"a.js", "", script, NewJavaScriptExtractor(), "1"},
		{"a.jsx", "", script, NewJavaScriptExtractor(), "1"},
		{"a.html", "#script:1", "<script>\n" + script + "</script>\n", NewHTMLExtractor(), "2"},
		{"a.vue", "#script:1", "<script>\n" + script + "</script>\n", NewVueExtractor(), "2"},
		{"a.svelte", "#script:1", "<script>\n" + script + "</script>\n", NewSvelteExtractor(), "2"},
		{"a.astro", "#script:1", "<script>\n" + script + "</script>\n", NewAstroExtractor(), "2"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			assert.Equal(t, []string{tc.path + tc.scope + "::init_L" + tc.line}, javaScriptInitIDs(t, tc.extractor, tc.path, tc.src, graph.KindVariable))
			assert.Equal(t, []string{tc.path + tc.scope + "::init"}, javaScriptInitIDs(t, tc.extractor, tc.path, tc.src, graph.KindFunction))
		})
	}
}

func TestJavaScriptExtractorEmitsTopLevelArrowOnce(t *testing.T) {
	for _, src := range []string{
		"const init = () => 1;\n",
		"export const init = () => 1;\n",
	} {
		assert.Equal(t, []string{"a.js::init"}, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindFunction))
		assert.Empty(t, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindVariable))
	}
}

func TestJavaScriptExtractorKeepsConstantOnTheLineOfANestedArrow(t *testing.T) {
	const src = "const init = 42; function setup() { const init = () => 1; return init(); }\n"
	assert.Equal(t, []string{"a.js::init_L1"}, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindVariable))
	assert.Equal(t, []string{"a.js::init"}, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindFunction))
}

func TestJavaScriptExtractorKeepsClassExpressionBesideNestedArrow(t *testing.T) {
	const src = "function setup() {\n  const init = () => 1;\n  return init();\n}\nconst init = class init extends Base {};\n"
	assert.Equal(t, []string{"a.js::init_L5"}, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindType))
	assert.Equal(t, []string{"a.js::init"}, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindFunction))
	assert.Empty(t, javaScriptInitIDs(t, NewJavaScriptExtractor(), "a.js", src, graph.KindVariable))
}
