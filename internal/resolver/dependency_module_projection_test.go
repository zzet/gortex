package resolver

import (
	"iter"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type dependencyProjectionStore struct {
	graph.Store
	calls int
	broad int
}

func (s *dependencyProjectionStore) RepoNodeIdentitiesSeq(_ []string, _ ...graph.NodeKind) iter.Seq[graph.RepoNodeIdentity] {
	s.broad++
	return func(func(graph.RepoNodeIdentity) bool) {}
}
func (s *dependencyProjectionStore) DependencyModuleIdentitiesSeq() iter.Seq[graph.RepoNodeIdentity] {
	s.calls++
	return func(yield func(graph.RepoNodeIdentity) bool) {
		for _, node := range []graph.RepoNodeIdentity{
			{ID: "dep::example.org/lib", RepoPrefix: "a"},
			{ID: "dep::example.org/lib/sub", RepoPrefix: "a"},
			{ID: "dep::other.org/lib", RepoPrefix: "b"},
			{ID: "dep::sibling::local", RepoPrefix: "a"},
		} {
			if !yield(node) {
				return
			}
		}
	}
}

func TestDependencyModuleResolverUsesBoundedProjection(t *testing.T) {
	for _, cross := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_repo", true: "cross_repo"}[cross], func(t *testing.T) {
			store := &dependencyProjectionStore{Store: graph.New()}
			var lookup func(string, string) string
			if cross {
				r := NewCrossRepo(store)
				r.buildDepModuleIndex()
				lookup = r.lookupDepModule
			} else {
				r := New(store)
				r.buildDepModuleIndex()
				lookup = r.lookupDepModule
			}
			require.Zero(t, store.broad, "a save must not enumerate unrelated contracts")
			require.Equal(t, 1, store.calls)
			require.Equal(t, "dep::example.org/lib/sub", lookup("a", "example.org/lib/sub/pkg"))
			require.Equal(t, "", lookup("b", "example.org/lib/sub/pkg"))
			require.Equal(t, "dep::other.org/lib", lookup("b", "other.org/lib/pkg"))
			require.Equal(t, "", lookup("a", "sibling::local/pkg"))
		})
	}
}
