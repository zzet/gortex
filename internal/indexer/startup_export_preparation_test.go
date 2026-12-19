//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// coldExportProvider models the go-types provider over a cold build cache:
// the binding pass reads compiled exports, and compiling them takes longer
// than the semantic timeout. If nothing prepared them first, the binding pass
// compiles them itself, inside its own deadline.
type coldExportProvider struct {
	mu        sync.Mutex
	compile   time.Duration
	prepared  bool
	prepares  int
	binds     int
	bindAfter time.Duration // binding deadline left when the binding pass began
	// blockPrepare makes preparation wait for its context, announcing entry
	// on entered, so a test can cancel a startup pass mid-compile.
	blockPrepare bool
	entered      chan struct{}
	// entries counts every preparation that began; liveEntries those that
	// began on a context not yet done.
	entries, liveEntries int
	// enriches counts whole-repository passes.
	enriches int
}

func (p *coldExportProvider) Name() string        { return "cold-export" }
func (p *coldExportProvider) Languages() []string { return []string{"go"} }
func (p *coldExportProvider) Available() bool     { return true }
func (p *coldExportProvider) Close() error        { return nil }
func (p *coldExportProvider) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	p.mu.Lock()
	p.enriches++
	p.mu.Unlock()
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}
func (p *coldExportProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}

