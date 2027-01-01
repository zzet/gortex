//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

const cargoLockTestRegistry = "registry+https://github.com/rust-lang/crates.io-index"

// Measure just the incremental save. File creation, the initial index
// and validation of every changed binding stay outside the timer.
func BenchmarkCargoLockRefresh200Members(b *testing.B) {
	for _, deps := range []int{1, 20} {
		b.Run(fmt.Sprintf("deps=%d", deps), func(b *testing.B) {
			benchmarkCargoLockRefresh(b, deps)
		})
	}
}

func benchmarkCargoLockRefresh(b *testing.B, deps int) {
	const members = 200
	root := b.TempDir()
	write := func(rel, content string) {
		b.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(b, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(b, os.WriteFile(abs, []byte(content), 0o644))
	}
	var decls strings.Builder
	var names []string
	for i := range deps {
		name := fmt.Sprintf("dep%02d", i)
		names = append(names, name)
		fmt.Fprintf(&decls, "%s = '1'\n", name)
	}
	lockFor := func(version string) string {
		var sb, dependencies strings.Builder
		for _, name := range names {
			fmt.Fprintf(&dependencies, " '%s %s (%s)',\n", name, version, cargoLockTestRegistry)
		}
		sb.WriteString("version = 4\n")
		for i := range members {
			fmt.Fprintf(&sb, "\n[[package]]\nname = 'member-%03d'\nversion = '0.1.0'\ndependencies = [\n%s]\n", i, dependencies.String())
		}
		for _, name := range names {
			fmt.Fprintf(&sb, "\n[[package]]\nname = '%s'\nversion = '%s'\nsource = '%s'\n", name, version, cargoLockTestRegistry)
		}
		return sb.String()
	}
	write("ws/Cargo.toml", "[workspace]\nmembers = ['crates/*']\n")
	for i := range members {
		write(fmt.Sprintf("ws/crates/member-%03d/Cargo.toml", i),
			fmt.Sprintf("[package]\nname = 'member-%03d'\nversion = '0.1.0'\nedition = '2021'\n\n[dependencies]\n%s", i, decls.String()))
		write(fmt.Sprintf("ws/crates/member-%03d/src/lib.rs", i), "pub fn f() {}\n")
	}
	versions := []string{"1.0.200", "1.0.201"}
	locks := []string{lockFor(versions[0]), lockFor(versions[1])}
	write("ws/Cargo.lock", locks[0])

	cm, err := config.NewConfigManager(filepath.Join(b.TempDir(), "config.yaml"))
	require.NoError(b, err)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
	store, err := store_sqlite.Open(filepath.Join(b.TempDir(), "store.sqlite"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })
	reg := parser.NewRegistry()
	reg.Register(languages.NewRustExtractor())
	reg.Register(languages.NewTOMLExtractor())
	mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = mi.IndexAll()
	require.NoError(b, err)
	mi.ResetBatch()

	checkBinding := func(version string) {
		b.Helper()
		for _, name := range names {
			id := "repo/ws/Cargo.lock::package:" + name + "@" + version
			files := make(map[string]bool, members)
			for _, e := range mi.graph.GetInEdges(id) {
				if e.Kind == graph.EdgeReferences && strings.HasSuffix(e.From, "/Cargo.toml::"+name) {
					files[e.FilePath] = true
				}
			}
			require.Len(b, files, members, id)
		}
	}
	checkBinding(versions[0])
	changed := []string{filepath.Join(root, "ws", "Cargo.lock")}
	b.StopTimer()
	b.ResetTimer()
	for i := range b.N {
		next := (i + 1) % 2
		write("ws/Cargo.lock", locks[next])
		b.StartTimer()
		_, err := mi.IncrementalReindexRepo("repo", changed)
		b.StopTimer()
		require.NoError(b, err)
		checkBinding(versions[next])
	}
}

// setupCargoLinkIndexer indexes a one-package app workspace (serde,
// locked at 1.0.200) and returns the indexer and repo root.
func setupCargoLinkIndexer(t *testing.T) (*MultiIndexer, string) {
	t.Helper()
	root := t.TempDir()
	writeWorkspaceFile(t, root, "app/Cargo.toml", "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\nserde = \"1\"\n")
	writeWorkspaceFile(t, root, "app/Cargo.lock", cargoLockTestLock("app", "0.1.0", " \"serde 1.0.200 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.200"}))
	writeWorkspaceFile(t, root, "app/src/lib.rs", "pub fn app() {}\n")
	return buildCargoLinks(t, root), root
}

