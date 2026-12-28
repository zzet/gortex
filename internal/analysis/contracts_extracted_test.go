package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// The declaration a function already has verifies clean. A parameter added to
// it is counted from the real list.
func TestVerifyChanges_ExtractedSignature(t *testing.T) {
	ts, js, py := languages.NewTypeScriptExtractor(), languages.NewJavaScriptExtractor(), languages.NewPythonExtractor()
	rb, ex, ml := languages.NewRubyExtractor(), languages.NewElixirExtractor(), languages.NewOCamlExtractor()
	for _, tc := range []struct {
		name, file, src, symbol, proposal, added, counts string
		extractor                                        parser.Extractor
	}{
		{"typescript function", "a.ts", "export function load(id: string, n: number): void {}", "load", "function load(id: string, n: number): void", "function load(id: string, n: number, x: A): void", "2 to 3", ts},
		{"typescript function without parameters", "a.ts", "export function load(): void {}", "load", "function load(): void", "function load(x: A): void", "0 to 1", ts},
		{"typescript arrow", "a.ts", "export const load = (id: string, n: number) => n", "load", "const load = (id: string, n: number) =>", "const load = (id: string, n: number, x: A) =>", "2 to 3", ts},
		{"typescript arrow without parameters", "a.ts", "export const load = () => 1", "load", "const load = () =>", "const load = (x: A) =>", "0 to 1", ts},
		{"typescript object method", "a.ts", "export const api = { load(id: string) { return id } }", "api.load", "load(id: string)", "api.load(id: string, x: A)", "1 to 2", ts},
		{"typescript object arrow", "a.ts", "export const api = { load: (id: string) => id }", "api.load", "load: (id: string) =>", "api.load: (id: string, x: A) =>", "1 to 2", ts},
		{"typescript class method", "a.ts", "export class A { load(id: string): void {} }", "load", "load(id: string): void", "load(id: string, x: A): void", "1 to 2", ts},
		{"typescript interface method", "a.ts", "export interface A { load(id: string): void }", "load", "load(id: string): void", "load(id: string, x: A): void", "1 to 2", ts},
		{"vue function", "a.vue", "<script lang=\"ts\">\nexport function load(id: string, m: Map<string, number>): void {}\n</script>\n", "load", "function load(id: string, m: Map<string,number>): void", "function load(id: string, m: Map<string, number>, x: A): void", "2 to 3", languages.NewVueExtractor()},
		{"javascript function", "a.js", "function load(id, n) {}", "load", "function load(id, n)", "function load(id, n, x)", "2 to 3", js},
		{"javascript arrow", "a.js", "const load = (id, n) => n", "load", "const load = (id, n) =>", "const load = (id, n, x) =>", "2 to 3", js},
		{"javascript object method", "a.js", "const api = { load(id) { return id } }", "api.load", "load(id)", "load(id, x)", "1 to 2", js},
		{"javascript object arrow", "a.js", "const api = { load: (id) => id }", "api.load", "load: (id) =>", "load: (id, x) =>", "1 to 2", js},
		{"javascript class method", "a.js", "class A { load(id) {} }", "load", "load(id)", "load(id, x)", "1 to 2", js},
		{"javascript class arrow", "a.js", "class A { load = (id) => { run() } }", "load", "load = (id) =>", "load = (id, x) =>", "1 to 2", js},
		{"python function", "a.py", "def load(a, b):\n    return a\n", "load", "def load(a, b)", "def load(a, b, x)", "2 to 3", py},
		{"python function without parameters", "a.py", "def load():\n    return 1\n", "load", "def load()", "def load(x)", "0 to 1", py},
		{"python method", "a.py", "class A:\n    def load(self, a):\n        return a\n", "load", "def load(self, a)", "def load(self, a, x)", "1 to 2", py},
		{"ruby function", "a.rb", "def load(a, b)\n  a\nend\n", "load", "def load(a, b)", "def load a, b, x", "2 to 3", rb},
		{"ruby function without parameters", "a.rb", "def load\n  1\nend\n", "load", "def load", "def load(x)", "0 to 1", rb},
		{"ruby method", "a.rb", "class A\n  def load(a)\n    a\n  end\nend\n", "load", "def load(a)", "def load(a, x)", "1 to 2", rb},
		{"ruby singleton method", "a.rb", "class A\n  def self.load(a)\n    a\n  end\nend\n", "load", "def self.load(a)", "def self.load(a, x)", "1 to 2", rb},
		{"elixir function", "a.ex", "defmodule A do\n  def load(a, b) do\n    a\n  end\nend\n", "load", "def load(a, b)", "def load(a, b, x)", "2 to 3", ex},
		{"elixir private function", "a.ex", "defmodule A do\n  defp load(a, b) do\n    a\n  end\nend\n", "load", "defp load(a, b)", "defp load(a, b, x)", "2 to 3", ex},
		{"elixir function without parameters", "a.ex", "defmodule A do\n  def load do\n    1\n  end\nend\n", "load", "def load", "def load(x)", "0 to 1", ex},
		{"ocaml let", "a.ml", "let load (a : int) (b : int) = a + b\n", "load", "let load (a : int) (b : int)", "let load (a : int) (b : int) x", "2 to 3", ml},
		{"ocaml external", "a.ml", "external load : (int -> int) -> int = \"load\"\n", "load", "external load : (int -> int) -> int", "external load : (int -> int) -> int -> int", "1 to 2", ml},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, id := extractedCallee(t, tc.extractor, tc.file, tc.src, tc.symbol)
			r := verifyProposal(g, id, tc.proposal)
			require.Equal(t, 1, r.CheckedCallers)
			require.True(t, r.Clean, "stored signature %q: %+v", g.GetNode(id).Meta["signature"], r)

			r = verifyProposal(g, id, tc.added)
			require.Empty(t, r.Errors)
			require.Len(t, r.Violations, 1)
			require.Equal(t, "caller_mismatch", r.Violations[0].Kind)
			require.Contains(t, r.Violations[0].Description, "parameter count changed from "+tc.counts)
		})
	}
}

