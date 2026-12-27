package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestKotlinExtractor_CallsCarryTheirImport(t *testing.T) {
	const head = "package app\n\nimport lib.go\nimport lib.go as run\nimport lib.*\nimport lib.`in`\n\n"
	tests := []struct {
		name, src, to string
		path, lambda  any // kotlin_import and kotlin_lambda, nil when absent
	}{
		{"imported name", "fun m() { go() }", "go", "lib.go", nil},
		{"alias", "fun m() { run() }", "go", "lib.go", nil},
		{"name in backticks", "fun m() { `in`() }", "`in`", "lib.`in`", nil},
		{"inside a lambda", "fun m() { x { go() } }", "go", "lib.go", true},
		{"name covered by a star import only", "fun m() { other() }", "other", nil, nil},
		{"call on a value", "fun m() { x.go() }", "go", nil, nil},
		{"parameter hides the import", "fun m(go: () -> Unit) { go() }", "go", nil, nil},
		{"function of the file hides the import", "class A {\n    fun go() {}\n    fun m() { go() }\n}", "go", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := NewKotlinExtractor().Extract("app/Main.kt", []byte(head+tt.src+"\n"))
			require.NoError(t, err)
			var calls []*graph.Edge
			for _, e := range res.Edges {
				if e.Kind == graph.EdgeCalls && e.To == "unresolved::*."+tt.to {
					calls = append(calls, e)
				}
			}
			require.Len(t, calls, 1)
			assert.Equal(t, tt.path, calls[0].Meta["kotlin_import"])
			assert.Equal(t, tt.lambda, calls[0].Meta["kotlin_lambda"])
		})
	}
	res, err := NewKotlinExtractor().Extract("app/Main.kt", []byte(head+"fun m() {}\n"))
	require.NoError(t, err)
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction {
			assert.Equal(t, "app", n.Meta["scope_pkg"])
		}
	}
}
