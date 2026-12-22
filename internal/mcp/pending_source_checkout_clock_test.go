//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestPendingSourceRegistryCheckoutTerminalAtTenAndThirtyMinutes(t *testing.T) {
	clock := &receiptTestClock{now: time.Now()}
	s := &Server{mutationReceiptAfterFunc: clock.after}
	const checkoutID, incarnation, repo = "checkout", "incarnation", "fixture"
	root := t.TempDir()
	const cohortSize = 8
	for cohort := range 2 {
		var records []*mutationCommitRecord
		var receipts []*mutationReceipt
		var paths []string
		for i := range cohortSize {
			path := filepath.Join(root, fmt.Sprintf("cohort-%d-file-%d.go", cohort, i))
			generation := uint64(cohort*(cohortSize+1) + i + 1)
			record := checkoutSourceVersion(s, checkoutID, incarnation, path)
			record.markCommitted("bytes", 5)
			done := make(chan indexer.MutationResult, 1)
			receipt := s.trackCheckoutRefreshTicket(&indexer.CheckoutRefreshTicket{
				CheckoutID: checkoutID, Incarnation: incarnation, Root: root, RepoPrefix: repo,
				Ticket: &indexer.MutationTicket{Path: path, Generation: generation, Done: done},
			})
			record.recordGraph(checkoutOutcome(record, mutationReindexOutcome{
				Pending: true, Receipt: receipt.id, Generation: generation,
			}))
			done <- indexer.MutationResult{RequestedGeneration: generation, Err: context.DeadlineExceeded}
			close(done)
			<-receipt.done
			records = append(records, record)
			receipts = append(receipts, receipt)
			paths = append(paths, path)
		}

		sample := func(elapsed time.Duration, retained bool) {
			t.Helper()
			// A terminal checkout failure leaves committed bytes without publication
			// evidence. Time can expire the receipt without settling that version.
			require.ElementsMatch(t, paths, s.pendingSourcePaths(checkoutID, incarnation))
			require.Equal(t, cohortSize, pendingSourceVersionCount(s, checkoutID))
			for i, record := range records {
				payload := s.mutationStatusPayload(record)
				require.Equal(t, mutationGraphFailed, payload["graph_status"])
				require.Equal(t, true, payload["graph_status_terminal"])
				require.Equal(t, mutationDiskCommitted, payload["disk_status"])
				require.NotEqual(t, "receipt_lost", payload["reason"], "terminal failure was captured before expiry")
				_, found := s.mutationReceipts.Load(receipts[i].id)
				require.Equal(t, retained, found)
			}
			t.Logf("checkout cohort=%d elapsed=%s graph_status=failed pending_versions=%d freshness_receipts_retained=%t",
				cohort+1, elapsed, pendingSourceVersionCount(s, checkoutID), retained)
		}
		clock.advance(10 * time.Minute)
		sample(10*time.Minute, true)
		clock.advance(20 * time.Minute)
		sample(30*time.Minute, false)

		// A later successful root ticket can retire these exact versions even
		// after the original freshness receipts have expired.
		eligible := s.failedCheckoutRefreshReceiptsBefore(checkoutID, incarnation)
		require.Len(t, eligible, cohortSize)
		generation := uint64((cohort + 1) * (cohortSize + 1))
		done := make(chan indexer.MutationResult, 1)
		recovery := s.trackCheckoutRecoveryTicket(&indexer.CheckoutRefreshTicket{
			CheckoutID: checkoutID, Incarnation: incarnation, Root: root, RepoPrefix: repo,
			Ticket: &indexer.MutationTicket{Path: root, Generation: generation, Done: done},
		}, eligible)
		done <- indexer.MutationResult{RequestedGeneration: generation, AppliedGeneration: generation, Reindexed: true}
		close(done)
		<-recovery.done
		require.Empty(t, s.pendingSourcePaths(checkoutID, incarnation))
		require.Zero(t, pendingSourceVersionCount(s, checkoutID))
		for _, record := range records {
			require.Equal(t, mutationGraphFailed, s.mutationStatusPayload(record)["graph_status"], "recovery does not rewrite the failed historical outcome")
		}
		t.Logf("checkout cohort=%d after captured recovery pending_versions=0", cohort+1)
	}
}
