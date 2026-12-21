package indexer

import (
	"io"

	"github.com/zzet/gortex/internal/indexer/source"
)

type admissionOpenRecorder struct {
	source.ContentSource
	opens int
}

func (s *admissionOpenRecorder) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	s.opens++
	return s.ContentSource.Open(path)
}
