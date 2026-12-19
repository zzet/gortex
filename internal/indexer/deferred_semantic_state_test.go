//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

func TestDeferredEnrichmentReleasesEveryRepoStateAfterDrain(t *testing.T) {
	// One node per fixture repo: disable the admission floor so the test
	// exercises retain/release mechanics, not enrichment admission.
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	const repoCount = 9
	g := graph.New()
	provider := &retainingRepoProvider{
		retained: make(map[string]struct{}),
		leased:   make(map[string]struct{}),
	}
	manager := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	manager.RegisterProvider(provider)

	mi := &MultiIndexer{
		graph:       g,
		indexers:    make(map[string]*Indexer, repoCount),
		logger:      zap.NewNop(),
		semanticMgr: manager,
	}
	for i := 0; i < repoCount; i++ {
		prefix := fmt.Sprintf("repo-%02d", i)
		root := t.TempDir()
		idx := &Indexer{
			graph:       g,
			rootPath:    root,
			repoPrefix:  prefix,
			logger:      zap.NewNop(),
			semanticMgr: manager,
		}
		idx.pendingEnrich.Store(true)
		mi.indexers[prefix] = idx
		g.AddNode(&graph.Node{
			ID: prefix + "/main.go::F", Kind: graph.KindFunction, Name: "F",
			FilePath: prefix + "/main.go", StartLine: 1, EndLine: 1,
			Language: "go", RepoPrefix: prefix,
		})
	}

	scheduled := mi.RunDeferredPassesAllResult(context.Background()).EnrichScheduled
	if scheduled != repoCount {
		t.Fatalf("scheduled enrichment = %d, want %d", scheduled, repoCount)
	}
	provider.mu.Lock()
	peak := provider.peak
	retained := len(provider.retained)
	leases := len(provider.leased)
	retains := provider.retains
	releases := provider.releases
	unleased := provider.unleased
	provider.mu.Unlock()
	// Contract passes now run only after the whole enrichment pool drains
	// (no contract mutation may overlap enrichment), so every enriched
	// repo's state is retained until its serial contract pass. That state
	// is the compact binding projection — cheap to hold — and the bound is
	// the repo count, not the lane count.
	if peak > repoCount {
		t.Fatalf("peak retained repo states = %d, want <= repo count %d", peak, repoCount)
	}
	if retained != 0 {
		t.Fatalf("retained repo states after deferred batch = %d, want 0", retained)
	}
	if leases != 0 || retains != repoCount || unleased {
		t.Fatalf("deferred leases: active=%d retains=%d unleased_enrich=%v, want 0/%d/false", leases, retains, unleased, repoCount)
	}
	if releases != repoCount {
		t.Fatalf("released repo states = %d, want %d", releases, repoCount)
	}
}
