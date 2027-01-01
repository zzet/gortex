package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

// admitBatchReconciliation hands the complete unscheduled frontier to owned
// background work. Each repository gets one scoped reconcile on its normal
// mutation lane, even when no watcher is attached to schedule the files.
// Files of linked checkouts are returned, by checkout, without an outcome.
func (s *Server) admitBatchReconciliation(ctx context.Context, paths []string, outcomes map[string]mutationReindexOutcome) map[store_sqlite.Checkout][]string {
	if len(paths) == 0 {
		return nil
	}
	lap := s.beginAcknowledgementLap(ctx, editAckTicketAdmission)
	defer lap.finish()
	_, done, admitted := s.admitBackground()
	if !admitted {
		err := errors.New("batch graph admission refused: server is closing")
		for _, path := range paths {
			outcomes[path] = mutationReindexOutcome{Err: err}
		}
		return nil
	}

	type owner struct {
		prefix string
		root   string // nonempty only for a standalone Indexer
	}
	type member struct {
		receipt    *mutationReceipt
		retirement *sourceProjectionRetirement
	}
	type frontier struct {
		paths   []string
		members []member
	}
	groups := make(map[owner]*frontier)
	checkouts := make(map[store_sqlite.Checkout][]string)
	for _, path := range paths {
		var target owner
		idx := s.indexer
		if mi := s.multiIndexer; mi != nil {
			idx, target.prefix = mi.IndexerForFile(path)
			if idx == nil && target.prefix == "" {
				// An unnamed repository also has the empty prefix.
				idx = mi.GetIndexer("")
			}
		} else if idx != nil {
			target.root = idx.RootPath()
		}
		if !idx.AdmitsSourcePath(path) {
			if s.multiIndexer != nil {
				// An expired ACK deadline must not read as an unowned path.
				if checkout, found := s.owningCheckout(context.WithoutCancel(ctx), path); found {
					checkouts[checkout] = append(checkouts[checkout], path)
					continue
				}
			}
			outcomes[path] = mutationReindexOutcome{Err: fmt.Errorf("batch graph admission refused: %s: %s", committedReconcileNotTracked, path)}
			continue
		}
		group := groups[target]
		if group == nil {
			group = &frontier{}
			groups[target] = group
		}
		receipt := newMutationReceipt(path, target.prefix)
		receipt.batchPending = &mutationReceipt{path: path}
		receipt.reconcilePathKey = pathkey.MutationKey(path)
		s.batchRepairCandidates.Add(1)
		s.mutationReceipts.Store(receipt.id, receipt)
		s.pendingSourceFiles.canonicalReconciles.Store(receipt.reconcilePathKey, receipt)
		group.paths = append(group.paths, path)
		group.members = append(group.members, member{receipt: receipt, retirement: s.canonicalProjectionRetirement(path)})
		outcomes[path] = receipt.outcome(true)
	}
	if len(groups) == 0 {
		done()
		return checkouts
	}
	go func() {
		defer done()
		for target, group := range groups {
			var result *indexer.IndexResult
			var err error
			if target.root != "" {
				result, err = s.indexer.IncrementalReindexPaths(target.root, group.paths)
			} else {
				result, err = s.multiIndexer.IncrementalReindexRepo(target.prefix, group.paths)
			}
			var failures map[string]error
			if err == nil {
				failures, err = batchReconciliationFileErrors(result, group.paths)
			}
			if err == nil {
				for _, prior := range s.batchRepairCandidateReceipts(group.paths) {
					i := slices.Index(group.paths, prior.path)
					if prior != group.members[i].receipt && failures[prior.path] == nil && batchPathRepaired(result, prior.path) {
						s.repairBatchReceipt(prior, group.members[i].receipt.sequence)
					}
				}
			}
			for i := range group.members {
				member := &group.members[i]
				receipt := member.receipt
				memberErr := err
				if memberErr == nil {
					memberErr = failures[receipt.path]
				}
				receipt.mu.Lock()
				receipt.result = indexer.MutationResult{Reindexed: memberErr == nil, Err: memberErr}
				receipt.completed = true
				if memberErr == nil {
					s.retireBatchCandidateLocked(receipt)
				}
				receipt.mu.Unlock()
				s.pendingSourceFiles.canonicalReconciles.CompareAndDelete(receipt.reconcilePathKey, receipt)
				s.scheduleMutationReceiptExpiry(receipt, mutationReceiptRetention)
				close(receipt.done)
				if memberErr != nil {
					member.retirement = nil
				}
			}
		}
		for _, group := range groups {
			for _, member := range group.members {
				member.retirement.run()
			}
		}
	}()
	return checkouts
}

