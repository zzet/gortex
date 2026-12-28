//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// Given a Go repository whose stored rows carry a go-types confirmation and
// whose stored "go" extractor version predates the last bump that must
// restate Go files, when the repository is reconciled, then its unchanged Go
// files are re-derived from source without reusing the prior resolutions
// (the confirmation is gone) and queued for semantic enrichment again. A
// directory discovery cannot read keeps the repository-wide snapshot
// unstamped, but the restated language is stamped on its own, so the next
// reconcile does not restate it again.
func TestGoExtractorBumpRestatesFilesAndQueuesGoTypes(t *testing.T) {
	t.Run("clean", func(t *testing.T) { testGoExtractorBumpRestates(t, false) })
	t.Run("unreadable_dir", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory permissions do not make a directory unreadable on Windows")
		}
		testGoExtractorBumpRestates(t, true)
	})
}

func testGoExtractorBumpRestates(t *testing.T, unreadableDir bool) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "main.go"), "package sample\n\nfunc Alpha() {}\n\nfunc Beta() { Alpha() }\n")
	entry := config.RepoEntry{Path: root, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	seed := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = seed.IndexAll()
	require.NoError(t, err)
	seedIdx := seed.GetIndexer("repo")
	prior := seedIdx.FileMtimes()

	call := func() *graph.Edge {
		t.Helper()
		for _, e := range store.GetOutEdges(seedIdx.prefixPath("main.go") + "::Beta") {
			if e.Kind == graph.EdgeCalls {
				return e
			}
		}
		t.Fatal("Beta's call edge is missing")
		return nil
	}
	confirmed := call()
	confirmed.Confidence, confirmed.ConfidenceLabel = 1.0, "EXTRACTED"
	if confirmed.Meta == nil {
		confirmed.Meta = map[string]any{}
	}
	confirmed.Meta["semantic_source"] = "go-types"
	store.PersistEdgeAttributesBatch([]*graph.Edge{confirmed})
	require.Equal(t, "go-types", call().Meta["semantic_source"])

	// The snapshot of the binary before the last restating "go" bump.
	state, found, err := store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	require.True(t, found)
	older := extractorVersionsSnapshot()
	older["go"] = extractorRestateVersions["go"] - 1
	encoded, err := json.Marshal(older)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))

	if unreadableDir {
		locked := filepath.Join(root, "locked")
		require.NoError(t, os.MkdirAll(locked, 0o755))
		writeFile(t, filepath.Join(locked, "x.go"), "package locked\n")
		require.NoError(t, os.Chmod(locked, 0))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if _, err := os.ReadDir(locked); err == nil {
			t.Skip("directory permissions are not enforced for this user")
		}
	}

	restarted := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = restarted.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)

	assert.Nil(t, call().Meta["semantic_source"], "the restage re-derives the file instead of keeping the prior confirmation")
	idx := restarted.GetIndexer("repo")
	files, _, _ := idx.deferredEnrichScope()
	assert.True(t, idx.pendingEnrich.Load(), "the restated files are queued for semantic enrichment")
	assert.Contains(t, files, idx.prefixPath("main.go"))

	state, _, err = store.GetRepoIndexState(seedIdx.repoPrefix)
	require.NoError(t, err)
	assert.NotContains(t, ExtractorVersionStaleLangs(state.ExtractorVersions), "go", "the restage fires once per bump")
	if !unreadableDir {
		assert.Empty(t, ExtractorVersionStaleLangs(state.ExtractorVersions))
	}
}

// compilerLinks returns the links the Go compiler check confirmed and the
// ones it added, as "from kind to:line".
func compilerLinks(store *store_sqlite.Store) (confirmed, added []string) {
	for _, e := range store.GetRepoEdges("repo") {
		if e.Meta["semantic_source"] != "go-types" {
			continue
		}
		link := fmt.Sprintf("%s %s %s:%d", e.From, e.Kind, e.To, e.Line)
		if _, ok := e.Meta["confirmed_from_origin"]; ok {
			confirmed = append(confirmed, link)
		} else {
			added = append(added, link)
		}
	}
	sort.Strings(confirmed)
	sort.Strings(added)
	return confirmed, added
}

// setStoredGoVersion makes the store look as if an older binary had indexed
// its Go files.
func setStoredGoVersion(t *testing.T, store *store_sqlite.Store, version int) {
	t.Helper()
	state, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	versions := extractorVersionsSnapshot()
	versions["go"] = version
	encoded, err := json.Marshal(versions)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))
}

// goTypesStart is one daemon start: load the repository, look for unfinished
// work, then run the deferred passes. A stopped start ends before those.
func goTypesStart(t *testing.T, store *store_sqlite.Store, cm *config.ConfigManager, entry config.RepoEntry, prior map[string]int64, stopped bool) *Indexer {
	t.Helper()
	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	mi.SetSemanticManager(goTypesManager(t))
	mi.BeginParallelBatch()
	var err error
	if prior == nil {
		_, err = mi.TrackRepoCtx(t.Context(), entry)
	} else {
		_, err = mi.ReconcileRepoCtx(t.Context(), entry, prior)
	}
	require.NoError(t, err)
	mi.SeedPendingEnrichAll()
	if !stopped {
		require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
		require.NoError(t, mi.RunDeferredPassesAllResult(t.Context()).EnrichErr)
	}
	return mi.GetIndexer("repo")
}

