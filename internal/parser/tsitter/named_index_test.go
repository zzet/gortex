package tsitter_test

import (
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

const namedIndexSource = `use a::{b, c as d};
#[derive(Debug)]
struct S<T> { x: Vec<Option<T>>, y: (u8, &'static str) }
impl<T> S<T> {
	fn f(&self) -> u8 { self.g(|z| { z.a().b().c().d()[0] + 1 }).h::<u8>()?; match self { S { x, .. } if x.len() > 0 => 1, _ => m!(a, { b }) } }
}
fn broken( { let x = ; }
`

func parseRust(t *testing.T, src string) *tsitter.Node {
	t.Helper()
	tree, err := parser.ParseFile([]byte(src), rust.GetLanguage())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tree.Close)
	return tree.RootNode()
}

// step is what a walk saw of a node.
type step struct {
	id, parent uintptr
	kind       string
	start      tsitter.Point
	named      int
}

func steps(root *tsitter.Node, skip string) []step {
	var out []step
	root.WalkNamed(func(n *tsitter.Node) bool {
		s := step{id: n.Id(), kind: n.Type(), start: n.StartPoint()}
		if p := n.Parent(); p != nil {
			s.parent = p.Id()
		}
		for range n.NamedChildren() {
			s.named++
		}
		out = append(out, s)
		return s.kind != skip
	})
	return out
}

// native is the same walk with tree-sitter's own functions only.
func native(root *tsitter.Node, skip string) []step {
	var out []step
	var walk func(n *tsitter.Node)
	walk = func(n *tsitter.Node) {
		in := n.Inner()
		start := in.StartPosition()
		s := step{id: in.Id(), kind: in.Kind(), start: tsitter.Point{Row: uint32(start.Row), Column: uint32(start.Column)}, named: int(in.NamedChildCount())}
		if p := in.Parent(); p != nil {
			s.parent = p.Id()
		}
		if n.StartByte() != uint32(in.StartByte()) {
			panic("start byte")
		}
		out = append(out, s)
		if s.kind == skip {
			return
		}
		for i := range s.named {
			walk(n.NamedChild(i))
		}
	}
	walk(root)
	return out
}

func TestNamedIndexAnswersLikeTheTree(t *testing.T) {
	sources := map[string]string{"small": namedIndexSource, "empty": "", "comment": "// a\n"}
	// Large enough for several blocks and nested deeply.
	big := "fn main() { let x = a"
	for range 400 {
		big += ".b(|c| c + 1)"
	}
	sources["deep"] = big + "; }\n"
	for name, src := range sources {
		t.Run(name, func(t *testing.T) {
			for _, skip := range []string{"", "closure_expression", "parameters"} {
				root := parseRust(t, src)
				want := native(root, skip)
				if got := steps(root, skip); !slices.Equal(got, want) {
					t.Fatalf("without an index, skipping %q: %d steps, want %d", skip, len(got), len(want))
				}
				root.IndexNamed()
				if got := steps(root, skip); !slices.Equal(got, want) {
					t.Fatalf("with an index, skipping %q: %d steps, want %d", skip, len(got), len(want))
				}
			}
		})
	}
}

// A node that a query found has no link to its parent, but the index knows it.
// An unnamed node is not in the index and still has its parent.
func TestNamedIndexFindsNodesReachedOtherwise(t *testing.T) {
	root := parseRust(t, namedIndexSource)
	root.IndexNamed()
	for _, want := range native(root, "") {
		var found *tsitter.Node
		root.WalkNamed(func(n *tsitter.Node) bool {
			if n.Id() == want.id {
				found = root.WrapVal(*n.Inner())
			}
			return found == nil
		})
		var parent uintptr
		if p := found.Parent(); p != nil {
			parent = p.Id()
		}
		if parent != want.parent {
			t.Fatalf("%s at %v: parent %x, want %x", want.kind, want.start, parent, want.parent)
		}
		var below []step
		if below = steps(found, ""); !slices.Equal(below, native(found, "")) {
			t.Fatalf("%s at %v: walk below it differs", want.kind, want.start)
		}
		for i := range int(found.ChildCount()) {
			c := root.WrapVal(*found.Child(i).Inner())
			if p := c.Parent(); p == nil || p.Id() != found.Id() {
				t.Fatalf("child %d (%s) of %s at %v has another parent", i, c.Type(), want.kind, want.start)
			}
		}
	}
}

func TestNamedIndexEndsWithTheScopeItWasMadeIn(t *testing.T) {
	root := parseRust(t, namedIndexSource)
	want := native(root, "")
	root.WithScratch(func() {
		root.IndexNamed()
		if got := steps(root, ""); !slices.Equal(got, want) {
			t.Fatal("the index differs from the tree")
		}
	})
	if got := steps(root, ""); !slices.Equal(got, want) {
		t.Fatal("the walk after the scope differs from the tree")
	}
	root.IndexNamed()
	root.WithScratch(func() { steps(root, "") })
	if got := steps(root, ""); !slices.Equal(got, want) {
		t.Fatal("a later scope damaged the index")
	}
}
