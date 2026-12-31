//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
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

// Retargeting a module also retargets calls into its descendant modules.
func TestRustMountSwitchRebindsDescendantCall(t *testing.T) {
	const lib = "app/src/lib.rs"
	const caller = "app/src/consumer.rs::call"
	withPath := func(dir string) string {
		return "#[path = \"" + dir + "/mod.rs\"]\nmod api;\nmod consumer;\n"
	}
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml":         rustMountParityManifest,
		lib:                      withPath("v1"),
		"app/src/v1/mod.rs":      "pub mod handlers;\n",
		"app/src/v1/handlers.rs": "pub fn list() {}\n",
		"app/src/v2/mod.rs":      "pub mod handlers;\n",
		"app/src/v2/handlers.rs": "pub fn list() {}\n",
		"app/src/consumer.rs":    "pub fn call() { crate::api::handlers::list(); }\n",
	})
	require.Equal(t, []string{"app/src/v1/handlers.rs::list"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("v2"))
	require.Equal(t, []string{"app/src/v2/handlers.rs::list"}, rustMountParityCalls(s.idx.graph, caller))
	fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("v1"))
	require.Equal(t, []string{"app/src/v1/handlers.rs::list"}, rustMountParityCalls(s.idx.graph, caller))
}

// A call through a use alias (`use crate::model as m; m::f()`) is
// revisited when the aliased module's mount changes.
func TestRustMountSwitchRebindsAliasedCall(t *testing.T) {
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
		"app/src/consumer.rs": "use crate::model as m;\npub fn call() { m::f(); }\n",
	})
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("b.rs"))
	require.Equal(t, []string{"app/src/b.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
	fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, withPath("a.rs"))
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
}

// Toggling rust_mount_blocked on a mount revisits bound calls in both
// directions: blocked leaves the call open, unblocked binds it again.
func TestRustMountBlockedToggleRebindsCall(t *testing.T) {
	const lib = "app/src/lib.rs"
	const caller = "app/src/consumer.rs::call"
	const plain = "mod model;\nmod consumer;\n"
	const blocked = "#[cfg_attr(feature = \"x\", path = \"w.rs\")]\nmod model;\nmod consumer;\n"
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml":      rustMountParityManifest,
		lib:                   plain,
		"app/src/model.rs":    "pub fn f() {}\n",
		"app/src/w.rs":        "pub fn f() {}\n",
		"app/src/consumer.rs": "pub fn call() { crate::model::f(); }\n",
	})
	require.Equal(t, []string{"app/src/model.rs::f"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, blocked)
	require.Equal(t, []string{"unresolved::f"}, rustMountParityCalls(s.idx.graph, caller),
		"a mount-blocked declaration leaves the call open, as a fresh index does")
	fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, plain)
	require.Equal(t, []string{"app/src/model.rs::f"}, rustMountParityCalls(s.idx.graph, caller))
}

// The reverse transitions: one mount becoming two competing mounts, and
// a mount being removed, both leave the consumer's call open.
func TestRustMountChangeToCompetingOrAbsentOpensCall(t *testing.T) {
	const lib = "app/src/lib.rs"
	const caller = "app/src/consumer.rs::call"
	single := "#[path = \"a.rs\"]\nmod model;\nmod consumer;\n"
	competing := "#[cfg(unix)]\n#[path = \"a.rs\"]\nmod model;\n#[cfg(not(unix))]\n#[path = \"b.rs\"]\nmod model;\nmod consumer;\n"
	s := newRustMountSaveParity(t, map[string]string{
		"app/Cargo.toml":      rustMountParityManifest,
		lib:                   single,
		"app/src/a.rs":        "pub fn f() {}\n",
		"app/src/b.rs":        "pub fn f() {}\n",
		"app/src/consumer.rs": "pub fn call() { crate::model::f(); }\n",
	})
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, competing)
	require.Equal(t, []string{"unresolved::f"}, rustMountParityCalls(s.idx.graph, caller))
	fresh := newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, single)
	require.Equal(t, []string{"app/src/a.rs::f"}, rustMountParityCalls(s.idx.graph, caller))

	s.save(lib, "mod consumer;\n")
	require.Equal(t, []string{"unresolved::f"}, rustMountParityCalls(s.idx.graph, caller))
	fresh = newRustMountIndexer(t, t.TempDir(), s.files).graph
	require.Equal(t, rustMountParityCalls(fresh, caller), rustMountParityCalls(s.idx.graph, caller))
}

// The batch entry (IncrementalReindexRepo) rebinds the same call on a
// mount-only save, checked against a fresh batch index.
func TestRustMountSwitchBatchRebindsCall(t *testing.T) {
	files := map[string]string{
		"Cargo.toml":      rustMountParityManifest,
		"src/lib.rs":      "#[path = \"a.rs\"]\nmod model;\nmod consumer;\n",
		"src/a.rs":        "pub fn f() {}\n",
		"src/b.rs":        "pub fn f() {}\n",
		"src/consumer.rs": "pub fn call() { crate::model::f(); }\n",
	}
	build := func(root string) *MultiIndexer {
		t.Helper()
		cm := newTestConfigManager(t)
		cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
		reg := parser.NewRegistry()
		reg.Register(languages.NewRustExtractor())
		reg.Register(languages.NewTOMLExtractor())
		mi := NewMultiIndexer(openTestSqlite(t), reg, search.NewNull(), cm, zap.NewNop())
		_, err := mi.IndexAll()
		require.NoError(t, err)
		mi.ResetBatch()
		return mi
	}
	calls := func(g graph.Store) []string {
		var got []string
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e != nil && strings.HasSuffix(e.From, "consumer.rs::call") {
				got = append(got, strings.TrimPrefix(e.To, "repo/"))
			}
		}
		return got
	}
	root := t.TempDir()
	for rel, body := range files {
		writeWorkspaceFile(t, root, rel, body)
	}
	mi := build(root)
	require.Equal(t, []string{"src/a.rs::f"}, calls(mi.graph))

	save := func(body string) {
		t.Helper()
		writeWorkspaceFile(t, root, "src/lib.rs", body)
		files["src/lib.rs"] = body
		_, err := mi.IncrementalReindexRepo("repo", []string{filepath.Join(root, "src/lib.rs")})
		require.NoError(t, err)
	}
	save("#[path = \"b.rs\"]\nmod model;\nmod consumer;\n")
	require.Equal(t, []string{"src/b.rs::f"}, calls(mi.graph), "batch mount switch a->b must rebind the call")
	freshRoot := t.TempDir()
	for rel, body := range files {
		writeWorkspaceFile(t, freshRoot, rel, body)
	}
	require.Equal(t, calls(build(freshRoot).graph), calls(mi.graph))

	save("#[path = \"a.rs\"]\nmod model;\nmod consumer;\n")
	require.Equal(t, []string{"src/a.rs::f"}, calls(mi.graph))
}
