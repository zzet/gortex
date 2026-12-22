//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// heldComputeProvider stands in for a compiler-backed provider. Its compute
// for the held repository ignores cancellation until the test releases it,
// the way a go/packages load in flight does. Its apply follows the provider
// contract: take the resolve mutex, re-check the pass context, admit the
// write through semantic.BeginApply, then write one node and one edge for the
// repository.
type heldComputeProvider struct {
	hold      string
	computing chan struct{}
	release   chan struct{}

	mu      sync.Mutex
	applied map[string]bool
}

func newHeldComputeProvider(hold string) *heldComputeProvider {
	return &heldComputeProvider{
		hold:      hold,
		computing: make(chan struct{}),
		release:   make(chan struct{}),
		applied:   map[string]bool{},
	}
}

func (p *heldComputeProvider) Name() string        { return "held-compute" }
func (p *heldComputeProvider) Languages() []string { return []string{"go"} }
func (p *heldComputeProvider) Available() bool     { return true }
func (p *heldComputeProvider) Close() error        { return nil }

func (p *heldComputeProvider) Enrich(g graph.Store, repoRoot string) (*semantic.EnrichResult, error) {
	return p.EnrichRepoContext(context.Background(), g, "", repoRoot, nil)
}

func (p *heldComputeProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func (p *heldComputeProvider) EnrichRepoContext(ctx context.Context, g graph.Store, repoPrefix, _ string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	// Compute reads its projection first, as a real provider does.
	var anchor *graph.Node
	for _, node := range g.GetRepoNodes(repoPrefix) {
		if node.Kind == graph.KindFunction {
			anchor = node
			break
		}
	}
	if anchor == nil {
		return nil, os.ErrNotExist
	}
	if repoPrefix == p.hold {
		close(p.computing)
		<-p.release
	}
	mu := g.ResolveMutex()
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return &semantic.EnrichResult{Provider: p.Name(), Language: "go", Partial: true, AbortReason: err.Error()}, nil
	}
	release, ok := semantic.BeginApply(ctx)
	if !ok {
		return &semantic.EnrichResult{Provider: p.Name(), Language: "go", Partial: true, AbortReason: semantic.ErrApplyWithdrawn.Error()}, nil
	}
	defer release()
	node := enrichedNode(repoPrefix)
	g.AddBatch([]*graph.Node{node}, []*graph.Edge{{
		From: node.ID, To: anchor.ID, Kind: graph.EdgeCalls,
		FilePath: node.FilePath, Line: 1, Origin: graph.OriginLSPResolved,
	}})
	p.mu.Lock()
	p.applied[repoPrefix] = true
	p.mu.Unlock()
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go", EdgesAdded: 1}, nil
}

func (p *heldComputeProvider) didApply(repoPrefix string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.applied[repoPrefix]
}

func enrichedNode(repoPrefix string) *graph.Node {
	return &graph.Node{
		ID:         repoPrefix + "/enriched.go::Enriched",
		Kind:       graph.KindFunction,
		Name:       "Enriched",
		FilePath:   repoPrefix + "/enriched.go",
		StartLine:  1,
		EndLine:    1,
		Language:   "go",
		RepoPrefix: repoPrefix,
	}
}

