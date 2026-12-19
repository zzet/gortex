package indexer

import (
	"context"
	"errors"
	"sync"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/semantic"
)

// scopeSpyProvider is a context-aware provider that records the resume
// scope the manager attached to its repo pass.
type scopeSpyProvider struct {
	spyEnrichProvider
	mu     sync.Mutex
	scopes []semantic.EnrichResumeScope
}

func (s *scopeSpyProvider) EnrichRepoContext(ctx context.Context, g graph.Store, repoPrefix, repoRoot string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	if scope, ok := semantic.EnrichResumeFrom(ctx); ok {
		s.mu.Lock()
		s.scopes = append(s.scopes, scope)
		s.mu.Unlock()
	}
	return s.EnrichRepo(g, repoPrefix, repoRoot)
}

func (s *scopeSpyProvider) recorded() []semantic.EnrichResumeScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]semantic.EnrichResumeScope(nil), s.scopes...)
}

func attachScopeSpyWith(idx *Indexer, spy *scopeSpyProvider, cfg semantic.Config) {
	mgr := semantic.NewManager(cfg, zap.NewNop())
	mgr.RegisterProvider(spy)
	idx.SetSemanticManager(mgr)
}

// clearResumeFailStore fails the repository-wide discard of resume points
// and lets every other write through.
type clearResumeFailStore struct {
	*store_sqlite.Store
}

func (clearResumeFailStore) ClearRepoEnrichmentResume(string) error {
	return errors.New("injected: discard resume points failed")
}

func reparseEpoch(t *testing.T, g graph.Store, path string) string {
	t.Helper()
	for _, n := range g.GetFileNodes(path) {
		if n.Kind == graph.KindFile {
			epoch, _ := n.Meta[graph.MetaReparseEpoch].(string)
			return epoch
		}
	}
	t.Fatalf("no file node for %s", path)
	return ""
}
