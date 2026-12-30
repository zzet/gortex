package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestNimExtractor_ProcsAndTypes(t *testing.T) {
	src := []byte(`import strutils
import sequtils, tables

type
  Point* = object
    x*, y*: int

  Shape = enum
    Circle, Square

proc distance*(a, b: Point): float =
  let dx = float(a.x - b.x)
  let dy = float(a.y - b.y)
  return sqrt(dx * dx + dy * dy)

func double(n: int): int =
  n * 2
`)
	e := NewNimExtractor()
	require.Equal(t, "nim", e.Language())

	res, err := e.Extract("geo.nim", src)
	require.NoError(t, err)

	var gotPoint, gotShape, gotDistance, gotDouble bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Point":
			gotPoint = true
		case "Shape":
			gotShape = true
		case "distance":
			gotDistance = true
		case "double":
			gotDouble = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::strutils" {
			gotImport = true
		}
	}
	assert.True(t, gotPoint)
	assert.True(t, gotShape)
	assert.True(t, gotDistance)
	assert.True(t, gotDouble)
	assert.True(t, gotImport)
}

func TestNimExtractor_EmptyInput(t *testing.T) {
	res, err := NewNimExtractor().Extract("e.nim", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestNimExtractor_ImportLists(t *testing.T) {
	src := []byte(`import std/[os, strutils]
import tables, sets
import
  json,
  times
from math import sqrt, floor
include a, b
import strformat as fmt, sugar
import pkg/[x, y/z], other # not, modules
import os except getEnv
`)
	res, err := NewNimExtractor().Extract("m.nim", src)
	require.NoError(t, err)

	got := map[string]int{}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got[strings.TrimPrefix(ed.To, "unresolved::import::")] = ed.Line
		}
	}
	assert.Equal(t, map[string]int{
		"std/os": 1, "std/strutils": 1,
		"tables": 2, "sets": 2,
		"json": 4, "times": 5,
		"math": 6,
		"a":    7, "b": 7,
		"strformat": 8, "sugar": 8,
		"pkg/x": 9, "pkg/y/z": 9, "other": 9,
		"os": 10,
	}, got)
}

func TestNimExtractor_ImportListEnds(t *testing.T) {
	src := []byte(`import std / [os, strutils], ".." / shared
import a; import b
import system/io {.all.}
import x, #[ not y,
  not z ]# w
import m except p,
  q
import
  # the parser
  "sub/dir", last
discard """
import these modules, please
"""
`)
	res, err := NewNimExtractor().Extract("m.nim", src)
	require.NoError(t, err)

	var got []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got = append(got, fmt.Sprintf("%s:%d", strings.TrimPrefix(ed.To, "unresolved::import::"), ed.Line))
		}
	}
	// Two known limits are kept here: `b` after `import a;` is not found, and
	// `these` inside the """ string is read as an import.
	assert.ElementsMatch(t, []string{
		"std/os:1", "std/strutils:1", "../shared:1",
		"a:2", "system/io:3", "x:4", "w:5", "m:6",
		"sub/dir:10", "last:10", "these:12",
	}, got)
}
