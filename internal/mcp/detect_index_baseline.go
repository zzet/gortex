package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/indexer"
)

// detectIndexBaselineNote says what a comparison with the index can and cannot
// tell, for a root where Git has no repository to compare with.
const detectIndexBaselineNote = "no Git repository here: compared with the last published index, which keeps a hash of each file and not its text. " +
	"There are no line ranges, so every indexed symbol of a modified file is listed. " +
	"A save the index already holds is not a change. Files it does not hold yet are marked untracked"

// detectIndexBaseline returns the indexer whose published index can stand in
// for Git when target's root has no repository, or nil. A staged or compare
// scope asks for something only Git has, and a selected checkout is a Git one.
func (s *Server) detectIndexBaseline(target detectTarget, checkoutScoped bool) *indexer.Indexer {
	if checkoutScoped || target.scope != "unstaged" && target.scope != "all" {
		return nil
	}
	idx := s.indexerForPrefix(target.prefix)
	if idx == nil || idx.RepoPrefix() != target.prefix || !sameEmbeddedDiffRoot(idx.RootPath(), target.root) {
		return nil
	}
	return idx
}

// detectIndexDiff lists the files that differ from idx's published index, in
// the place and under the budget of the git diff. An index without file records
// leaves ErrNotInWorkTree standing.
func (s *Server) detectIndexDiff(ctx context.Context, budget *detectBudget, target detectTarget, idx *indexer.Indexer) (*analysis.DiffResult, error) {
	diskCtx, cancel := detectPhaseContext(ctx, budget.gitSoft, detectGitCap, detectGitShare)
	defer cancel()
	started := time.Now()
	found, err := idx.DiskChanges(diskCtx)
	budget.record(detectPhaseGitDiff, started)
	switch {
	case errors.Is(err, indexer.ErrNoFileRecords):
		return nil, fmt.Errorf("%w: %s (%w)", analysis.ErrNotInWorkTree, target.root, err)
	case err != nil && softExpired(diskCtx, ctx):
		budget.hit(detectPhaseGitDiff)
		return nil, fmt.Errorf("comparing the files with the index did not finish within its time budget: %w", err)
	case err != nil:
		return nil, err
	}
	var changes []analysis.FileChange
	for _, change := range found {
		if target.file != "" && change.Path != target.file {
			continue
		}
		file := analysis.FileChange{Path: change.Path, Kind: analysis.FileModified}
		switch change.Kind {
		case indexer.DiskFileAdded:
			file.Kind, file.Untracked = analysis.FileAdded, true
		case indexer.DiskFileDeleted:
			file.Kind = analysis.FileDeleted
		}
		changes = append(changes, file)
	}
	return analysis.WholeFileDiff(changes), nil
}
