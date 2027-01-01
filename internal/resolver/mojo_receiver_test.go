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

// The target of a call on a nested expression has no type to go by. A function
// of that name inside another function elsewhere must not make it ambiguous.
func TestResolveMojoCallIgnoresLocalFunctionElsewhere(t *testing.T) {
	files := map[string]string{
		"std/collections/deque.mojo": `struct Deque[ElementType: Movable]:
    def peekleft(
        self,
    ) raises -> Self.ElementType where conforms_to(Self.ElementType, Copyable):
        return (self._data.unsafe_offset(self._head))[].copy()
`,
		"std/memory/memory.mojo": `def memcpy(n: Int):
    def copy[width: Int](offset: Int):
        store(offset)

    copy(n)
`,
		"std/memory/pointer.mojo": `struct Pointer[T: AnyType]:
    def unsafe_offset(self, offset: Int) -> Self:
        return self
`,
		"std/traits/copyable.mojo": `trait Copyable(Movable):
    def copy(self) -> Self:
        return self
`,
	}
	g := graph.New()
	for path, src := range files {
		res, err := languages.NewMojoExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		g.AddBatch(res.Nodes, res.Edges)
	}
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()

	targets := func(caller string) (got []string) {
		for _, e := range g.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls {
				got = append(got, e.To)
			}
		}
		return got
	}
	assert.ElementsMatch(t, []string{"unresolved::conforms_to", "std/traits/copyable.mojo::copy", "std/memory/pointer.mojo::unsafe_offset"},
		targets("std/collections/deque.mojo::peekleft"))
	assert.Contains(t, targets("std/memory/memory.mojo::memcpy"), "std/memory/memory.mojo::copy")
}