func buildCargoLinks(t *testing.T, root string) *MultiIndexer {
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

func cargoLinkedEntries(t *testing.T, g graph.Store, from string) []string {
	t.Helper()
	var out []string
	for _, e := range g.GetOutEdges(from) {
		if e != nil && e.Kind == graph.EdgeReferences && strings.Contains(e.To, "::package:") {
			out = append(out, e.To)
		}
	}
	slices.Sort(out)
	return out
}

// An unchanged manifest against an unchanged lock produces an empty
// delta: stored links that the lock still proves are neither
// removed nor rewritten.
func TestCargoLinkDeltaUnchangedEdgesFiltered(t *testing.T) {
	mi, _ := setupCargoLinkIndexer(t)
	idx := mi.GetIndexer("repo")
	require.NotNil(t, idx)
	require.Equal(t, []string{"repo/app/Cargo.lock::package:serde@1.0.200"},
		cargoLinkedEntries(t, mi.graph, "repo/app/Cargo.toml::serde"))

	cache := newCargoRefreshCache()
	src := cache.read(idx, "app/Cargo.toml")
	require.NotNil(t, src)
	member := cargoMemberInfo{rel: "app/Cargo.toml", src: src, parsed: cache.parsed(idx, "app/Cargo.toml", src)}
	pkgs := cache.lockPackages(idx, "app/Cargo.lock")
	require.NotEmpty(t, pkgs)
	entryIDs := modules.CargoLockEntryIDs(idx.prefixPath("app/Cargo.lock"), pkgs)
	removals, additions := idx.computeCargoLinkDelta(member, member.parsed,
		modules.NewCargoLockIndex(pkgs), entryIDs, idx.prefixPath("app/Cargo.lock")+"::package:", true)
	assert.Empty(t, removals, "unchanged stored links must not be scheduled for removal")
	assert.Empty(t, additions, "links the lock already proves must not be rewritten")
}

// Changing one locked version must not rewrite another live link, even
// when the anchor is shared by two dependency declarations.
func TestCargoLinkDeltaOnePackageChanged(t *testing.T) {
	edge := func(pkg string) *graph.Edge {
		return &graph.Edge{From: "app/Cargo.toml::[dependencies]", To: "app/Cargo.lock::package:" + pkg, Kind: graph.EdgeReferences}
	}
	old, next := edge("serde@1.0.200"), edge("serde@1.0.201")
	remove, add := filterUnchangedCargoEdges(
		[]*graph.Edge{edge("itoa@1.0.15"), old},
		[]*graph.Edge{next, edge("itoa@1.0.15"), edge("serde@1.0.201")},
	)
	require.Equal(t, []*graph.Edge{old}, remove)
	require.Equal(t, []*graph.Edge{next}, add)
}

func TestCargoLinkRefreshMemberStructuralGuard(t *testing.T) {
	root := t.TempDir()
	const member = "ws/crates/foo/Cargo.toml"
	const manifest = "[package]\nname = 'foo'\nversion = '0.1.0'\n[dependencies]\nserde = '1'\n"
	writeWorkspaceFile(t, root, "ws/Cargo.toml", "[workspace]\nmembers = ['crates/*']\n")
	writeWorkspaceFile(t, root, member, manifest)
	writeWorkspaceFile(t, root, "ws/crates/foo/src/lib.rs", "pub fn f() {}\n")
	writeWorkspaceFile(t, root, "ws/Cargo.lock", cargoLockTestLock("foo", "0.1.0", ` "serde"`, map[string]string{"serde": "1.0.200"}))
	mi := buildCargoLinks(t, root)
	idx := mi.GetIndexer("repo")
	const manifestPath = "repo/" + member
	const lockPath = "repo/ws/Cargo.lock"
	from := manifestPath + "::serde"
	want := []string{lockPath + "::package:serde@1.0.200"}
	require.Equal(t, want, cargoLinkedEntries(t, mi.graph, from))
	abs := filepath.Join(root, member)
	writeWorkspaceFile(t, root, member, manifest+"itoa = '1'\n")
	// Observe the outer window alone, not the structural commit or the
	// delta window. Neither of those covers the interval between them.
	seq, _ := idx.StructuralReplaceState()
	end := idx.beginCargoLinkRefresh([]string{abs})
	for _, file := range []string{manifestPath, lockPath} {
		_, open, _ := idx.StructuralReplaceOpenFor([]string{file})
		assert.True(t, open, file)
	}
	_, other, _ := idx.StructuralReplaceOpenFor([]string{"repo/other/Cargo.lock"})
	assert.False(t, other)
	end()
	for _, file := range []string{manifestPath, lockPath} {
		_, open, _ := idx.StructuralReplaceOpenFor([]string{file})
		require.False(t, open, file)
		require.True(t, idx.StructuralReplaceTouchedSince(seq, []string{file}), file)
	}
	_, err := mi.IncrementalReindexRepo("repo", []string{abs})
	require.NoError(t, err)
	require.Equal(t, want, cargoLinkedEntries(t, mi.graph, from))
}

// The require_fresh guard watches begin windows (not beginFiles):
// the pre-eviction capture window and the delta window must both
// name the affected manifests and the lock, so a fresh read can
// never observe the half-relinked state between lock eviction and
// the new links landing.
func TestCargoLinkRefreshStructuralGuard(t *testing.T) {
	mi, root := setupCargoLinkIndexer(t)
	idx := mi.GetIndexer("repo")
	require.NotNil(t, idx)
	manifestGP := "repo/app/Cargo.toml"
	lockGP := "repo/app/Cargo.lock"
	lockAbs := filepath.Join(root, "app", "Cargo.lock")

	seqBefore, _, _ := idx.StructuralReplaceOpenFor([]string{manifestGP})
	end := idx.beginCargoLinkRefresh([]string{lockAbs})
	_, openManifest, _ := idx.StructuralReplaceOpenFor([]string{manifestGP})
	assert.True(t, openManifest, "pre-eviction window names the previously linked manifest")
	_, openLock, _ := idx.StructuralReplaceOpenFor([]string{lockGP})
	assert.True(t, openLock, "pre-eviction window names the lock")
	end()
	_, openManifest, _ = idx.StructuralReplaceOpenFor([]string{manifestGP})
	assert.False(t, openManifest)
	assert.True(t, idx.StructuralReplaceTouchedSince(seqBefore, []string{manifestGP}))

	// Exercise the delta alone: a batch's pre-eviction window would
	// otherwise mask a missing window around the writes. With no change
	// the refresh must leave both files untouched.
	seqBefore, _ = idx.StructuralReplaceState()
	idx.refreshCargoLinksForTouched([]string{lockAbs})
	require.False(t, idx.StructuralReplaceTouchedSince(seqBefore, []string{manifestGP, lockGP}))
	idx.graph.RemoveEdge(manifestGP+"::serde", lockGP+"::package:serde@1.0.200", graph.EdgeReferences)
	require.Empty(t, cargoLinkedEntries(t, mi.graph, manifestGP+"::serde"))
	seqBefore, _ = idx.StructuralReplaceState()
	idx.refreshCargoLinksForTouched([]string{lockAbs})
	for _, file := range []string{manifestGP, lockGP} {
		require.True(t, idx.StructuralReplaceTouchedSince(seqBefore, []string{file}), file)
		_, open, _ := idx.StructuralReplaceOpenFor([]string{file})
		require.False(t, open, file)
	}
	require.Equal(t, []string{lockGP + "::package:serde@1.0.200"}, cargoLinkedEntries(t, mi.graph, manifestGP+"::serde"))

	writeWorkspaceFile(t, root, "app/Cargo.lock", cargoLockTestLock("app", "0.1.0", " \"serde 1.0.201 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.201"}))
	_, err := mi.IncrementalReindexRepo("repo", []string{lockAbs})
	require.NoError(t, err)
	assert.Equal(t, []string{lockGP + "::package:serde@1.0.201"},
		cargoLinkedEntries(t, mi.graph, "repo/app/Cargo.toml::serde"))

	// A comment-only manifest save still leaves the binding intact.
	manifestAbs := filepath.Join(root, "app", "Cargo.toml")
	orig, err := os.ReadFile(manifestAbs)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestAbs, append(orig, []byte("# note\n")...), 0o644))
	_, err = mi.IncrementalReindexRepo("repo", []string{manifestAbs})
	require.NoError(t, err)
	assert.Equal(t, []string{lockGP + "::package:serde@1.0.201"},
		cargoLinkedEntries(t, mi.graph, "repo/app/Cargo.toml::serde"))
}

