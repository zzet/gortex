package indexer

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

type deferredBatchProvider struct {
	batchCalls  int
	singleCalls int
	fullCalls   int
	batches     [][]string
}

func (p *deferredBatchProvider) Name() string        { return "deferred-batch-test" }
func (p *deferredBatchProvider) Languages() []string { return []string{"go"} }
func (p *deferredBatchProvider) Available() bool     { return true }
func (p *deferredBatchProvider) Close() error        { return nil }

func (p *deferredBatchProvider) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	p.fullCalls++
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func (p *deferredBatchProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	p.singleCalls++
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func (p *deferredBatchProvider) EnrichFiles(_ graph.Store, _ string, _ string, files []string) (*semantic.EnrichResult, error) {
	p.batchCalls++
	p.batches = append(p.batches, append([]string(nil), files...))
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}
