package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCoffeeScriptExtractor_Basics(t *testing.T) {
	src := []byte(`fs = require 'fs'
_ = require "lodash"

PI = 3.14

square = (x) ->
  x * x

bound = (x) =>
  x + 1

class Animal extends Base
  move: ->
    console.log 'moving'
`)
	e := NewCoffeeScriptExtractor()
	require.Equal(t, "coffeescript", e.Language())

	res, err := e.Extract("app.coffee", src)
	require.NoError(t, err)

	var gotSquare, gotBound, gotAnimal, gotPI bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "square":
			gotSquare = n.Kind == graph.KindFunction
		case "bound":
			gotBound = n.Kind == graph.KindFunction
		case "Animal":
			gotAnimal = n.Kind == graph.KindType
		case "PI":
			gotPI = n.Kind == graph.KindVariable
		}
	}
	var gotFs, gotLodash bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::fs" {
			gotFs = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::lodash" {
			gotLodash = true
		}
	}
	assert.True(t, gotSquare)
	assert.True(t, gotBound)
	assert.True(t, gotAnimal)
	assert.True(t, gotPI)
	assert.True(t, gotFs)
	assert.True(t, gotLodash)
}

func TestCoffeeScriptExtractor_ParenthesesInParameters(t *testing.T) {
	cases := []struct {
		name string
		src  string
		kind graph.NodeKind
	}{
		{"parenthesized default", `f = (a, b = (1)) -> a`, graph.KindFunction},
		{"bound arrow", `f = (a, b = (1)) => a`, graph.KindFunction},
		{"call as default", `f = (a, b = g()) -> a`, graph.KindFunction},
		{"function as default", `f = (a, cb = (x) -> x) -> cb a`, graph.KindFunction},
		{"nested parentheses", `f = (a, b = ((1) + g(h(2)))) -> a`, graph.KindFunction},
		{"two defaults", `f = (a = (1), b = (2)) -> a`, graph.KindFunction},
		{"over several lines", "f = (\n  a = (1) # don't (\n  b\n) -> a", graph.KindFunction},
		{"parenthesis in a string", `f = (a = ")", b = '\')') -> a`, graph.KindFunction},
		{"parenthesis in a block comment", `f = (a ### (b ###, c = (1)) -> a`, graph.KindFunction},
		{"no default", `f = (a, b) -> a`, graph.KindFunction},
		{"plain default", `f = (a, b = 1) -> a`, graph.KindFunction},
		{"open parenthesis in a string", `f = (a = "(") -> a`, graph.KindFunction},
		{"open parenthesis in a regex", `f = (a = /\(/) -> a`, graph.KindFunction},
		{"quote in a regex", `f = (a = /"/) -> a`, graph.KindFunction},
		{"no parameters", `f = -> 1`, graph.KindFunction},
		{"function in parentheses", `f = ((x) -> x)`, graph.KindFunction},

		// Without parentheses this calls x with a function.
		{"call without parentheses", `f = x -> x * x`, graph.KindVariable},
		{"call in parentheses", `f = (g (x) -> x)`, graph.KindVariable},
		{"parenthesized value", `f = (1 + (2))`, graph.KindVariable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := NewCoffeeScriptExtractor().Extract("app.coffee", []byte(tc.src+"\n"))
			require.NoError(t, err)
			var got []graph.NodeKind
			for _, n := range res.Nodes {
				if n.Name == "f" {
					got = append(got, n.Kind)
				}
			}
			assert.Equal(t, []graph.NodeKind{tc.kind}, got)
		})
	}
}

func TestCoffeeScriptExtractor_EmptyInput(t *testing.T) {
	res, err := NewCoffeeScriptExtractor().Extract("e.coffee", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}
