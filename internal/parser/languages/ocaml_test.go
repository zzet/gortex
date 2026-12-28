package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/ocaml"
)

func TestOCamlAST_Debug(t *testing.T) {
	src := []byte(`
open Printf

type user = { name : string; age : int }

module Config = struct
  let default_port = 8080
  let max_retries = 3
end

let greet name =
  printf "Hello, %s!\n" name

let add x y = x + y

let () =
  greet "world"
`)
	lang := ocaml.GetLanguage()
	tree, err := parser.ParseFile(src, lang)
	require.NoError(t, err)
	defer tree.Close()

	root := tree.RootNode()
	var walk func(n *sitter.Node, depth int)
	walk = func(n *sitter.Node, depth int) {
		indent := ""
		for i := 0; i < depth; i++ {
			indent += "  "
		}
		if n.IsNamed() {
			t.Logf("%s%s [%d:%d - %d:%d] %q", indent, n.Type(),
				n.StartPoint().Row, n.StartPoint().Column,
				n.EndPoint().Row, n.EndPoint().Column,
				truncate(n.Content(src), 60))
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i), depth+1)
		}
	}
	walk(root, 0)
}

func TestOCamlExtractor_Functions(t *testing.T) {
	src := []byte(`
let greet name =
  Printf.printf "Hello, %s!\n" name

let add x y = x + y

let double = fun x -> x * 2
`)
	e := NewOCamlExtractor()
	result, err := e.Extract("utils.ml", src)
	require.NoError(t, err)

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	names := make([]string, len(funcs))
	for i, f := range funcs {
		names[i] = f.Name
	}

	assert.Contains(t, names, "greet")
	assert.Contains(t, names, "add")
}

func TestOCamlExtractor_Types(t *testing.T) {
	src := []byte(`
type color = Red | Green | Blue

type 'a tree =
  | Leaf
  | Node of 'a * 'a tree * 'a tree

type user = {
  name : string;
  age : int;
}
`)
	e := NewOCamlExtractor()
	result, err := e.Extract("types.ml", src)
	require.NoError(t, err)

	types := nodesOfKind(result.Nodes, graph.KindType)
	require.GreaterOrEqual(t, len(types), 2)
}

func TestOCamlExtractor_ParameterizedTypeNames(t *testing.T) {
	src := []byte(`
type 'a tree = Leaf | Node of 'a * 'a tree
type 'a queue = 'a list
type ('k, 'v) table = ('k * 'v) list
type +'a box = 'a
type _ expr = Int : int -> int expr

module Store = struct
  type 'a t = 'a list
end
`)
	result, err := NewOCamlExtractor().Extract("types.ml", src)
	require.NoError(t, err)

	var ids []string
	for _, n := range nodesOfKind(result.Nodes, graph.KindType) {
		if n.Name != "Store" {
			ids = append(ids, n.ID)
		}
	}
	assert.ElementsMatch(t, []string{
		"types.ml::tree", "types.ml::queue", "types.ml::table",
		"types.ml::box", "types.ml::expr", "types.ml::Store.t",
	}, ids)
}

func TestOCamlExtractor_Module(t *testing.T) {
	src := []byte(`
module Config = struct
  let port = 8080
  let host = "localhost"
end
`)
	e := NewOCamlExtractor()
	result, err := e.Extract("config.ml", src)
	require.NoError(t, err)

	types := nodesOfKind(result.Nodes, graph.KindType)
	hasConfig := false
	for _, tp := range types {
		if tp.Name == "Config" {
			hasConfig = true
		}
	}
	assert.True(t, hasConfig, "should find Config module")
}

