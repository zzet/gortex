package mcp

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const (
	committedReconcileUnproved     = "publication_unproved"
	committedReconcileSuperseded   = "publication_superseded"
	committedReconcileOwnerChanged = "publication_owner_changed"
	// committedReconcileNotTracked settles an edit to a path no tracked
	// repository indexes: an excluded path, a nested checkout of the same
	// family, or a file outside every tracked root. The bytes are on disk;
	// the canonical graph will never read them, so nothing is reindexed.
	committedReconcileNotTracked = "path_not_tracked"
)

func settledCommittedReconcileWithoutPublication(reason string) bool {
	switch reason {
	case committedReconcileUnproved, committedReconcileSuperseded, committedReconcileOwnerChanged, committedReconcileNotTracked:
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
			if receipt.batchPending != nil {
				// A watched reader can keep this snapshot after the batch settles.
				// It observed pending work, not the owning request's verdict.
				receipt = receipt.batchPending
			}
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
	receipt := newMutationReceipt(path, fallback.repo)
	receipt.reconcileCommitSeq, receipt.reconcileBlob = snapshot.CommitSeq, snapshot.NewSHA
	receipt.reconcilePathKey = key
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
	if result.Err == nil && result.Reindexed {
		s.repairOlderBatchFailures(receipt.path, receipt.sequence)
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

// untrackedSourcePath reports whether an edit that got no watcher ticket
// targets a path no tracked repository indexes. Reindexing the parent
// repository for such a path does no useful work and holds its mutation
// lane, so these edits settle at once instead.
func (s *Server) untrackedSourcePath(ctx context.Context, absPath string, fallback committedSourceReconcile) bool {
	if s.multiIndexer == nil || requestViewFromContext(ctx).readsOwnCheckout() {
		return false
	}
	owner, repo := fallback.owner, fallback.repo
	if owner == nil && repo == "" {
		owner, repo = s.multiIndexer.IndexerForFile(absPath)
		if owner == nil {
			// A single-repository index may register under the empty prefix.
			owner = s.multiIndexer.GetIndexer("")
		}
	}
	if owner == nil {
		return repo == ""
	}
	return !owner.AdmitsSourcePath(absPath)
}

// admitUntrackedSourcePath settles an edit to an untracked path with a
// terminal outcome. When a registered linked checkout owns the path, its
// coordinator is asked to refresh in the background, so that checkout's view
// picks the bytes up; the canonical graph still never reads them.
func (s *Server) admitUntrackedSourcePath(ctx context.Context, absPath string) sourceMutationAdmission {
	s.requestOwningCheckoutRefresh(ctx, absPath)
	return sourceMutationAdmission{immediate: mutationReindexOutcome{graphReason: committedReconcileNotTracked}}
}

func (s *Server) requestOwningCheckoutRefresh(ctx context.Context, absPath string) {
	checkout, found := s.owningCheckout(ctx, absPath)
	if !found {
		return
	}
	bg, finish, alive := s.admitBackground()
	if !alive {
		return
	}
	go func() {
		defer finish()
		_, _ = s.lifecycle.RequestCheckoutRefresh(bg, checkout.CheckoutID, checkout.RootPath)
	}()
}

// owningCheckout is the ready registered checkout, other than the path's own
// tracked root, whose view reads absPath.
func (s *Server) owningCheckout(ctx context.Context, absPath string) (store_sqlite.Checkout, bool) {
	if s.lifecycle == nil {
		return store_sqlite.Checkout{}, false
	}
	checkout, found, err := s.registeredCheckoutForPath(ctx, absPath)
	if err != nil || !found || checkout.State != store_sqlite.CheckoutStateReady || checkout.RootPath == "" {
		return store_sqlite.Checkout{}, false
	}
	if owner, _ := s.multiIndexer.IndexerForFile(absPath); owner != nil && pathkey.EqualPaths(owner.RootPath(), checkout.RootPath) {
		// The path's own tracked root is not another checkout to route to.
		return store_sqlite.Checkout{}, false
	}
	return checkout, true
}

// admitOwningCheckoutRefresh returns the publication receipt of a refresh of
// checkout. The caller's ACK deadline does not bound a dormant checkout's start.
func (s *Server) admitOwningCheckoutRefresh(ctx context.Context, checkout store_sqlite.Checkout) mutationReindexOutcome {
	ticket, err := s.lifecycle.RequestCommittedCheckoutRefresh(context.WithoutCancel(ctx), checkout.CheckoutID, checkout.RootPath)
	if err != nil {
		return mutationReindexOutcome{Err: err}
	}
	return s.trackSessionCheckoutRefreshTicket(ticket, SessionIDFromContext(ctx)).outcome(true)
}
