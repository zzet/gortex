//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func batchModuleIndexer(t *testing.T, store *store_sqlite.Store, entries ...config.RepoEntry) *MultiIndexer {
	t.Helper()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos(entries)
	mi := NewMultiIndexer(graph.Store(store), reg, search.NewNull(), cm, zap.NewNop())
	mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	return mi
}

type moduleRestartSource struct {
	source.ContentSource
	sourceOpens   atomic.Int64
	manifestOpens atomic.Int64
	failPath      string
}

func (s *moduleRestartSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	switch filepath.Ext(path) {
	case ".go", ".py", ".ts":
		s.sourceOpens.Add(1)
	}
	if path == "package.json" || path == "pyproject.toml" {
		s.manifestOpens.Add(1)
	}
	if path == s.failPath {
		return nil, source.FileMeta{}, syscall.EIO
	}
	return s.ContentSource.Open(path)
}

func observeModuleRestart(t *testing.T, mi *MultiIndexer, entry config.RepoEntry) *moduleRestartSource {
	t.Helper()
	fs, err := source.NewFilesystemSource(entry.Path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, fs.Close()) })
	src := &moduleRestartSource{ContentSource: fs}
	mi.newIndexer = func(g graph.Store, reg *parser.Registry, cfg config.IndexConfig, log *zap.Logger) *Indexer {
		idx := New(g, reg, cfg, log)
		idx.SetContentSource(src)
		return idx
	}
	return src
}

// batchModuleLinks lists the module links of one repository.
func batchModuleLinks(store *store_sqlite.Store, repo string) []string {
	var links []string
	for e := range store.EdgesByKind(graph.EdgeDependsOnModule) {
		if strings.HasPrefix(e.From, repo+"/") {
			links = append(links, fmt.Sprintf("%s -> %s (%s:%d)", e.From, e.To, e.FilePath, e.Line))
		}
	}
	slices.Sort(links)
	return links
}

