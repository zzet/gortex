//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

// A repository with no JS/TS file never walks for resolution inputs: not on
// the full index, not on a file save, and not on a whole-root rescan.
func TestResolutionDiscovery_GoOnlyRepositorySkipsWalk(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "main.go")
	writeFileMk(t, file, "package main\nfunc main() {}\n")
	abs := absRootForTest(t, root)
	invalidateResolutionInputs(abs)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)

	bumpMtime(t, file, "package main\nfunc main() { helper() }\nfunc helper() {}\n")
	_, err = idx.IncrementalReindexPaths(root, []string{file})
	require.NoError(t, err)
	_, err = idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)

	require.Zero(t, resolutionDiscoveryWalkCount(abs))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Equal(t, inertResolutionDigest, digest, "a pass that read no input certifies the inert set")
	require.True(t, idx.censusResolutionCurrent(abs))
	require.Zero(t, resolutionDiscoveryWalkCount(abs))
}

// The first JS/TS files in a Go repository still get alias-directed bindings
// and a certified policy.
func TestResolutionDiscovery_FirstJSFilesInGoRepository(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "main.go"), "package main\nfunc main() {}\n")
	abs := absRootForTest(t, root)
	invalidateResolutionInputs(abs)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Zero(t, resolutionDiscoveryWalkCount(abs))

	configPath := aliasRebindFixture(t, root)
	paths := []string{
		configPath,
		filepath.Join(root, "old/auth.ts"),
		filepath.Join(root, "new/auth.ts"),
		filepath.Join(root, "pages/index.ts"),
	}
	_, err = idx.IncrementalReindexPaths(root, paths)
	require.NoError(t, err)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest)
}

// A certified digest records its inputs beside it.
func TestResolutionDiscovery_CertifiedDigestRecordsInputs(t *testing.T) {
	root := t.TempDir()
	aliasRebindFixture(t, root)
	abs := absRootForTest(t, root)
	invalidateResolutionInputs(abs)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, int64(1), resolutionDiscoveryWalkCount(abs))
	inputs, err := store.TSAliasInputs(idx.repoPrefix)
	require.NoError(t, err)
	require.Contains(t, inputs, "tsconfig.json")
	require.NotEmpty(t, inputs["tsconfig.json"])
}

func TestResolutionDiscovery_NestedLinkedCheckout(t *testing.T) {
	git := familyTestGit(t)
	root := familyTestRepo(t, git, filepath.Join(realTempDir(t), "primary"), map[string]string{
		".gitignore":     ".nuxt/\n",
		"tsconfig.json":  `{"compilerOptions":{"paths":{"~/*":["lib/*"]}}}`,
		"nuxt.config.ts": "export default {}\n",
		"lib/auth.ts":    "export function useAuth() {}\n",
		"page.ts":        "import { useAuth } from '~/auth'; export function run() { useAuth() }\n",
	})
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	before, err := store.TSAliasInputs("")
	require.NoError(t, err)
	require.Contains(t, before, "tsconfig.json")
	check := func(paths ...string) {
		t.Helper()
		result, err := idx.IncrementalReindexPaths(root, paths)
		require.NoError(t, err)
		require.Zero(t, result.StaleFileCount)
		after, err := store.TSAliasInputs("")
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Equal(t, "lib/auth.ts::useAuth", callTargetForName(t, store, "page.ts", "run"))
	}

	nested := filepath.Join(root, "scratch", "feature")
	git(root, "worktree", "add", "-q", "-b", "feature", nested)
	check()
	config := filepath.Join(nested, "tsconfig.json")
	list := filepath.Join(nested, ".nuxt/imports.d.ts")
	writeFileMk(t, config, `{"extends":"./.nuxt/tsconfig.app.json"}`)
	writeFileMk(t, filepath.Join(nested, ".nuxt/tsconfig.app.json"), `{"compilerOptions":{"paths":{"~/*":["../lib/*"]}}}`)
	writeFileMk(t, list, "export { useAuth } from '../lib/auth'\n")
	walks := resolutionDiscoveryWalkCount(root)
	check(config, list)
	require.Equal(t, walks, resolutionDiscoveryWalkCount(root), "a point in another checkout must not trigger discovery")
	check()
	writeFileMk(t, list, "export { useAuth } from '../other'\n")
	check()
	check()

	// The linked checkout is still an independent resolution root.
	own, err := discoverResolutionInputs(nested, nil)
	require.NoError(t, err)
	require.Contains(t, own.reads, ".nuxt/tsconfig.app.json")
	require.Equal(t, "other", own.nuxt.Resolve("page.ts", "useAuth").File)

	// Reproduce a cached or persisted census taken before the boundary
	// existed. Config contents and timestamps stay identical.
	marker := filepath.Join(nested, ".git")
	require.NoError(t, os.Rename(marker, marker+".saved"))
	old, err := discoverResolutionInputs(root, nil)
	require.NoError(t, err)
	require.Contains(t, old.reads, "scratch/feature/.nuxt/imports.d.ts")
	require.NoError(t, os.Rename(marker+".saved", marker))
	require.Nil(t, restoreResolutionInputs(root, old.digest, old.reads))
	cacheResolutionInputs(root, old)
	current, err := checkoutResolutionInputs(root, nil, []string{"page.ts"})
	require.NoError(t, err)
	require.Equal(t, before, current.reads)
}

