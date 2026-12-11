package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// deferredLanguageProvider is a single-language provider that can fail or
// stop partial, counting how often the file-frontier pass reached it.
type deferredLanguageProvider struct {
	language string
	fail     bool
	partial  bool
	calls    int
}

func (p *deferredLanguageProvider) Name() string        { return "language-" + p.language }
func (p *deferredLanguageProvider) Languages() []string { return []string{p.language} }
func (p *deferredLanguageProvider) Available() bool     { return true }
func (p *deferredLanguageProvider) Close() error        { return nil }
func (p *deferredLanguageProvider) Enrich(g graph.Store, root string) (*semantic.EnrichResult, error) {
	return p.EnrichFile(g, root, "")
}
func (p *deferredLanguageProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	p.calls++
	if p.fail {
		return nil, fmt.Errorf("%s provider failed", p.language)
	}
	return &semantic.EnrichResult{Provider: p.Name(), Language: p.language, Partial: p.partial}, nil
}

// deferredLanguageFixture registers a go and a typescript provider and queues
// one pending file of each language as a file frontier on repo "r".
func deferredLanguageFixture(t *testing.T, goProvider, tsProvider *deferredLanguageProvider) (idx *Indexer, mi *MultiIndexer, goPath, tsPath string) {
	t.Helper()
	store := openTestSqlite(t)
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(goProvider)
	mgr.RegisterProvider(tsProvider)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })
	idx = New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("r")
	idx.SetRootPath(t.TempDir())
	idx.SetSemanticManager(mgr)
	goPath = seedWatchIndexedFile(t, store, "r", "a.go")
	tsPath = seedWatchIndexedFile(t, store, "r", "a.ts")
	node := store.GetFileNodes(tsPath)[0]
	node.Language = "typescript"
	store.AddBatch([]*graph.Node{node}, nil)
	idx.markPendingEnrichFiles([]string{goPath, tsPath})
	mi = newEmptyMultiIndexer(t, store)
	mi.indexers["r"] = idx
	return idx, mi, goPath, tsPath
}

// TestDeferredFileFrontier_FailedLanguageDoesNotBlockOthers: a file-frontier
// pass that hits a failing or partial language must still enrich the repo's
// other languages, discharge the files of the languages that completed, and
// keep only the failed language's files pending — in memory and on the
// durable ledger a restart resumes from.
func TestDeferredFileFrontier_FailedLanguageDoesNotBlockOthers(t *testing.T) {
	for _, mode := range []string{"error", "partial"} {
		t.Run(mode, func(t *testing.T) {
			goProvider := &deferredLanguageProvider{language: "go", fail: mode == "error", partial: mode == "partial"}
			tsProvider := &deferredLanguageProvider{language: "typescript"}
			idx, mi, goPath, _ := deferredLanguageFixture(t, goProvider, tsProvider)

			result := mi.RunDeferredPassesAllResult(context.Background())

			require.Error(t, result.EnrichErr, "the failed language must be reported")
			require.Equal(t, 1, goProvider.calls)
			require.Equal(t, 1, tsProvider.calls, "a later language must still run after a failed one")
			require.Equal(t, []string{goPath}, pendingLedger(t, idx),
				"the completed language's files leave the ledger; the failed ones stay")
			require.True(t, idx.pendingEnrich.Load(), "the failed language keeps the repo pending")
			files, full, _ := idx.deferredEnrichScope()
			require.False(t, full)
			require.Equal(t, []string{goPath}, files, "only the failed language is retried")

			resumed := New(idx.graph, newTestRegistry(), config.Default().Index, zap.NewNop())
			resumed.SetRepoPrefix("r")
			resumed.SetRootPath(idx.rootPath)
			resumed.SetSemanticManager(idx.semanticMgr)
			require.True(t, resumed.MaybeSeedPendingEnrich())
			files, full, _ = resumed.deferredEnrichScope()
			require.False(t, full)
			require.Equal(t, []string{goPath}, files, "a restart re-arms only the failed language")
		})
	}
}

// TestDeferredPasses_LostAdmissionReportsEnrichErr: a repo with required
// enrichment whose deferred attempt could not be admitted did not enrich, so
// the run must carry an error for it (warmup maps EnrichErr to
// enrichment_partial) and leave its pending work in place.
func TestDeferredPasses_LostAdmissionReportsEnrichErr(t *testing.T) {
	idx, mi, _, _ := deferredLanguageFixture(t,
		&deferredLanguageProvider{language: "go"}, &deferredLanguageProvider{language: "typescript"})
	idx.repositoryMutations().closeAdmission()

	result := mi.RunDeferredPassesAllResult(context.Background())

	require.Error(t, result.EnrichErr)
	require.True(t, idx.pendingEnrich.Load())
	require.Len(t, pendingLedger(t, idx), 2)
}