func (p *coldExportProvider) PrepareFileExportsContext(ctx context.Context, _, _ string, _ []string) error {
	p.mu.Lock()
	block := p.blockPrepare
	p.entries++
	if ctx.Err() == nil {
		p.liveEntries++
	}
	p.mu.Unlock()
	if block {
		close(p.entered)
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-time.After(p.compile):
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prepared = true
	p.prepares++
	return nil
}

func (p *coldExportProvider) EnrichFilesContext(ctx context.Context, _ graph.Store, _, _ string, _ []string) (*semantic.EnrichResult, error) {
	p.mu.Lock()
	p.binds++
	prepared := p.prepared
	if deadline, ok := ctx.Deadline(); ok {
		p.bindAfter = time.Until(deadline)
	}
	p.mu.Unlock()
	if !prepared {
		select {
		case <-time.After(p.compile):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

// Given a warm restart whose changed Go files need a compile that takes longer
// than semantic.timeout_seconds, when the daemon warmup's deferred enrichment
// pool runs the file frontier, then the exports are compiled first, outside
// the binding deadline, and the binding pass starts with its full timeout and
// completes. Before the fix the compile ran inside the binding deadline and
// the startup pass ended with a deadline error.
func TestStartupDeferredEnrichCompilesExportsOutsideBindingTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &coldExportProvider{compile: 3 * time.Second}
		manager := semantic.NewManager(semantic.Config{
			Enabled:        true,
			TimeoutSeconds: 2,
			Providers: []semantic.ProviderConfig{{
				Name: provider.Name(), Languages: provider.Languages(), Priority: 1, Enabled: true,
			}},
		}, zap.NewNop())
		defer func() { _ = manager.Close() }()
		manager.RegisterProvider(provider)

		g := graph.New()
		idx := New(g, newTestRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("r")
		idx.SetRootPath(t.TempDir())
		idx.SetSemanticManager(manager)
		g.AddNode(&graph.Node{
			ID: "r/main.go", Kind: graph.KindFile, Name: "main.go",
			FilePath: "r/main.go", Language: "go", RepoPrefix: "r",
		})
		idx.markPendingEnrichFiles([]string{"r/main.go"})

		mi := newEmptyMultiIndexer(t, g)
		require.NoError(t, mi.runDeferredEnrichPoolErr(t.Context(), []*Indexer{idx}),
			"the startup file pass must not spend its binding timeout compiling exports")

		assert.Equal(t, 1, provider.prepares, "exports are prepared once, before binding")
		assert.Equal(t, 1, provider.binds)
		assert.Equal(t, 2*time.Second, provider.bindAfter,
			"the binding deadline starts after export preparation")
		assert.False(t, idx.pendingEnrich.Load(), "the completed frontier is discharged")
	})
}

// newColdExportIndexer wires one repository with a pending one-file Go
// frontier to a manager whose only Go provider is p.
func newColdExportIndexer(t *testing.T, p *coldExportProvider) (*Indexer, *semantic.Manager) {
	t.Helper()
	manager := semantic.NewManager(semantic.Config{
		Enabled:        true,
		TimeoutSeconds: 2,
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
	g.AddNode(&graph.Node{
		ID: "r/main.go", Kind: graph.KindFile, Name: "main.go",
		FilePath: "r/main.go", Language: "go", RepoPrefix: "r",
	})
	idx.markPendingEnrichFiles([]string{"r/main.go"})
	return idx, manager
}

// Given a startup deferred pass compiling exports for a cold build cache, when
// the daemon cancels the warmup context (a stop during startup), then the pass
// returns promptly with the cancellation, keeps the frontier pending, and
// frees the export slot for the next startup pass.
func TestStartupDeferredEnrichStopsOnWarmupCancel(t *testing.T) {
	provider := &coldExportProvider{blockPrepare: true, entered: make(chan struct{})}
	idx, manager := newColdExportIndexer(t, provider)
	mi := newEmptyMultiIndexer(t, idx.graph)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := mi.beginDeferredPasses(ctx, nil, []*Indexer{idx}, true)
	select {
	case <-provider.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("export preparation never started")
	}
	cancel()
	done := make(chan DeferredPassesResult, 1)
	go func() { done <- run.FinishTailResult() }()
	var result DeferredPassesResult
	select {
	case result = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the startup pass did not stop after the warmup context was cancelled")
	}
	require.ErrorIs(t, result.EnrichErr, context.Canceled)
	assert.Zero(t, provider.binds, "a cancelled preparation does not bind")
	assert.True(t, idx.pendingEnrich.Load(), "the cancelled frontier stays pending")

	provider.mu.Lock()
	provider.blockPrepare = false
	provider.mu.Unlock()
	again, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	_, err := manager.EnrichStartupFilesContext(again, idx.graph, "r", idx.rootPath, "go", []string{"r/main.go"})
	require.NoError(t, err, "the cancelled pass released the export slot")
	assert.Equal(t, 1, provider.prepares)
}

// Given a startup deferred pass compiling exports for a cold build cache, when
// the repository is untracked (its enrichment fence withdrawn), then the
// preparation stops at once instead of running out its own deadline, nothing
// binds, and the withdrawn pass reports no error: the startup form runs under
// the fence's context as well as the warmup's.
func TestStartupDeferredEnrichExportPreparationStopsOnWithdraw(t *testing.T) {
	provider := &coldExportProvider{blockPrepare: true, entered: make(chan struct{})}
	idx, manager := newColdExportIndexer(t, provider)

	passErr := make(chan error, 1)
	go func() { passErr <- idx.runDeferredEnrichErr(t.Context(), true) }()
	select {
	case <-provider.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("export preparation never started")
	}
	idx.withdrawDeferredEnrichment()
	select {
	case err := <-passErr:
		require.NoError(t, err, "a withdrawn repository has no enrichment left to report")
	case <-time.After(10 * time.Second):
		t.Fatal("export preparation kept running after the repository's enrichment was withdrawn")
	}
	assert.Zero(t, provider.binds, "a withdrawn preparation does not bind")
	assert.True(t, idx.pendingEnrich.Load(), "the withdrawn pass leaves its pending marker set")

	provider.mu.Lock()
	provider.blockPrepare = false
	provider.mu.Unlock()
	again, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	_, err := manager.EnrichStartupFilesContext(again, idx.graph, "r", idx.rootPath, "go", []string{"r/main.go"})
	require.NoError(t, err, "the withdrawn pass released the export slot")
	assert.Equal(t, 1, provider.prepares)
}

// Given a daemon stop that cancelled the warmup before its deferred pool ran,
// when the pool reaches its repositories, then none of them starts a pass:
// nothing prepares exports, binds or enriches a whole repository (a pass only
// the fence bounds), every pending marker stays set, and the pool reports the
// cancellation.
func TestStartupDeferredEnrichPoolStartsNothingAfterWarmupCancel(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	repos := func() ([]*coldExportProvider, []*Indexer) {
		var providers []*coldExportProvider
		var indexers []*Indexer
		for i := range 6 {
			provider := &coldExportProvider{}
			idx, _ := newColdExportIndexer(t, provider)
			if i%2 == 1 {
				idx.markPendingEnrichFull()
			}
			providers = append(providers, provider)
			indexers = append(indexers, idx)
		}
		return providers, indexers
	}

	// With a live warmup, the full-scope repositories do enrich.
	live, liveIndexers := repos()
	require.NoError(t, newEmptyMultiIndexer(t, liveIndexers[0].graph).runDeferredEnrichPoolErr(t.Context(), liveIndexers))
	for i, provider := range live {
		require.Equal(t, i%2, provider.enriches, "repository %d whole-repository passes with a live warmup", i)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	providers, indexers := repos()
	err := newEmptyMultiIndexer(t, indexers[0].graph).runDeferredEnrichPoolErr(ctx, indexers)

	require.ErrorIs(t, err, context.Canceled)
	for i, provider := range providers {
		assert.Zero(t, provider.entries, "repository %d started a pass after the warmup was cancelled", i)
		assert.Zero(t, provider.binds, "repository %d bound after the warmup was cancelled", i)
		assert.Zero(t, provider.enriches, "repository %d enriched after the warmup was cancelled", i)
		assert.True(t, indexers[i].pendingEnrich.Load(), "repository %d lost its pending marker", i)
	}
}

// Given a startup pass called with a warmup context that is already
// cancelled, then its export preparation never sees a live context: the
// startup context is cancelled before the pass starts, not later by the
// goroutine that context.AfterFunc spawns for a done context.
func TestStartupDeferredEnrichPassStartsCancelledWhenWarmupAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i := range 50 {
		provider := &coldExportProvider{}
		idx, _ := newColdExportIndexer(t, provider)

		err := idx.runDeferredEnrichErr(ctx, true)

		require.ErrorIs(t, err, context.Canceled, "pass %d", i)
		require.Zero(t, provider.liveEntries, "pass %d prepared exports on a live context", i)
		require.Zero(t, provider.binds, "pass %d bound", i)
		require.True(t, idx.pendingEnrich.Load(), "pass %d lost its pending marker", i)
	}
}

// The watcher's deferred pass keeps the plain file entry point: its build
// cache is warm after startup, so it never pays for a separate export stage.
func TestWatcherDeferredEnrichDoesNotPrepareExports(t *testing.T) {
	provider := &coldExportProvider{}
	idx, _ := newColdExportIndexer(t, provider)

	idx.runDeferredEnrich()

	assert.Zero(t, provider.prepares)
	assert.Equal(t, 1, provider.binds)
}
