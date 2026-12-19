package mcp

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// The indexer tests exercise the real bind-before-wake critical section. This
// adapter deterministically makes completion available before admission returns,
// exercising the MCP side without depending on a debounce scheduling race.
type canonicalPublicationWatcher struct {
	mutationTestWatcher
	hold      bool
	records   []*indexer.PublicationPhaseRecord
	snapshots []indexer.PublicationPhaseSnapshot
	results   []chan indexer.MutationResult
}

func (w *canonicalPublicationWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	if w.scheduleErr != nil {
		return nil, w.scheduleErr
	}
	generation := uint64(len(w.records) + 1)
	record := indexer.PublicationRecordFromContext(ctx)
	if record != nil {
		record.BindTicket(generation)
		record.Mark(indexer.PublicationTicketEnqueued)
		w.snapshots = append(w.snapshots, record.Snapshot())
	}
	done := make(chan indexer.MutationResult, 1)
	w.records = append(w.records, record)
	w.results = append(w.results, done)
	if !w.hold {
		done <- indexer.MutationResult{RequestedGeneration: generation, AppliedGeneration: generation, Reindexed: true}
		close(done)
	}
	return &indexer.MutationTicket{Path: path, Generation: generation, Done: done, PublicationRecord: record}, nil
}

func canonicalTimingContext() context.Context {
	ctx := withToolReceivedAt(context.Background(), time.Now())
	ctx, _ = withMutationCommitNote(ctx)
	return indexer.WithPublicationStamps(ctx)
}

func commitTimingFixture(t *testing.T, s *Server, ctx context.Context, path, content string) *mutationCommitRecord {
	t.Helper()
	record, err := s.commitHeldFileMutationForTest(t, ctx, "write_file", "", "", filepath.Base(path), path, []byte(content), 0o600)
	require.NoError(t, err)
	return record
}
