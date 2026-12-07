package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func ceeSafeNodes(t *testing.T, src string) (map[string]*graph.Node, []*graph.Edge) {
	t.Helper()
	res, err := NewCeeSafeExtractor().Extract("geo.cee", []byte(src))
	require.NoError(t, err)
	nodes := make(map[string]*graph.Node, len(res.Nodes))
	for _, n := range res.Nodes {
		require.NotContains(t, nodes, n.ID, "duplicate node ID")
		nodes[n.ID] = n
	}
	return nodes, res.Edges
}

func assertCeeSafeNode(t *testing.T, nodes map[string]*graph.Node, id string, kind graph.NodeKind, name string, start, end int) *graph.Node {
	t.Helper()
	n, ok := nodes[id]
	require.True(t, ok, "missing node %s", id)
	assert.Equal(t, kind, n.Kind, id)
	assert.Equal(t, name, n.Name, id)
	assert.Equal(t, start, n.StartLine, id+" start")
	assert.Equal(t, end, n.EndLine, id+" end")
	assert.Equal(t, "ceesafe", n.Language, id)
	return n
}

func hasCeeSafeEdge(edges []*graph.Edge, kind graph.EdgeKind, from, to string) bool {
	for _, e := range edges {
		if e.Kind == kind && e.From == from && e.To == to {
			return true
		}
	}
	return false
}

func TestCeeSafeExtractor_Basics(t *testing.T) {
	src := `import geo.shapes;
import base;

public struct Point {
    x: f64;
    y: f64;

    public fn norm(this) -> f64 {
        return sqrt(this.x * this.x + this.y * this.y);
    }
}

enum Color {
    Red,
    Green,
}

public interface Shape {
    fn area(borrow this) -> f64;
    fn name(borrow this) -> String {
        return "shape";
    }
}

impl Shape for Point {
    fn area(borrow this) -> f64 {
        return 0.0;
    }
}

public async fn distance(a: Point, b: Point) -> f64 {
    let dx = a.x - b.x;
    return dx;
}

fn first<T: Into<Vector<U>>, U>(items: Slice<T>) -> T {
    return items[0];
}
`
	nodes, edges := ceeSafeNodes(t, src)

	assertCeeSafeNode(t, nodes, "geo.cee::Point", graph.KindType, "Point", 4, 11)
	assertCeeSafeNode(t, nodes, "geo.cee::Color", graph.KindType, "Color", 13, 16)
	assertCeeSafeNode(t, nodes, "geo.cee::Shape", graph.KindInterface, "Shape", 18, 23)

	assertCeeSafeNode(t, nodes, "geo.cee::distance", graph.KindFunction, "distance", 31, 34)
	generic := assertCeeSafeNode(t, nodes, "geo.cee::first", graph.KindFunction, "first", 36, 38)
	assert.Nil(t, generic.Meta)

	// A method in a type body and one in an `impl ... for ...` block are
	// KindMethod nodes named by the bare method, owned by the type.
	norm := assertCeeSafeNode(t, nodes, "geo.cee::Point.norm", graph.KindMethod, "norm", 8, 10)
	assert.Equal(t, "Point", norm.Meta["receiver"])
	implArea := assertCeeSafeNode(t, nodes, "geo.cee::Point.area", graph.KindMethod, "area", 26, 28)
	assert.Equal(t, "Point", implArea.Meta["receiver"])
	assert.True(t, hasCeeSafeEdge(edges, graph.EdgeMemberOf, "geo.cee::Point.norm", "geo.cee::Point"))
	assert.True(t, hasCeeSafeEdge(edges, graph.EdgeMemberOf, "geo.cee::Point.area", "geo.cee::Point"))

	// An interface method signature ending in `;` stays on its own line
	// instead of running into the next method.
	sig := assertCeeSafeNode(t, nodes, "geo.cee::Shape.area", graph.KindMethod, "area", 19, 19)
	assert.Equal(t, "Shape", sig.Meta["receiver"])
	assertCeeSafeNode(t, nodes, "geo.cee::Shape.name", graph.KindMethod, "name", 20, 22)
	assert.True(t, hasCeeSafeEdge(edges, graph.EdgeMemberOf, "geo.cee::Shape.area", "geo.cee::Shape"))

	for _, id := range []string{"geo.cee::Point", "geo.cee::distance", "geo.cee::Point.norm", "geo.cee::Shape.area"} {
		assert.True(t, hasCeeSafeEdge(edges, graph.EdgeDefines, "geo.cee", id), id)
	}

	assert.True(t, hasCeeSafeEdge(edges, graph.EdgeImports, "geo.cee", "unresolved::import::geo.shapes"))
	assert.True(t, hasCeeSafeEdge(edges, graph.EdgeImports, "geo.cee", "unresolved::import::base"))
	for _, e := range edges {
		if e.Kind == graph.EdgeImports && e.To == "unresolved::import::geo.shapes" {
			assert.Equal(t, 1, e.Line)
		}
	}
}

