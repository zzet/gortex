//go:build !gortex_indexer_sharded || gortex_indexer_shard2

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
	cache := &goModuleColdCache{}

	base, _ := mi.goModuleSnapshot()
	require.Empty(t, base)
	first := cache.lookupModules(mi, "a", root)
	require.Equal(t, "example.org/cold", first["a"])
	assert.Empty(t, base, "cold lookup must not mutate the shared base map")
	assert.Empty(t, mi.goModuleSnapshotMust(t)["a"], "unpublished identity must not enter the shared snapshot")

	second := cache.lookupModules(mi, "a", root)
	assert.Equal(t, mapIdentity(first), mapIdentity(second), "unchanged lookup reuses the cached immutable map")

	// A same-stamp change outside the racy window is served from the cache
	// without rereading go.mod (the stamp is the invalidation key).
	writeFile(t, goMod, "module example.org/gold\n")
	require.NoError(t, os.Chtimes(goMod, oldModTime, oldModTime))
	cached := cache.lookupModules(mi, "a", root)
	assert.Equal(t, "example.org/cold", cached["a"], "cache hit must not reread unchanged-stamp manifest")
	assert.Equal(t, mapIdentity(first), mapIdentity(cached), "cache hit returns the existing immutable map")

	// Inside the racy window, the same stamp cannot prove the file unchanged
	// and the lookup rereads it.
	writeFile(t, goMod, "module example.org/ball\n")
	require.NoError(t, os.Chtimes(goMod, oldModTime, oldModTime))
	require.True(t, cache.moduleOK)
	cache.module.stampedAt = oldModTime.Add(time.Second)
	rewritten := cache.lookupModules(mi, "a", root)
	assert.Equal(t, "example.org/ball", rewritten["a"], "racy same-stamp rewrite must invalidate the cold identity")

	// A normal manifest change updates the identity and merged map.
	writeFile(t, goMod, "module example.org/changed\n")
	changed := cache.lookupModules(mi, "a", root)
	assert.Equal(t, "example.org/changed", changed["a"])
	assert.Equal(t, mapIdentity(changed), mapIdentity(cache.lookupModules(mi, "a", root)), "new identity is cached in turn")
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
	cache := &goModuleColdCache{}

	base := mi.goModuleSnapshotMust(t)
	first := cache.lookupModules(mi, "a", root)
	assert.Empty(t, first["a"])
	assert.Equal(t, mapIdentity(base), mapIdentity(first), "missing manifest returns the shared base map")
	require.True(t, cache.moduleOK)
	assert.Empty(t, cache.module.module, "empty identity remains cached until the stamp changes")

	writeFile(t, goMod, "")
	empty := cache.lookupModules(mi, "a", root)
	assert.Empty(t, empty["a"])

	writeFile(t, goMod, "module example.org/repaired\n")
	repaired := cache.lookupModules(mi, "a", root)
	assert.Equal(t, "example.org/repaired", repaired["a"], "manifest creation/repair invalidates the cached empty identity")

	require.NoError(t, os.Remove(goMod))
	removed := cache.lookupModules(mi, "a", root)
	assert.Empty(t, removed["a"], "manifest removal invalidates the cached identity")
}

