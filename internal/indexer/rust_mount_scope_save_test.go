//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func rustMountScopeTypedTargets(t *testing.T, g graph.Store, from string) []string {
	t.Helper()
	var got []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeTypedAs && !graph.IsUnresolvedTarget(e.To) {
			got = append(got, e.To)
		}
	}
	slices.Sort(got)
	return got
}

func (s *rustMountSaveParity) checkTypedParity(from string) {
	s.t.Helper()
	fresh := newRustMountIndexer(s.t, s.t.TempDir(), s.files).graph
	require.Equal(s.t,
		rustMountScopeTypedTargets(s.t, fresh, from),
		rustMountScopeTypedTargets(s.t, s.idx.graph, from),
		"typed targets for %s must match a fresh index", from)
}

// Switching only the #[path] mount in lib.rs retargets the qualified type
// link of an unchanged consumer file, in both directions. Saves go through
// the standalone IndexFile path (the harness's idx), not a batch reindex.
func TestRustMountSwitchRebindsConsumerTypeLink(t *testing.T) {
	const lib = "app/src/lib.rs"
	const field = "app/src/consumer.rs::Holder.row"
	withPath := func(file string) string {
		return "#[path = \"" + file + "\"]\nmod model;\nmod consumer;\n"
	}
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml":      rustMountParityManifest,
		lib:                   withPath("a.rs"),
		"app/src/a.rs":        "pub struct Row;\n",
		"app/src/b.rs":        "pub struct Row;\n",
		"app/src/consumer.rs": "pub struct Holder {\n    pub row: crate::model::Row,\n}\n",
	})
	require.Equal(t, []string{"app/src/a.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field))

	s.save(lib, withPath("b.rs"))
	require.Equal(t, []string{"app/src/b.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field),
		"mount switch a->b must rebind the unchanged consumer")
	s.checkTypedParity(field)

	s.save(lib, withPath("a.rs"))
	require.Equal(t, []string{"app/src/a.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field),
		"reverting the mount must rebind back to a")
	s.checkTypedParity(field)
}

// Moving a struct between inline modules that each declare their own Row
// retargets its self::Row field in both directions, even though the field
// ID and written qualifier do not change.
func TestRustInlineScopeMoveRebindsSelfField(t *testing.T) {
	const lib = "app/src/lib.rs"
	const field = "app/src/lib.rs::Holder.row"
	inA := `
mod a {
    pub struct Row;
    pub struct Holder { pub row: self::Row }
}
mod b {
    pub struct Row;
}
`
	inB := `
mod a {
    pub struct Row;
}
mod b {
    pub struct Row;
    pub struct Holder { pub row: self::Row }
}
`
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml": rustMountParityManifest,
		lib:              inA,
	})
	scopeOf := func() string {
		targets := rustMountScopeTypedTargets(t, s.idx.graph, field)
		require.Len(t, targets, 1, "targets %v", targets)
		node := s.idx.graph.GetNode(targets[0])
		require.NotNil(t, node, targets[0])
		scope, _ := node.Meta["scope_mod"].(string)
		return scope
	}
	require.Equal(t, "a", scopeOf())

	s.save(lib, inB)
	require.Equal(t, "b", scopeOf(), "moving Holder into b must rebind self::Row to b's Row")
	s.checkTypedParity(field)

	s.save(lib, inA)
	require.Equal(t, "a", scopeOf(), "moving Holder back into a must rebind to a's Row")
	s.checkTypedParity(field)
}
