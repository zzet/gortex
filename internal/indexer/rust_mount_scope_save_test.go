//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRustMountSwitchRebindsCall(t *testing.T) {
	const lib = "app/src/lib.rs"
	const caller = "app/src/consumer.rs::call"
	withPath := func(file string) string {
		return "#[path = \"" + file + "\"]\nmod model;\nmod consumer;\n"
	}
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml":      rustMountParityManifest,
		lib:                   withPath("a.rs"),
		"app/src/a.rs":        "pub fn f() {}\n",
		"app/src/b.rs":        "pub fn f() {}\n",
		"app/src/consumer.rs": "pub fn call() { crate::model::f(); }\n",
	})
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("b.rs"))
	require.Equal(t, []string{"app/src/b.rs::f"}, rustMountParityCalls(s.idx.graph, caller),
		"mount switch a->b must rebind the call")
	fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("a.rs"))
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
}

// A mount change can make a path resolvable without any declaration in
// the target files changing: competing branches collapsing to one, a
// module declaration appearing, or a #[path] corrected to an existing
// file. The unchanged consumer's open links
// bind in each case.
func TestRustMountPendingBindsAfterChange(t *testing.T) {
	const lib = "app/src/lib.rs"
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
				"app/src/a.rs":        "pub fn f() {}\n",
				"app/src/b.rs":        "pub fn f() {}\n",
				"app/src/consumer.rs": "pub fn call() { crate::model::f(); }\n",
			})
			require.Equal(t, []string{"unresolved::f"}, rustMountParityCalls(s.idx.graph, caller), "call starts open")

			s.save(lib, tc.after)
			require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
			fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
			require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))
		})
	}
}