func TestResolutionDiscovery_IndependentNestedProjects(t *testing.T) {
	git := familyTestGit(t)
	tmp := realTempDir(t)
	root := familyTestRepo(t, git, filepath.Join(tmp, "primary"), map[string]string{"root.ts": "export const root = 1"})
	other := familyTestRepo(t, git, filepath.Join(tmp, "other"), map[string]string{"tsconfig.json": `{"compilerOptions":{"baseUrl":"."}}`})
	git(other, "worktree", "add", "--detach", filepath.Join(root, "external"))
	git("", "init", "-q", "--separate-git-dir", filepath.Join(tmp, "admin"), "--", filepath.Join(root, "sub"))
	writeFileMk(t, filepath.Join(root, "sub/.nuxt/imports.d.ts"), "export { useAuth } from '../auth'\n")
	inputs, err := discoverResolutionInputs(root, nil)
	require.NoError(t, err)
	for _, in := range []*resolutionInputs{inputs, restoreResolutionInputs(root, inputs.digest, inputs.reads)} {
		require.NotNil(t, in)
		require.NotNil(t, in.aliases.FindForFile("external/src"))
		require.Equal(t, "sub/auth", in.nuxt.Resolve("sub/page.ts", "useAuth").File)
	}
}

// A re-export keeps its spelling while its target moves. The caller outside
// the changed scope must bind to the new definition, not the barrel node.
func TestResolutionDiscovery_CrossScopeBarrel(t *testing.T) {
	root := t.TempDir()
	aliasRebindFixture(t, root)
	writeFileMk(t, filepath.Join(root, ".gortexignore"), "tsconfig.json\n")
	config := filepath.Join(root, "app/tsconfig.json")
	writeFileMk(t, config, `{"extends":"../tsconfig.json"}`)
	barrel := filepath.Join(root, "app/index.ts")
	writeFileMk(t, barrel, "export { useRedirect } from '~/auth'\n")
	writeFileMk(t, filepath.Join(root, "pages/x.ts"), "import { useRedirect } from '../app'\nexport function run() { return useRedirect() }\n")
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	check := func(target string) {
		t.Helper()
		require.Equal(t, target+"/auth.ts::useRedirect", callTargetForName(t, store, "pages/x.ts", "run"))
		require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	}
	check("old")
	writeFileMk(t, config, `{"compilerOptions":{"paths":{"~/*":["../new/*"]}}}`)
	result, err := idx.IncrementalReindexPaths(root, []string{config})
	require.NoError(t, err)
	require.Equal(t, []string{barrel}, result.ReparsedFiles)
	check("new")
	require.NoError(t, os.Remove(config))
	result, err = idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.Equal(t, []string{barrel}, result.ReparsedFiles)
	check("old")

	// A direct rebuild does not run incremental module parking.
	writeFileMk(t, config, `{"compilerOptions":{"paths":{"~/*":["../new/*"]}}}`)
	_, err = idx.Index(root)
	require.NoError(t, err)
	check("new")
}

