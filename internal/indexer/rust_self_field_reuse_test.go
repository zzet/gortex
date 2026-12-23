//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReuseRejectsOldRustSelfFieldTarget(t *testing.T) {
	meta := map[string]any{"rust_recv_expr": "self.lifecycle"}
	old := &graph.Edge{From: "repo/src/lib.rs::Engine.recover", To: "repo/src/lib.rs::Engine.recover", Kind: graph.EdgeCalls, Meta: meta}
	target := &graph.Node{ID: old.To, Name: "recover", Kind: graph.KindMethod}
	reuse := map[reuseKey]*reuseVal{}
	recordReuseEdge(reuse, old, target, false)
	fresh := &graph.Edge{From: old.From, To: "unresolved::*.recover", Kind: graph.EdgeCalls, Meta: meta}
	require.NotNil(t, lookupReuseVal(reuse, fresh), "the old selector identity can carry the bad target")
	fresh.To = "unresolved::rust_self_field/self.lifecycle.recover"
	require.Nil(t, lookupReuseVal(reuse, fresh), "the field must be re-resolved by the Rust scope pass")
}
