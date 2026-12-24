package declparams

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		lang, header string
		params       []string
	}{
		{"typescript", "function load(): void", nil},
		{"typescript", "export default async function load(id: string, n?: number)", []string{"string", "number"}},
		{"typescript", "function load(id: string): void { return }", []string{"string"}},
		{"typescript", "function load<T extends () => void>(cb: T, m: Map<string, number>)", []string{"T", "Map<string, number>"}},
		{"typescript", "function load(this: Loader, { a, b }: { a: string; b: number }, ...rest: string[])", []string{"{ a: string; b: number }", "...string[]"}},
		{"typescript", "const load = async (id: string, n = 1) =>", []string{"string", "n = 1"}},
		{"typescript", "const load: Handler<(a: A) => void> = (id) =>", []string{"id"}},
		{"typescript", "const load = <T,>(a: T): a is B =>", []string{"T"}},
		{"typescript", "private static async load(id: string): Promise<void>", []string{"string"}},
		{"typescript", "abstract load(id: string): void", []string{"string"}},
		{"typescript", "load?(id: string): void", []string{"string"}},
		{"typescript", "load: (id: string) =>", []string{"string"}},
		{"typescript", "(id: string) => void", []string{"string"}},
		{"javascript", "function* load(a, b = 1, ...c)", []string{"a", "b = 1", "...c"}},
		{"javascript", "const load = x =>", []string{"x"}},
		{"javascript", "async load({ a, b })", []string{"{ a, b }"}},
		{"javascript", "load(cb = (x, y) => x)", []string{"cb = (x, y) => x"}},
		{"javascript", "handle = (event) =>", []string{"event"}},
		{"python", "def load()", nil},
		{"python", "async def load(self, a, /, b: int, c=1, d: int = 2, *args: str, e, **kw) -> None", []string{"a", "int", "c=1", "int", "*str", "e", "**kw"}},
		{"python", "def load(cls, a):", []string{"a"}},
		{"python", "def load(self: Self, a: int)", []string{"int"}},
		{"python", "def load(a, self: Loader)", []string{"a", "Loader"}},
		{"python", "def load(a, *, b)", []string{"a", "b"}},
		{"python", "load(a, b)", []string{"a", "b"}},
		{"ruby", "def load", nil},
		{"ruby", "def load a, b = 1, *c, d:, e: 2, **f, &block", []string{"a", "b = 1", "*c", "d:", "e: 2", "**f"}},
		{"ruby", "def self.load(a)", []string{"a"}},
		{"ruby", "def load(...)", []string{"..."}},
		{"elixir", "def load", nil},
		{"elixir", "def load()", nil},
		{"elixir", `def load(%{id: id} = a, opts \\ []) when is_map(a) and id > 0`, []string{"%{id: id} = a", `opts \\ []`}},
		{"elixir", "defp load(a), do: a", []string{"a"}},
		{"ocaml", "let rec load (a : int) ~b ?(c = 1) () : int", []string{"int", "~b", "?(c = 1)", "()"}},
		{"ocaml", "let load a = fun b c ->", []string{"a", "b", "c"}},
		{"ocaml", "let load a = function", []string{"a", "_"}},
		{"ocaml", "method load a b", []string{"a", "b"}},
		{"ocaml", "val load : id:int -> (int -> int) -> string", []string{"int", "(int -> int)"}},
		{"ocaml", "val load : int", nil},
		{"ocaml", "external load : int -> int", []string{"int"}},
	} {
		t.Run(tc.lang+"/"+tc.header, func(t *testing.T) {
			shape, ok := Parse(tc.lang, tc.header)
			require.True(t, ok)
			require.Equal(t, tc.params, shape.Params)
			require.Len(t, shape.Keys, len(tc.params))
		})
	}
}

// Functions of an embedded script are stored with the language of its host.
func TestParse_EmbeddedScript(t *testing.T) {
	for _, lang := range []string{"vue", "svelte", "astro"} {
		require.True(t, Supports(lang), lang)
		for _, header := range []string{"function load(id, m: Map<string, number>)", "const load = (id, m) =>", "load = (id, m) =>", "async load({ id }, m)"} {
			shape, ok := Parse(lang, header)
			require.True(t, ok, header)
			require.Len(t, shape.Params, 2, header)
		}
	}
}