func TestCeeSafeExtractor_BodilessDeclarations(t *testing.T) {
	src := `extern "C" {
    fn puts(s: borrow u8) -> i32;
    fn memset(dst: borrow mut u8, value: i32, n: [u8; 4]) -> borrow mut u8;
    struct FILE;
}

fn twice(x: i32) -> i32 => x * 2;

fn after() {
    puts("x");
}
`
	nodes, _ := ceeSafeNodes(t, src)

	assertCeeSafeNode(t, nodes, "geo.cee::puts", graph.KindFunction, "puts", 2, 2)
	// The `;` inside `[u8; 4]` does not end the declaration early.
	assertCeeSafeNode(t, nodes, "geo.cee::memset", graph.KindFunction, "memset", 3, 3)
	assertCeeSafeNode(t, nodes, "geo.cee::FILE", graph.KindType, "FILE", 4, 4)
	assertCeeSafeNode(t, nodes, "geo.cee::twice", graph.KindFunction, "twice", 7, 7)
	assertCeeSafeNode(t, nodes, "geo.cee::after", graph.KindFunction, "after", 9, 11)
}

// Two impl blocks may give one type methods with the same name, one per
// interface. They stay separate nodes: the first keeps the plain ID and the
// second gets a line suffix.
func TestCeeSafeExtractor_SameMethodInTwoImpls(t *testing.T) {
	src := `struct Money {
    cents: i64;
}

impl Display for Money {
    fn fmt(borrow this) -> String {
        return "display";
    }
}

impl<T> Debug<T> for geo.Money<T> {
    fn fmt(borrow this) -> String {
        return "debug";
    }
}

impl Into<Remote> for Remote {
    fn into(this) -> Remote {
        return this;
    }
}
`
	nodes, edges := ceeSafeNodes(t, src)

	first := assertCeeSafeNode(t, nodes, "geo.cee::Money.fmt", graph.KindMethod, "fmt", 6, 8)
	second := assertCeeSafeNode(t, nodes, "geo.cee::Money.fmt_L12", graph.KindMethod, "fmt", 12, 14)
	assert.Equal(t, "Money", first.Meta["receiver"])
	assert.Equal(t, "Money", second.Meta["receiver"])
	assert.True(t, hasCeeSafeEdge(edges, graph.EdgeMemberOf, "geo.cee::Money.fmt_L12", "geo.cee::Money"))

	// A receiver type defined elsewhere gets no member_of edge.
	remote := assertCeeSafeNode(t, nodes, "geo.cee::Remote.into", graph.KindMethod, "into", 18, 20)
	assert.Equal(t, "Remote", remote.Meta["receiver"])
	for _, e := range edges {
		if e.Kind == graph.EdgeMemberOf {
			assert.NotEqual(t, "geo.cee::Remote.into", e.From)
		}
	}
}

