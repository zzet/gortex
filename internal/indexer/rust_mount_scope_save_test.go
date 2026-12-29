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

func TestRustMountSwitchRebindsCall(t *testing.T) {
	const lib = "app/src/lib.rs"
	const field = "app/src/consumer.rs::Holder.row"
	const caller = "app/src/consumer.rs::call"
	withPath := func(file string) string {
		return "#[path = \"" + file + "\"]\nmod model;\nmod consumer;\n"
	}
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml":      rustMountParityManifest,
		lib:                   withPath("a.rs"),
		"app/src/a.rs":        "pub struct Row;\npub fn f() {}\n",
		"app/src/b.rs":        "pub struct Row;\npub fn f() {}\n",
		"app/src/consumer.rs": "pub struct Holder {\n    pub row: crate::model::Row,\n}\npub fn call() { crate::model::f(); }\n",
	})
	require.Equal(t, []string{"app/src/a.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field))
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("b.rs"))
	require.Equal(t, []string{"app/src/b.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field),
		"mount switch a->b must rebind the field type")
	require.Equal(t, []string{"app/src/b.rs::f"}, rustMountParityCalls(s.idx.graph, caller),
		"mount switch a->b must rebind the call")
	s.checkTypedParity(field)
	fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("a.rs"))
	require.Equal(t, []string{"app/src/a.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field))
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
	s.checkTypedParity(field)
}

// A mount change can make a path resolvable without any declaration in
// the target files changing: competing branches collapsing to one, a
// module declaration appearing, or a #[path] corrected to an existing
// file. The unchanged consumer's open links
// bind in each case.
func TestRustMountPendingBindsAfterChange(t *testing.T) {
	const lib = "app/src/lib.rs"
	const field = "app/src/consumer.rs::Holder.row"
	const caller = "app/src/consumer.rs::call"
	for _, tc := range []struct {
		name, before, after string
	}{
		{name: "competing mounts become one", before: "#[cfg(unix)]\n#[path = \"a.rs\"]\nmod model;\n#[cfg(not(unix))]\n#[path = \"b.rs\"]\nmod model;\nmod consumer;\n",
			after: "#[path = \"a.rs\"]\nmod model;\nmod consumer;\n"},
		{name: "module declaration added", before: "mod consumer;\n",
			after: "#[path = \"a.rs\"]\nmod model;\nmod consumer;\n"},
		{name: "path corrected to existing file", before: "#[path = \"missing.rs\"]\nmod model;\nmod consumer;\n",
			after: "#[path = \"a.rs\"]\nmod model;\nmod consumer;\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRustMountSaveParity(t, map[string]string{
				"app/Cargo.toml":      rustMountParityManifest,
				lib:                   tc.before,
				"app/src/a.rs":        "pub struct Row;\npub fn f() {}\n",
				"app/src/b.rs":        "pub struct Row;\npub fn f() {}\n",
				"app/src/consumer.rs": "pub struct Holder {\n    pub row: crate::model::Row,\n}\npub fn call() { crate::model::f(); }\n",
			})
			require.Empty(t, rustMountScopeTypedTargets(t, s.idx.graph, field), "field starts open")
			require.Equal(t, []string{"unresolved::f"}, rustMountParityCalls(s.idx.graph, caller), "call starts open")

			s.save(lib, tc.after)
			require.Equal(t, []string{"app/src/a.rs::Row"}, rustMountScopeTypedTargets(t, s.idx.graph, field))
			require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
			s.checkTypedParity(field)
			fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
			require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))
		})
	}
}