func TestParse_Unknown(t *testing.T) {
	for _, tc := range [][2]string{
		{"python", ""},
		{"go", "func load()"},
		// Placeholders of older indexes.
		{"python", "def load(...)"},
		{"elixir", "def load(...)"},
		{"elixir", "defp load(...)"},
		{"ocaml", "let load ..."},
		{"ocaml", "val load : ..."},
		{"ocaml", "external load : ..."},
		// Not one declaration.
		{"typescript", "function load(id: string"},
		{"typescript", "load"},
		{"javascript", "function a() {} function b() {}"},
		{"javascript", "load(cb => 1)"},
		{"python", "a, b"},
		{"elixir", "load"},
	} {
		t.Run(tc[0]+"/"+tc[1], func(t *testing.T) {
			_, ok := Parse(tc[0], tc[1])
			require.False(t, ok)
		})
	}
}

func TestParse_KeysIgnoreFormatting(t *testing.T) {
	a, ok := Parse("typescript", "function load(m: Map<string,number>, o: { a: A, b: B })")
	require.True(t, ok)
	b, ok := Parse("typescript", "function load(\n  m: Map<string, /* count */ number>,\n  o: {a: A; b: B},\n)")
	require.True(t, ok)
	require.Equal(t, a.Keys, b.Keys)
	c, ok := Parse("typescript", "function load(m: Map<string, string>, o: { a: A })")
	require.True(t, ok)
	require.NotEqual(t, a.Keys[0], c.Keys[0])
	require.NotEqual(t, a.Keys[1], c.Keys[1])
}

func TestHeader(t *testing.T) {
	for _, tc := range []struct{ lang, src, want string }{
		{"typescript", "function load(\n  id: string, // id, or \"\"\n  /* n) */ n: number,\n)", `function load(id: string, n: number,)`},
		{"typescript", "function load({ a }: {\n  a: string // first\n  b?: number\n})", "function load({ a }: { a: string; b?: number })"},
		{"javascript", "function load(cb = () => {\n  a()\n  b()\n}, s = \"a  // b\")", `function load(cb = () => { a(); b() }, s = "a  // b")`},
		{"python", "def load(\n    a,  # first, or None\n    b='#',\n)", "def load(a, b='#',)"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			l := languages[tc.lang]
			tree, err := parser.ParseFile([]byte(tc.src), l.grammar())
			require.NoError(t, err)
			defer tree.Close()
			got := Header([]byte(tc.src), tree.RootNode(), 0, uint32(len(tc.src)))
			require.Equal(t, tc.want, got)
			_, ok := Parse(tc.lang, got)
			require.True(t, ok)
		})
	}
}

// A cut header is never read as one with fewer parameters.
func TestHeader_CutIsUnknown(t *testing.T) {
	long := strings.Repeat("é, ", maxHeader)
	for _, tc := range []struct{ lang, src string }{
		{"typescript", "function load(a: string, s = [" + long + "]) {}"},
		{"typescript", "function load(a: string, s = `" + long + "`) {}"},
		{"javascript", "function load(a, s = \"" + long + "\") {}"},
		{"python", "def load(a, s=\"\"\"" + long + "\"\"\"): pass"},
		{"ruby", "def load a, s = \"" + long + "\"\nend"},
		{"elixir", "def load(a, s \\\\ \"" + long + "\") do\nend"},
		{"ocaml", "let load " + strings.Repeat("a ", maxHeader) + "= 0"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			tree, err := parser.ParseFile([]byte(tc.src), languages[tc.lang].grammar())
			require.NoError(t, err)
			defer tree.Close()
			require.False(t, tree.RootNode().HasError())
			got := Header([]byte(tc.src), tree.RootNode(), 0, uint32(len(tc.src)))
			require.LessOrEqual(t, len(got), maxHeader+len(cutMark))
			require.True(t, utf8.ValidString(got))
			_, ok := Parse(tc.lang, got)
			require.False(t, ok)
		})
	}
}
