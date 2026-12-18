package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

func mapIdentity[M ~map[K]V, K comparable, V any](m M) string {
	return fmt.Sprintf("%p", m)
}

func coldTestMultiIndexer() *MultiIndexer {
	return &MultiIndexer{repos: map[string]*RepoMetadata{}}
}

// backdateManifest moves go.mod outside the racy timestamp window so a
// repeated unchanged lookup exercises the cache rather than the safe reread.
func backdateManifest(tb testing.TB, path string) time.Time {
	tb.Helper()
	old := time.Now().Add(-time.Hour)
	require.NoError(tb, os.Chtimes(path, old, old))
	info, err := os.Stat(path)
	require.NoError(tb, err)
	return info.ModTime()
}

func TestColdGoModulesCacheReuseAndInvalidation(t *testing.T) {
	root := t.TempDir()
	goMod := filepath.Join(root, "go.mod")
	writeFile(t, goMod, "module example.org/cold\n")
	oldModTime := backdateManifest(t, goMod)
	mi := coldTestMultiIndexer()

	base, _ := mi.goModuleSnapshot()
	require.Empty(t, base)
	first := mi.coldGoModules("a", root)
	require.Equal(t, "example.org/cold", first["a"])
	assert.Empty(t, base, "cold lookup must not mutate the shared base map")
	assert.Empty(t, mi.goModuleSnapshotMust(t)["a"], "unpublished identity must not enter the shared snapshot")

	second := mi.coldGoModules("a", root)
	assert.Equal(t, mapIdentity(first), mapIdentity(second), "unchanged lookup reuses the cached immutable map")

	// A same-stamp change outside the racy window is served from the cache
	// without rereading go.mod (the stamp is the invalidation key).
	writeFile(t, goMod, "module example.org/gold\n")
	require.NoError(t, os.Chtimes(goMod, oldModTime, oldModTime))
	cached := mi.coldGoModules("a", root)
	assert.Equal(t, "example.org/cold", cached["a"], "cache hit must not reread unchanged-stamp manifest")
	assert.Equal(t, mapIdentity(first), mapIdentity(cached), "cache hit returns the existing immutable map")

	// Inside the racy window, the same stamp cannot prove the file unchanged
	// and the lookup rereads it.
	writeFile(t, goMod, "module example.org/ball\n")
	require.NoError(t, os.Chtimes(goMod, oldModTime, oldModTime))
	mi.goModuleMu.Lock()
	key := goModuleColdKey{prefix: "a", root: root}
	entry := mi.goModuleColdModules[key]
	entry.stampedAt = oldModTime.Add(time.Second)
	mi.goModuleColdModules[key] = entry
	mi.goModuleMu.Unlock()
	rewritten := mi.coldGoModules("a", root)
	assert.Equal(t, "example.org/ball", rewritten["a"], "racy same-stamp rewrite must invalidate the cold identity")

	// A normal manifest change updates the identity and merged map.
	writeFile(t, goMod, "module example.org/changed\n")
	changed := mi.coldGoModules("a", root)
	assert.Equal(t, "example.org/changed", changed["a"])
	assert.Equal(t, mapIdentity(changed), mapIdentity(mi.coldGoModules("a", root)), "new identity is cached in turn")
}

func (mi *MultiIndexer) goModuleSnapshotMust(t *testing.T) map[string]string {
	t.Helper()
	modules, _ := mi.goModuleSnapshot()
	return modules
}

func TestColdGoModulesMissingAndRepairedManifest(t *testing.T) {
	root := t.TempDir()
	goMod := filepath.Join(root, "go.mod")
	mi := coldTestMultiIndexer()

	base := mi.goModuleSnapshotMust(t)
	first := mi.coldGoModules("a", root)
	assert.Empty(t, first["a"])
	assert.Equal(t, mapIdentity(base), mapIdentity(first), "missing manifest returns the shared base map")

	writeFile(t, goMod, "")
	empty := mi.coldGoModules("a", root)
	assert.Empty(t, empty["a"])

	writeFile(t, goMod, "module example.org/repaired\n")
	repaired := mi.coldGoModules("a", root)
	assert.Equal(t, "example.org/repaired", repaired["a"], "manifest creation/repair invalidates the cached empty identity")

	require.NoError(t, os.Remove(goMod))
	removed := mi.coldGoModules("a", root)
	assert.Empty(t, removed["a"], "manifest removal invalidates the cached identity")
}

func TestColdGoModulesReturnsBaseOncePublished(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/published\n")
	cm := newTestConfigManager(t)
	mi := &MultiIndexer{configMgr: cm, repos: map[string]*RepoMetadata{}}

	oldBase, oldGen := mi.goModuleSnapshot()
	require.Empty(t, oldBase["a"])
	cold := mi.coldGoModules("a", root)
	require.Equal(t, "example.org/published", cold["a"])

	cm.Global().ReplaceRepos([]config.RepoEntry{{Name: "a", Path: root}})
	mi.goModuleChecked = time.Time{}
	newBase, newGen := mi.goModuleSnapshot()
	require.Equal(t, "example.org/published", newBase["a"])
	require.Greater(t, newGen, oldGen)
	require.NotEqual(t, mapIdentity(oldBase), mapIdentity(newBase))

	owned := mi.coldGoModules("a", root)
	assert.Equal(t, mapIdentity(newBase), mapIdentity(owned), "published identity returns the shared base map directly")
	assert.Empty(t, oldBase["a"], "previous published snapshot stayed immutable")
}