func TestResolutionDiscovery_ScopedInheritedAliases(t *testing.T) {
	root := t.TempDir()
	aliasRebindFixture(t, root)
	// These files are resolution dependencies, not source to reparse.
	writeFileMk(t, filepath.Join(root, ".gortexignore"), ".nuxt/\ntsconfig.json\n")
	const caller = "import { useRedirect } from '~/auth'; export function run() { useRedirect() }\n"
	writeFileMk(t, filepath.Join(root, "app/page.ts"), caller)
	writeFileMk(t, filepath.Join(root, "app/admin/page.ts"), caller)
	writeFileMk(t, filepath.Join(root, "app/admin/tsconfig.json"), `{"extends":"../../tsconfig.json"}`)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	check := func(want string, stale int, paths ...string) {
		t.Helper()
		result, err := idx.IncrementalReindexPaths(root, paths)
		require.NoError(t, err)
		require.Equal(t, stale, result.StaleFileCount, "reparsed %v", result.ReparsedFiles)
		if stale != 0 {
			require.Equal(t, []string{filepath.Join(root, "app/page.ts")}, result.ReparsedFiles)
		}
		require.Equal(t, want+"/auth.ts::useRedirect", callTargetForName(t, store, "app/page.ts", "run"))
		for _, file := range []string{"pages/index.ts", "app/admin/page.ts"} {
			require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, file, "run"))
		}
	}
	config := filepath.Join(root, "app/tsconfig.json")
	parent := filepath.Join(root, "app/.nuxt/tsconfig.app.json")
	setParent := func(target string) {
		writeFileMk(t, parent, `{"compilerOptions":{"paths":{"~/*":["../../`+target+`/*"]}}}`)
	}
	setParent("new")
	writeFileMk(t, config, `{"extends":"./.nuxt/tsconfig.app.json"}`)
	check("new", 1, config)
	setParent("old")
	check("old", 1)
	setParent("new")
	check("new", 1, parent)
	require.NoError(t, os.Remove(config))
	check("old", 1, config)
	check("old", 0)
}

func TestResolutionDiscovery_ScopedNuxtBindings(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, ".gortexignore"), ".nuxt/\n")
	for _, mod := range []string{"old", "new"} {
		writeFileMk(t, filepath.Join(root, mod+".ts"), "export function useAuth() {}\n")
	}
	writeFileMk(t, filepath.Join(root, ".nuxt/imports.d.ts"), "export { useAuth } from '../old'\n")
	for _, file := range []string{"page.ts", "app/page.ts", "app/server/api.ts", "app/admin/page.ts"} {
		writeFileMk(t, filepath.Join(root, file), "export function run() { useAuth() }\n")
	}
	writeFileMk(t, filepath.Join(root, "app/admin/.nuxt/imports.d.ts"), "export { useAuth } from '../../../old'\n")
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	check := func(want string, stale int, paths ...string) {
		t.Helper()
		result, err := idx.IncrementalReindexPaths(root, paths)
		require.NoError(t, err)
		require.Equal(t, stale, result.StaleFileCount, "reparsed %v", result.ReparsedFiles)
		require.Equal(t, want+".ts::useAuth", callTargetForName(t, store, "app/page.ts", "run"))
		for _, file := range []string{"page.ts", "app/admin/page.ts"} {
			require.Equal(t, "old.ts::useAuth", callTargetForName(t, store, file, "run"))
		}
	}
	list := filepath.Join(root, "app/.nuxt/imports.d.ts")
	writeFileMk(t, list, "export { useAuth } from '../../new'\n")
	check("new", 2, list) // the new project also stops applying root imports to app/server
	writeFileMk(t, list, "export { useAuth } from '../../old'\n")
	check("old", 1)
	writeFileMk(t, list, "export { useAuth } from '../../new'\n")
	check("new", 1, list)
	require.NoError(t, os.Remove(list))
	check("old", 2, list)
	check("old", 0)
}

// A failed full resolve does not fail an index whose resolution inputs are
// unchanged; it withholds certification so the next pass resolves again.
func TestResolutionDiscovery_FailedFullResolveWithUnchangedInputsCompletes(t *testing.T) {
	root := t.TempDir()
	aliasRebindFixture(t, root)
	invalidateResolutionInputs(absRootForTest(t, root))
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	certified, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, certified)

	healthy := idx.resolver
	idx.resolver = resolver.New(failingResolveStore{Store: store, err: errors.New("injected pending page failure")})
	result, err := idx.Index(root)
	idx.resolver = healthy
	require.NoError(t, err)
	require.NotNil(t, result)
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "a failed resolve withholds the certificate")

	_, err = idx.Index(root)
	require.NoError(t, err)
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Equal(t, certified, digest)
}