func TestCeeSafeExtractor_EmptyInput(t *testing.T) {
	res, err := NewCeeSafeExtractor().Extract("e.cee", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
	assert.Empty(t, res.Edges)
}

// The item grammar allows `Attribute* Visibility?` before `impl`, and an
// inherent `impl Type { ... }` without `for`. Each form must scope its
// methods to the owner type.
func TestCeeSafeExtractor_ImplForms(t *testing.T) {
	src := `struct Point {
    x: f64;
}

@derive(Eq) impl Shape for Point {
    fn area(this) -> f64 {
        return 0.0;
    }
}

public impl Point {
    fn norm(this) -> f64 {
        return this.x;
    }
}

@inline
internal impl<T> Into<T> for Point {
    fn into(this) -> T {
        return this.x;
    }
}

impl Point {
    fn len(this) -> f64 => this.x;
}
`
	nodes, edges := ceeSafeNodes(t, src)
	for _, c := range []struct {
		name       string
		start, end int
	}{
		{"area", 6, 8},
		{"norm", 12, 14},
		{"into", 19, 21},
		{"len", 25, 25},
	} {
		id := "geo.cee::Point." + c.name
		n := assertCeeSafeNode(t, nodes, id, graph.KindMethod, c.name, c.start, c.end)
		assert.Equal(t, "Point", n.Meta["receiver"], id)
		assert.True(t, hasCeeSafeEdge(edges, graph.EdgeMemberOf, id, "geo.cee::Point"), id+" member_of")
		assert.NotContains(t, nodes, "geo.cee::"+c.name, "%s must not also be a free function", c.name)
	}
}

// Braces inside literals and comments must not end a block: before they
// were skipped, the `"}"` in render closed the impl, so area became a free
// function with no receiver.
func TestCeeSafeExtractor_BracesInLiteralsAndComments(t *testing.T) {
	src := `struct Point {
    x: f64;
}

impl Point {
    fn render(this) -> string {
        let close = "}";
        let open = c"{{";
        let ch = '}';
        let esc = "\"}\\";
        // a } in a line comment
        /* a } in a
           block comment { { */
        let raw = """
            }
            not the end: """ here }
            """;
        return close;
    }

    fn area(this) -> f64 {
        return this.x;
    }
}

fn free() {
}
`
	nodes, edges := ceeSafeNodes(t, src)
	assertCeeSafeNode(t, nodes, "geo.cee::Point", graph.KindType, "Point", 1, 3)
	for _, c := range []struct {
		name       string
		start, end int
	}{
		{"render", 6, 19},
		{"area", 21, 23},
	} {
		id := "geo.cee::Point." + c.name
		n := assertCeeSafeNode(t, nodes, id, graph.KindMethod, c.name, c.start, c.end)
		assert.Equal(t, "Point", n.Meta["receiver"], id)
		assert.True(t, hasCeeSafeEdge(edges, graph.EdgeMemberOf, id, "geo.cee::Point"), id+" member_of")
		assert.NotContains(t, nodes, "geo.cee::"+c.name, "%s must not also be a free function", c.name)
	}
	free := assertCeeSafeNode(t, nodes, "geo.cee::free", graph.KindFunction, "free", 26, 27)
	assert.Nil(t, free.Meta)
}

// Declarations inside comments and literals are not symbols: a retired
// function left in a block comment, or a code sample in a raw string, used
// to come out as real nodes and edges.
func TestCeeSafeExtractor_DeclarationsInTrivia(t *testing.T) {
	src := `/*
fn retired() {}
struct Ghost {}
impl Ghost for Point { fn haunt(this) {} }
import old.module;
*/
// fn commented() {}
struct Point {
    x: f64;
}

const SAMPLE: string = """
    import sample.lib;
    struct Fake {}
    impl Point {
        fn fake(this) {}
    }
    fn example() {}
    """;

fn real() {
    let s = "fn quoted() {}";
}
`
	nodes, edges := ceeSafeNodes(t, src)
	for _, id := range []string{
		"geo.cee::retired", "geo.cee::Ghost", "geo.cee::Point.haunt", "geo.cee::haunt",
		"geo.cee::commented", "geo.cee::Fake", "geo.cee::Point.fake", "geo.cee::fake",
		"geo.cee::example", "geo.cee::quoted",
	} {
		assert.NotContains(t, nodes, id)
	}
	for _, e := range edges {
		assert.NotEqual(t, graph.EdgeImports, e.Kind, "import edge to %s", e.To)
		assert.NotEqual(t, graph.EdgeMemberOf, e.Kind, "member_of edge from %s", e.From)
	}
	assertCeeSafeNode(t, nodes, "geo.cee::Point", graph.KindType, "Point", 8, 10)
	real := assertCeeSafeNode(t, nodes, "geo.cee::real", graph.KindFunction, "real", 21, 23)
	assert.Nil(t, real.Meta)
	assert.Len(t, nodes, 3, "file, Point and real only")
}

func BenchmarkCeeSafeExtractor_LargeFile(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&sb, "struct S%d {\n    x: i32;\n}\n\nimpl S%d {\n    fn get(this) -> i32 {\n        return this.x;\n    }\n}\n\n", i, i)
	}
	src := []byte(sb.String())
	e := NewCeeSafeExtractor()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Extract("big.cee", src); err != nil {
			b.Fatal(err)
		}
	}
}
