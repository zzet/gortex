package resolver

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestAppendUniqueResolverNodesReusesScratch(t *testing.T) {
	seen := make(map[string]struct{})
	first := &graph.Node{ID: "1", Name: "first"}
	second := &graph.Node{ID: "2"}
	duplicate := &graph.Node{ID: "1", Name: "duplicate"}
	third := &graph.Node{ID: "3"}

	got := appendUniqueResolverNodes(nil, []*graph.Node{nil, first, second, duplicate}, seen)
	require.Equal(t, []*graph.Node{first, second}, got)
	got = appendUniqueResolverNodes(got, []*graph.Node{duplicate, third, second}, seen)
	require.Equal(t, []*graph.Node{first, second, third}, got)
	require.Equal(t, got, appendUniqueResolverNodes(got, nil, seen))

	// Force the scratch path and prove it ignores candidates from the
	// preceding name, even when the backing hash table is reused.
	large := []*graph.Node{duplicate, third}
	for i := 4; i < 16; i++ {
		large = append(large, &graph.Node{ID: strconv.Itoa(i)})
	}
	require.Equal(t, large, appendUniqueResolverNodes(nil, large, seen))
	require.Equal(t, large, appendUniqueResolverNodes(nil, append(large, first, third), seen))
}

func BenchmarkAppendUniqueResolverNodes(b *testing.B) {
	for _, n := range []int{4, 64, 512} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			src := make([]*graph.Node, n)
			for i := range src {
				src[i] = &graph.Node{ID: strconv.Itoa(i)}
			}
			dst := make([]*graph.Node, n/2, n)
			copy(dst, src)
			seen := make(map[string]struct{})
			b.ReportAllocs()
			for b.Loop() {
				appendUniqueResolverNodes(dst, src, seen)
			}
		})
	}
}