func TestColdGoModulesReturnsBaseOncePublished(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/published\nreplace example.org/dep => ./fork\n")
	cm := newTestConfigManager(t)
	mi := &MultiIndexer{configMgr: cm, repos: map[string]*RepoMetadata{}}
	cache := &goModuleColdCache{}

	oldBase, oldGen := mi.goModuleSnapshot()
	require.Empty(t, oldBase["a"])
	cold := cache.lookupModules(mi, "a", root)
	require.Equal(t, "example.org/published", cold["a"])
	coldReplacements := cache.lookupReplacements(mi, "a", root)
	require.Len(t, coldReplacements["a"], 1)
	require.NotNil(t, cache.module.merged)
	require.NotNil(t, cache.replacement.merged)

	cm.Global().ReplaceRepos([]config.RepoEntry{{Name: "a", Path: root}})
	mi.goModuleChecked = time.Time{}
	newBase, newGen := mi.goModuleSnapshot()
	require.Equal(t, "example.org/published", newBase["a"])
	require.Greater(t, newGen, oldGen)
	require.NotEqual(t, mapIdentity(oldBase), mapIdentity(newBase))

	assert.Equal(t, mapIdentity(newBase), mapIdentity(cache.lookupModules(mi, "a", root)),
		"published identity returns the shared base map directly")
	assert.Equal(t, mapIdentity(newBase), mapIdentity(mi.goModuleSnapshotView().modules))
	ownedReplacements := cache.lookupReplacements(mi, "a", root)
	assert.Equal(t, "a/fork", ownedReplacements["a"][0].Directory)
	assert.Empty(t, oldBase["a"], "previous published snapshot stayed immutable")
	assert.Equal(t, "example.org/published", cold["a"], "previously returned cold snapshot stayed immutable")
	assert.Len(t, coldReplacements["a"], 1, "previously returned replacement snapshot stayed immutable")
	assert.Nil(t, cache.module.merged, "published module cold entry must be released")
	assert.Nil(t, cache.replacement.merged, "published replacement cold entry must be released")
	assert.False(t, cache.moduleOK)
	assert.False(t, cache.replacementOK)
}

func TestColdGoModuleCacheSwitchesIdentityAcrossCheckouts(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(rootA, "go.mod"), "module example.org/a\nreplace example.org/dep => ./fork\n")
	writeFile(t, filepath.Join(rootB, "go.mod"), "module example.org/b\nreplace example.org/dep => ./other\n")
	mi := coldTestMultiIndexer()
	cache := &goModuleColdCache{}

	firstA := cache.lookupModules(mi, "a", rootA)
	require.Equal(t, "example.org/a", firstA["a"])
	firstReplacementsA := cache.lookupReplacements(mi, "a", rootA)
	require.Equal(t, "a/fork", firstReplacementsA["a"][0].Directory)
	otherPrefixReplacements := cache.lookupReplacements(mi, "b", rootA)
	require.Equal(t, "b/fork", otherPrefixReplacements["b"][0].Directory,
		"a new prefix must not reuse another checkout's replacement directory")
	otherRootReplacements := cache.lookupReplacements(mi, "b", rootB)
	require.Equal(t, "b/other", otherRootReplacements["b"][0].Directory,
		"a new root must not reuse another checkout's replacement directory")

	sameRootOtherPrefix := cache.lookupModules(mi, "b", rootA)
	assert.Equal(t, "example.org/a", sameRootOtherPrefix["b"], "a new prefix must not reuse another checkout's module identity")
	assert.NotContains(t, sameRootOtherPrefix, "a")
	otherRoot := cache.lookupModules(mi, "b", rootB)
	assert.Equal(t, "example.org/b", otherRoot["b"], "a new root must not reuse the prior checkout's identity")
	assert.Equal(t, mapIdentity(otherRoot), mapIdentity(cache.lookupModules(mi, "b", rootB)))
	replacementsB := cache.lookupReplacements(mi, "b", rootB)
	require.Equal(t, "b/other", replacementsB["b"][0].Directory)
	assert.Equal(t, "a/fork", firstReplacementsA["a"][0].Directory, "previously returned snapshot stays immutable")
	assert.Equal(t, "b/fork", otherPrefixReplacements["b"][0].Directory, "previously returned snapshot stays immutable")
	assert.Equal(t, "example.org/a", firstA["a"], "previously returned module snapshot stays immutable")
}

