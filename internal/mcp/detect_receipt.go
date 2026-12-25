package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/pathkey"
)

// A physical receipt can name a synchronous publication or the ticket admitted
// for that commit. Never substitute the newest ticket for the same path.
func (s *Server) waitDetectReceipt(ctx context.Context, target detectTarget, id string) string {
	if graphFreshnessReceiptID.MatchString(id) {
		return waitDetectTicket(ctx, s.detectPublicationTicket(ctx, target, id))
	}
	record, ok := s.mutationCommits.byReceipt(id)
	if !ok || time.Since(record.startedAt) > mutationCommitRetention || !s.detectPublicationPathInScope(target, record.absPath) {
		return detectPublicationUnavailable
	}
	checkout, incarnation := mutationCheckoutScope(ctx)
	snap := record.snapshot()
	if snap.CheckoutID != checkout || snap.CheckoutIncarnation != incarnation ||
		snap.DiskStatus != mutationDiskCommitted || !snap.GraphRecorded || snap.Reason == "receipt_lost" {
		return detectPublicationUnavailable
	}
	switch {
	case snap.GraphStatus == mutationGraphSuperseded || snap.Reason == committedReconcileSuperseded:
		return mutationGraphSuperseded
	case snap.GraphStatus == mutationGraphFailed:
		return mutationGraphFailed
	case snap.GraphStatus == mutationGraphFresh:
		if snap.coalescedByOwnedPublication || snap.AppliedGeneration > snap.ReindexGeneration {
			return mutationGraphSuperseded
		}
		if snap.AppliedGeneration < snap.ReindexGeneration {
			return mutationGraphFailed
		}
	case snap.GraphStatus != mutationGraphPending:
		return detectPublicationUnavailable
	}

	// Full ACK omits the public ID. If it retained an internal binding, check
	// it even on success: a later repair can make the ledger look fresh.
	ticketID := snap.ReindexReceipt
	if ticketID == "" {
		ticketID = snap.publicationReceipt
	}
	if ticketID == "" {
		if snap.GraphStatus == mutationGraphFresh {
			return mutationGraphFresh
		}
		return detectPublicationUnavailable
	}
	ticket := s.detectPublicationTicket(ctx, target, ticketID)
	if ticket == nil || ticket.generation != snap.ReindexGeneration || !pathkey.EqualPaths(ticket.path, record.absPath) ||
		(ticket.reconcileCommitSeq != 0 && (ticket.reconcileCommitSeq != snap.CommitSeq || ticket.reconcileBlob != snap.NewSHA)) {
		return detectPublicationUnavailable
	}
	return waitDetectTicket(ctx, ticket)
}