// admitBatchCheckoutRefreshes asks each linked checkout for one refresh that
// its files share. A dormant checkout is waited for, so hold no path lock.
func (s *Server) admitBatchCheckoutRefreshes(ctx context.Context, checkouts map[store_sqlite.Checkout][]string, outcomes map[string]mutationReindexOutcome) {
	for checkout, paths := range checkouts {
		outcome := s.admitOwningCheckoutRefresh(ctx, checkout)
		for _, path := range paths {
			outcomes[path] = outcome
		}
	}
}

func batchPathRepaired(result *indexer.IndexResult, path string) bool {
	return !result.ResolutionWriteRefused && (slices.Contains(result.ReparsedFiles, path) || slices.Contains(result.EvictedFiles, path))
}

// A member leaves repair consideration once, on successful publication,
// supersession, explicit repair or expiry. Its historical verdict is immutable.
func (s *Server) retireBatchCandidateLocked(receipt *mutationReceipt) {
	if !receipt.reconciled {
		receipt.reconciled = true
		s.batchRepairCandidates.Add(-1)
	}
}

func (s *Server) repairBatchReceipt(prior *mutationReceipt, published uint64) {
	if prior.sequence >= published {
		return
	}
	prior.mu.Lock()
	s.retireBatchCandidateLocked(prior)
	prior.mu.Unlock()
}

func (s *Server) repairOlderBatchFailures(path string, published uint64) {
	if s.batchRepairCandidates.Load() == 0 {
		return
	}
	for _, prior := range s.batchRepairCandidateReceipts([]string{path}) {
		s.repairBatchReceipt(prior, published)
	}
}

// Include unfinished members: an older failure may arrive after its repair.
// A pending receipt stays visible until it actually completes.
func (s *Server) batchRepairCandidateReceipts(paths []string) []*mutationReceipt {
	var candidates []*mutationReceipt
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt := value.(*mutationReceipt)
		if receipt.batchPending == nil || !slices.Contains(paths, receipt.path) {
			return true
		}
		receipt.mu.RLock()
		candidate := !receipt.reconciled
		receipt.mu.RUnlock()
		if candidate {
			candidates = append(candidates, receipt)
		}
		return true
	})
	return candidates
}

func batchReconciliationFileErrors(result *indexer.IndexResult, paths []string) (map[string]error, error) {
	if result != nil {
		if len(result.FailedFiles) == 0 {
			return nil, nil
		}
		failed := make(map[string]error, len(result.FailedFiles))
		for _, path := range result.FailedFiles {
			if clean := filepath.Clean(path); slices.Contains(paths, clean) {
				failed[clean] = errors.New("scoped batch reconciliation did not index this file")
			}
		}
		if len(failed) != 0 {
			for _, detail := range result.Errors {
				if clean := filepath.Clean(detail.FilePath); failed[clean] != nil && detail.Error != "" {
					failed[clean] = errors.New(detail.Error)
				}
			}
			return failed, nil
		}
	}
	// Preserve a pass-level failure if there is no attributable member.
	return nil, errors.New("scoped batch reconciliation did not index the complete frontier")
}
