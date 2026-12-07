package graph

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDependencyModuleProjectionFallbackPreservesOwnership(t *testing.T) {
	store := New()
	store.AddBatch([]*Node{
		{ID: "dep::example.org/lib", Kind: KindContract, RepoPrefix: "a"},
		{ID: "unrelated::contract", Kind: KindContract, RepoPrefix: "b"},
		{ID: "dep::wrong-kind", Kind: KindFunction, RepoPrefix: "a"},
	}, nil)
	var got []RepoNodeIdentity
	for n := range DependencyModuleIdentitiesSeq(store) {
		got = append(got, n)
	}
	require.Equal(t, []RepoNodeIdentity{{ID: "dep::example.org/lib", RepoPrefix: "a"}}, got)
	for range DependencyModuleIdentitiesSeq(nil) {
		t.Fatal("nil store must be empty")
	}
}
