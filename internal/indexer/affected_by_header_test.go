//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/semantic"
)

// Six languages store the declared header as the signature. An edit of the
// header resolves the files that call the function again only when it changes
// something they bind to.
func TestAffectedBy_HeaderEdit(t *testing.T) {
	for _, tc := range []struct {
		name, def, caller string // file names
		before, call      string
		quiet, loud       map[string]string // edits of before
	}{
		{
			name: "typescript function", def: "a.ts", caller: "b.ts",
			before: "export function load(id: Map<string, A>, n = 1): B { return id }\n",
			call:   "import { load } from './a'\n\nexport function run() { return load(1, 2) }\n",
			quiet: map[string]string{
				"rename":  "export function load(key: Map<string, A>, n = 1): B { return key }\n",
				"default": "export function load(id: Map<string, A>, n = 2): B { return id }\n",
				"spacing": "export function load( id : Map<string,A>,\n  n=1, ) : B { return id }\n",
				"async":   "export async function load(id: Map<string, A>, n = 1): B { return id }\n",
				"generic": "export function load<T>(id: Map<string, A>, n = 1): B { return id }\n",
			},
			loud: map[string]string{
				"count":  "export function load(id: Map<string, A>): B { return id }\n",
				"type":   "export function load(id: Map<string, C>, n = 1): B { return id }\n",
				"return": "export function load(id: Map<string, A>, n = 1): C { return id }\n",
			},
		},
		{
			name: "typescript destructured parameter", def: "a.tsx", caller: "b.tsx",
			before: "export const Button = ({ label }: Props) => label\n",
			call:   "import { Button } from './a'\n\nexport function run() { return Button({}) }\n",
			quiet: map[string]string{
				"field": "export const Button = ({ label, onClick }: Props) => label\n",
			},
			loud: map[string]string{
				"count": "export const Button = ({ label }: Props, { ref }: Refs) => label\n",
			},
		},
		{
			// return_type is Promise in one and A in the other; the return
			// edges are the same.
			name: "typescript method", def: "a.ts", caller: "b.ts",
			before: "export class Loader { load(id: string): Promise<A> { return id } }\n",
			call:   "import { Loader } from './a'\n\nexport function run(l: Loader) { return l.load('1') }\n",
			quiet: map[string]string{
				"rename": "export class Loader { load(key: string): Promise<A> { return key } }\n",
			},
			loud: map[string]string{
				"count":  "export class Loader { load(): Promise<A> { return 1 } }\n",
				"return": "export class Loader { load(id: string): A { return id } }\n",
			},
		},
		{
			name: "typescript interface method", def: "a.ts", caller: "b.ts",
			before: "export interface Loader { load(id: string): Promise<A> }\n",
			call:   "import { Loader } from './a'\n\nexport function run(l: Loader) { return l.load('1') }\n",
			quiet: map[string]string{
				"rename": "export interface Loader { load(key: string): Promise<A> }\n",
			},
			loud: map[string]string{
				"count":  "export interface Loader { load(): Promise<A> }\n",
				"return": "export interface Loader { load(id: string): A }\n",
			},
		},
		{
			name: "python method", def: "a.py", caller: "b.py",
			before: "class Loader:\n    def load(self, a: Dict[str, A], b=1) -> List[B]:\n        return a\n",
			call:   "from a import Loader\n\ndef run(l: Loader):\n    return l.load(1)\n",
			quiet: map[string]string{
				"rename":  "class Loader:\n    def load(self, c: Dict[str, A], b=1) -> List[B]:\n        return c\n",
				"default": "class Loader:\n    def load(self, a: Dict[str, A], b=2) -> List[B]:\n        return a\n",
				"spacing": "class Loader:\n    def load(self,a: Dict[str,A], b = 1,)->List[B]:\n        return a\n",
				"async":   "class Loader:\n    async def load(self, a: Dict[str, A], b=1) -> List[B]:\n        return a\n",
			},
			loud: map[string]string{
				"count":  "class Loader:\n    def load(self, a: Dict[str, A]) -> List[B]:\n        return a\n",
				"type":   "class Loader:\n    def load(self, a: Dict[str, C], b=1) -> List[B]:\n        return a\n",
				"return": "class Loader:\n    def load(self, a: Dict[str, A], b=1) -> B:\n        return a\n",
			},
		},
		{
			name: "python optional return", def: "a.py", caller: "b.py",
			before: "class Loader:\n    def load(self) -> B | None:\n        return a\n",
			call:   "from a import Loader\n\ndef run(l: Loader):\n    return l.load()\n",
			quiet: map[string]string{
				"spacing": "class Loader:\n    def load(self) -> B|None:\n        return a\n",
			},
			loud: map[string]string{
				"return": "class Loader:\n    def load(self) -> C | None:\n        return a\n",
			},
		},
		{
			// The script's functions are stored with the language vue.
			name: "vue", def: "a.vue", caller: "b.ts",
			before: "<script lang=\"ts\">\nexport function load(id: string, n = 1) { return id }\n</script>\n",
			call:   "import { load } from './a.vue'\n\nexport function run() { return load('1') }\n",
			quiet: map[string]string{
				"rename": "<script lang=\"ts\">\nexport function load(key: string, n = 1) { return key }\n</script>\n",
			},
			loud: map[string]string{
				"count": "<script lang=\"ts\">\nexport function load(id: string) { return id }\n</script>\n",
			},
		},
		{
			name: "javascript", def: "a.js", caller: "b.js",
			before: "export function load(a, b = 1) { return a }\n",
			call:   "import { load } from './a.js'\n\nexport function run() { return load(1) }\n",
			quiet: map[string]string{
				"rename":  "export function load(c, b = 1) { return c }\n",
				"default": "export function load(a, b = () => { x() }) { return a }\n",
				"spacing": "export function load(a,b=1,) { return a }\n",
			},
			loud: map[string]string{"count": "export function load(a) { return a }\n"},
		},
		{
			name: "ruby", def: "a.rb", caller: "b.rb",
			before: "def load_it(a, b = 1)\n  a\nend\n",
			call:   "require_relative 'a'\n\ndef run\n  load_it(1)\nend\n",
			quiet: map[string]string{
				"rename":  "def load_it(c, b = 1)\n  c\nend\n",
				"spacing": "def load_it a,b=1\n  a\nend\n",
			},
			loud: map[string]string{"count": "def load_it(a)\n  a\nend\n"},
		},
		{
			name: "elixir", def: "a.ex", caller: "b.ex",
			before: "defmodule A do\n  def load(a, b) do\n    a\n  end\nend\n",
			call:   "defmodule B do\n  def run do\n    A.load(1, 2)\n  end\nend\n",
			quiet: map[string]string{
				"rename": "defmodule A do\n  def load(c, b) do\n    c\n  end\nend\n",
				"guard":  "defmodule A do\n  def load(a,b) when is_map(a) do\n    a\n  end\nend\n",
			},
			loud: map[string]string{"count": "defmodule A do\n  def load(a) do\n    a\n  end\nend\n"},
		},
		{
			name: "ocaml", def: "a.ml", caller: "b.ml",
			before: "let load a b = a + b\n",
			call:   "let run x = A.load x 2\n",
			quiet: map[string]string{
				"rename":  "let load c b = c + b\n",
				"spacing": "let load a\n  b = a + b\n",
			},
			loud: map[string]string{"count": "let load a = a\n"},
		},
	} {
		edit := func(name, content string, want []string) {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				defPath := filepath.Join(dir, tc.def)
				writeFile(t, defPath, tc.before)
				writeFile(t, filepath.Join(dir, tc.caller), tc.call)
				idx, _ := newSQLiteIndexer(t)
				obs := &affectedByBoundObservation{}
				idx.incrementalCatchupHook = obs.record
				_, err := idx.Index(dir)
				require.NoError(t, err)

				bumpMtime(t, defPath, content)
				_, err = idx.IncrementalReindexPaths(dir, []string{defPath})
				require.NoError(t, err)
				require.Equal(t, want, obs.resolvedSet())
			})
		}
		for name, content := range tc.quiet {
			edit(name, content, []string{})
		}
		for name, content := range tc.loud {
			edit(name, content, []string{tc.caller})
		}
	}
}

