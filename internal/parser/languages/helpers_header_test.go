package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/declparams"
)

// Every function is stored with the header it was declared with, and with the
// number of parameters that header lists.
func TestExtractedSignatureIsDeclarationHeader(t *testing.T) {
	ts, js := NewTypeScriptExtractor(), NewJavaScriptExtractor()
	py, rb, ex, ml := NewPythonExtractor(), NewRubyExtractor(), NewElixirExtractor(), NewOCamlExtractor()
	for _, tc := range []struct {
		extractor       parser.Extractor
		file, src, name string
		want            string
	}{
		{ts, "a.ts", "export async function load(\n  id: string, // the id, or \"\"\n  n?: number\n): Promise<void> { run() }", "load", "async function load(id: string, n?: number): Promise<void>"},
		{ts, "a.ts", "export function load(): void {}", "load", "function load(): void"},
		{ts, "a.ts", "export declare function load(id: string): void;", "load", "function load(id: string): void"},
		{ts, "a.ts", "export const other = 1, load = (id: string): string => id", "load", "const load = (id: string): string =>"},
		{ts, "a.ts", "const load: Handler = (async (id) => { run() }) as Handler", "load", "const load: Handler = async (id) =>"},
		{ts, "a.ts", "export const api = { async load(id: string) { return id } }", "api.load", "async api.load(id: string)"},
		{ts, "a.ts", "export const api = { load: (id: string) => id }", "api.load", "api.load: (id: string) =>"},
		{ts, "a.ts", "class A { private load(id: string): void {} }", "load", "private load(id: string): void"},
		{ts, "a.ts", "interface A { load(id: string): void }", "load", "load(id: string): void"},
		{ts, "a.tsx", "export const Load = ({ id }: {\n  id: string\n  n: number\n}) => <p>{id}</p>", "Load", "const Load = ({ id }: { id: string; n: number }) =>"},
		{js, "a.js", "const x = function load(a, b) {}", "load", "function load(a, b)"},
		{js, "a.js", "const a = (x) => x, load = (y, z) => y", "load", "const load = (y, z) =>"},
		{js, "a.js", "const load = x => x", "load", "const load = x =>"},
		{js, "a.js", "const api = { load(id) { return id } }", "api.load", "api.load(id)"},
		{js, "a.js", "const api = { load: async (id) => id }", "api.load", "api.load: async (id) =>"},
		{js, "a.js", "class A { static load(id) {} }", "load", "static load(id)"},
		{js, "a.js", "class A { load = (id) => { run() } }", "load", "load = (id) =>"},
		{py, "a.py", "@cached\nasync def load(\n    a: int,  # first\n    *,\n    b=':',\n) -> str:\n    return a\n", "load", "async def load(a: int, *, b=':',) -> str"},
		{py, "a.py", "class A:\n    def load(self): return 1\n", "load", "def load(self)"},
		{rb, "a.rb", "def load a, b = 1\n  a\nend\n", "load", "def load a, b = 1"},
		{rb, "a.rb", "class A\n  def self.load(a:, &block) = a\nend\n", "load", "def self.load(a:, &block)"},
		{rb, "a.rb", "class A\n  def load\n    1\n  end\nend\n", "load", "def load"},
		{ex, "a.ex", "defmodule A do\n  def load(a, b \\\\ 1) when is_map(a) do\n    a\n  end\nend\n", "load", "def load(a, b \\\\ 1) when is_map(a)"},
		{ex, "a.ex", "defmodule A do\n  defp load(a), do: a\nend\n", "load", "defp load(a)"},
		{ex, "a.ex", "defmodule A do\n  def load do\n    1\n  end\nend\n", "load", "def load"},
		{ml, "a.ml", "let rec load (a : int) ~b : int = a + b\n", "load", "let rec load (a : int) ~b : int"},
		{ml, "a.ml", "let load a = fun b -> a + b\n", "load", "let load a = fun b ->"},
		{ml, "a.ml", "let load = function 0 -> 1 | n -> n\n", "load", "let load = function"},
		{ml, "a.ml", "external load : int -> int = \"c_load\"\n", "load", "external load : int -> int"},
		{ml, "a.mli", "val load : int -> int\n", "load", "val load : int -> int"},
		{ml, "a.ml", "class a = object\n  method load b = b\nend\n", "load", "method load b"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			extracted, err := tc.extractor.Extract(tc.file, []byte(tc.src))
			require.NoError(t, err)
			var got []any
			for _, n := range extracted.Nodes {
				if n.Name == tc.name && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
					got = append(got, n.Meta["signature"])
					shape, ok := declparams.Parse(n.Language, strings.Replace(tc.want, "api.", "", 1))
					require.True(t, ok)
					require.Equal(t, len(shape.Params), n.Meta[graph.MetaParamCount])
				}
			}
			require.Equal(t, []any{tc.want}, got)
		})
	}
}
