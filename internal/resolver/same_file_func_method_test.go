package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A function and a method share a name in one file; the bare call goes to
// the function in languages where a bare name never reaches a method.
func TestSameFileBareCallPrefersFunctionOverMethod(t *testing.T) {
	for _, tc := range []struct {
		name, path, src, caller, want string
		extractor                     parser.Extractor
	}{
		{
			name: "go",
			path: "conv/conv.go",
			src: "package conv\n\n" +
				"type Temp struct{ C float64 }\n\n" +
				"func (t Temp) parse(s string) float64 { return 1 }\n\n" +
				"func parse(s string) int { return len(s) }\n\n" +
				"func Use(s string) int { return parse(s) }\n",
			caller:    "conv/conv.go::Use",
			want:      "conv/conv.go::parse",
			extractor: languages.NewGoExtractor(),
		},
		{
			name: "python",
			path: "app/beta.py",
			src: "def process(x):\n    return x\n\n" +
				"class Worker:\n    def process(self, x):\n        return x * 2\n\n" +
				"def run_beta():\n    return process(2)\n",
			caller:    "app/beta.py::run_beta",
			want:      "app/beta.py::process",
			extractor: languages.NewPythonExtractor(),
		},
		{
			name: "typescript",
			path: "web/view.ts",
			src: "class View {\n  render() { return 1; }\n}\n\n" +
				"function render(x: number) { return x; }\n\n" +
				"export function show() { return render(3); }\n",
			caller:    "web/view.ts::show",
			want:      "web/view.ts::render",
			extractor: languages.NewTypeScriptExtractor(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			r, err := tc.extractor.Extract(tc.path, []byte(tc.src))
			require.NoError(t, err)
			for _, n := range r.Nodes {
				g.AddNode(n)
			}
			for _, e := range r.Edges {
				g.AddEdge(e)
			}

			New(g).ResolveAll()

			var callees []string
			for _, e := range g.GetOutEdges(tc.caller) {
				if e.Kind == graph.EdgeCalls {
					callees = append(callees, e.To)
				}
			}
			require.Equal(t, []string{tc.want}, callees)
		})
	}
}
