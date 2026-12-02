package indexer

import (
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// reindexCountingSQLiteStore embeds *store_sqlite.Store so every optional
// SQLite capability stays promoted, and counts the re-keys that touch edges
// recorded in one watched file. Each override delegates straight to the
// embedded store, never to another method of the wrapper.
type reindexCountingSQLiteStore struct {
	*store_sqlite.Store
	watchFile string

	mu          sync.Mutex
	watched     int
	aliasInputs int
}

func (s *reindexCountingSQLiteStore) note(batch []graph.EdgeReindex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, move := range batch {
		if move.Edge != nil && move.Edge.FilePath == s.watchFile {
			s.watched++
		}
	}
}

func (s *reindexCountingSQLiteStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.note(batch)
	s.Store.ReindexEdges(batch)
}

func (s *reindexCountingSQLiteStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	s.note(batch)
	return s.Store.ReindexEdgesApplied(batch)
}

func (s *reindexCountingSQLiteStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	s.note(batch)
	return s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

func (s *reindexCountingSQLiteStore) SetTSAliasInputs(repoPrefix string, payload map[string]string) error {
	s.mu.Lock()
	s.aliasInputs++
	s.mu.Unlock()
	return s.Store.SetTSAliasInputs(repoPrefix, payload)
}

func (s *reindexCountingSQLiteStore) counts() (watched, aliasInputs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watched, s.aliasInputs
}

func newReindexCountingIndexer(t *testing.T, watchFile string) (*Indexer, *reindexCountingSQLiteStore) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	wrapped := &reindexCountingSQLiteStore{Store: store, watchFile: watchFile}
	var g graph.Store = wrapped
	_, ok := g.(graph.MutationReceiptStore)
	require.True(t, ok, "wrapper must keep graph.MutationReceiptStore")
	_, ok = g.(graph.RefFactsRebuilder)
	require.True(t, ok, "wrapper must keep graph.RefFactsRebuilder")
	_, ok = g.(aliasStateStore)
	require.True(t, ok, "wrapper must keep aliasStateStore")
	_, ok = g.(resolutionInputStore)
	require.True(t, ok, "wrapper must keep resolutionInputStore")
	_, ok = g.(interface{ JSModuleDependents(string) []*graph.Edge })
	require.True(t, ok, "wrapper must keep the JS module dependency index")

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 1
	return New(wrapped, reg, cfg, zap.NewNop()), wrapped
}

const (
	parityTSConfigBase = `{"compilerOptions":{"baseUrl":"."}}`
	parityTSConfig     = `{"extends":"./tsconfig.base.json","compilerOptions":{"paths":{"@/*":["src/*"]}}}`
	parityConsumer     = "import { Example, missing } from '@/provider'\n" +
		"export function Use(): number { missing(); return Example(); }\n"
	parityProviderBase = "export function Example(): number { return localA(); }\n" +
		"export function Caller(): number { return Example(); }\n" +
		"export function Other(x: number): number { return x; }\n" +
		"function localA(): number { return 1; }\n" +
		"function localB(): number { return 2; }\n"
)

// A non-Nuxt TypeScript save that keeps the provider's exports must not
// restub, park or re-resolve the importer: its import and call edges into
// the surviving export are carried, and only the edited file is resolved.
func TestNonNuxtTS_SurvivingExportEditHasZeroRestubAndOneFileScope(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.base.json"), parityTSConfigBase)
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), parityTSConfig)
	provider := filepath.Join(root, "src", "provider.ts")
	writeFileMk(t, provider, parityProviderBase)
	writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), parityConsumer)

	idx, store := newReindexCountingIndexer(t, "src/consumer.ts")
	_, err := idx.Index(root)
	require.NoError(t, err)
	g := idx.Graph()

	requireConsumerBound := func(step string) {
		t.Helper()
		var imports, calls int
		for _, e := range g.GetOutEdges("src/consumer.ts") {
			if e.Kind == graph.EdgeImports && e.To == "src/provider.ts::Example" {
				imports++
			}
		}
		for _, e := range g.GetOutEdges(fnNodeID(t, g, "src/consumer.ts", "Use")) {
			if e.Kind == graph.EdgeCalls && e.To == "src/provider.ts::Example" {
				calls++
				require.Equal(t, "src/provider", e.Meta[graph.JSBindingModuleMeta], step)
			}
		}
		require.Equal(t, 1, imports, "%s: consumer import of Example", step)
		require.Equal(t, 1, calls, "%s: consumer call of Example", step)
	}
	requireConsumerBound("initial")

	var hookMu sync.Mutex
	var resolveFiles []string
	reindexBeforeResolve := -1
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind != "resolve" {
			return
		}
		hookMu.Lock()
		defer hookMu.Unlock()
		resolveFiles = append(resolveFiles, files...)
		if reindexBeforeResolve < 0 {
			reindexBeforeResolve, _ = store.counts()
		}
	}
	watchedBase, aliasBase := store.counts()

	edits := []struct {
		name    string
		content string
	}{
		{"body-only", "export function Example(): number { return localB(); }\n" +
			"export function Caller(): number { return Example(); }\n" +
			"export function Other(x: number): number { return x; }\n" +
			"function localA(): number { return 1; }\n" +
			"function localB(): number { return 2; }\n"},
	}
	for _, edit := range edits {
		hookMu.Lock()
		resolveFiles, reindexBeforeResolve = nil, -1
		hookMu.Unlock()
		advanceMtimeWrite(t, provider, edit.content)
		res, err := idx.incrementalPointWatcherPath(root, provider)
		require.NoError(t, err, edit.name)
		require.Equal(t, 1, res.StaleFileCount, edit.name)
		require.Zero(t, res.DerivedInvalidation.InertFiles, edit.name)
		require.Zero(t, res.DerivedInvalidation.MetadataOnlyFiles, edit.name)

		watched, aliasInputs := store.counts()
		hookMu.Lock()
		gotResolve := appendUniqueSorted(nil, resolveFiles...)
		before := reindexBeforeResolve
		hookMu.Unlock()
		require.Equal(t, watchedBase, before, "%s: no consumer re-key before resolve", edit.name)
		require.Equal(t, watchedBase, watched, "%s: no consumer re-key at all", edit.name)
		require.Equal(t, []string{"src/provider.ts"}, gotResolve, "%s: resolve scope", edit.name)
		files := append([]string(nil), res.DerivedInvalidation.Files...)
		sort.Strings(files)
		require.Equal(t, []string{"src/provider.ts"}, files, "%s: derived scope", edit.name)
		_ = aliasInputs
		_ = aliasBase
		requireConsumerBound(edit.name)
	}
}
