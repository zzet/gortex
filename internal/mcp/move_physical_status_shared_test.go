package mcp

import (
	"github.com/zzet/gortex/internal/parser"
	"sync/atomic"
)

type movePhysicalStatusExtractor struct {
	parser.Extractor
	active  atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (e *movePhysicalStatusExtractor) Extract(path string, raw []byte) (*parser.ExtractionResult, error) {
	if e.active.Load() {
		select {
		case e.entered <- struct{}{}:
		default:
		}
		<-e.release
	}
	return e.Extractor.Extract(path, raw)
}
