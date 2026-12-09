package indexer

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// startupMarkProvider records whether each stage ran as startup's own
// enrichment (semantic.StartupCompile).
type startupMarkProvider struct {
	mu      sync.Mutex
	prepare []bool
	bind    []bool
	repo    []bool
}

func (p *startupMarkProvider) Name() string        { return "startup-mark" }
func (p *startupMarkProvider) Languages() []string { return []string{"go"} }
func (p *startupMarkProvider) Available() bool     { return true }
func (p *startupMarkProvider) Close() error        { return nil }
func (p *startupMarkProvider) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	return nil, nil
}
func (p *startupMarkProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}

func (p *startupMarkProvider) PrepareFileExportsContext(ctx context.Context, _, _ string, _ []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prepare = append(p.prepare, semantic.StartupCompile(ctx))
	return nil
}

func (p *startupMarkProvider) EnrichFilesContext(ctx context.Context, _ graph.Store, _, _ string, _ []string) (*semantic.EnrichResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bind = append(p.bind, semantic.StartupCompile(ctx))
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func (p *startupMarkProvider) EnrichRepoContext(ctx context.Context, _ graph.Store, _, _ string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.repo = append(p.repo, semantic.StartupCompile(ctx))
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func newStartupMarkIndexer(t *testing.T, p *startupMarkProvider) *Indexer {
	t.Helper()
	manager := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{{
			Name: p.Name(), Languages: p.Languages(), Priority: 1, Enabled: true,
		}},
	}, zap.NewNop())
	t.Cleanup(func() { _ = manager.Close() })
	manager.RegisterProvider(p)
	g := graph.New()
	idx := New(g, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("r")
	idx.SetRootPath(t.TempDir())
	idx.SetSemanticManager(manager)
	for i := range semantic.EnrichmentAdmissionFloor() + 1 {
		id := "r/main.go::F" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "r/main.go", Language: "go", RepoPrefix: "r"})
	}
	g.AddNode(&graph.Node{
		ID: "r/main.go", Kind: graph.KindFile, Name: "main.go",
		FilePath: "r/main.go", Language: "go", RepoPrefix: "r",
	})
	return idx
}

// The daemon warmup's deferred pool runs startup's own enrichment, so every
// provider stage it starts (export preparation, file binding, a whole-repo
// pass) carries the startup mark; the watcher's deferred pass never does, so
// an edit's load is not bounded or queued as startup work.
func TestStartupDeferredEnrichMarksStartupCompile(t *testing.T) {
	t.Run("file frontier", func(t *testing.T) {
		p := &startupMarkProvider{}
		idx := newStartupMarkIndexer(t, p)
		idx.markPendingEnrichFiles([]string{"r/main.go"})
		require.NoError(t, newEmptyMultiIndexer(t, idx.graph).runDeferredEnrichPoolErr(t.Context(), []*Indexer{idx}))
		assert.Equal(t, []bool{true}, p.prepare)
		assert.Equal(t, []bool{true}, p.bind)

		idx.markPendingEnrichFiles([]string{"r/main.go"})
		idx.runDeferredEnrich()
		assert.Equal(t, []bool{true, false}, p.bind, "the watcher's pass is not startup work")
	})
	t.Run("whole repository", func(t *testing.T) {
		p := &startupMarkProvider{}
		idx := newStartupMarkIndexer(t, p)
		idx.pendingEnrich.Store(true)
		require.NoError(t, newEmptyMultiIndexer(t, idx.graph).runDeferredEnrichPoolErr(t.Context(), []*Indexer{idx}))
		require.NotEmpty(t, p.repo)
		assert.True(t, p.repo[0])

		idx.pendingEnrich.Store(true)
		idx.runDeferredEnrich()
		require.Len(t, p.repo, 2)
		assert.False(t, p.repo[1], "the watcher's pass is not startup work")
	})
}
