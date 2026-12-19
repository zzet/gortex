package mcp

import (
	"sync/atomic"

	"github.com/zzet/gortex/internal/parser"
)

type pendingBudgetExtractor struct {
	base                       parser.Extractor
	hold                       atomic.Bool
	entered, release, finished chan struct{}
}

func (e *pendingBudgetExtractor) Language() string     { return "go" }
func (e *pendingBudgetExtractor) Extensions() []string { return []string{".go"} }
func (e *pendingBudgetExtractor) Extract(path string, raw []byte) (*parser.ExtractionResult, error) {
	if e.hold.CompareAndSwap(true, false) {
		close(e.entered)
		<-e.release
		defer close(e.finished)
	}
	return e.base.Extract(path, raw)
}
