package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/zzet/gortex/internal/indexer"
)

// admitBatchReconciliation hands the complete unscheduled frontier to owned
// background work. Each repository gets one scoped reconcile on its normal
// mutation lane, even when no watcher is attached to schedule the files.
func (s *Server) admitBatchReconciliation(ctx context.Context, paths []string, outcomes map[string]mutationReindexOutcome) {
	if len(paths) == 0 {
		return
	}
	lap := s.beginAcknowledgementLap(ctx, editAckTicketAdmission)
	defer lap.finish()
	_, done, admitted := s.admitBackground()
	if !admitted {
		err := errors.New("batch graph admission refused: server is closing")
		for _, path := range paths {
			outcomes[path] = mutationReindexOutcome{Err: err}
		}
		return
	}

	type owner struct {
		prefix string
		root   string // nonempty only for a standalone Indexer
	}
	type frontier struct {
		paths   []string
		results []chan indexer.MutationResult
	}
	groups := make(map[owner]*frontier)
	standaloneRoot := ""
	if s.indexer != nil {
		standaloneRoot = s.indexer.RootPath()
	}
	for _, path := range paths {
		var target owner
		var covered bool
		if mi := s.multiIndexer; mi != nil {
			target.prefix = mi.RepoForFile(path)
			covered = target.prefix != ""
			if !covered {
				// RepoForFile also returns the empty prefix for an unnamed repo.
				if idx := mi.GetIndexer(""); idx != nil {
					_, covered = relativeWithinRoot(idx.RootPath(), path)
				}
			}
		}
		if !covered && standaloneRoot != "" {
			_, covered = relativeWithinRoot(standaloneRoot, path)
			target.root = standaloneRoot
		}
		if !covered {
			outcomes[path] = mutationReindexOutcome{Err: fmt.Errorf("batch graph admission refused: no indexer owns %s", path)}
			continue
		}
		group := groups[target]
		if group == nil {
			group = &frontier{}
			groups[target] = group
		}
		result := make(chan indexer.MutationResult, 1)
		group.paths = append(group.paths, path)
		group.results = append(group.results, result)
		// Repository reconciliation has no watcher generation. Do not compare
		// its receipt with watcher generations or use it as watcher evidence.
		ticket := &indexer.MutationTicket{Path: path, Done: result}
		tracked := s.trackScopedMutationTicket(ticket, target.prefix, "", "", nil, s.canonicalProjectionRetirement(path))
		outcomes[path] = tracked.outcome(true)
	}
	if len(groups) == 0 {
		done()
		return
	}
	go func() {
		defer done()
		for target, group := range groups {
			priorFailures := s.batchReconciliationFailures(group.paths)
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
			if err == nil && !result.ResolutionWriteRefused {
				for _, prior := range priorFailures {
					if failures[prior.path] == nil && (slices.Contains(result.ReparsedFiles, prior.path) || slices.Contains(result.EvictedFiles, prior.path)) {
						prior.mu.Lock()
						prior.reconciled = true
						prior.mu.Unlock()
					}
				}
			}
			for i, done := range group.results {
				memberErr := err
				if memberErr == nil {
					memberErr = failures[group.paths[i]]
				}
				done <- indexer.MutationResult{Reindexed: memberErr == nil, Err: memberErr}
				close(done)
			}
		}
	}()
}

// Snapshot only older failures from this path set. Pending tickets, including
// ones that fail during the reconcile, are not evidence of an older gap.
func (s *Server) batchReconciliationFailures(paths []string) []*mutationReceipt {
	var failures []*mutationReceipt
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt := value.(*mutationReceipt)
		if receipt.checkoutScoped || receipt.generation != 0 || !slices.Contains(paths, receipt.path) {
			return true
		}
		receipt.mu.RLock()
		failed := !receipt.reconciled && receipt.completed && (receipt.result.Err != nil || !receipt.result.Reindexed)
		receipt.mu.RUnlock()
		if failed {
			failures = append(failures, receipt)
		}
		return true
	})
	return failures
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
