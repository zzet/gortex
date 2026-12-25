package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/pathkey"
)

func (s *Server) waitDetectTransaction(ctx context.Context, target detectTarget, id string) string {
	receipt, state, err := s.batchTransactionEvidence(ctx, id)
	if err != nil || receipt.Status != "committed" || receipt.DiskStatus != "committed" || len(receipt.Files) == 0 {
		return detectPublicationUnavailable
	}
	// The whole committed file set must be in scope, even for a file diff.
	for i := range receipt.Files {
		path := receipt.Files[i].Path
		if !s.detectPublicationPathInScope(target, path) || pathkey.EqualPaths(path, target.root) {
			return detectPublicationUnavailable
		}
	}

	// The ACK can precede even the first ticket. Never join/replay the
	// transaction: only its existing owner may advance publication.
	if state != nil && receipt.GraphStatus == "pending" && receipt.CompletedAt == nil {
		if admitted := state.detectBatchAdmission(); admitted != nil {
			select {
			case <-admitted:
			case <-ctx.Done():
				return mutationGraphPending
			}
		}
		receipt = state.snapshot()
	}
	return s.waitDetectBatchPublication(ctx, target, &receipt)
}

// Register under the same lock as publish so admission can't be missed
// between reading the ACK and subscribing. state.done only denotes the ACK.
func (state *batchTransactionState) detectBatchAdmission() <-chan struct{} {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.ownsPublication() || state.receipt.CompletedAt != nil || state.receipt.GraphStatus != "pending" {
		return nil
	}
	for i := range state.receipt.Files {
		if state.receipt.Files[i].ReindexReceipt != "" {
			return nil
		}
	}
	if state.admission == nil {
		state.admission = make(chan struct{})
	}
	return state.admission
}

func (s *Server) waitDetectBatchPublication(ctx context.Context, target detectTarget, receipt *batchTransactionReceipt) string {
	switch receipt.GraphStatus {
	case "fresh", "pending", "failed":
	default:
		return detectPublicationUnavailable
	}

	// Inspect every member before blocking. A known failure or a missing
	// ticket must not be hidden behind a slow sibling.
	var pending []*mutationReceipt
	tracked := false
	for i := range receipt.Files {
		file := &receipt.Files[i]
		if i > 0 && receipt.CheckoutID != "" {
			if file.ReindexReceipt != receipt.Files[0].ReindexReceipt || file.ReindexGeneration != receipt.Files[0].ReindexGeneration {
				return detectPublicationUnavailable
			}
			continue // A checkout shares one ticket across its entire batch.
		}
		if file.ReindexReceipt == "" {
			// Only a completed ACK can attest to a synchronous member
			// alongside the still-pending tickets of a canonical batch.
			if receipt.GraphStatus == "pending" && (receipt.CompletedAt == nil || file.ReindexGeneration != 0) {
				return detectPublicationUnavailable
			}
			continue
		}
		ticket := s.detectPublicationTicket(ctx, target, file.ReindexReceipt)
		if ticket == nil {
			if _, present := s.mutationReceipts.Load(file.ReindexReceipt); present || receipt.GraphStatus == "pending" {
				return detectPublicationUnavailable
			}
			continue // A durable terminal verdict outlives receipt retention.
		}
		if ticket.generation != file.ReindexGeneration || (receipt.CheckoutID == "" && !pathkey.EqualPaths(file.Path, ticket.path)) {
			return detectPublicationUnavailable
		}
		tracked = true
		switch status := detectTicketStatus(ticket); status {
		case mutationGraphPending:
			pending = append(pending, ticket)
		case mutationGraphFresh:
		default:
			return status
		}
	}
	if receipt.GraphStatus == "failed" {
		return mutationGraphFailed
	}
	if !tracked && receipt.GraphStatus == "pending" {
		return detectPublicationUnavailable
	}
	// Ordinary freshness accepts a newer covering generation. A canonical
	// batch still records which generation actually reached the graph.
	if receipt.CheckoutID == "" && receipt.GraphStatus == "fresh" {
		for i := range receipt.Results {
			r := &receipt.Results[i]
			if r.Reindexed && r.ReindexAppliedGeneration > r.ReindexGeneration {
				return mutationGraphSuperseded
			}
			if r.Reindexed && r.ReindexAppliedGeneration < r.ReindexGeneration {
				return mutationGraphFailed
			}
		}
	}
	for _, ticket := range pending {
		if status := waitDetectTicket(ctx, ticket); status != mutationGraphFresh {
			return status
		}
	}
	return mutationGraphFresh
}