func TestOCamlExtractor_Open(t *testing.T) {
	src := []byte(`
open Printf
open List

let () = printf "hello\n"
`)
	e := NewOCamlExtractor()
	result, err := e.Extract("main.ml", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	require.GreaterOrEqual(t, len(imports), 2)
}

func TestOCamlExtractor_Variables(t *testing.T) {
	src := []byte(`
let version = "1.0.0"
let max_count = 100
`)
	e := NewOCamlExtractor()
	result, err := e.Extract("consts.ml", src)
	require.NoError(t, err)

	vars := nodesOfKind(result.Nodes, graph.KindVariable)
	require.GreaterOrEqual(t, len(vars), 2)
}

// TestOCamlExtractor_FunctionCalls reproduces zzet/gortex#2764: extractCalls
// only accepted nodes of type "application", but the bundled grammar names the
// function-application node "application_expression", so the check never
// matched and OCaml functions never received any calls edges.
func TestOCamlExtractor_FunctionCalls(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string // expected callee of the calls edge emitted from b.ml::run
	}{
		{
			name: "qualified call",
			src:  "let run x = A.load x 2\n",
			want: "unresolved::*.load",
		},
		{
			name: "unqualified call after open",
			src:  "open A\n\nlet run x =\n  load x 2\n",
			want: "unresolved::load",
		},
		{
			name: "call inside nested let",
			src:  "open A\n\nlet run x =\n  let y = load x 2 in\n  y\n",
			want: "unresolved::load",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewOCamlExtractor()
			result, err := e.Extract("b.ml", []byte(tc.src))
			require.NoError(t, err)

			var targets []string
			for _, ed := range edgesOfKind(result.Edges, graph.EdgeCalls) {
				if ed.From == "b.ml::run" {
					targets = append(targets, ed.To)
				}
			}
			require.NotEmpty(t, targets, "OCaml function application should produce a calls edge from run")
			assert.Contains(t, targets, tc.want, "expected a calls edge from run to load")
		})
	}
}

// TestOCamlExtractor_FunctionCalls_ApplicationShape pins what the
// application_expression nodes yield once #2764 is fixed, so the fix neither
// drops nor duplicates call sites: one application is one edge to its callee,
// an application nested in an argument contributes its own edge, and `open M`
// keeps its imports edge beside the calls.
func TestOCamlExtractor_FunctionCalls_ApplicationShape(t *testing.T) {
	cases := []struct {
		name        string
		src         string
		wantCalls   []string // every calls edge from b.ml::run: no more, no fewer
		wantImports []string // every imports edge in the file
	}{
		{
			name:      "multi-argument application is one call",
			src:       "let run x = f x 1 2\n",
			wantCalls: []string{"unresolved::f"},
		},
		{
			name:      "nested application is not itself a callee",
			src:       "let run x = (f x) 2\n",
			wantCalls: []string{"unresolved::f"},
		},
		{
			name:      "application nested in an argument is its own call",
			src:       "let run x = f (g x)\n",
			wantCalls: []string{"unresolved::f", "unresolved::g"},
		},
		{
			name:        "open keeps its imports edge beside the call",
			src:         "open A\n\nlet run x =\n  load x 2\n",
			wantCalls:   []string{"unresolved::load"},
			wantImports: []string{"unresolved::import::A"},
		},
		{
			name:      "qualified call names its last path segment",
			src:       "let run x = A.load x\n",
			wantCalls: []string{"unresolved::*.load"},
		},
		{
			name:      "nested module path names its last segment",
			src:       "let run x = A.B.load x\n",
			wantCalls: []string{"unresolved::*.load"},
		},
		{
			name:      "constructor application is not a call",
			src:       "let run x = Some (f x)\n",
			wantCalls: []string{"unresolved::f"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewOCamlExtractor()
			result, err := e.Extract("b.ml", []byte(tc.src))
			require.NoError(t, err)

			var calls, imports []string
			for _, ed := range result.Edges {
				switch ed.Kind {
				case graph.EdgeCalls:
					if ed.From == "b.ml::run" {
						calls = append(calls, ed.To)
					}
				case graph.EdgeImports:
					imports = append(imports, ed.To)
				}
			}
			assert.ElementsMatch(t, tc.wantCalls, calls, "calls edges from run")
			assert.ElementsMatch(t, tc.wantImports, imports, "imports edges")
		})
	}
}
