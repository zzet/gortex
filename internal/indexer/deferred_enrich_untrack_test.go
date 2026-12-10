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
// reports its error and stays pending instead of passing as withdrawn.
func TestReopenedDeferredEnrichmentKeepsWithdrawnPassPending(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, reopen := range []bool{false, true} {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "r/r.go::F", Kind: graph.KindFunction, Name: "F",
			FilePath: "r/r.go", StartLine: 1, EndLine: 1, Language: "go", RepoPrefix: "r"})
		provider := newHeldComputeProvider("r")
		mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
		mgr.RegisterProvider(provider)
		idx := New(g, newTestRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("r")
		idx.SetSemanticManager(mgr)
		idx.pendingEnrich.Store(true)

		passErr := make(chan error, 1)
		go func() { passErr <- idx.runDeferredEnrichErr(context.Background(), false) }()
		<-provider.computing
		idx.withdrawDeferredEnrichment()
		if reopen {
			idx.reopenDeferredEnrichment()
		}
		close(provider.release)
		err := <-passErr

		require.False(t, provider.didApply("r"), "reopen=%v: the withdrawn pass wrote", reopen)
		require.True(t, idx.pendingEnrich.Load(), "reopen=%v: the withdrawn pass cleared its pending marker", reopen)
		if reopen {
			require.Error(t, err, "a pass cancelled by an untrack that did not commit must not report success")
		} else {
			require.NoError(t, err, "a removed repository has no enrichment left to report")
		}
	}
}

// A repository re-index swaps in a new indexer while the pool may still run
// the old one's pass. The new indexer shares the old fence, so withdrawing it
// withdraws the old pass too.
func TestReplacedIndexerSharesDeferredEnrichmentFence(t *testing.T) {
	g := graph.New()
	cfg := config.Default().Index
	old := New(g, newTestRegistry(), cfg, zap.NewNop())
	replacement := New(g, newTestRegistry(), cfg, zap.NewNop())
	oldFence := old.deferredEnrichFence()
	replacement.inheritDeferredEnrichFence(old)
	replacement.withdrawDeferredEnrichment()
	require.True(t, oldFence.Withdrawn(), "withdrawing the replacement left the old pass unfenced")

	// A replacement never inherits a fence a teardown already withdrew.
	next := New(g, newTestRegistry(), cfg, zap.NewNop())
	next.inheritDeferredEnrichFence(replacement)
	require.False(t, next.deferredEnrichFence().Withdrawn())
}
