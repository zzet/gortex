//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReuseRejectsRustCallAfterImportChange(t *testing.T) {
	old := &graph.Edge{From: "app/src/lib.rs::run", To: "b/src/lib.rs::parse", Kind: graph.EdgeCalls, CrossRepo: true,
		Meta: map[string]any{"rust_bare_call": true}}
	target := &graph.Node{ID: old.To, Name: "parse", Kind: graph.KindFunction}
	reuse := map[reuseKey]*reuseVal{}
	recordReuseEdge(reuse, old, target, false)
	fresh := &graph.Edge{From: old.From, To: "unresolved::parse", Kind: graph.EdgeCalls, Meta: old.Meta}
	require.Nil(t, lookupReuseVal(reuse, fresh), "changing use b::parse to use c::parse must consult the new import")
}

func TestReuseRejectsRustSelectorChangedToBareCall(t *testing.T) {
	old := &graph.Edge{From: "repo/tests/fixture.rs::run", To: "repo/src/lib.rs::Book.procedure", Kind: graph.EdgeCalls}
	target := &graph.Node{ID: old.To, Name: "procedure", Kind: graph.KindMethod}
	reuse := map[reuseKey]*reuseVal{}
	recordReuseEdge(reuse, old, target, false)
	fresh := &graph.Edge{From: old.From, To: "unresolved::*.procedure", Kind: graph.EdgeCalls}
	require.NotNil(t, lookupReuseVal(reuse, fresh))
	fresh.To = "unresolved::procedure"
	fresh.Meta = map[string]any{"rust_bare_call": true}
	require.Nil(t, lookupReuseVal(reuse, fresh), "removing the receiver must not carry Book.procedure into procedure()")
}

func TestReuseRejectsRemovedRustParentGlob(t *testing.T) {
	old := &graph.Edge{From: "repo/src/tests/mod.rs::exercise", To: "repo/src/lib.rs::recover", Kind: graph.EdgeCalls,
		Meta: map[string]any{"rust_bare_call": true, "rust_parent_glob": true}}
	target := &graph.Node{ID: old.To, Name: "recover", Kind: graph.KindFunction}
	reuse := map[reuseKey]*reuseVal{}
	recordReuseEdge(reuse, old, target, false)
	fresh := &graph.Edge{From: old.From, To: "unresolved::recover", Kind: graph.EdgeCalls, Meta: old.Meta}
	require.NotNil(t, lookupReuseVal(reuse, fresh))
	fresh.Meta = map[string]any{"rust_bare_call": true}
	require.Nil(t, lookupReuseVal(reuse, fresh), "removing the parent glob invalidates the previous target")
}
