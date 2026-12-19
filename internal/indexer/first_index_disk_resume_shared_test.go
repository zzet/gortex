package indexer

import (
	"sync"

	"github.com/zzet/gortex/internal/parser"
)

type diskBulkCountingExtractor struct {
	parser.Extractor
	mu    sync.Mutex
	paths map[string]int
}

func (e *diskBulkCountingExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	e.mu.Lock()
	e.paths[path]++
	e.mu.Unlock()
	return e.Extractor.Extract(path, src)
}