// A function rewritten as an arrow function with as many parameters keeps the
// kind and ID its callers are bound to, so they need no resolving.
func TestAffectedBy_FunctionToArrowKeepsCallerBound(t *testing.T) {
	dir := t.TempDir()
	defPath := filepath.Join(dir, "a.js")
	writeFile(t, defPath, "export function load(a) { return 1 }\n")
	writeFile(t, filepath.Join(dir, "b.js"), "import { load } from './a'\n\nexport function run() { return load(1) }\n")
	idx, store := newSQLiteIndexer(t)
	obs := &affectedByBoundObservation{}
	idx.incrementalCatchupHook = obs.record
	_, err := idx.Index(dir)
	require.NoError(t, err)
	before := store.GetNode("a.js::load")
	require.NotNil(t, before)

	bumpMtime(t, defPath, "export const load = (a) => 1\n")
	_, err = idx.IncrementalReindexPaths(dir, []string{defPath})
	require.NoError(t, err)
	require.Empty(t, obs.resolvedSet())
	after := store.GetNode("a.js::load")
	require.NotNil(t, after)
	require.Contains(t, after.Meta["signature"], "=>")
	require.Equal(t, before.Kind, after.Kind)
	require.Equal(t, "a.js::load", callTargetFrom(t, store, fnNodeID(t, store, "b.js", "run")))
}

// The type step stamps return types that the extractor leaves empty. A save
// that changes nothing about such a function must not resolve its callers again.
func TestAffectedBy_ReturnTypeOfTheTypeStepIsNoChange(t *testing.T) {
	for _, tc := range []struct{ name, def, caller, call, before, after, function string }{
		{"python", "a.py", "b.py", "from a import load\n\ndef run():\n    return load(1)\n",
			"def load(a) -> str:\n    return a\n", "def load(a) -> str:\n    return a\n\n\ndef more():\n    return 1\n", "load"},
		{"python with another parameter name", "a.py", "b.py", "from a import load\n\ndef run():\n    return load(1)\n",
			"def load(a) -> str:\n    return a\n", "def load(b) -> str:\n    return b\n", "load"},
		{"typescript", "a.ts", "b.ts", "import { load } from './a'\n\nexport function run() { return load(1) }\n",
			"export function load(a: number): string { return '' }\n", "export function load(a: number): string { return '' }\n\nexport function more() { return 1 }\n", "load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			defPath := filepath.Join(dir, tc.def)
			writeFile(t, defPath, tc.before)
			writeFile(t, filepath.Join(dir, tc.caller), tc.call)
			idx, store := newSQLiteIndexer(t)
			obs := &affectedByBoundObservation{}
			idx.incrementalCatchupHook = obs.record
			_, err := idx.Index(dir)
			require.NoError(t, err)
			node := store.GetNode(tc.def + "::" + tc.function)
			require.NotNil(t, node)
			require.NotContains(t, node.Meta, "return_type", "the extractor stamps this type itself: take another one")
			semantic.EnrichNodeMeta(node, "return_type", "str", "types")
			store.AddNode(node)

			bumpMtime(t, defPath, tc.after)
			_, err = idx.IncrementalReindexPaths(dir, []string{defPath})
			require.NoError(t, err)
			require.Empty(t, obs.resolvedSet())
		})
	}
}
