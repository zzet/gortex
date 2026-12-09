package mcp

import (
	"context"
	"errors"
	"fmt"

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
			var result *indexer.IndexResult
			var err error
			if target.root != "" {
				result, err = s.indexer.IncrementalReindexPaths(target.root, group.paths)
			} else {
				result, err = s.multiIndexer.IncrementalReindexRepo(target.prefix, group.paths)
			}
			outcome := indexer.MutationResult{Reindexed: incrementalReindexSucceeded(result, err), Err: err}
			if !outcome.Reindexed && outcome.Err == nil {
				outcome.Err = errors.New("scoped batch reconciliation did not index the complete frontier")
			}
			for _, result := range group.results {
				result <- outcome
				close(result)
			}
		}
	}()
}