func TestColdGoModuleCachesAreIndexerLocal(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(rootA, "go.mod"), "module example.org/a\n")
	writeFile(t, filepath.Join(rootB, "go.mod"), "module example.org/b\n")
	mi := coldTestMultiIndexer()
	cacheA := &goModuleColdCache{}
	cacheB := &goModuleColdCache{}

	gotA := cacheA.lookupModules(mi, "repo-a", rootA)
	gotB := cacheB.lookupModules(mi, "repo-b", rootB)
	assert.Equal(t, "example.org/a", gotA["repo-a"])
	assert.Equal(t, "example.org/b", gotB["repo-b"])
	assert.NotContains(t, gotA, "repo-b", "one indexer's cold snapshot must not receive another checkout")
	assert.NotContains(t, gotB, "repo-a", "one indexer's cold snapshot must not receive another checkout")
	assert.NotEqual(t, mapIdentity(gotA), mapIdentity(gotB))
	assert.Equal(t, "repo-a", cacheA.prefix)
	assert.Equal(t, "repo-b", cacheB.prefix)
	assert.Equal(t, mapIdentity(gotA), mapIdentity(cacheA.lookupModules(mi, "repo-a", rootA)))
	assert.Equal(t, mapIdentity(gotB), mapIdentity(cacheB.lookupModules(mi, "repo-b", rootB)))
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
	cache := &goModuleColdCache{}

	first := cache.lookupReplacements(mi, "a", root)
	require.Len(t, first["a"], 1, "untracked replacement target blocks the module")
	assert.Equal(t, "example.org/dep", first["a"][0].Module)
	second := cache.lookupReplacements(mi, "a", root)
	assert.Equal(t, mapIdentity(first), mapIdentity(second), "unchanged cold replacement lookup reuses the cached map")

	// Same-stamp change outside the racy window must return the cached map
	// without rereading the manifest.
	stamp, err := os.Stat(goMod)
	require.NoError(t, err)
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/xyz => "+filepath.ToSlash(fork)+"\n")
	require.NoError(t, os.Chtimes(goMod, stamp.ModTime(), stamp.ModTime()))
	cached := cache.lookupReplacements(mi, "a", root)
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
	afterRoots := cache.lookupReplacements(mi, "a", root)
	assert.Empty(t, afterRoots["a"], "tracked provider root change must invalidate the cold replacement cache")

	// Changing the cold manifest's replace line invalidates by stamp.
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/other => "+filepath.ToSlash(fork)+"\n")
	afterEdit := cache.lookupReplacements(mi, "a", root)
	assert.Empty(t, afterEdit["a"])
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/other => ./local\n")
	afterLocal := cache.lookupReplacements(mi, "a", root)
	require.Len(t, afterLocal["a"], 1)
	assert.Equal(t, "example.org/other", afterLocal["a"][0].Module)
	assert.Equal(t, "a/local", afterLocal["a"][0].Directory)
}

func TestColdGoModuleReplacementsMissingManifestRepair(t *testing.T) {
	root := t.TempDir()
	mi := coldTestMultiIndexer()
	cache := &goModuleColdCache{}
	empty := cache.lookupReplacements(mi, "a", root)
	require.Empty(t, empty)
	emptyAgain := cache.lookupReplacements(mi, "a", root)
	assert.Equal(t, mapIdentity(empty), mapIdentity(emptyAgain), "missing cold manifest lookup is cached")

	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/cold\nreplace example.org/dep => ./fork\n")
	repaired := cache.lookupReplacements(mi, "a", root)
	require.Len(t, repaired["a"], 1)
	assert.Equal(t, "a/fork", repaired["a"][0].Directory)
}

func TestColdGoModuleCacheStampsAreRacyAfterRewrite(t *testing.T) {
	root := t.TempDir()
	goMod := filepath.Join(root, "go.mod")
	writeFile(t, goMod, "module example.org/cold\n")
	mi := coldTestMultiIndexer()
	cache := &goModuleColdCache{}
	first := cache.lookupReplacements(mi, "a", root)
	require.Empty(t, first["a"])
	require.True(t, cache.replacementOK)
	cache.replacement.stampedAt = time.Now().Add(time.Second)
	writeFile(t, goMod, "module example.org/cold\nreplace example.org/dep => ./fork\n")
	rewritten := cache.lookupReplacements(mi, "a", root)
	require.Len(t, rewritten["a"], 1, "racy replacement lookup must reread the manifest")
	assert.Equal(t, "a/fork", rewritten["a"][0].Directory)
}

func BenchmarkColdGoModuleLookupUnchanged(b *testing.B) {
	root := b.TempDir()
	goMod := filepath.Join(root, "go.mod")
	if err := os.WriteFile(goMod, []byte("module example.org/cold\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	backdateManifest(b, goMod)
	mi := coldTestMultiIndexer()
	cache := &goModuleColdCache{}
	_ = cache.lookupModules(mi, "a", root)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = cache.lookupModules(mi, "a", root)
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
	cache := &goModuleColdCache{}
	_ = cache.lookupReplacements(mi, "a", root)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = cache.lookupReplacements(mi, "a", root)
	}
}