// A clean warm restart rechecks the recorded inputs instead of walking the
// checkout, and the next save reuses the restored inputs.
func TestResolutionDiscovery_CleanWarmRestartDoesNotWalk(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	parent := filepath.Join(root, ".nuxt", "aliases.json")
	writeFileMk(t, configPath, `{"extends":"./.nuxt/aliases.json"}`)
	writeFileMk(t, parent, `{"compilerOptions":{"paths":{"~/*":["../old/*"]}}}`)

	entry := config.RepoEntry{Path: root, Name: "repo"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{entry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	idx, store := newSQLiteIndexer(t)
	abs := absRootForTest(t, root)
	start := func() *MultiIndexer {
		invalidateResolutionInputs(abs)
		return NewMultiIndexer(store, idx.registry, search.NewNull(), cm, zap.NewNop())
	}
	first := start()
	_, err = first.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	mtimes := first.FileMtimes("repo")

	walks := resolutionDiscoveryWalkCount(abs)
	second := start()
	result, err := second.ReconcileRepoCtx(t.Context(), entry, mtimes)
	require.NoError(t, err)
	require.Zero(t, result.StaleFileCount)
	require.Equal(t, walks, resolutionDiscoveryWalkCount(abs), "a clean restart must not walk the checkout")

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	_, err = second.GetIndexer("repo").IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, walks, resolutionDiscoveryWalkCount(abs), "the first save after a restart reuses the restored inputs")
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
}

// Recorded inputs that no longer match fall back to the walk.
func TestResolutionDiscovery_RestoreRejectsChangedInputs(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	abs := absRootForTest(t, root)
	current, err := discoverResolutionInputs(abs, nil)
	require.NoError(t, err)
	restored := restoreResolutionInputs(abs, current.digest, current.reads)
	require.NotNil(t, restored)
	require.Equal(t, current.digest, restored.digest)

	require.Nil(t, restoreResolutionInputs(abs, "other-digest", current.reads))
	require.NoError(t, os.WriteFile(configPath, []byte(`{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`), 0o644))
	require.Nil(t, restoreResolutionInputs(abs, current.digest, current.reads))
}

// A save rereads an input only when its stat moved; a touch without a content
// change keeps the inputs, and a deleted point needs no walk.
func TestResolutionDiscovery_SaveRechecksInputsByStat(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	abs := absRootForTest(t, root)
	current, err := discoverResolutionInputs(abs, nil)
	require.NoError(t, err)
	caller := filepath.Join(abs, "pages", "index.ts")
	require.True(t, current.unchangedForPoints(abs, []string{caller}, nil))

	later := time.Now().Add(time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(configPath, later, later))
	require.True(t, current.unchangedForPoints(abs, []string{caller}, nil), "a touch keeps the inputs")
	require.Equal(t, later.UnixNano(), current.stats["tsconfig.json"].mtime, "the new stat is remembered")

	gone := filepath.Join(abs, "pages", "gone.ts")
	require.True(t, current.unchangedForPoints(abs, []string{gone}, nil), "a deleted point is not a discovery trigger")

	require.NoError(t, os.WriteFile(configPath, []byte(`{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`), 0o644))
	require.False(t, current.unchangedForPoints(abs, []string{caller}, nil))
}

// A generated import list that appeared in an ignored directory since the
// record is invisible to a clean census, so restore must refuse it.
func TestResolutionDiscovery_RestoreRejectsNewGeneratedList(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "nuxt.config.ts"), "export default defineNuxtConfig({})\n")
	abs := absRootForTest(t, root)
	current, err := discoverResolutionInputs(abs, nil)
	require.NoError(t, err)
	require.NotNil(t, restoreResolutionInputs(abs, current.digest, current.reads))

	writeFileMk(t, filepath.Join(root, ".nuxt", "imports.d.ts"), "export { useAuth } from '../auth'\n")
	require.Nil(t, restoreResolutionInputs(abs, current.digest, current.reads))
}

