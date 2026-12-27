package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The resolver merges the types of two files by the identity stamped on them,
// so two declarations carry the same one exactly when C# reads them as parts
// of one type.
func TestCSharpEnclosingType(t *testing.T) {
	res, err := NewCSharpExtractor().Extract("A.cs", []byte("namespace App { class Outer<T> { struct Mid { enum Leaf { X } } } }"))
	require.NoError(t, err)
	got := map[string]any{}
	for _, n := range res.Nodes {
		if n.Kind == graph.KindType {
			got[n.Name] = n.Meta[graph.MetaEnclosingType]
		}
	}
	assert.Equal(t, map[string]any{"Outer": nil, "Mid": "Outer", "Leaf": "Mid"}, got)
}

func TestCSharpPartialIdentity(t *testing.T) {
	const partial = "namespace App { public partial class Foo { } }"
	const nested = "namespace App { public partial class Outer { partial class Foo { } } }"
	for _, tc := range []struct {
		name, a, b string
		same       bool
	}{
		{"class", partial, partial, true},
		{"struct", "partial struct Foo { }", "partial struct Foo { }", true},
		{"record", "partial record Foo { }", "partial record Foo { }", true},
		{"record struct", "partial record struct Foo { }", "partial record struct Foo { }", true},
		{"file-scoped and block namespace", "namespace App;\npartial class Foo { }", partial, true},
		{"dotted and nested namespaces", "namespace A.B { partial class Foo { } }", "namespace A { namespace B { partial class Foo { } } }", true},
		{"namespace spelled verbatim", "namespace @App { partial class Foo { } }", partial, true},
		{"nested in a partial type", nested, nested, true},
		{"renamed type parameter", "partial class Foo<T> { }", "partial class Foo<TItem> { }", true},

		{"not partial", "class Foo { }", "class Foo { }", false},
		{"one part not partial", "class Foo { }", "partial class Foo { }", false},
		{"other namespace", partial, "namespace Lib { partial class Foo { } }", false},
		{"global namespace", partial, "partial class Foo { }", false},
		{"other type parameters", "partial class Foo { }", "partial class Foo<T> { }", false},
		{"other enclosing type", nested, "namespace App { public partial class Other { partial class Foo { } } }", false},
		{"nested and top level", nested, partial, false},
		{"enclosing type with other type parameters", nested, "namespace App { public partial class Outer<T> { partial class Foo { } } }", false},
		{"enclosing type not partial", "class Outer { partial class Foo { } }", "class Outer { partial class Foo { } }", false},
		{"file-local", "file partial class Foo { }", "file partial class Foo { }", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := func(file, src string) any {
				res, err := NewCSharpExtractor().Extract(file, []byte(src))
				require.NoError(t, err)
				for _, n := range res.Nodes {
					if n.ID == file+"::Foo" {
						return n.Meta[graph.MetaPartialIdentity]
					}
				}
				t.Fatalf("%s has no type Foo", file)
				return nil
			}
			a, b := identity("A.cs", tc.a), identity("B.cs", tc.b)
			assert.Equal(t, tc.same, a != nil && a == b, "A.cs: %v, B.cs: %v", a, b)
		})
	}
}
