package languages

import (
	"testing"

	gleam "github.com/gleam-lang/tree-sitter-gleam/bindings/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

func TestGleamExtractor_Basics(t *testing.T) {
	src := []byte(`import gleam/io
import gleam/list.{map, filter}
import gleam/string as s

pub type Point {
  Point(x: Float, y: Float)
}

pub type Shape {
  Circle(radius: Float)
  Square(side: Float)
}

pub fn distance(a: Point, b: Point) -> Float {
  let dx = a.x -. b.x
  let dy = a.y -. b.y
  sqrt(dx *. dx +. dy *. dy)
}

fn sqrt(x: Float) -> Float {
  x
}
`)
	e := NewGleamExtractor()
	require.Equal(t, "gleam", e.Language())

	res, err := e.Extract("geo.gleam", src)
	require.NoError(t, err)

	var gotPoint, gotShape, gotDistance bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Point":
			gotPoint = true
		case "Shape":
			gotShape = true
		case "distance":
			gotDistance = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::gleam/io" {
			gotImport = true
		}
	}
	assert.True(t, gotPoint)
	assert.True(t, gotShape)
	assert.True(t, gotDistance)
	assert.True(t, gotImport)
}

func TestGleamExtractor_EmptyInput(t *testing.T) {
	res, err := NewGleamExtractor().Extract("e.gleam", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestGleamExtractor_CurrentSyntax(t *testing.T) {
	src := []byte(`pub type Config {
  Config(name: String, debug: Bool)
}

pub const base = Config(name: "a", debug: False)

pub const dev = Config(..base, debug: True)

pub const rest = [2, 3]

pub const all = [1, ..rest]

pub fn run(n: Int) -> Int {
  case n {
    -1 -> 1
    _ -> 0
  }
}
`)
	tree, err := parser.ParseFile(src, sitter.NewLanguage(gleam.Language()))
	require.NoError(t, err)
	defer tree.Close()
	assert.False(t, tree.RootNode().HasError(), "record update and list prepend in constants must parse")

	result, err := NewGleamExtractor().Extract("app.gleam", src)
	require.NoError(t, err)
	var names []string
	for _, n := range result.Nodes {
		names = append(names, n.Name)
	}
	assert.Contains(t, names, "Config")
	assert.Contains(t, names, "run")
}
