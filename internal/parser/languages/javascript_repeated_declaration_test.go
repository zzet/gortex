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
		{"a.js", "", script, NewJavaScriptExtractor(), "4"},
		{"a.jsx", "", script, NewJavaScriptExtractor(), "4"},
		{"a.html", "#script:1", "<script>\n" + script + "</script>\n", NewHTMLExtractor(), "5"},
		{"a.vue", "#script:1", "<script>\n" + script + "</script>\n", NewVueExtractor(), "5"},
		{"a.svelte", "#script:1", "<script>\n" + script + "</script>\n", NewSvelteExtractor(), "5"},
		{"a.astro", "#script:1", "<script>\n" + script + "</script>\n", NewAstroExtractor(), "5"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			assert.Equal(t, []string{tc.path + tc.scope + "::init"}, javaScriptInitIDs(t, tc.extractor, tc.path, tc.src, graph.KindVariable))
			assert.Equal(t, []string{tc.path + tc.scope + "::init_L" + tc.line}, javaScriptInitIDs(t, tc.extractor, tc.path, tc.src, graph.KindFunction))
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

func TestJavaScriptExtractorKeepsPlainIDForTopLevelDeclaration(t *testing.T) {
	for _, tc := range []struct {
		name, src                   string
		functions, variables, types []string
	}{
		{"nested function", "function setup() {\n  function init() {}\n}\nconst init = 42;\n", []string{"a.js::init_L2"}, []string{"a.js::init"}, nil},
		{"named function expression", "run(function init() {});\nexport const init = 42;\n", []string{"a.js::init_L1"}, []string{"a.js::init"}, nil},
		{"arrow on the same line", "const init = 42; function setup() { const init = () => 1; }\n", []string{"a.js::init_L1"}, []string{"a.js::init"}, nil},
		{"two arrows on one line", "function setup() { const init = () => 1; } const init = () => 2;\n", []string{"a.js::init_L1", "a.js::init"}, nil, nil},
		{"nested before top-level function", "function setup() {\n  const init = () => 1;\n}\nexport function init() {}\n", []string{"a.js::init_L2", "a.js::init"}, nil, nil},
		{"class expression", "function setup() {\n  const init = () => 1;\n}\nconst init = class init extends Base {};\n", []string{"a.js::init_L2"}, nil, []string{"a.js::init"}},
		{"function wrapped by its own constant", "const init = memo(function init() {});\n", []string{"a.js::init"}, []string{"a.js::init"}, nil},
		{"no top-level declaration", "function setup() {\n  const init = () => 1;\n}\n", []string{"a.js::init"}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewJavaScriptExtractor()
			assert.Equal(t, tc.functions, javaScriptInitIDs(t, e, "a.js", tc.src, graph.KindFunction))
			assert.Equal(t, tc.variables, javaScriptInitIDs(t, e, "a.js", tc.src, graph.KindVariable))
			assert.Equal(t, tc.types, javaScriptInitIDs(t, e, "a.js", tc.src, graph.KindType))
		})
	}
}
