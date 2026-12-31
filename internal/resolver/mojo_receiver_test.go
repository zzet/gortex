package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A call names the type its method belongs to. The type is imported, and a
// second type next to the caller has a method with the same name.
func TestResolveMojoCallByReceiver(t *testing.T) {
	files := map[string]string{
		"std/utils/numerics.mojo": `struct FPUtils[dtype: DType]:
    @staticmethod
    fn exponent_width() -> Int:
        return 8
`,
		"std/builtin/dtype.mojo": `struct DType:
    @staticmethod
    fn exponent_width[dtype: DType]() -> Int:
        return 5
`,
		"std/builtin/simd.mojo": `from std.utils.numerics import FPUtils

fn imported(x: SIMD):
    use(FPUtils[x.dtype].exponent_width())

fn sibling(x: SIMD):
    use(DType.exponent_width[x.dtype]())
    use(DType.exponent_width())

fn unknown(x: SIMD):
    use(x.exponent_width())
`,
	}
	g := graph.New()
	for path, src := range files {
		res, err := languages.NewMojoExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		g.AddBatch(res.Nodes, res.Edges)
	}
	New(g).ResolveAll()

	target := func(caller string) string {
		for _, e := range g.GetOutEdges("std/builtin/simd.mojo::" + caller) {
			if e.Kind == graph.EdgeCalls && graph.UnresolvedName(e.To) != "use" {
				return e.To
			}
		}
		return ""
	}
	assert.Equal(t, "std/utils/numerics.mojo::exponent_width", target("imported"))
	assert.Equal(t, "std/builtin/dtype.mojo::exponent_width", target("sibling"))
	// A value names no type, so the choice is the same as without a receiver.
	assert.Equal(t, "std/builtin/dtype.mojo::exponent_width", target("unknown"))
}
