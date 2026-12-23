package mcp

import (
	"context"
	"path/filepath"

	"github.com/zzet/gortex/internal/indexer"
)

func checkoutSourceVersion(s *Server, checkoutID, incarnation, absPath string) *mutationCommitRecord {
	record := s.beginMutationCommit(context.Background(), "edit", "", "", filepath.Base(absPath), absPath)
	record.mu.Lock()
	record.checkoutID, record.checkoutIncarnation = checkoutID, incarnation
	record.mu.Unlock()
	return record
}

func checkoutOutcome(record *mutationCommitRecord, outcome mutationReindexOutcome) mutationReindexOutcome {
	snap := record.snapshot()
	outcome.checkoutScoped = true
	outcome.checkoutID, outcome.checkoutIncarnation = snap.CheckoutID, snap.CheckoutIncarnation
	return outcome
}

func supersededOutcome(record *mutationCommitRecord) mutationReindexOutcome {
	return checkoutOutcome(record, mutationReindexOutcome{Receipt: record.id + "-ticket", Err: indexer.ErrCheckoutRefreshSuperseded})
}

func freshOutcome(record *mutationCommitRecord) mutationReindexOutcome {
	return checkoutOutcome(record, mutationReindexOutcome{Reindexed: true})
}
