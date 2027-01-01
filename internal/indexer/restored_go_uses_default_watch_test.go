//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
)

type goUseRefreshSpy struct {
	mu           sync.Mutex
	enrichCalls  [][]string
	refreshCalls [][]string
}

func (s *goUseRefreshSpy) Name() string        { return "go-use-refresh-spy" }
func (s *goUseRefreshSpy) Languages() []string { return []string{"go"} }
func (s *goUseRefreshSpy) Available() bool     { return true }
func (s *goUseRefreshSpy) Close() error        { return nil }

func (s *goUseRefreshSpy) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	return &semantic.EnrichResult{}, nil
}

func (s *goUseRefreshSpy) EnrichFile(_ graph.Store, _, filePath string) (*semantic.EnrichResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enrichCalls = append(s.enrichCalls, []string{filePath})
	return &semantic.EnrichResult{}, nil
}

func (s *goUseRefreshSpy) EnrichFilesContext(_ context.Context, _ graph.Store, _, _ string, filePaths []string) (*semantic.EnrichResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enrichCalls = append(s.enrichCalls, append([]string(nil), filePaths...))
	return &semantic.EnrichResult{}, nil
}

func (s *goUseRefreshSpy) RefreshFileUsesContext(_ context.Context, _ graph.Store, _, _ string, filePaths []string) (*semantic.EnrichResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshCalls = append(s.refreshCalls, append([]string(nil), filePaths...))
	return &semantic.EnrichResult{}, nil
}

func (s *goUseRefreshSpy) snapshot() (enrich, refresh [][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	enrich = make([][]string, len(s.enrichCalls))
	for i, call := range s.enrichCalls {
		enrich[i] = append([]string(nil), call...)
	}
	refresh = make([][]string, len(s.refreshCalls))
	for i, call := range s.refreshCalls {
		refresh[i] = append([]string(nil), call...)
	}
	return enrich, refresh
}

func TestRefreshRestoredGoUsesUnderDefaultWatch(t *testing.T) {
	newIdx := func(enabled, onWatch bool) (*Indexer, *goUseRefreshSpy) {
		g := graph.New()
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		cfg := config.Default().Index
		cfg.Workers = 2
		idx := New(g, reg, cfg, zap.NewNop())
		spy := &goUseRefreshSpy{}
		mgr := semantic.NewManager(semantic.Config{Enabled: enabled, EnrichOnWatch: onWatch}, zap.NewNop())
		mgr.RegisterProvider(spy)
		idx.SetSemanticManager(mgr)
		return idx, spy
	}

	t.Run("default watch skips ordinary rebound and refreshes restored", func(t *testing.T) {
		idx, spy := newIdx(true, false)
		assert.Nil(t, idx.refreshReboundGoUses([]string{"caller.go"}))
		enrich, refresh := spy.snapshot()
		assert.Empty(t, enrich)
		assert.Empty(t, refresh)

		got := idx.refreshRestoredGoUses([]string{"caller.go"})
		assert.Equal(t, []string{"caller.go"}, got)
		enrich, refresh = spy.snapshot()
		assert.Empty(t, enrich)
		assert.Equal(t, [][]string{{"caller.go"}}, refresh)
	})

	t.Run("disabled semantic manager skips restored refresh", func(t *testing.T) {
		idx, spy := newIdx(false, false)
		assert.Nil(t, idx.refreshRestoredGoUses([]string{"caller.go"}))
		enrich, refresh := spy.snapshot()
		assert.Empty(t, enrich)
		assert.Empty(t, refresh)
	})
}

func TestIndexFile_DefaultWatchRefreshesRestoredGoUses(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/restoretest\n\ngo 1.22\n"), 0o644))

	targetPath := filepath.Join(dir, "target.go")
	callerPath := filepath.Join(dir, "caller.go")
	targetSrc := []byte("package restoretest\n\nfunc Target() int { return 1 }\n")
	callerSrc := []byte("package restoretest\n\nvar fn = Target\n")
	require.NoError(t, os.WriteFile(targetPath, targetSrc, 0o644))
	require.NoError(t, os.WriteFile(callerPath, callerSrc, 0o644))

	g := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 2
	idx := New(g, reg, cfg, zap.NewNop())

	spy := &goUseRefreshSpy{}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: false}, zap.NewNop())
	mgr.RegisterProvider(spy)
	idx.SetSemanticManager(mgr)

	_, err := idx.Index(dir)
	require.NoError(t, err)

	// Delete and restore target.go under the default EnrichOnWatch=false setting.
	require.NoError(t, os.Remove(targetPath))
	idx.EvictFile(targetPath)
	require.NoError(t, os.WriteFile(targetPath, targetSrc, 0o644))
	require.NoError(t, idx.IndexFile(targetPath))

	enrich, refresh := spy.snapshot()
	assert.Empty(t, enrich, "ordinary watch enrichment must stay gated by semantic.enrich_on_watch")
	assert.Equal(t, [][]string{{"caller.go"}}, refresh, "restub round-trip restore must refresh caller Go Use edges under default watch settings")
}

func TestMultiWatcher_DefaultWatchRefreshesRestoredGoUses(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/restoretest\n\ngo 1.22\n")
	targetPath := filepath.Join(dir, "target.go")
	callerPath := filepath.Join(dir, "caller.go")
	targetSrc := "package restoretest\n\nfunc Target() int { return 1 }\n"
	callerSrc := "package restoretest\n\nvar fn = Target\n"
	writeTestFile(t, targetPath, targetSrc)
	writeTestFile(t, callerPath, callerSrc)

	g := graph.New()
	idx := newTestIndexer(g)
	idx.SetRepoPrefix("repo")
	spy := &goUseRefreshSpy{}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: false}, zap.NewNop())
	mgr.RegisterProvider(spy)
	idx.SetSemanticManager(mgr)

	_, err := idx.Index(dir)
	require.NoError(t, err)

	mi := &MultiIndexer{
		graph:    g,
		repos:    map[string]*RepoMetadata{"repo": {RepoPrefix: "repo", RootPath: dir, FileMtimes: idx.FileMtimes()}},
		indexers: map[string]*Indexer{"repo": idx},
		logger:   zap.NewNop(),
	}
	idx.repositoryMutationOwner = mi

	mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{"repo": {DebounceMs: 60000}}, zap.NewNop())
	require.NoError(t, err)
	w := mw.watchers["repo"]
	require.NotNil(t, w)
	w.degradedNoFsnotify = true
	t.Cleanup(func() { require.NoError(t, w.Stop()) })

	// Delete target.go through the daemon watcher path.
	require.NoError(t, os.Remove(targetPath))
	delTicket, err := w.EnqueueFileMutation(context.Background(), targetPath)
	require.NoError(t, err)
	delResult := awaitMutationSetTicket(t, delTicket)
	require.NoError(t, delResult.Err)
	require.True(t, delResult.Reindexed)

	// Restore target.go through the daemon watcher path under default EnrichOnWatch=false.
	writeTestFile(t, targetPath, targetSrc)
	restoreTicket, err := w.EnqueueFileMutation(context.Background(), targetPath)
	require.NoError(t, err)
	restoreResult := awaitMutationSetTicket(t, restoreTicket)
	require.NoError(t, restoreResult.Err)
	require.True(t, restoreResult.Reindexed)

	enrich, refresh := spy.snapshot()
	assert.Empty(t, enrich, "ordinary watch enrichment must stay gated by semantic.enrich_on_watch")
	assert.Equal(t, [][]string{{"repo/caller.go"}}, refresh, "daemon watcher multi-repo catchup must preserve restored Go files separately from rebound files under default watch settings")
}
