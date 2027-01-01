package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestMojoExtractor_Basics(t *testing.T) {
	src := []byte(`from math import sqrt
import tensor

struct Point:
    var x: Float64
    var y: Float64

trait Shape:
    fn area(self) -> Float64: ...

fn distance(a: Point, b: Point) -> Float64:
    let dx = a.x - b.x
    let dy = a.y - b.y
    return sqrt(dx * dx + dy * dy)

def greet(name: String):
    print("hello", name)
`)
	e := NewMojoExtractor()
	require.Equal(t, "mojo", e.Language())

	res, err := e.Extract("geo.mojo", src)
	require.NoError(t, err)

	var gotPoint, gotShape, gotDistance, gotGreet bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Point":
			gotPoint = true
		case "Shape":
			gotShape = true
		case "distance":
			gotDistance = true
		case "greet":
			gotGreet = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::math" {
			gotImport = true
		}
	}
	assert.True(t, gotPoint)
	assert.True(t, gotShape)
	assert.True(t, gotDistance)
	assert.True(t, gotGreet)
	assert.True(t, gotImport)
}

func TestMojoExtractor_EmptyInput(t *testing.T) {
	res, err := NewMojoExtractor().Extract("e.mojo", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// mojoFacts returns "name start-end" of each declaration, "caller -> callee@line"
// of each call and "import module" of each import.
func mojoFacts(t *testing.T, src string) []string {
	t.Helper()
	res, err := NewMojoExtractor().Extract("f.mojo", []byte(src))
	require.NoError(t, err)
	var got []string
	for _, n := range res.Nodes {
		if n.Kind != graph.KindFile {
			got = append(got, fmt.Sprintf("%s %d-%d", n.Name, n.StartLine, n.EndLine))
		}
	}
	for _, ed := range res.Edges {
		switch ed.Kind {
		case graph.EdgeCalls:
			got = append(got, fmt.Sprintf("%s -> %s@%d", strings.TrimPrefix(ed.From, "f.mojo::"), strings.TrimPrefix(ed.To, "unresolved::"), ed.Line))
		case graph.EdgeImports:
			got = append(got, "import "+strings.TrimPrefix(ed.To, "unresolved::import::"))
		}
	}
	return got
}

func TestMojoExtractor_TextIsNotCode(t *testing.T) {
	assert.Equal(t, []string{"run 5-14", "run -> load@6", "run -> store@14"}, mojoFacts(t, `"""Example:

fn shown(): pass
"""
fn run():
    load("call(1)")  # then save(x)
    """
import os
from math import sqrt
struct Old:
fn older():
    gone()
    """
    store('fn x(')
`))
}

func TestMojoExtractor_Signatures(t *testing.T) {
	assert.Equal(t, []string{"add 2-3", "scale 5-12", "last 14-15", "add -> sum@3", "scale -> mul@11", "scale -> div@12"}, mojoFacts(t, `
fn add[T: Num](a: T, b: T) -> T:
    return sum(a, b)

fn scale[
    T: Num,
    n: Int = (2),
](
    a: T,
) raises -> T:
    mul(a, n)
    return div(a)

def last(a: Int, b: List[Int] = [(1)]):
    pass
`))
}

func TestMojoExtractor_SignatureClauses(t *testing.T) {
	assert.Equal(t, []string{"union 1-7", "bounds 9-11", "union -> conforms@3", "union -> conforms@3", "union -> add@7", "bounds -> size@11"}, mojoFacts(t, `def union(
    self, other: Self
) -> Self where conforms(Self.T, Copyable) and conforms(
    Self.T, Deinitable
):
    """Set union."""
    add(other)

def bounds(self,
           n: Int) raises {mut x, y}:
    size(n)
`))
}

func TestMojoExtractor_UnfinishedSignature(t *testing.T) {
	assert.Equal(t, []string{"f 1-1"}, mojoFacts(t, "fn f[T"))
	assert.Equal(t, []string{"f 1-1"}, mojoFacts(t, "fn f("))
}

func TestMojoExtractor_CallReceivers(t *testing.T) {
	res, err := NewMojoExtractor().Extract("a.mojo", []byte(`fn run(x: Int):
    a(FPUtils[x.dtype].width())
    b(Outer.Inner[List[Int]].size())
    x.size()
    self.size()
    make()[0].size()
    size()
`))
	require.NoError(t, err)
	var got []string
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls && (e.To == "unresolved::width" || e.To == "unresolved::size") {
			receiver, _ := e.Meta["receiver_type"].(string)
			got = append(got, receiver)
		}
	}
	assert.Equal(t, []string{"FPUtils", "Inner", "x", "", "", ""}, got)
}

func TestMojoExtractor_FunctionsOfOneName(t *testing.T) {
	assert.Equal(t, []string{"__init__ 2-3", "S 1-5", "__init__ -> first@3", "__init__ -> second@5"}, mojoFacts(t, `struct S:
    def __init__(out self):
        first()
    def __init__(out self, n: Int):
        second(n)
`))
}

func TestMojoExtractor_TemplateStrings(t *testing.T) {
	assert.Equal(t, []string{
		"name 1-19", "after 21-22",
		"name -> String@2", "name -> repr@2", "name -> repr@2", "name -> Int@2",
		"name -> outer@3", "name -> inner@3", "name -> quoted@3",
		"name -> raw@4", "name -> raw@5", "name -> set@6",
		"name -> several@9", "name -> last@19", "after -> done@22",
	}, mojoFacts(t, `def name():
    a = String(t"text(1) [{repr(Self.dtype)}, {repr(Int(Self.length))}] text(2)")
    b = t"{outer(t"text(3) {inner("text(4) }")}", 'text(5)')} text(6) {x} ({quoted(1)})"
    c = rt"text(7)\{raw(1)}"
    d = Tr'text(8) {raw(2)}'
    e = t"{{text(9)}} {set({1, 2})} \" {{{x}}} text(10)"
    f = t"""
text(11)
{several(
1)}
def text():
"""
    g = "{text(12)}"
    h = r"{text(13)}"
    i = list"{text(14)}"
    j = t"{x
    k = t"{"
    l = t"{text
    last(1)

def after():
    done(1)
`))
}

func TestMojoExtractor_LocalFunctions(t *testing.T) {
	res, err := NewMojoExtractor().Extract("a.mojo", []byte(`def outer():
    def inner[n: Int]():
        def deep(): pass
    def both(): pass
    inner()

struct S:
    def both(self): pass
    def last(self): pass
`))
	require.NoError(t, err)
	var local []string
	for _, n := range res.Nodes {
		if n.Meta["local"] == true {
			local = append(local, n.Name)
		}
	}
	assert.Equal(t, []string{"inner", "deep"}, local)
}
