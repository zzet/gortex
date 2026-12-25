//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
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

	t.Run("graceful stop before module census", func(t *testing.T) {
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

		next := batchModuleIndexer(t, interrupted, entries...)
		next.BeginParallelBatch()
		for _, entry := range entries {
			result, err := next.ReconcileRepoCtx(ctx, entry, interrupted.LoadFileMtimes(entry.Name))
			require.NoError(t, err)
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
