package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/pathkey"
)

// A later watcher generation on the same path covers an earlier edit. A
// checkout's applied generation is a route ID, not its admission sequence.
func publicationStatus(graph, reason string, requested, applied uint64, checkout bool) string {
	switch {
	case reason == committedReconcileSuperseded:
		return mutationGraphSuperseded
	case reason == "receipt_lost" || graph == mutationGraphStale || graph == "untracked":
		return detectPublicationUnavailable
	case graph == mutationGraphFresh && !checkout && applied < requested:
		return mutationGraphFailed
	default:
		return graph
	}
}

// Both change.receipt and change.detect report this verdict. The historical
// graph_status of a commit remains unchanged if a later repair covers it.
func (r *mutationReceipt) publicationStatus() string {
	select {
	case <-r.done:
	default:
		return mutationGraphPending
	}
	outcome := r.outcome(false)
	return publicationStatus(graphStatusFor(outcome), outcome.graphReason, outcome.Generation, outcome.AppliedGeneration, outcome.checkoutScoped)
}

func (s *Server) commitPublication(snap mutationCommitSnapshot, path string) (string, *mutationReceipt) {
	if snap.DiskStatus != mutationDiskCommitted || !snap.GraphRecorded || snap.Reason == "receipt_lost" {
		return detectPublicationUnavailable, nil
	}
	status := publicationStatus(snap.GraphStatus, snap.Reason, snap.ReindexGeneration, snap.AppliedGeneration, snap.CheckoutID != "")
	if status == mutationGraphSuperseded {
		return status, nil
	}
	id := snap.ReindexReceipt
	if id == "" {
		id = snap.publicationReceipt // full ACK omits the public ID
	}
	if id == "" {
		if status == mutationGraphPending {
			return detectPublicationUnavailable, nil
		}
		return status, nil
	}
	value, _ := s.mutationReceipts.Load(id)
	ticket, _ := value.(*mutationReceipt)
	if ticket == nil || ticket.generation != snap.ReindexGeneration || ticket.checkoutID != snap.CheckoutID ||
		ticket.checkoutIncarnation != snap.CheckoutIncarnation || !pathkey.EqualPaths(ticket.path, path) ||
		(ticket.reconcileCommitSeq != 0 && (ticket.reconcileCommitSeq != snap.CommitSeq || ticket.reconcileBlob != snap.NewSHA)) {
		return detectPublicationUnavailable, nil
	}
	return ticket.publicationStatus(), ticket
}

func (s *Server) waitDetectReceipt(ctx context.Context, target detectTarget, id string) string {
	if graphFreshnessReceiptID.MatchString(id) {
		return waitDetectTicket(ctx, s.detectPublicationTicket(ctx, target, id))
	}
	record, ok := s.mutationCommits.byReceipt(id)
	if !ok || time.Since(record.startedAt) > mutationCommitRetention || !mutationCommitInScope(ctx, record) ||
		!s.detectPublicationPathInScope(target, record.absPath) {
		return detectPublicationUnavailable
	}
	status, ticket := s.commitPublication(record.snapshot(), record.absPath)
	if ticket != nil && ticket.repo != "" && ticket.repo != target.prefix {
		return detectPublicationUnavailable
	}
	if status == mutationGraphPending {
		return waitDetectTicket(ctx, ticket)
	}
	return status
}
