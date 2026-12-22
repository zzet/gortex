package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustVariantUsesSkipUnsupportedHeads(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/inner.rs", []byte(`enum Payload { Present { x: u8 } }
impl Payload {
    fn value() -> Self { Self::Present { x: 1 } }
}
fn sibling() { let _ = super::Payload::Present { x: 1 }; }
fn exact() { let _ = self::Payload::Present { x: 1 }; }`))
	require.NoError(t, err)
	var refs []string
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeReferences && strings.Contains(edge.To, "rust_variant::") {
			require.Equal(t, "src/inner.rs::exact", edge.From)
			refs = append(refs, edge.To)
		}
	}
	require.ElementsMatch(t, []string{"unresolved::rust_variant::self::Payload::Present", "unresolved::rust_variant::self::Payload::Present.x"}, refs)
}

func BenchmarkRustVariantUsesInLargeTestModule(b *testing.B) {
	for _, size := range []int{1000, 4000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var module strings.Builder
			module.WriteString("enum Payload { Present { a: u8, b: u8, c: u8 } }\nmod tests { use super::Payload;\n")
			for i := range size {
				fmt.Fprintf(&module, "#[test] fn check_%d() { let _ = Payload::Present { a: 1, b: 2, c: 3 }; }\n", i)
			}
			module.WriteString("}\n")
			src := []byte(module.String())
			extractor := NewRustExtractor()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_, err := extractor.Extract("src/lib.rs", src)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
