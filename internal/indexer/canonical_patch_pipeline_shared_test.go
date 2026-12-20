package indexer

import (
	"bytes"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer/source"
)

func beginRealPatchObservation(t *testing.T) (*PublicationPhaseRecord, *PublicationStamps) {
	t.Helper()
	r := newPointPublication(t, "real-core")
	require.True(t, r.bindCanonicalTicket(1, time.Now()))
	s := &PublicationStamps{patchLaps: &canonicalPatchLaps{}}
	s.markAt(PublicationPatchExecutionStarted, time.Now())
	return r, s
}

// This controlled source changes both prepared refresh reads. It exhausts the
// one bounded fresh preparation, forcing the real legacy combined fallback
// without a production knob or timing-dependent filesystem race. All later
// reads serve the actual owned file bytes again.
type refreshMismatchSource struct {
	source.ContentSource
	reads atomic.Int32
}

func (s *refreshMismatchSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	rc, meta, err := s.ContentSource.Open(path)
	if err != nil || path != "edit.go" {
		return rc, meta, err
	}
	read := s.reads.Add(1)
	if read != 2 {
		return rc, meta, nil
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return nil, meta, err
	}
	data = append(data, []byte("\n// prepared refresh moved on\n")...)
	meta.Size = int64(len(data))
	return io.NopCloser(bytes.NewReader(data)), meta, nil
}
