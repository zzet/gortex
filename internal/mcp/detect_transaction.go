package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/pathkey"
)

func (s *Server) waitDetectTransaction(ctx context.Context, target detectTarget, id string) (string, string) {
	for {
		receipt, state, err := s.batchTransactionEvidence(ctx, id)
		if err != nil || receipt.Status != "committed" || receipt.DiskStatus != "committed" || len(receipt.Files) == 0 {
			return detectPublicationUnavailable, ""
		}
		// File filters narrow the diff, never the barrier or its authority.
		for i := range receipt.Files {
			path := receipt.Files[i].Path
			if !s.detectPublicationPathInScope(target, path) || pathkey.EqualPaths(path, target.root) {
				return detectPublicationUnavailable, ""
			}
		}
		if state != nil && receipt.GraphStatus == "pending" && receipt.CompletedAt == nil && !batchHasTickets(receipt) {
			// A manifest update can wake us before admission. Re-read under
			// the original deadline, never join or replay the transaction.
			if admitted := state.detectBatchAdmission(); admitted != nil {
				select {
				case <-admitted:
				case <-ctx.Done():
					return mutationGraphPending, ""
				}
			}
			continue
		}
		if receipt.admissionRefused {
			return mutationGraphFailed, receipt.Error + ". " + batchReplayHint
		}
		status, tickets := s.batchPublicationStatus(&receipt, &target)
		if status == mutationGraphPending {
			for _, ticket := range tickets {
				if verdict := waitDetectTicket(ctx, ticket); verdict != mutationGraphFresh {
					return verdict, ""
				}
			}
			return mutationGraphFresh, ""
		}
		return status, receipt.Error
	}
}

func batchHasTickets(receipt batchTransactionReceipt) bool {
	for i := range receipt.Files {
		if receipt.Files[i].ReindexReceipt != "" {
			return true
		}
	}
	return false
}

// Register under the same lock as publish so admission can't be missed
// between reading the ACK and subscribing. state.done only denotes the ACK.
func (state *batchTransactionState) detectBatchAdmission() <-chan struct{} {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.ownsPublication() || state.receipt.CompletedAt != nil || state.receipt.GraphStatus != "pending" || batchHasTickets(state.receipt) {
		return nil
	}
	if state.admission == nil {
		state.admission = make(chan struct{})
	}
	return state.admission
}

// A status read and a wait classify the same snapshot. Only the wait retains
// pending tickets. Inspect the entire set before blocking on a slow sibling.
func (s *Server) batchPublicationStatus(receipt *batchTransactionReceipt, target *detectTarget) (string, []*mutationReceipt) {
	if receipt.Status != "committed" || receipt.DiskStatus != "committed" || len(receipt.Files) == 0 {
		return detectPublicationUnavailable, nil
	}
	var tickets []*mutationReceipt
	var tracked, pending bool
	for i := range receipt.Files {
		file := &receipt.Files[i]
		if i > 0 && receipt.CheckoutID != "" {
			if file.ReindexReceipt != receipt.Files[0].ReindexReceipt || file.ReindexGeneration != receipt.Files[0].ReindexGeneration {
				return detectPublicationUnavailable, nil
			}
			continue // a worktree has one ticket for the batch
		}
		if file.ReindexReceipt == "" {
			if file.ReindexGeneration != 0 && receipt.GraphStatus == "pending" {
				return detectPublicationUnavailable, nil
			}
			continue
		}
		value, ok := s.mutationReceipts.Load(file.ReindexReceipt)
		if !ok {
			if receipt.GraphStatus == "fresh" || receipt.GraphStatus == "failed" {
				continue // a durable verdict outlives the ticket
			}
			return detectPublicationUnavailable, nil
		}
		ticket := value.(*mutationReceipt)
		if ticket.checkoutID != receipt.CheckoutID || ticket.checkoutIncarnation != receipt.Incarnation ||
			ticket.generation != file.ReindexGeneration || (target != nil && ticket.repo != "" && ticket.repo != target.prefix) ||
			(receipt.CheckoutID == "" && !pathkey.EqualPaths(file.Path, ticket.path)) {
			return detectPublicationUnavailable, nil
		}
		tracked = true
		switch status := ticket.publicationStatus(); status {
		case mutationGraphPending:
			pending = true
			if target != nil {
				tickets = append(tickets, ticket)
			}
		case mutationGraphFresh:
		default:
			return status, nil
		}
	}
	if receipt.GraphStatus == "failed" {
		return mutationGraphFailed, nil
	}
	if pending {
		return mutationGraphPending, tickets
	}
	if tracked {
		return mutationGraphFresh, nil
	}
	if receipt.GraphStatus == "pending" && (target != nil || receipt.CompletedAt != nil) {
		return detectPublicationUnavailable, nil
	}
	if receipt.GraphStatus == "fresh" && receipt.CheckoutID == "" {
		for i := range receipt.Results {
			r := &receipt.Results[i]
			if r.Reindexed && r.ReindexAppliedGeneration < r.ReindexGeneration {
				return mutationGraphFailed, nil
			}
		}
	}
	return publicationStatus(receipt.GraphStatus, "", 0, 0, false), nil
}