// Given a committed Go repository with links the compiler check confirmed and
// links it added, when a newer binary whose Go extractor version changed reads
// the unchanged files again, then the same start checks the whole repository
// and both kinds of links are back. That also holds when a file changed while
// no daemon ran, and when the start was stopped before the check: the old
// completion marker names the same commit, so it must not count. Once the
// check has run, the next start owes nothing.
func TestExtractorUpgradeRestoresCompilerLinks(t *testing.T) {
	// The fixture is below the enrichment admission floor.
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, tc := range []struct {
		name                         string
		stopped                      bool
		changedBefore, changedAtStop bool
	}{
		{name: "clean"},
		{name: "file_changed_before_upgrade", changedBefore: true},
		{name: "stopped", stopped: true},
		{name: "stopped_then_file_changed", stopped: true, changedAtStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := commitGitRepo(t)
			writeFile(t, filepath.Join(root, "go.mod"), "module example.com/sample\n\ngo 1.22\n")
			writeFile(t, filepath.Join(root, "main.go"), "package main\n\nvar limit = 3\n\nfunc main() { helper() }\n\nfunc helper() int { return limit }\n")
			for _, name := range []string{"other", "third", "fourth", "fifth"} {
				writeFile(t, filepath.Join(root, name+".go"), "package main\n\nfunc "+name+"() {}\n")
			}
			runGit(t, root, "add", ".")
			runGit(t, root, "commit", "-q", "-m", "sample")
			entry := config.RepoEntry{Path: root, Name: "repo"}
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{entry})
			store := openTestSqlite(t)
			change := func(text string) {
				writeFile(t, filepath.Join(root, "other.go"), "package main\n\n// "+text+"\nfunc other() {}\n")
			}

			prior := goTypesStart(t, store, cm, entry, nil, false).FileMtimes()
			confirmed, added := compilerLinks(store)
			require.Contains(t, confirmed, "repo/main.go::main calls repo/main.go::helper:5")
			require.Contains(t, added, "repo/main.go::helper references repo/main.go::limit:7")

			setStoredGoVersion(t, store, extractorRestateVersions["go"]-1)
			if tc.changedBefore {
				change("changed before the upgrade")
			}
			if tc.stopped {
				prior = goTypesStart(t, store, cm, entry, prior, true).FileMtimes()
				if tc.changedAtStop {
					change("changed after the stop")
				}
			}
			prior = goTypesStart(t, store, cm, entry, prior, false).FileMtimes()
			gotConfirmed, gotAdded := compilerLinks(store)
			assert.Equal(t, confirmed, gotConfirmed, "links the compiler check confirmed")
			assert.Equal(t, added, gotAdded, "links the compiler check added")

			assert.Empty(t, store.RepoWork("repo"))
			next := goTypesStart(t, store, cm, entry, prior, true)
			assert.False(t, next.pendingEnrich.Load(), "the check runs once per upgrade")
		})
	}
}

// Given a repository whose extractor versions are current, when one file
// changed while no daemon ran, then the next start queues only that file for
// semantic enrichment and records no whole-repository check.
func TestOfflineChangeQueuesOnlyItsFile(t *testing.T) {
	entry, cm := workTestRepo(t)
	for _, name := range []string{"other.go", "third.go", "fourth.go"} {
		writeFile(t, filepath.Join(entry.Path, name), "package sample\n")
	}
	store := openTestSqlite(t)
	prior := goTypesStart(t, store, cm, entry, nil, false).FileMtimes()

	writeFile(t, filepath.Join(entry.Path, "other.go"), "package sample\n\nfunc Gamma() {}\n")
	files, full, _ := goTypesStart(t, store, cm, entry, prior, true).deferredEnrichScope()
	assert.False(t, full)
	assert.Equal(t, []string{"repo/other.go"}, files)
	assert.Empty(t, store.RepoWork("repo"))
}

// Given a repository whose completed check is recorded for a commit, when the
// check is owed again, then a base copied from the repository at that commit
// does not claim the compiler's links.
func TestCopiedBaseDoesNotClaimAnOwedCompilerCheck(t *testing.T) {
	store := openTestSqlite(t)
	builder := builderNewBuilder(store)
	builder.Semantic = goTypesManager(t)
	builder.Semantic.RecordRepoEnrichmentComplete(store, "repo", "c1", false)
	require.True(t, builder.copiedCorpusTypes("repo", "c1").complete)

	require.NoError(t, store.BeginRepoWork(graph.RepoWork{
		RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses, Passes: []string{graph.DeferredPassEnrich},
	}))
	require.False(t, builder.copiedCorpusTypes("repo", "c1").complete)
}