func TestColdGoModuleReplacementsCacheAndProviderRootInvalidation(t *testing.T) {
	root := t.TempDir()
	fork := t.TempDir()
	writeFile(t, filepath.Join(fork, "go.mod"), "module example.org/fork\n")
	goMod := filepath.Join(root, "go.mod")
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/dep => "+filepath.ToSlash(fork)+"\n")
	oldModTime := backdateManifest(t, goMod)
	cm := newTestConfigManager(t)
	mi := &MultiIndexer{configMgr: cm, repos: map[string]*RepoMetadata{}}

	first := mi.coldGoModuleReplacements("a", root)
	require.Len(t, first["a"], 1, "untracked replacement target blocks the module")
	assert.Equal(t, "example.org/dep", first["a"][0].Module)
	second := mi.coldGoModuleReplacements("a", root)
	assert.Equal(t, mapIdentity(first), mapIdentity(second), "unchanged cold replacement lookup reuses the cached map")

	// Same-stamp change outside the racy window must return the cached map
	// without rereading the manifest.
	stamp, err := os.Stat(goMod)
	require.NoError(t, err)
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/xyz => "+filepath.ToSlash(fork)+"\n")
	require.NoError(t, os.Chtimes(goMod, stamp.ModTime(), stamp.ModTime()))
	cached := mi.coldGoModuleReplacements("a", root)
	assert.Equal(t, mapIdentity(first), mapIdentity(cached), "cache hit must not rebuild/replace the replacement map")
	require.Len(t, cached["a"], 1)
	assert.Equal(t, "example.org/dep", cached["a"][0].Module, "cache hit must not reread changed same-stamp manifest")
	// Restore the manifest content (same stamp as the cached entry) for the
	// root-invalidation case below.
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/dep => "+filepath.ToSlash(fork)+"\n")
	require.NoError(t, os.Chtimes(goMod, oldModTime, oldModTime))

	// Track the provider root: the cold repository's replacement target is now
	// a known provider, so its replacement classification changes and the
	// cached roots/replacements must invalidate.
	cm.Global().ReplaceRepos([]config.RepoEntry{{Name: "fork", Path: fork}})
	mi.mu.Lock()
	mi.repos["fork"] = &RepoMetadata{RootPath: fork}
	mi.mu.Unlock()
	afterRoots := mi.coldGoModuleReplacements("a", root)
	assert.Empty(t, afterRoots["a"], "tracked provider root change must invalidate the cold replacement cache")

	// Changing the cold manifest's replace line invalidates by stamp.
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/other => "+filepath.ToSlash(fork)+"\n")
	afterEdit := mi.coldGoModuleReplacements("a", root)
	assert.Empty(t, afterEdit["a"])
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/other => ./local\n")
	afterLocal := mi.coldGoModuleReplacements("a", root)
	require.Len(t, afterLocal["a"], 1)
	assert.Equal(t, "example.org/other", afterLocal["a"][0].Module)
	assert.Equal(t, "a/local", afterLocal["a"][0].Directory)
}

func TestColdGoModuleReplacementsMissingManifestRepair(t *testing.T) {
	root := t.TempDir()
	mi := coldTestMultiIndexer()
	empty := mi.coldGoModuleReplacements("a", root)
	require.Empty(t, empty)
	emptyAgain := mi.coldGoModuleReplacements("a", root)
	assert.Equal(t, mapIdentity(empty), mapIdentity(emptyAgain), "missing cold manifest lookup is cached")

	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/cold\nreplace example.org/dep => ./fork\n")
	repaired := mi.coldGoModuleReplacements("a", root)
	require.Len(t, repaired["a"], 1)
	assert.Equal(t, "a/fork", repaired["a"][0].Directory)
}

func BenchmarkColdGoModuleLookupUnchanged(b *testing.B) {
	root := b.TempDir()
	goMod := filepath.Join(root, "go.mod")
	if err := os.WriteFile(goMod, []byte("module example.org/cold\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	backdateManifest(b, goMod)
	mi := coldTestMultiIndexer()
	_ = mi.coldGoModules("a", root)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = mi.coldGoModules("a", root)
	}
}

func BenchmarkColdGoModuleReplacementLookupUnchanged(b *testing.B) {
	root := b.TempDir()
	goMod := filepath.Join(root, "go.mod")
	if err := os.WriteFile(goMod, []byte("module example.org/cold\nreplace example.org/dep => ./fork\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	backdateManifest(b, goMod)
	mi := coldTestMultiIndexer()
	_ = mi.coldGoModuleReplacements("a", root)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = mi.coldGoModuleReplacements("a", root)
	}
}
