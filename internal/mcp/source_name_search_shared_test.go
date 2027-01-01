package mcp

import (
	"sync"
	"time"

	"github.com/zzet/gortex/internal/parser"
)

type sourceNameCountingExtractor struct {
	parser.Extractor
	wait  time.Duration // how long each file takes
	mu    sync.Mutex
	paths []string
}

func (e *sourceNameCountingExtractor) Extract(path string, content []byte) (*parser.ExtractionResult, error) {
	e.mu.Lock()
	e.paths = append(e.paths, path)
	e.mu.Unlock()
	time.Sleep(e.wait)
	return e.Extractor.Extract(path, content)
}

func (e *sourceNameCountingExtractor) snapshotPaths() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.paths...)
}

func (e *sourceNameCountingExtractor) resetPaths() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paths = nil
}