// Without a type only the number of parameters is compared.
func TestVerifyChanges_ExtractedParameterTypes(t *testing.T) {
	ts, js, py := languages.NewTypeScriptExtractor(), languages.NewJavaScriptExtractor(), languages.NewPythonExtractor()
	for _, tc := range []struct {
		name, file, src, proposal, want string
		extractor                       parser.Extractor
	}{
		{"typescript rename", "a.ts", "function load(id: string) {}", "function load(key: string)", "", ts},
		{"typescript type", "a.ts", "function load(id: string, m: Map<string, number>) {}", "function load(id: string, m: Map<string, string>)", "parameter 2 type changed from Map<string, number> to Map<string, string>", ts},
		{"typescript removed", "a.ts", "function load(id: string, n: number) {}", "function load(n: number)", "parameter count changed from 2 to 1", ts},
		{"javascript rename and default", "a.js", "function load(id, n) {}", "function load(key, n = 1)", "", js},
		{"javascript all removed", "a.js", "function load(id, n) {}", "function load()", "parameter count changed from 2 to 0", js},
		{"python rename and annotation", "a.py", "def load(a, n):\n    pass\n", "def load(b: str, n=1)", "", py},
		{"python type", "a.py", "def load(a: int):\n    pass\n", "def load(a: str)", "parameter 1 type changed from int to str", py},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, id := extractedCallee(t, tc.extractor, tc.file, tc.src, "load")
			r := verifyProposal(g, id, tc.proposal)
			require.Empty(t, r.Errors)
			if tc.want == "" {
				require.Empty(t, r.Violations)
				return
			}
			require.Len(t, r.Violations, 1)
			require.Contains(t, r.Violations[0].Description, tc.want)
		})
	}
}

// Text that is not a declaration, such as the placeholders of older indexes,
// has no known arity.
func TestVerifyChanges_UnreadableHeader(t *testing.T) {
	g, id := extractedCallee(t, languages.NewPythonExtractor(), "a.py", "def load(a):\n    pass\n", "load")
	r := verifyProposal(g, id, "def load(a")
	require.Empty(t, r.Violations)
	require.Equal(t, []string{id + ": proposed signature arity unknown"}, r.Errors)

	g.GetNode(id).Meta["signature"] = "def load(...)"
	r = verifyProposal(g, id, "def load(a, b)")
	require.Empty(t, r.Violations)
	require.Equal(t, []string{id + ": indexed signature arity unknown"}, r.Errors)
}

func verifyProposal(g *graph.Graph, id, proposal string) *VerifyResult {
	return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: proposal}})
}

// extractedCallee returns the graph of one extracted file, the ID of its only
// function with that name, and adds a caller to it.
func extractedCallee(t *testing.T, extractor parser.Extractor, file, src, name string) (*graph.Graph, string) {
	t.Helper()
	extracted, err := extractor.Extract(file, []byte(src))
	require.NoError(t, err)
	g := graph.New()
	var ids []string
	for _, n := range extracted.Nodes {
		g.AddNode(n)
		if n.Name == name && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
			ids = append(ids, n.ID)
		}
	}
	require.Len(t, ids, 1)
	for _, e := range extracted.Edges {
		g.AddEdge(e)
	}
	g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: "caller", To: ids[0], Kind: graph.EdgeCalls})
	return g, ids[0]
}
