package tsitter

import (
	"context"
	"fmt"
	"strings"
	"testing"

	ts "github.com/gortexhq/go-tree-sitter"
	golang "github.com/tree-sitter/tree-sitter-go/bindings/go"
	scala "github.com/tree-sitter/tree-sitter-scala/bindings/go"
)

// The Scala scanner looks past the line it is on, which makes the lexer jump
// back and read again. The bytes handed over must stay in proportion to the
// source, not grow with its square.
func TestParseReadsStayProportionalToTheSource(t *testing.T) {
	src := []byte("object A {\n" + strings.Repeat("  def f(x: Int): Int =\n    x + 1\n\n", 2000) + "}\n")

	p := NewParser()
	defer p.Close()
	p.SetLanguage(NewLanguage(scala.Language()))

	read, copied := sourceReader(src), 0
	tree := p.inner.ParseWithOptions(func(offset int, at ts.Point) []byte {
		chunk := read(offset, at)
		copied += len(chunk)
		return chunk
	}, nil, nil)
	if tree == nil {
		t.Fatal("no tree")
	}
	defer tree.Close()

	// Handing over the rest of the source on every read copies about a
	// thousand times its length here.
	if limit := 250 * len(src); copied > limit {
		t.Fatalf("parser was handed %d bytes for %d bytes of source, want at most %d", copied, len(src), limit)
	}
}

// Reading in pieces must build the tree that one read of the whole source
// builds, also where a piece ends inside a character or at invalid UTF-8.
func TestParseInPiecesBuildsTheSameTree(t *testing.T) {
	long := strings.Repeat("€é𝔸", 2*maxReadBytes/9+1)
	bad := strings.Repeat("\x80\xff\xc3\xe2\x82 ", 2*maxReadBytes/6+1)
	for name, body := range map[string]string{"multi-byte": long, "invalid UTF-8": bad} {
		// Each shift moves the end of the first piece to another byte of a character.
		for shift := range 9 {
			src := []byte("package p\n\n// " + strings.Repeat("x", shift) + body +
				"\nvar s = \"" + body + "\"\n\nfunc f() { _ = s }\n")

			want := goTree(t, src, func(offset int, _ ts.Point) []byte {
				if offset >= len(src) {
					return nil
				}
				return src[offset:]
			})
			if got := goTree(t, src, sourceReader(src)); got != want {
				t.Fatalf("%s, shift %d: reading in pieces built another tree", name, shift)
			}

			p := NewParser()
			p.SetLanguage(NewLanguage(golang.Language()))
			tree, err := p.ParseCtx(context.Background(), nil, src)
			if err != nil {
				t.Fatal(err)
			}
			got := dumpTree(tree.inner.RootNode())
			tree.Close()
			p.Close()
			if got != want {
				t.Fatalf("%s, shift %d: ParseCtx built another tree", name, shift)
			}
		}
	}
}

func goTree(t *testing.T, src []byte, read func(int, ts.Point) []byte) string {
	t.Helper()
	p := NewParser()
	defer p.Close()
	p.SetLanguage(NewLanguage(golang.Language()))
	tree := p.inner.ParseWithOptions(read, nil, nil)
	if tree == nil {
		t.Fatalf("no tree for %d bytes", len(src))
	}
	defer tree.Close()
	return dumpTree(tree.RootNode())
}

// dumpTree writes every node with its kind, byte range, positions and flags.
func dumpTree(root *ts.Node) string {
	var b strings.Builder
	var walk func(n *ts.Node)
	walk = func(n *ts.Node) {
		fmt.Fprintf(&b, "(%s %d-%d %v-%v %t %t", n.Kind(), n.StartByte(), n.EndByte(),
			n.StartPosition(), n.EndPosition(), n.IsError(), n.IsMissing())
		for i := range n.ChildCount() {
			walk(n.Child(i))
		}
		b.WriteByte(')')
	}
	walk(root)
	return b.String()
}