func cargoLockTestLock(ownName, ownVersion, deps string, pkgs map[string]string) string {
	var b strings.Builder
	b.WriteString("version = 4\n\n[[package]]\nname = \"" + ownName + "\"\nversion = \"" + ownVersion + "\"\ndependencies = [\n")
	b.WriteString(deps)
	b.WriteString("\n]\n")
	names := make([]string, 0, len(pkgs))
	for name := range pkgs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		b.WriteString("\n[[package]]\nname = \"" + name + "\"\nversion = \"" + pkgs[name] + "\"\nsource = \"" + cargoLockTestRegistry + "\"\nchecksum = \"sha256:x\"\n")
	}
	return b.String()
}

// A lock-only change falls back from the chained builder. The direct
// generation must also replace the unchanged manifest's dependency link.
func TestDirtyChildCargoLockRebindsManifest(t *testing.T) {
	for _, member := range []string{".", "crates/app"} {
		t.Run(member, func(t *testing.T) {
			testDirtyCargoLock(t, member)
		})
	}
}

func testDirtyCargoLock(t *testing.T, member string) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "cargo-lock")
	store := builderOpenStore(t, "cargo-lock")
	builderGit(t, dir, "init", "--initial-branch=main")
	lock := func(version string) string {
		return cargoLockTestLock("app", "0.1.0", ` "serde"`, map[string]string{"serde": version})
	}
	manifest := cargoJoin(member, "Cargo.toml")
	tree := map[string]string{
		manifest:                        "[package]\nname = 'app'\nversion = '0.1.0'\n[dependencies]\nserde = '1'\n",
		"Cargo.lock":                    lock("1.0.200"),
		cargoJoin(member, "src/lib.rs"): "pub fn f() {}\n",
	}
	if member != "." {
		tree["Cargo.toml"] = "[workspace]\nmembers = ['crates/*']\n"
	}
	builderWriteTree(t, dir, tree)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-q", "-m", "base")
	builderIndex(t, store, dir)
	chains := newDirtyChainBuilder(t, builderNewBuilder(store), store, dir, true)
	require.NoError(t, os.WriteFile(filepath.Join(dir, member, "src", "lib.rs"), []byte("pub fn changed() {}\n"), 0o644))
	chains.build()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte(lock("1.0.201")), 0o644))
	_, report, chain := chains.build()
	require.Equal(t, dirtyChainFallbackDependencyManifestChanged, report.ChainFallbackReason)
	view := dirtyChainComposed(t, store, chain)
	var locked []string
	for _, e := range view.GetOutEdges(builderRepoPrefix + "/" + manifest + "::serde") {
		if e.Kind == graph.EdgeReferences {
			locked = append(locked, e.To)
		}
	}
	require.Equal(t, []string{builderRepoPrefix + "/Cargo.lock::package:serde@1.0.201"}, locked)
}