// A start with several new repositories indexes them as a batch and leaves the
// contract pass for later. With the contract core installed, that pass has to
// link every package file to its modules, as the index of one repository does,
// and not only in a repository with a go.mod. A start that finds nothing
// changed owes no such pass and writes no link.
func TestBatchStartLinksModulesOfEveryPackageFile(t *testing.T) {
	repos := []struct {
		name       string
		files      map[string]string
		importNode string
	}{
		{"node", map[string]string{
			"package.json": `{"name": "node", "dependencies": {"express": "4.18.0"}}`,
			"app.ts":       "import express from \"express\"\n\nexport const app = express()\n",
		}, "node/app.ts::import::express"},
		{"python", map[string]string{
			"pyproject.toml": "[project]\nname = \"python\"\ndependencies = [\"requests==2.31.0\"]\n",
			"app.py":         "import requests\n\n\ndef fetch(url):\n    return requests.get(url)\n",
		}, "python/app.py::import::requests"},
		{"mixed", map[string]string{
			"go.mod":       "module example.test/mixed\n\ngo 1.24\n\nrequire example.test/dependency v1.0.0\n",
			"main.go":      "package mixed\n\nimport \"example.test/dependency\"\n\nfunc Main() { dependency.Run() }\n",
			"package.json": `{"name": "mixed", "dependencies": {"react": "18.2.0"}}`,
			"view.ts":      "import React from \"react\"\n\nexport const view = React\n",
		}, "mixed/view.ts::import::react"},
	}
	ctx := t.Context()
	var entries []config.RepoEntry
	want := make(map[string][]string)
	for _, repo := range repos {
		root := t.TempDir()
		for name, text := range repo.files {
			writeFile(t, filepath.Join(root, name), text)
		}
		entry := config.RepoEntry{Path: root, Name: repo.name}
		entries = append(entries, entry)

		single := openTestSqlite(t)
		_, err := batchModuleIndexer(t, single, entry).TrackRepoCtx(ctx, entry)
		require.NoError(t, err)
		want[repo.name] = batchModuleLinks(single, repo.name)
		require.Contains(t, strings.Join(want[repo.name], "\n"), repo.importNode+" -> ", "control: one repository's index links its import")
	}

	store := openTestSqlite(t)
	mi := batchModuleIndexer(t, store, entries...)
	mi.BeginParallelBatch()
	for _, entry := range entries {
		_, err := mi.TrackRepoCtx(ctx, entry)
		require.NoError(t, err)
	}
	require.NoError(t, mi.RunPreEnrichResolve(ctx, nil, nil))

	stopBeforeModules := func(t *testing.T, entries ...config.RepoEntry) *store_sqlite.Store {
		t.Helper()
		interrupted := openTestSqlite(t)
		first := batchModuleIndexer(t, interrupted, entries...)
		first.BeginParallelBatch()
		for _, entry := range entries {
			_, err := first.TrackRepoCtx(ctx, entry)
			require.NoError(t, err)
		}
		require.NoError(t, first.RunPreEnrichResolve(ctx, nil, nil))
		require.Equal(t, len(entries), first.SettleContractBitsOnGracefulStop())
		first.ResetBatch()
		return interrupted
	}

	t.Run("module recovery opens no extra source files", func(t *testing.T) {
		// A ContentSource uses snapshot receipts, so keep the working-tree
		// restart and its mtime checks on a separate store.
		interrupted := stopBeforeModules(t, entries...)
		// Measure the same unchanged graph with only the modules bit removed.
		control := batchModuleIndexer(t, interrupted, entries...)
		control.BeginParallelBatch()
		baseline := make(map[string]int64)
		for _, entry := range entries {
			row, ok := graph.FindRepoWork(interrupted.RepoWork(entry.Name), graph.RepoWorkDeferredPasses)
			require.True(t, ok && row.HasPass(graph.DeferredPassModules))
			require.NoError(t, interrupted.ClearRepoWorkPasses(entry.Name, row.Kind, graph.DeferredPassModules))
			src := observeModuleRestart(t, control, entry)
			_, err := control.ReconcileRepoCtx(ctx, entry, interrupted.LoadFileMtimes(entry.Name))
			require.NoError(t, err)
			baseline[entry.Name] = src.sourceOpens.Load()
			require.NoError(t, interrupted.BeginRepoWork(row))
		}
		control.ResetBatch()

		next := batchModuleIndexer(t, interrupted, entries...)
		next.BeginParallelBatch()
		for _, entry := range entries {
			src := observeModuleRestart(t, next, entry)
			_, err := next.ReconcileRepoCtx(ctx, entry, interrupted.LoadFileMtimes(entry.Name))
			require.NoError(t, err)
			assert.Positive(t, src.manifestOpens.Load(), entry.Name)
			assert.Equal(t, baseline[entry.Name], src.sourceOpens.Load(), entry.Name)
			assert.Equal(t, want[entry.Name], batchModuleLinks(interrupted, entry.Name), entry.Name)
			t.Logf("%s source opens: control=%d recovery=%d", entry.Name, baseline[entry.Name], src.sourceOpens.Load())
		}
		next.ResetBatch()
	})

	checkReadFailure := func(t *testing.T, store *store_sqlite.Store, restart *MultiIndexer, entry config.RepoEntry, manifest string, cause error) {
		t.Helper()
		core, logs := observer.New(zap.WarnLevel)
		restart.logger = zap.New(core)
		restart.BeginParallelBatch()
		defer restart.ResetBatch()
		result, err := restart.ReconcileRepoCtx(ctx, entry, store.LoadFileMtimes(entry.Name))
		require.NoError(t, err)
		require.NotNil(t, restart.GetIndexer(entry.Name))
		assert.False(t, result.FullRetrack)
		assert.Zero(t, result.StaleFileCount)
		assert.Zero(t, result.DeletedFileCount)
		assert.Empty(t, result.FailedFiles)
		assert.Empty(t, result.RearmedDeferredPasses)

		warnings := logs.FilterMessageSnippet("module links").All()
		require.Len(t, warnings, 1)
		fields := warnings[0].ContextMap()
		assert.Equal(t, entry.Name, fields["repo"])
		assert.Contains(t, fields["error"], manifest)
		assert.Contains(t, fields["error"], cause.Error())

		restart.RunDeferredPassesAllResult(ctx)
		durable, err := store_sqlite.ReadRepoWorkOutstanding(store.Path())
		require.NoError(t, err)
		row, ok := graph.FindRepoWork(durable[entry.Name], graph.RepoWorkDeferredPasses)
		require.True(t, ok && row.HasPass(graph.DeferredPassModules))
		assert.Empty(t, batchModuleLinks(store, entry.Name), "failed recovery published partial links")
	}

	t.Run("permission denied", func(t *testing.T) {
		node := entries[0]
		interrupted := stopBeforeModules(t, node)
		path := filepath.Join(node.Path, "package.json")
		restore := denyFileRead(t, path)
		_, readErr := os.ReadFile(path)
		if readErr == nil {
			t.Skip("process can still read the restricted manifest")
		}
		for range 2 {
			checkReadFailure(t, interrupted, batchModuleIndexer(t, interrupted, node), node, "package.json", readErr)
		}
		restore()

		next := batchModuleIndexer(t, interrupted, node)
		next.BeginParallelBatch()
		_, err := next.ReconcileRepoCtx(ctx, node, interrupted.LoadFileMtimes(node.Name))
		require.NoError(t, err)
		require.NotNil(t, next.GetIndexer(node.Name))
		next.ResetBatch()
		assert.Equal(t, want[node.Name], batchModuleLinks(interrupted, node.Name))
		_, pending := graph.FindRepoWork(interrupted.RepoWork(node.Name), graph.RepoWorkDeferredPasses)
		assert.False(t, pending)
		checkUnchangedModuleStart(t, interrupted, []config.RepoEntry{node}, want)
	})

	t.Run("late manifest read failure", func(t *testing.T) {
		node := config.RepoEntry{Name: "node", Path: t.TempDir()}
		for name, text := range repos[0].files {
			writeFile(t, filepath.Join(node.Path, name), text)
		}
		writeFile(t, filepath.Join(node.Path, "requirements.txt"), "requests==2.31.0\n")
		interrupted := stopBeforeModules(t, node)
		failed := batchModuleIndexer(t, interrupted, node)
		src := observeModuleRestart(t, failed, node)
		src.failPath = "requirements.txt"
		checkReadFailure(t, interrupted, failed, node, src.failPath, syscall.EIO)
		require.Positive(t, src.manifestOpens.Load(), "package.json was read before the failure")

		// The unchanged import must not retain a link to the old dependency.
		writeFile(t, filepath.Join(node.Path, "package.json"), `{"name":"node","dependencies":{"koa":"2.14.0"}}`)
		single := openTestSqlite(t)
		_, err := batchModuleIndexer(t, single, node).TrackRepoCtx(ctx, node)
		require.NoError(t, err)
		links := batchModuleLinks(single, node.Name)
		require.Len(t, links, 2)

		next := batchModuleIndexer(t, interrupted, node)
		next.BeginParallelBatch()
		result, err := next.ReconcileRepoCtx(ctx, node, interrupted.LoadFileMtimes(node.Name))
		require.NoError(t, err)
		assert.False(t, result.FullRetrack)
		next.RunDeferredPassesAllResult(ctx)
		next.ResetBatch()
		assert.Equal(t, links, batchModuleLinks(interrupted, node.Name))
		_, pending := graph.FindRepoWork(interrupted.RepoWork(node.Name), graph.RepoWorkDeferredPasses)
		assert.False(t, pending)
		checkUnchangedModuleStart(t, interrupted, []config.RepoEntry{node}, map[string][]string{node.Name: links})
	})

	t.Run("graceful stop before module census", func(t *testing.T) {
		node := entries[0]
		// A directory with a manifest name must not block working-tree recovery.
		require.NoError(t, os.Mkdir(filepath.Join(node.Path, "requirements.txt"), 0o755))
		interrupted := stopBeforeModules(t, entries...)
		mtimes := interrupted.LoadFileMtimes(node.Name)
		failed := batchModuleIndexer(t, interrupted, entries...)
		observeModuleRestart(t, failed, node).failPath = "package.json"
		checkReadFailure(t, interrupted, failed, node, "package.json", syscall.EIO)
		require.Equal(t, mtimes, interrupted.LoadFileMtimes(node.Name))

		next := batchModuleIndexer(t, interrupted, entries...)
		next.BeginParallelBatch()
		for _, entry := range entries {
			result, err := next.ReconcileRepoCtx(ctx, entry, interrupted.LoadFileMtimes(entry.Name))
			require.NoError(t, err)
			require.NotNil(t, next.GetIndexer(entry.Name), entry.Name)
			assert.False(t, result.FullRetrack, entry.Name)
			assert.Empty(t, result.ReparsedFiles, entry.Name)
			assert.Empty(t, result.RearmedDeferredPasses, entry.Name)
		}
		next.RunDeferredPassesAllResult(ctx)
		next.ResetBatch()
		for _, entry := range entries {
			assert.Equal(t, want[entry.Name], batchModuleLinks(interrupted, entry.Name), entry.Name)
			_, pending := graph.FindRepoWork(interrupted.RepoWork(entry.Name), graph.RepoWorkDeferredPasses)
			assert.False(t, pending, entry.Name)
		}
		checkUnchangedModuleStart(t, interrupted, entries, want)
	})

	mi.RunDeferredPassesAllResult(ctx)
	mi.EndBatch()
	for _, repo := range repos {
		assert.Equal(t, want[repo.name], batchModuleLinks(store, repo.name), repo.name)
	}

	checkUnchangedModuleStart(t, store, entries, want)
}

func checkUnchangedModuleStart(t *testing.T, store *store_sqlite.Store, entries []config.RepoEntry, want map[string][]string) {
	t.Helper()
	ctx := t.Context()
	token := store.BeginMutationReceipt()
	restarted := batchModuleIndexer(t, store, entries...)
	restarted.BeginParallelBatch()
	for _, entry := range entries {
		result, err := restarted.ReconcileRepoCtx(ctx, entry, store.LoadFileMtimes(entry.Name))
		require.NoError(t, err)
		assert.Zero(t, result.StaleFileCount, entry.Name)
		assert.Nil(t, restarted.GetIndexer(entry.Name).pendingContractReg, "an unchanged repository owes no contract pass: %s", entry.Name)
	}
	restarted.RunDeferredPassesAllResult(ctx)
	restarted.ResetBatch()
	receipt := store.EndMutationReceipt(token)
	assert.True(t, receipt.Complete, receipt.IncompleteReason)
	assert.Empty(t, receipt.ChangedFiles, "an unchanged start wrote links")
	for _, entry := range entries {
		assert.Equal(t, want[entry.Name], batchModuleLinks(store, entry.Name), entry.Name)
	}
}
