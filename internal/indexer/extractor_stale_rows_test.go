//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// #2526: a file a transform re-types through as_language is extracted by that
// language's extractor, so a bump of it must restage the file and salt its
// Merkle leaf, while a path the registry recognizes keeps its own language.
func TestTransformedFileFollowsItsExtractorVersion(t *testing.T) {
	require.Greater(t, extractorVersionForLang("csharp"), 1, "the test needs a bumped C# extractor")
	cfg := config.Default().Index
	cfg.Transforms = []config.TransformRule{
		{Name: "cs-template", Extensions: []string{".cstpl"}, Command: []string{"cat"}, AsLanguage: "csharp"},
		{Name: "md-as-cs", Extensions: []string{".md"}, Command: []string{"cat"}, AsLanguage: "csharp"},
		{Name: "untracked", Extensions: []string{".zzz"}, Command: []string{"cat"}, AsLanguage: "no-such-language"},
	}
	idx := New(graph.New(), parser.NewRegistry(), cfg, zap.NewNop())
	csharp := map[string]struct{}{"csharp": {}}

	assert.True(t, idx.extractorLangStale(csharp, "src/S.cstpl"), "a C# bump restages the re-typed template")
	assert.Equal(t, merkleSaltFor("src/S.cs"), idx.merkleLeafSalt("src/S.cstpl"), "the template carries the C# salt")
	assert.Empty(t, merkleSaltFor("src/S.cstpl"), "by extension alone the template has no salt")

	older := extractorVersionsSnapshot()
	older["csharp"]--
	stored, err := json.Marshal(older)
	require.NoError(t, err)
	assert.Equal(t, []string{"csharp"}, idx.StaleExtractorLangsForFile("src/S.cstpl", string(stored)))

	assert.False(t, idx.extractorLangStale(csharp, "README.md"), "a natively mapped extension keeps its language")
	assert.Equal(t, merkleSaltFor("README.md"), idx.merkleLeafSalt("README.md"))
	assert.Equal(t, merkleSaltFor("x.zzz"), idx.merkleLeafSalt("x.zzz"), "an untracked as_language adds no version")

	plain := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	assert.False(t, plain.extractorLangStale(csharp, "src/S.cstpl"), "without the transform the template is not C#")
	assert.Empty(t, plain.merkleLeafSalt("src/S.cstpl"))
}

// #2526: a freshness write after a pass that did not restage every stale
// language keeps exactly the stored staleness, so the next whole-root pass
// still restages those languages.
func TestCarryStaleExtractorVersionsKeepsExactlyTheStoredStaleness(t *testing.T) {
	current := extractorVersionsSnapshot()
	var bumped string
	for lang, v := range current {
		if lang != postExtractionPolicySnapshotKey && v > 1 {
			bumped = lang
			break
		}
	}
	require.NotEmpty(t, bumped)
	encode := func(edit func(map[string]int)) string {
		m := extractorVersionsSnapshot()
		edit(m)
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return string(b)
	}
	for name, stored := range map[string]string{
		"no baseline":          "",
		"unparseable":          "{",
		"current":              encode(func(map[string]int) {}),
		"one language behind":  encode(func(m map[string]int) { m["go"]-- }),
		"two languages behind": encode(func(m map[string]int) { m["go"]--; m["csharp"]-- }),
		"newer than running":   encode(func(m map[string]int) { m["go"]++ }),
		"never recorded":       encode(func(m map[string]int) { delete(m, bumped) }),
		"policy changed":       encode(func(m map[string]int) { m[postExtractionPolicySnapshotKey]-- }),
		"policy missing":       encode(func(m map[string]int) { delete(m, postExtractionPolicySnapshotKey) }),
	} {
		t.Run(name, func(t *testing.T) {
			carried := carryStaleExtractorVersions(stored)
			assert.Equal(t, ExtractorVersionStaleLangs(stored), ExtractorVersionStaleLangs(carried))

			var got map[string]int
			require.NoError(t, json.Unmarshal([]byte(carried), &got))
			stale := map[string]bool{}
			for _, lang := range ExtractorVersionStaleLangs(stored) {
				stale[lang] = true
			}
			for lang, v := range current {
				if lang != postExtractionPolicySnapshotKey && !stale[lang] {
					assert.Equal(t, v, got[lang], "%s is current and is recorded as such", lang)
				}
			}
		})
	}
}

// #2526: with a stored Go version behind the running binary, a warm start
// that changed one file of four takes the scoped route, which restages only
// that file and skips the version scan. The watcher's finalization then wrote
// the current versions for the whole repository, so the next reconcile
// believed the other files current and never restaged them.
func TestScopedWarmStartLeavesStaleLanguageForTheNextReconcile(t *testing.T) {
	// Python, because the latest bump of Go restates its files.
	registry := func() *parser.Registry {
		reg := parser.NewRegistry()
		reg.Register(languages.NewPythonExtractor())
		return reg
	}
	root := t.TempDir()
	for i := range 4 {
		writeFile(t, filepath.Join(root, fmt.Sprintf("f%d.py", i)), fmt.Sprintf("def f%d():\n    pass\n", i))
	}
	entry := config.RepoEntry{Path: root, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	seed := NewMultiIndexer(graph.Store(store), registry(), search.NewNull(), cm, zap.NewNop())
	_, err = seed.IndexAll()
	require.NoError(t, err)
	seedIdx := seed.GetIndexer("repo")
	require.False(t, seedIdx.merkleEnabled(), "the scoped route under test is the non-Merkle one")
	prior := seedIdx.FileMtimes()

	state, found, err := store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	require.True(t, found)
	older := extractorVersionsSnapshot()
	older["python"]--
	require.GreaterOrEqual(t, older["python"], extractorRestateVersions["python"], "a plain bump, not a restating one")
	encoded, err := json.Marshal(older)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))

	changed := filepath.Join(root, "f0.py")
	writeFile(t, changed, "def f0():\n    f1()\n")
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(changed, later, later))

	warm := NewMultiIndexer(graph.Store(store), registry(), search.NewNull(), cm, zap.NewNop())
	_, err = warm.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	idx := warm.GetIndexer("repo")
	// What GitWatcher.finalizeReconcile and the poller run after the pass.
	idx.reconcileRepoIndexState(t.Context(), root, false)

	state, _, err = store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	assert.Contains(t, ExtractorVersionStaleLangs(state.ExtractorVersions), "python",
		"the scoped pass restaged one file, so Python must stay stale")

	next := NewMultiIndexer(graph.Store(store), registry(), search.NewNull(), cm, zap.NewNop())
	res, err := next.ReconcileRepoCtx(t.Context(), entry, idx.FileMtimes())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.StaleFileCount, 3, "the untouched files are restaged under the current extractor")
	state, _, err = store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	assert.Empty(t, ExtractorVersionStaleLangs(state.ExtractorVersions), "the whole-root restage records the current versions")
}
