package indexer

import (
	"sync"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

type retainingRepoProvider struct {
	mu       sync.Mutex
	retained map[string]struct{}
	leased   map[string]struct{}
	peak     int
	retains  int
	releases int
	unleased bool
}

func (p *retainingRepoProvider) Name() string        { return "retaining-go" }
func (p *retainingRepoProvider) Languages() []string { return []string{"go"} }
func (p *retainingRepoProvider) Available() bool     { return true }
func (p *retainingRepoProvider) Close() error        { return nil }

func (p *retainingRepoProvider) Enrich(_ graph.Store, repoRoot string) (*semantic.EnrichResult, error) {
	return p.retain(repoRoot), nil
}

func (p *retainingRepoProvider) EnrichRepo(_ graph.Store, _ string, repoRoot string) (*semantic.EnrichResult, error) {
	return p.retain(repoRoot), nil
}

func (p *retainingRepoProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}

func (p *retainingRepoProvider) RetainRepoState(repoRoot string) bool {
	p.mu.Lock()
	p.leased[repoRoot] = struct{}{}
	p.retains++
	p.mu.Unlock()
	return true
}

func (p *retainingRepoProvider) ReleaseRepoState(repoRoot string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.leased, repoRoot)
	if _, ok := p.retained[repoRoot]; !ok {
		return false
	}
	delete(p.retained, repoRoot)
	p.releases++
	return true
}

func (p *retainingRepoProvider) retain(repoRoot string) *semantic.EnrichResult {
	p.mu.Lock()
	if _, ok := p.leased[repoRoot]; !ok {
		p.unleased = true
	}
	p.retained[repoRoot] = struct{}{}
	if len(p.retained) > p.peak {
		p.peak = len(p.retained)
	}
	p.mu.Unlock()
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}
}