// Untracking a repository while its deferred semantic enrichment is computing
// must withdraw that enrichment rather than wait for it: the untrack returns
// while the compute is still running, the enrichment's later apply writes
// nothing, and no node or edge of the repository survives both. Another
// repository's enrichment is unaffected.
func TestUntrackWithdrawsInFlightDeferredEnrichment(t *testing.T) {
	cases := map[string]func(ctx context.Context, f *lifecycleFixture, entry config.RepoEntry) error{
		"confirmed": func(ctx context.Context, f *lifecycleFixture, entry config.RepoEntry) error {
			preview, err := f.lc.PreviewUntrack(ctx, entry.Path)
			if err != nil {
				return err
			}
			_, err = f.lc.ApplyConfirmedUntrack(ctx, preview)
			return err
		},
		"legacy": func(ctx context.Context, f *lifecycleFixture, entry config.RepoEntry) error {
			_, _, err := f.mi.UntrackRepoChecked(ctx, entry.Name)
			return err
		},
	}
	for name, untrack := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
			f := newLifecycleFixture(t)
			t.Cleanup(f.close)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			entries := map[string]config.RepoEntry{}
			for _, repo := range []string{"a", "b"} {
				root := filepath.Join(f.dir, repo)
				require.NoError(t, os.Mkdir(root, 0o700))
				writeFile(t, filepath.Join(root, repo+".go"), "package "+repo+"\n\nfunc F() {}\n")
				entries[repo] = config.RepoEntry{Path: root, Name: repo}
				_, err := f.mi.TrackRepoCtx(ctx, entries[repo])
				require.NoError(t, err)
			}

			provider := newHeldComputeProvider("a")
			mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
			mgr.RegisterProvider(provider)
			f.mi.mu.RLock()
			idxA, idxB := f.mi.indexers["a"], f.mi.indexers["b"]
			f.mi.mu.RUnlock()
			require.NotNil(t, idxA)
			require.NotNil(t, idxB)
			for _, idx := range []*Indexer{idxA, idxB} {
				idx.SetSemanticManager(mgr)
				idx.pendingEnrich.Store(true)
			}

			poolA := make(chan error, 1)
			go func() { poolA <- f.mi.runDeferredEnrichPoolErr(ctx, []*Indexer{idxA}) }()
			select {
			case <-provider.computing:
			case <-ctx.Done():
				t.Fatal("a's enrichment never started computing")
			}
			// b enriches while a is still computing, and finishes before the
			// untrack starts: the purge refuses when any payload input moved
			// since it planned, so b's write must not land in that window.
			require.NoError(t, f.mi.runDeferredEnrichPoolErr(ctx, []*Indexer{idxB}))
			require.True(t, provider.didApply("b"))

			type untrackOutcome struct {
				elapsed time.Duration
				err     error
			}
			untrackDone := make(chan untrackOutcome, 1)
			go func() {
				start := time.Now()
				err := untrack(ctx, f, entries["a"])
				untrackDone <- untrackOutcome{time.Since(start), err}
			}()
			select {
			case out := <-untrackDone:
				require.NoError(t, out.err)
				t.Logf("untrack during a's enrichment compute took %s", out.elapsed)
			case <-time.After(10 * time.Second):
				close(provider.release)
				t.Fatal("untrack waited for a's enrichment compute instead of withdrawing it")
			}
			close(provider.release)
			select {
			case err := <-poolA:
				// A withdrawn repository has no enrichment left to report.
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("a's enrichment pool never finished")
			}

			if provider.didApply("a") {
				t.Error("a's enrichment applied after a was untracked")
			}
			require.Nil(t, f.mi.GetMetadata("a"))
			for _, node := range f.store.GetRepoNodes("a") {
				t.Errorf("untracked repository a has node %s (%s) after its enrichment finished", node.ID, node.Kind)
			}
			if edges := f.store.GetOutEdges(enrichedNode("a").ID); len(edges) > 0 {
				t.Errorf("untracked repository a has %d enrichment edges after its enrichment finished", len(edges))
			}
			require.NotNil(t, f.store.GetNode(enrichedNode("b").ID), "b's enrichment node is gone")
			require.Len(t, f.store.GetOutEdges(enrichedNode("b").ID), 1, "b's enrichment edge is gone")
		})
	}
}

// A teardown whose purge does not commit reopens the fence. The pass it
// cancelled did not finish and the repository is still tracked, so the pass
// reports its error and stays pending instead of passing as withdrawn. That
// holds for a pass of an indexer a re-index replaced: the teardown withdraws
// and reopens the replacement, which shares the replaced indexer's fence. It
// also holds when the pool reaches the replaced indexer only after the reopen.
func TestReopenedDeferredEnrichmentKeepsWithdrawnPassPending(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, tc := range []struct {
		name                     string
		replaced, queued, reopen bool
	}{
		{"withdrawn", false, false, false},
		{"reopened", false, false, true},
		{"replaced withdrawn", true, false, false},
		{"replaced reopened", true, false, true},
		{"replaced queued withdrawn", true, true, false},
		{"replaced queued reopened", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "r/r.go::F", Kind: graph.KindFunction, Name: "F",
				FilePath: "r/r.go", StartLine: 1, EndLine: 1, Language: "go", RepoPrefix: "r"})
			hold := "r"
			if tc.queued {
				// A queued pass starts after the teardown; nothing to hold.
				hold = ""
			}
			provider := newHeldComputeProvider(hold)
			mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
			mgr.RegisterProvider(provider)
			cfg := config.Default().Index
			idx := New(g, newTestRegistry(), cfg, zap.NewNop())
			idx.SetRepoPrefix("r")
			idx.SetSemanticManager(mgr)
			idx.pendingEnrich.Store(true)

			passErr := make(chan error, 1)
			if !tc.queued {
				go func() { passErr <- idx.runDeferredEnrichErr(context.Background(), false) }()
				<-provider.computing
			}
			// The teardown acts on the indexer registered for the repository.
			current := idx
			if tc.replaced {
				current = New(g, newTestRegistry(), cfg, zap.NewNop())
				current.inheritDeferredEnrichFence(idx)
			}
			current.withdrawDeferredEnrichment()
			// A re-index during the teardown never inherits the withdrawn fence.
			next := New(g, newTestRegistry(), cfg, zap.NewNop())
			next.inheritDeferredEnrichFence(current)
			require.False(t, next.deferredEnrichFence().Withdrawn(), "a replacement inherited a withdrawn fence")
			if tc.reopen {
				current.reopenDeferredEnrichment()
			}
			if tc.queued {
				passErr <- idx.runDeferredEnrichErr(context.Background(), false)
			} else {
				close(provider.release)
			}
			err := <-passErr

			require.False(t, provider.didApply("r"), "the withdrawn pass wrote")
			require.True(t, idx.pendingEnrich.Load(), "the withdrawn pass cleared its pending marker")
			if tc.reopen {
				require.Error(t, err, "a pass cancelled by an untrack that did not commit must not report success")
			} else {
				require.NoError(t, err, "a removed repository has no enrichment left to report")
			}
		})
	}
}

