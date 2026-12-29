package tsitter_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ts "github.com/gortexhq/go-tree-sitter"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/golang"
	"github.com/zzet/gortex/internal/parser/tsitter/javascript"
	"github.com/zzet/gortex/internal/parser/tsitter/kotlin"
	"github.com/zzet/gortex/internal/parser/tsitter/python"
	"github.com/zzet/gortex/internal/parser/tsitter/ruby"
)

// TestDeepAndWideTreesAgreeWithTreeSitter compares every node reached through
// Child, NamedChild, ChildByFieldName, Parent and the sibling calls with what
// tree-sitter answers, on files of this repository and on sources with a node
// that has many children. Each is read as an ordinary and as a deep tree.
func TestDeepAndWideTreesAgreeWithTreeSitter(t *testing.T) {
	const many = 2 * tsitter.WideFrom
	file := func(path string) string {
		src, err := os.ReadFile(filepath.Join("../../..", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	for _, tc := range []struct {
		name, src string
		lang      *tsitter.Language
	}{
		{"tsitter.go", file("internal/parser/tsitter/tsitter.go"), golang.GetLanguage()},
		{"run_eval.py", file("eval/run_eval.py"), python.GetLanguage()},
		{"gortex.js", file("internal/agents/opencode/plugin/gortex.js"), javascript.GetLanguage()},
		{"go", "package p\nvar x = []int{" + strings.Repeat("1, /* c */ f(2),\n", many) + "}\n", golang.GetLanguage()},
		{"go broken", "package p\nvar x = " + strings.Repeat("a ? b : ", many) + "c\n", golang.GetLanguage()},
		{"javascript", "f(" + strings.Repeat("a, {b: 1}, ", many) + ");\nclass C { m(x) { return x.y } }\n", javascript.GetLanguage()},
		{"python", "x = [" + strings.Repeat("a, 'b', ", many) + "]\nif a:\n  pass\nelif b:\n  pass\n", python.GetLanguage()},
		{"ruby", "x = [" + strings.Repeat("a, :b, ", many) + "]\ndef f(a, b: 1)\n  a.b\nend\n", ruby.GetLanguage()},
		{"kotlin", "val x = listOf(" + strings.Repeat("a, \"b\", ", many) + ")\nclass C { fun f() = 1 }\n", kotlin.GetLanguage()},
	} {
		for _, deep := range []bool{false, true} {
			tree, err := parser.ParseFile([]byte(tc.src), tc.lang)
			if err != nil {
				t.Fatal(err)
			}
			if deep {
				tsitter.TreatAsDeep(tree)
			}
			root := tree.RootNode()
			widest := compareWithTreeSitter(t, tc.name, root)
			if generated := !strings.Contains(tc.name, "."); generated && widest < many {
				t.Errorf("%s: widest node has %d children, want at least %d", tc.name, widest, many)
			}
			if got, want := tsitter.ChildLists(root) > 0, deep || widest > tsitter.WideFrom; got != want {
				t.Errorf("%s: children read from a list = %v, want %v", tc.name, got, want)
			}
			tree.Close()
		}
	}
}

// compareWithTreeSitter checks n and everything below it and returns the
// largest number of children seen on one node.
func compareWithTreeSitter(t *testing.T, name string, n *tsitter.Node) int {
	t.Helper()
	inner := n.Inner()
	widest := int(inner.ChildCount())
	for i := 0; i <= int(inner.NamedChildCount()); i++ {
		want, got := inner.NamedChild(uint(i)), n.NamedChild(i)
		if (want == nil) != (got == nil) || want != nil && !want.Equals(*got.Inner()) {
			t.Fatalf("%s: NamedChild(%d) of %s differs", name, i, n.Type())
		}
	}
	for i := 0; i <= int(inner.ChildCount()); i++ {
		want, got := inner.Child(uint(i)), n.Child(i)
		if (want == nil) != (got == nil) || want != nil && !want.Equals(*got.Inner()) {
			t.Fatalf("%s: Child(%d) of %s differs", name, i, n.Type())
		}
		if got == nil {
			continue
		}
		// A wrapper made for a capture does not know its parent and asks.
		if p := n.WrapVal(*got.Inner()).Parent(); !p.Equal(n) {
			t.Fatalf("%s: Parent of child %d of %s differs", name, i, n.Type())
		}
		for _, s := range []struct {
			want *ts.Node
			got  *tsitter.Node
		}{
			{got.Inner().NextSibling(), got.NextSibling()},
			{got.Inner().PrevSibling(), got.PrevSibling()},
			{got.Inner().NextNamedSibling(), got.NextNamedSibling()},
			{got.Inner().PrevNamedSibling(), got.PrevNamedSibling()},
		} {
			if (s.want == nil) != (s.got == nil) || s.want != nil && !s.want.Equals(*s.got.Inner()) {
				t.Fatalf("%s: a sibling of child %d of %s differs", name, i, n.Type())
			}
		}
		if field := n.FieldNameForChild(i); field != "" {
			want, got := inner.ChildByFieldName(field), n.ChildByFieldName(field)
			if want == nil || got == nil || !want.Equals(*got.Inner()) {
				t.Fatalf("%s: field %s of %s differs", name, field, n.Type())
			}
		}
		widest = max(widest, compareWithTreeSitter(t, name, got))
	}
	return widest
}
