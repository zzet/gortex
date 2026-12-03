package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const (
	committedReconcileUnproved     = "publication_unproved"
	committedReconcileSuperseded   = "publication_superseded"
	committedReconcileOwnerChanged = "publication_owner_changed"
)

func settledCommittedReconcileWithoutPublication(reason string) bool {
	switch reason {
	case committedReconcileUnproved, committedReconcileSuperseded, committedReconcileOwnerChanged:
		return true
	default:
		return false
	}
}

// Only the latest active fallback for each physical path is carried into
// canonical freshness. Terminal history lives in mutationReceipts instead.
func (s *Server) activeCommittedReconciles(ctx context.Context) []*mutationReceipt {
	if requestViewFromContext(ctx).readsOwnCheckout() {
		return nil
	}
	if checkoutID, _ := mutationCheckoutScope(ctx); checkoutID != "" {
		return nil
	}
	var active []*mutationReceipt
	s.pendingSourceFiles.canonicalReconciles.Range(func(_, value any) bool {
		receipt := value.(*mutationReceipt)
		if receipt.outcome(true).Pending {
			active = append(active, receipt)
		}
		return true
	})
	return active
}

type committedSourceReconcile struct {
	owner  *indexer.Indexer
	repo   string
	commit *mutationCommitRecord
}

// Capture the original registered owner before the physical write. A later
// retirement or retrack must not authorize reconciliation on a replacement.
func (s *Server) captureCommittedSourceReconcile(ctx context.Context, path string) committedSourceReconcile {
	if s.multiIndexer == nil || checkoutMutationFromContext(ctx) != nil || requestViewFromContext(ctx).readsOwnCheckout() {
		return committedSourceReconcile{}
	}
	owner, repo := s.multiIndexer.IndexerForFile(path)
	return committedSourceReconcile{owner: owner, repo: repo}
}

// The caller still owns the file's source mutation lease. Enqueue in commit
// order and bind this exact receipt; all waiting happens after lease release.
func (s *Server) admitCommittedSourceReconcile(ctx context.Context, path string, fallback committedSourceReconcile) (*mutationReceipt, error) {
	record := fallback.commit
	key := pathkey.MutationKey(path)
	if !record.isPhysicalCommit() || record.owner != s || record.absPath != path ||
		!mutationPathAdmitted(ctx, key) {
		return nil, errors.New("committed reconcile requires the active source commit lease")
	}
	snapshot := record.snapshot()
	if snapshot.DiskStatus != mutationDiskCommitted || snapshot.CommitSeq == 0 || snapshot.NewSHA == "" || snapshot.CheckoutID != "" {
		return nil, errors.New("committed reconcile requires an exact canonical disk commit")
	}
	done, err := s.multiIndexer.EnqueueCommittedFileReconcile(context.WithoutCancel(ctx), fallback.repo, fallback.owner, path, snapshot.NewSHA)
	if err != nil {
		return nil, err
	}
	receipt := &mutationReceipt{
		id: fmt.Sprintf("mutation-%d", mutationReceiptSequence.Add(1)), repo: fallback.repo, path: path,
		done: make(chan struct{}), reconcileCommitSeq: snapshot.CommitSeq, reconcileBlob: snapshot.NewSHA,
		reconcilePathKey: key,
	}
	s.pendingSourceFiles.canonicalReconciles.Store(key, receipt)
	receipt.pinView(handoffRequestView(ctx, viewmetrics.HandoffFileMutation))
	s.mutationReceipts.Store(receipt.id, receipt)
	record.recordGraph(receipt.outcome(true))
	go func() {
		result, ok := <-done
		if !ok {
			result.Err = errors.New("committed reconcile closed without a result")
		}
		s.completeCommittedSourceReconcile(fallback.owner, record, receipt, result)
	}()
	return receipt, nil
}

func (s *Server) completeCommittedSourceReconcile(owner *indexer.Indexer, commit *mutationCommitRecord, receipt *mutationReceipt, result indexer.CommittedFileReconcileResult) {
	reason := ""
	switch {
	case result.Err != nil:
	case result.Superseded:
		result.Reindexed = false
		reason = committedReconcileSuperseded
	case !result.Reindexed:
		reason = committedReconcileUnproved
	default:
		current, prefix := s.multiIndexer.IndexerForFile(receipt.path)
		if owner == nil || current != owner || prefix != receipt.repo {
			result.Reindexed = false
			reason = committedReconcileOwnerChanged
		}
	}
	receipt.mu.Lock()
	receipt.result = indexer.MutationResult{Reindexed: result.Reindexed && result.Err == nil, Err: result.Err}
	receipt.graphReason = reason
	receipt.completed = true
	receipt.mu.Unlock()
	if receipt.reconcilePathKey != "" {
		s.pendingSourceFiles.canonicalReconciles.CompareAndDelete(receipt.reconcilePathKey, receipt)
	}

	s.applyPendingSourceReceipt(commit, commit.snapshot(), receipt)
	receipt.releaseViewPin()
	s.scheduleMutationReceiptExpiry(receipt, mutationCommitRetention)
	close(receipt.done)
	if result.Err == nil && result.Reindexed {
		if _, finish, alive := s.admitBackground(); alive {
			defer finish()
			s.canonicalProjectionRetirement(receipt.path).run()
		}
	}
}
