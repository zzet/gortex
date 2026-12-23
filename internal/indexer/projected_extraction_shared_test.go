package indexer

import (
	"sync/atomic"

	"github.com/zzet/gortex/internal/parser"
)

// countingParseExtractor counts the parses of one language's real extractor.
type countingParseExtractor struct {
	inner parser.Extractor
	calls atomic.Int32
}

func (e *countingParseExtractor) Language() string     { return e.inner.Language() }
func (e *countingParseExtractor) Extensions() []string { return e.inner.Extensions() }
func (e *countingParseExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	e.calls.Add(1)
	return e.inner.Extract(path, src)
}

func (e *countingParseExtractor) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	e.calls.Add(1)
	return parser.Extract(e.inner, path, src, opts)
}
