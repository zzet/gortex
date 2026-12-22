package indexer

import (
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/zzet/gortex/internal/indexer/source"
)

type failingIndexSource struct {
	source.ContentSource
	mu    sync.Mutex
	errs  map[string][]error
	opens map[string]int
}

func (s *failingIndexSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	s.mu.Lock()
	s.opens[path]++
	errs := s.errs[path]
	if len(errs) > 0 {
		err := errs[0]
		if len(errs) > 1 {
			s.errs[path] = errs[1:]
		}
		s.mu.Unlock()
		return nil, source.FileMeta{}, fmt.Errorf("source open failed: %w", &os.PathError{Op: "open", Path: path, Err: err})
	}
	s.mu.Unlock()
	return s.ContentSource.Open(path)
}