// A stat taken in the same mtime tick as a later same-size rewrite would match
// it, so a recent stat never stands in for the bytes.
func TestResolutionDiscovery_RacyStatDoesNotVouchForInputs(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	abs := absRootForTest(t, root)
	tick := time.Now().Truncate(time.Second)
	require.NoError(t, os.Chtimes(configPath, tick, tick))
	current, err := discoverResolutionInputsWithClock(abs, nil, func() time.Time { return tick.Add(time.Second) })
	require.NoError(t, err)
	require.True(t, current.stats["tsconfig.json"].racy)

	original, err := os.ReadFile(configPath)
	require.NoError(t, err)
	rewritten := []byte(strings.Replace(string(original), "old/*", "new/*", 1))
	require.Len(t, rewritten, len(original))
	require.NoError(t, os.WriteFile(configPath, rewritten, 0o644))
	require.NoError(t, os.Chtimes(configPath, tick, tick)) // same tick, same size
	caller := filepath.Join(abs, "pages", "index.ts")
	require.False(t, current.unchangedForPoints(abs, []string{caller}, nil))
}

// MayHaveTSAliasCallers (SQL language filter) and closureJSTSPath (extension
// list) must agree across every registered parser language/extension, modulo
// SAP HANA XSJS files which reuse the JS extractor for syntax but do not
// participate in Node/TypeScript path-alias resolution.
func TestTSAliasDiscovery_MayHaveCallersMatchesClosureJSTSPath(t *testing.T) {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)

	// Explicitly allowlisted extensions that route to the JavaScript extractor
	// for syntax extraction but are intentionally excluded from JS/TS path-alias
	// resolution.
	xsjsAllowlist := map[string]bool{
		".xsjs":    true,
		".xsjslib": true,
	}

	_, store := newSQLiteIndexer(t)
	checkLang := func(t *testing.T, repo, lang string) bool {
		t.Helper()
		store.AddNode(&graph.Node{
			ID:         repo + "/sample",
			Kind:       graph.KindFile,
			Name:       "sample",
			FilePath:   repo + "/sample",
			RepoPrefix: repo,
			Language:   lang,
		})
		has, err := store.MayHaveTSAliasCallers(t.Context(), repo)
		require.NoError(t, err)
		return has
	}

	// Bidirectional check across every extension registered in the parser registry.
	for _, lang := range reg.SupportedLanguages() {
		ext, ok := reg.GetByLanguage(lang)
		require.True(t, ok)
		for _, suffix := range ext.Extensions() {
			if !strings.HasPrefix(suffix, ".") {
				continue
			}
			sample := "sample" + suffix
			detected, ok := reg.DetectLanguage(sample)
			if !ok || detected != lang {
				continue
			}
			repo := "ext_" + strings.TrimPrefix(strings.ToLower(suffix), ".") + "_" + lang
			sqlHit := checkLang(t, repo, detected)
			pathHit := closureJSTSPath(sample)
			if pathHit {
				require.Truef(t, sqlHit, "closureJSTSPath(%q) is true (lang=%q) but MayHaveTSAliasCallers returned false", sample, detected)
			}
			if sqlHit && !xsjsAllowlist[strings.ToLower(suffix)] {
				require.Truef(t, pathHit, "MayHaveTSAliasCallers returned true for %q (lang=%q) but closureJSTSPath returned false", sample, detected)
			}
		}
	}

	// Forward check: every extension closureJSTSPath accepts is registered and
	// produces a language matched by MayHaveTSAliasCallers.
	for _, suffix := range []string{".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".vue", ".svelte", ".astro"} {
		sample := "dir/file" + suffix
		require.Truef(t, closureJSTSPath(sample), "expected closureJSTSPath(%q) to be true", sample)
		detected, ok := reg.DetectLanguage(sample)
		require.Truef(t, ok, "expected registry to detect language for %q", sample)
		require.Truef(t, checkLang(t, "jsts_"+strings.TrimPrefix(suffix, "."), detected),
			"MayHaveTSAliasCallers must match detected language %q for %q", detected, sample)
	}

	// Verify emitted node-level language tags (including jsx/tsx) all match SQL.
	for _, lang := range []string{"javascript", "typescript", "jsx", "tsx", "vue", "svelte", "astro"} {
		require.Truef(t, checkLang(t, "tag_"+lang, lang), "MayHaveTSAliasCallers must match language %q", lang)
	}
}