// app/ and other/ are independent nested workspaces locking the SAME
// serde version: their lock entries are file-owned, so neither
// workspace's edges can evict or shadow the other's. ws/ is a
// workspace root whose member inherits serde from
// [workspace.dependencies].
func TestCargoLockLinksFreshAndSaves(t *testing.T) {
	serdeDep := func(v string) string {
		return " \"serde " + v + " (" + cargoLockTestRegistry + ")\",\n \"tokio 1.40.0 (" + cargoLockTestRegistry + ")\""
	}
	manifest := func(name string, deps string) string {
		return "[package]\nname = \"" + name + "\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\n" + deps + "\n"
	}
	files := map[string]string{
		"app/Cargo.toml":   manifest("app", "serde = \"1.0\"\nmytokio = { package = \"tokio\", version = \"1\" }"),
		"app/Cargo.lock":   cargoLockTestLock("app", "0.1.0", serdeDep("1.0.219"), map[string]string{"serde": "1.0.219", "tokio": "1.40.0"}),
		"app/src/lib.rs":   "pub fn app() {}\n",
		"other/Cargo.toml": manifest("other", "serde = \"1.0\""),
		"other/Cargo.lock": cargoLockTestLock("other", "0.1.0", " \"serde 1.0.219 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.219"}),
		"other/src/lib.rs": "pub fn other() {}\n",
		"ws/Cargo.toml": `[workspace]
members = ["crates/app"]

[workspace.dependencies]
serde = "1.0"
`,
		"ws/Cargo.lock":            cargoLockTestLock("app", "0.1.0", " \"serde 1.0.180 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.180"}),
		"ws/crates/app/Cargo.toml": manifest("app", "serde = { workspace = true }"),
		"ws/crates/app/src/lib.rs": "pub fn wsapp() {}\n",
		// Orphan lock beside a claimed member: while the ws root
		// claims crates/app this lock must never be used for it.
		"ws/crates/app/Cargo.lock": cargoLockTestLock("app", "0.1.0", " \"serde 9.9.9 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "9.9.9"}),
		// Subtable + target-specific subtable declaration spellings.
		"sub/Cargo.toml": `[package]
name = "sub"
version = "0.1.0"
edition = "2021"

[dependencies.serde]
version = "1"

[target.'cfg(unix)'.dependencies]
itoa = "1"

[target.'cfg(unix)'.dependencies.tokio]
version = "1"
`,
		"sub/Cargo.lock": cargoLockTestLock("sub", "0.1.0", " \"serde 1.0.219 ("+cargoLockTestRegistry+")\",\n \"itoa 1.0.15 ("+cargoLockTestRegistry+")\",\n \"tokio 1.40.0 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.219", "itoa": "1.0.15", "tokio": "1.40.0"}),
		"sub/src/lib.rs": "pub fn sub() {}\n",
		// a/ is a virtual workspace claiming a/app via a bare "*"
		// glob; b/ is an unrelated independent workspace. Saving
		// manifests from both in one batch must never cross-apply.
		"a/Cargo.toml":     "[workspace]\nmembers = [\"*\"]\n",
		"a/app/Cargo.toml": manifest("app2", "serde = \"1\""),
		"a/Cargo.lock":     cargoLockTestLock("app2", "0.1.0", " \"serde 1.0.219 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.219"}),
		"a/app/src/lib.rs": "pub fn aapp() {}\n",
		"b/Cargo.toml":     manifest("bapp", "serde = \"1\""),
		"b/Cargo.lock":     cargoLockTestLock("bapp", "0.1.0", " \"serde 1.0.200 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.200"}),
		"b/src/lib.rs":     "pub fn bapp() {}\n",
		// [features] mentions serde before [dependencies] declares
		// it: the file-wide ::serde pair node belongs to [features],
		// so the anchor must be the [dependencies] table node.
		"feat/Cargo.toml": `[package]
name = "feat"
version = "0.1.0"
edition = "2021"

[features]
serde = ["dep:serde"]

[dependencies]
serde = "1.0"
`,
		"feat/Cargo.lock": cargoLockTestLock("feat", "0.1.0", " \"serde 1.0.219 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.219"}),
		"feat/src/lib.rs": "pub fn feat() {}\n",
		// Same key in [dependencies] and [build-dependencies]: the
		// file-wide pair belongs to the first block, so the build
		// declaration must anchor on its own block's table node.
		"kindws/Cargo.toml": `[package]
name = "kindws"
version = "0.1.0"
edition = "2021"

[dependencies]
serde = "1.0"

[build-dependencies]
serde = "1.0"
`,
		"kindws/Cargo.lock": cargoLockTestLock("kindws", "0.1.0", " \"serde 1.0.219 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.219"}),
		"kindws/src/lib.rs": "pub fn kindws() {}\n",
	}

	// LockEntryEdges are the manifest dependency-node -> lock-entry
	// references this pass owns, normalized for repo-prefix spelling.
	collect := func(g graph.Store) []string {
		norm := func(id string) string { return strings.TrimPrefix(id, "repo/") }
		var out []string
		for e := range g.EdgesByKind(graph.EdgeReferences) {
			if e == nil || !strings.Contains(e.To, "::package:") {
				continue
			}
			// Lock-internal references start at a lock entry; the
			// manifest links under test start in a Cargo.toml.
			if strings.Contains(e.From, "Cargo.lock::") {
				continue
			}
			out = append(out, norm(e.From)+" -> "+norm(e.To))
		}
		slices.Sort(out)
		return out
	}

	for _, entry := range []string{"batch", "file"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			tree := make(map[string]string, len(files))
			for rel, body := range files {
				tree[rel] = body
				writeWorkspaceFile(t, root, rel, body)
			}
			mi := buildCargoLinks(t, root)
			save := func(rel, body string) {
				t.Helper()
				writeWorkspaceFile(t, root, rel, body)
				tree[rel] = body
				abs := filepath.Join(root, filepath.FromSlash(rel))
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", []string{abs})
					require.NoError(t, err)
				} else {
					require.NoError(t, mi.GetIndexer("repo").IndexFile(abs))
				}
			}
			checkParity := func() {
				t.Helper()
				freshRoot := t.TempDir()
				for rel, body := range tree {
					writeWorkspaceFile(t, freshRoot, rel, body)
				}
				require.Equal(t, collect(buildCargoLinks(t, freshRoot).graph), collect(mi.graph))
			}

			joined := strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:serde@1.0.219")
			assert.Contains(t, joined, "app/Cargo.toml::mytokio -> app/Cargo.lock::package:tokio@1.40.0", "renamed dep links via its manifest key node")
			assert.Contains(t, joined, "other/Cargo.toml::serde -> other/Cargo.lock::package:serde@1.0.219", "same version, other workspace, its own entry")
			assert.Contains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:serde@1.0.180", "workspace-inherited dep links via the member's own lock entry")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.lock::package:", "the orphan member-local lock must not be used while the root claims the member")
			assert.Contains(t, joined, "sub/Cargo.toml::[dependencies.serde] -> sub/Cargo.lock::package:serde@1.0.219", "subtable declaration hangs from its subtable node")
			assert.Contains(t, joined, "sub/Cargo.toml::itoa -> sub/Cargo.lock::package:itoa@1.0.15")
			assert.Contains(t, joined, "dependencies.tokio] -> sub/Cargo.lock::package:tokio@1.40.0", "target-specific subtable declaration hangs from its target subtable node")
			assert.Contains(t, joined, "a/app/Cargo.toml::serde -> a/Cargo.lock::package:serde@1.0.219")
			assert.Contains(t, joined, "b/Cargo.toml::serde -> b/Cargo.lock::package:serde@1.0.200")
			assert.Contains(t, joined, "feat/Cargo.toml::[dependencies] -> feat/Cargo.lock::package:serde@1.0.219", "anchor is the dependency table, not the earlier [features] pair")
			assert.NotContains(t, joined, "feat/Cargo.toml::serde -> feat/Cargo.lock::package:")
			assert.Contains(t, joined, "kindws/Cargo.toml::serde -> kindws/Cargo.lock::package:serde@1.0.219", "normal declaration anchors on its pair")
			assert.Contains(t, joined, "kindws/Cargo.toml::[build-dependencies] -> kindws/Cargo.lock::package:serde@1.0.219", "build declaration anchors on the build table, not the normal pair")
			checkParity()

			// Lockfile-only save: manifests unchanged, serde bumps
			// in app's lock only.
			save("app/Cargo.lock", cargoLockTestLock("app", "0.1.0", serdeDep("1.0.220"), map[string]string{"serde": "1.0.220", "tokio": "1.40.0"}))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:serde@1.0.220")
			assert.NotContains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:serde@1.0.219")
			assert.Contains(t, joined, "other/Cargo.toml::serde -> other/Cargo.lock::package:serde@1.0.219", "unrelated workspace untouched by app's lock change")
			checkParity()

			// Manifest-only saves through this entry point too: an
			// incompatible requirement against the stale lock must
			// drop the claim, and restoring it must rebind.
			save("app/Cargo.toml", manifest("app", "serde = \"2.0\"\nmytokio = { package = \"tokio\", version = \"1\" }"))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.NotContains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:", "stale lock version must not be claimed for an incompatible requirement")
			checkParity()
			save("app/Cargo.toml", manifest("app", "serde = \"1.0\"\nmytokio = { package = \"tokio\", version = \"1\" }"))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:serde@1.0.220")
			checkParity()

			if entry != "batch" {
				return
			}
			// Lockfile removal: app's references fail closed (no
			// guessed versions), and other/ keeps its same-version
			// entry and edge — deleting one lock cannot evict the
			// other's file-owned entry.
			require.NoError(t, os.Remove(filepath.Join(root, "app", "Cargo.lock")))
			delete(tree, "app/Cargo.lock")
			_, err := mi.IncrementalReindexRepo("repo", []string{filepath.Join(root, "app", "Cargo.lock")})
			require.NoError(t, err)
			joined = strings.Join(collect(mi.graph), "\n")
			assert.NotContains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:")
			assert.Contains(t, joined, "other/Cargo.toml::serde -> other/Cargo.lock::package:serde@1.0.219")
			require.NotNil(t, mi.graph.GetNode("repo/other/Cargo.lock::package:serde@1.0.219"))
			checkParity()

			// Lockfile creation rebinds the unchanged manifest.
			save("app/Cargo.lock", cargoLockTestLock("app", "0.1.0", serdeDep("1.0.221"), map[string]string{"serde": "1.0.221", "tokio": "1.40.0"}))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:serde@1.0.221")
			checkParity()

			// Manifest-only incompatible requirement change with
			// the lock untouched (stale): the old locked version
			// must no longer be claimed, while compatible deps
			// in the same manifest keep their links.
			save("app/Cargo.toml", manifest("app", "serde = \"2.0\"\nmytokio = { package = \"tokio\", version = \"1\" }"))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.NotContains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:", "stale lock version must not be claimed for an incompatible requirement")
			assert.Contains(t, joined, "app/Cargo.toml::mytokio -> app/Cargo.lock::package:tokio@1.40.0")
			checkParity()

			save("app/Cargo.toml", manifest("app", "serde = \"1.0\"\nmytokio = { package = \"tokio\", version = \"1\" }"))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "app/Cargo.toml::serde -> app/Cargo.lock::package:serde@1.0.221")
			checkParity()

			// Two independent workspaces saved in ONE batch: a's
			// "*" glob must never claim b, and neither refresh may
			// erase the other's links.
			writeWorkspaceFile(t, root, "a/app/Cargo.toml", files["a/app/Cargo.toml"]+"# touch a\n")
			writeWorkspaceFile(t, root, "b/Cargo.toml", files["b/Cargo.toml"]+"# touch b\n")
			tree["a/app/Cargo.toml"] = files["a/app/Cargo.toml"] + "# touch a\n"
			tree["b/Cargo.toml"] = files["b/Cargo.toml"] + "# touch b\n"
			_, err = mi.IncrementalReindexRepo("repo", []string{
				filepath.Join(root, "a", "app", "Cargo.toml"),
				filepath.Join(root, "b", "Cargo.toml"),
			})
			require.NoError(t, err)
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "a/app/Cargo.toml::serde -> a/Cargo.lock::package:serde@1.0.219")
			assert.Contains(t, joined, "b/Cargo.toml::serde -> b/Cargo.lock::package:serde@1.0.200", "b must never be treated as under a's * glob")
			checkParity()

			// A glob member can have no previous links at all. A lock-only change
			// must discover it, and notify readers of the unchanged manifest.
			save("a/Cargo.lock", cargoLockTestLock("app2", "0.1.0", ` "serde"`, map[string]string{"serde": "2.0.0"}))
			assert.NotContains(t, strings.Join(collect(mi.graph), "\n"), "a/app/Cargo.toml::serde -> a/Cargo.lock::package:")
			idx := mi.GetIndexer("repo")
			const memberGraphPath = "repo/a/app/Cargo.toml"
			before := idx.FileReplaceEpoch(memberGraphPath)
			save("a/Cargo.lock", files["a/Cargo.lock"])
			joined = strings.Join(collect(mi.graph), "\n")
			require.Contains(t, joined, "a/app/Cargo.toml::serde -> a/Cargo.lock::package:serde@1.0.219")
			after := idx.FileReplaceEpoch(memberGraphPath)
			require.Greater(t, after.Seq, before.Seq)
			require.False(t, after.InFlight)
			checkParity()

			// Membership removal (root manifest only): crates/app
			// leaves the ws workspace — its former ws-lock links
			// must be reconciled away. Its `workspace = true` dep
			// no longer resolves standalone (fail-closed, exactly
			// as a fresh index decides), so no lock links it yet.
			save("ws/Cargo.toml", "[workspace]\nmembers = []\nexclude = [\"crates/app\"]\n\n[workspace.dependencies]\nserde = \"1.0\"\n")
			joined = strings.Join(collect(mi.graph), "\n")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:", "departed member keeps no stale ws-lock links")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/crates/app/Cargo.lock::package:", "inherited dep cannot resolve outside the workspace")
			checkParity()

			// Standalone again: the member rewrites the dep to a
			// plain requirement (as leaving a workspace forces),
			// and now its own lock — the former orphan — is
			// authoritative.
			save("ws/crates/app/Cargo.toml", manifest("app", "serde = \"9.9\""))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/crates/app/Cargo.lock::package:serde@9.9.9", "standalone, its own lock is authoritative")
			checkParity()

			// Membership restored (root and member manifest): ws
			// lock authoritative again and the orphan links
			// reconciled away.
			save("ws/Cargo.toml", files["ws/Cargo.toml"])
			save("ws/crates/app/Cargo.toml", files["ws/crates/app/Cargo.toml"])
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:serde@1.0.180")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.lock::package:", "orphan lock ignored again once the root claims the member")
			checkParity()

			// Inherited root dependency removal (root manifest
			// only): the member manifest is unchanged, but serde
			// no longer resolves through the ws lock.
			save("ws/Cargo.toml", "[workspace]\nmembers = [\"crates/app\"]\n")
			joined = strings.Join(collect(mi.graph), "\n")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:", "removed inherited dep drops its stale link")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.lock::package:", "still claimed by ws, so the orphan lock stays unused")
			checkParity()

			// Lock-only transitions for a virtual-workspace member
			// (member manifest never touched): membership is
			// derived from the workspace root, not surviving edges
			// to the new lock entries.
			save("ws/Cargo.toml", files["ws/Cargo.toml"])
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:serde@1.0.180")
			checkParity()

			save("ws/Cargo.lock", cargoLockTestLock("app", "0.1.0", " \"serde 1.0.181 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.181"}))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:serde@1.0.181", "lock-only bump rebinds the unchanged member")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:serde@1.0.180")
			checkParity()

			require.NoError(t, os.Remove(filepath.Join(root, "ws", "Cargo.lock")))
			delete(tree, "ws/Cargo.lock")
			_, err = mi.IncrementalReindexRepo("repo", []string{filepath.Join(root, "ws", "Cargo.lock")})
			require.NoError(t, err)
			joined = strings.Join(collect(mi.graph), "\n")
			assert.NotContains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:", "lock deletion drops the member link (fail closed)")
			checkParity()

			save("ws/Cargo.lock", cargoLockTestLock("app", "0.1.0", " \"serde 1.0.182 ("+cargoLockTestRegistry+")\"", map[string]string{"serde": "1.0.182"}))
			joined = strings.Join(collect(mi.graph), "\n")
			assert.Contains(t, joined, "ws/crates/app/Cargo.toml::serde -> ws/Cargo.lock::package:serde@1.0.182", "lock recreation rebinds the unchanged member")
			checkParity()
		})
	}
}