// A re-index swaps in a new indexer while the pool may still run the old
// one's pass. Driven through the lifecycle: re-index a while its enrichment
// computes, untrack it, track it again and release the old pass. The untrack
// withdraws the old pass through the replacement, so the old pass writes
// nothing into the re-tracked repository. The re-tracked repository enriches,
// before and after another re-index: no withdrawn fence blocks it.
func TestUntrackReTrackReindexFencesStaleEnrichment(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	root := filepath.Join(f.dir, "a")
	require.NoError(t, os.Mkdir(root, 0o700))
	writeFile(t, filepath.Join(root, "a.go"), "package a\n\nfunc F() {}\n")
	entry := config.RepoEntry{Path: root, Name: "a"}
	_, err := f.mi.TrackRepoCtx(ctx, entry)
	require.NoError(t, err)
	current := func() *Indexer {
		f.mi.mu.RLock()
		defer f.mi.mu.RUnlock()
		return f.mi.indexers["a"]
	}
	// enrich runs one deferred pass on the registered indexer with a provider
	// that does not hold, and asserts that the pass applied its write.
	enrich := func(step string) {
		t.Helper()
		provider := newHeldComputeProvider("")
		mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
		mgr.RegisterProvider(provider)
		idx := current()
		require.NotNil(t, idx, step)
		idx.SetSemanticManager(mgr)
		idx.pendingEnrich.Store(true)
		require.NoError(t, f.mi.runDeferredEnrichPoolErr(ctx, []*Indexer{idx}), step)
		require.True(t, provider.didApply("a"), "%s: enrichment was blocked", step)
		require.NotNil(t, f.store.GetNode(enrichedNode("a").ID), "%s: enrichment node missing", step)
	}

	stale := newHeldComputeProvider("a")
	staleMgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	staleMgr.RegisterProvider(stale)
	original := current()
	require.NotNil(t, original)
	original.SetSemanticManager(staleMgr)
	original.pendingEnrich.Store(true)
	stalePass := make(chan error, 1)
	go func() { stalePass <- f.mi.runDeferredEnrichPoolErr(ctx, []*Indexer{original}) }()
	select {
	case <-stale.computing:
	case <-ctx.Done():
		t.Fatal("the original indexer's enrichment never started computing")
	}
	released := false
	defer func() {
		if !released {
			close(stale.release)
		}
	}()

	_, err = f.mi.IndexRepo("a")
	require.NoError(t, err)
	require.NotSame(t, original, current(), "the re-index did not replace the indexer")

	preview, err := f.lc.PreviewUntrack(ctx, root)
	require.NoError(t, err)
	_, err = f.lc.ApplyConfirmedUntrack(ctx, preview)
	require.NoError(t, err)
	require.Nil(t, f.mi.GetMetadata("a"))

	_, err = f.mi.TrackRepoCtx(ctx, entry)
	require.NoError(t, err)
	require.NotNil(t, current())

	close(stale.release)
	released = true
	select {
	case err := <-stalePass:
		require.NoError(t, err, "the withdrawn pass of an untracked repository has nothing to report")
	case <-ctx.Done():
		t.Fatal("the original indexer's enrichment never finished")
	}
	require.False(t, stale.didApply("a"), "the replaced indexer's pass applied after its repository was untracked")
	require.Nil(t, f.store.GetNode(enrichedNode("a").ID), "the replaced indexer's pass wrote into the re-tracked repository")

	enrich("after re-track")
	_, err = f.mi.IndexRepo("a")
	require.NoError(t, err)
	enrich("after re-index")
}
