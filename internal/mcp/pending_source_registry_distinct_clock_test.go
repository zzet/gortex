//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestPendingSourceRegistryDrainsDistinctCanonicalPaths(t *testing.T) {
	clock := &receiptTestClock{now: time.Now()}
	s := &Server{mutationReceiptAfterFunc: clock.after}
	edits := 0
	run := func(count int) {
		for range count {
			edits++
			rel := fmt.Sprintf("file%04d.go", edits)
			path := "/fixture/" + rel
			record := s.beginMutationCommit(context.Background(), "edit", "", "", rel, path)
			record.markCommitted("bytes", 5)
			done := make(chan indexer.MutationResult, 1)
			receipt := s.trackMutationTicket(&indexer.MutationTicket{Path: path, Generation: uint64(edits), Done: done})
			record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id})
			done <- indexer.MutationResult{RequestedGeneration: uint64(edits), Err: context.DeadlineExceeded}
			close(done)
			<-receipt.done // Completion includes retention registration.
			require.Zero(t, pendingSourceVersionCount(s, ""))
			clock.advance(mutationReceiptRetention + time.Nanosecond)
			_, retained := s.mutationReceipts.Load(receipt.id)
			require.False(t, retained)
			require.Equal(t, mutationGraphFailed, record.snapshot().GraphStatus)
		}
	}
	// Warm the registry and receipt code with ten distinct paths, then compare
	// live heap after one thousand. Keep the bounded ledger alive through the
	// measurement: it is not an exclusive-registry allocation estimate.
	run(10)
	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	run(990)
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	growth := int64(after.HeapAlloc) - int64(baseline.HeapAlloc)
	runtime.KeepAlive(s)
	require.Less(t, growth, int64(1<<20), "live heap grew by %d bytes above the ten-edit baseline", growth)
	require.Zero(t, pendingSourceVersionCount(s, ""))
	require.Empty(t, clock.timers)
	s.mutationCommits.mu.Lock()
	held, ordered := len(s.mutationCommits.byID), len(s.mutationCommits.ordered)
	s.mutationCommits.mu.Unlock()
	require.LessOrEqual(t, held, maxMutationCommits)
	require.LessOrEqual(t, ordered, maxMutationCommits)
	t.Logf("canonical edits=%d; baseline edits=10; heap growth=%d bytes; registry versions=0", edits, growth)
}
