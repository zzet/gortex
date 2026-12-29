package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestFSharpExtractor_ModuleAndLets(t *testing.T) {
	src := []byte(`module Math.Shapes

open System
open System.Collections.Generic

type Circle = { Radius : float }

let area (c: Circle) =
    Math.PI * c.Radius * c.Radius

let rec fact n =
    if n <= 1 then 1
    else n * fact (n - 1)
`)
	e := NewFSharpExtractor()
	require.Equal(t, "fsharp", e.Language())

	res, err := e.Extract("shapes.fs", src)
	require.NoError(t, err)

	var gotModule, gotType, gotArea, gotFact, gotOpen bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Math.Shapes":
			gotModule = true
		case "Circle":
			gotType = true
		case "area":
			gotArea = true
		case "fact":
			gotFact = true
		}
	}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::System" {
			gotOpen = true
		}
	}
	assert.True(t, gotModule)
	assert.True(t, gotType)
	assert.True(t, gotArea)
	assert.True(t, gotFact)
	assert.True(t, gotOpen)
}

func TestFSharpExtractor_Member(t *testing.T) {
	src := []byte(`type Counter() =
    let mutable count = 0
    member this.Increment() = count <- count + 1
    member this.Value = count
`)
	res, err := NewFSharpExtractor().Extract("c.fs", src)
	require.NoError(t, err)

	var gotInc, gotValue bool
	for _, n := range res.Nodes {
		if n.Name == "Increment" && n.Kind == graph.KindMethod {
			gotInc = true
		}
		if n.Name == "Value" && n.Kind == graph.KindMethod {
			gotValue = true
		}
	}
	assert.True(t, gotInc, "member this.Increment should be a method")
	assert.True(t, gotValue, "member this.Value should be a method")
}

func TestFSharpExtractor_EmptyInput(t *testing.T) {
	res, err := NewFSharpExtractor().Extract("empty.fs", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// Attributes stand before the name of a type and are not its name, also with a
// comment between them and the type.
func TestFSharpExtractor_AttributedTypeName(t *testing.T) {
	src := []byte(`module M

type [<Struct>] Shape =
    | Circle
    | Square

[<CustomEquality; NoComparison>]
type Id =
    | Id of int

[<Sealed>]
/// A point.
type Point(x: int) =
    member this.X = x

[<AllowNullLiteral>]
// kept for the callers
type Box =
    | Box of int

type [<Measure>] Metre = float

type [<Struct>] Pair = { Left: int; Right: int }
`)

	res, err := NewFSharpExtractor().Extract("m.fs", src)
	require.NoError(t, err)

	var names []string
	for _, n := range res.Nodes {
		if n.Kind == graph.KindType {
			names = append(names, n.Name)
		}
	}
	assert.Equal(t, []string{"Shape", "Id", "Point", "Box", "Metre", "Pair"}, names)
}

// Where error recovery reads the keyword of the next declaration as the name,
// the declared name is still found.
func TestFSharpExtractor_TypeNameAfterRecovery(t *testing.T) {
	for name, tc := range map[string]struct {
		src  string
		want string
	}{
		"two measures":        {"module M\n\ntype [<Measure>] px\ntype [<Measure>] em\n\n[<Test>]\nlet f () =\n    1\n", "px"},
		"opaque, then a type": {"module M\n\ntype Opaque\n\ntype private Fields =\n    { Name: int }\n", "Opaque"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := NewFSharpExtractor().Extract("m.fs", []byte(tc.src))
			require.NoError(t, err)

			var names []string
			for _, n := range res.Nodes {
				if n.Kind == graph.KindType {
					names = append(names, n.Name)
				}
			}
			assert.Contains(t, names, tc.want)
			assert.NotContains(t, names, "type")
		})
	}
}

// A conditional directive inside a block comment is part of the comment and
// must not take the declaration around it.
func TestFSharpExtractor_DirectiveInsideBlockComment(t *testing.T) {
	src := []byte("module M\n\nlet v =\n(*\n#if DEBUG\n()\n#endif\n*)\n    42\n")

	res, err := NewFSharpExtractor().Extract("m.fs", src)
	require.NoError(t, err)

	var names []string
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction {
			names = append(names, n.Name)
		}
	}
	assert.Equal(t, []string{"v"}, names)
}
