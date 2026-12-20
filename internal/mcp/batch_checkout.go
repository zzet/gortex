package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// A known transaction is a catalog operation: its own interrupted publication
// may have withdrawn the route needed for ordinary source edits.
func (s *Server) isBatchContinuation(batch *batchRequest) bool {
	switch batch.mode {
	case batchStatus:
		return true
	case batchPreview:
		return false
	}
	if _, ok := s.batchTransactions.Load(batch.id); ok {
		return true
	}
	_, found, err := readBatchManifest(batch.id)
	return found || err != nil
}

func (s *Server) batchRequestArguments(req *mcp.CallToolRequest) map[string]any {
	args := req.GetArguments()
	if isFacadeToolName(req.Params.Name) {
		if spec, ok := s.viewFacadeOperation(req); ok {
			return normalizeFacadeArguments(spec, args)
		}
	}
	return args
}

func batchRequestID(args map[string]any) string {
	id, _ := args["transaction_id"].(string)
	return strings.TrimSpace(id)
}

type batchContinuationKey struct{}
type batchForwardKey struct{}

// A transaction lookup before checkout admission is not a reservation. The
// actual handler owns these resources until return or a lost registration race.
type batchForward struct {
	catalog         context.Context
	view            *requestView
	releaseByte     func()
	releaseIntent   func()
	releaseMutation func()
}

func (f *batchForward) close() {
	if f.releaseMutation != nil {
		f.releaseMutation()
	}
	if f.releaseIntent != nil {
		f.releaseIntent()
	}
	f.view.close()
	if f.releaseByte != nil {
		f.releaseByte()
	}
	*f = batchForward{}
}

// Closing a lease does not remove its context binding. Drop both before
// waiting for the owner, taking recoveryMu, or re-admitting publication.
func (s *Server) resumeBatchContinuation(ctx context.Context) (context.Context, error) {
	forward, _ := ctx.Value(batchForwardKey{}).(*batchForward)
	if forward == nil {
		return ctx, nil
	}
	catalog := forward.catalog
	control := checkoutControlFromContext(ctx)
	mutation := checkoutMutationFromContext(ctx)
	forward.close()
	if control == nil {
		// A routed contender can lose to a physical owner, or vice versa.
		selector := graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: mutation.checkoutID}
		var err error
		control, err = s.resolveCheckoutControlScope(catalog, selector, nil)
		if err != nil {
			return catalog, err
		}
	}
	return withCheckoutControl(catalog, control), nil
}

func (s *Server) validateBatchCheckout(ctx context.Context, receipt batchTransactionReceipt, physical *physicalBatchJournal) error {
	mutation := checkoutMutationFromContext(ctx)
	control := checkoutControlFromContext(ctx)
	if receipt.CheckoutID == "" {
		if mutation != nil || (control != nil && control.CheckoutScoped) {
			return fmt.Errorf("transaction %q belongs to the primary checkout, not the selected worktree", receipt.TransactionID)
		}
		return nil
	}
	id, inc, root := "", "", ""
	if mutation != nil {
		id, inc, root = mutation.checkoutID, mutation.incarnation, mutation.root
	} else if control != nil {
		id, inc, root = control.Checkout.CheckoutID, control.Checkout.Incarnation, control.Checkout.RootPath
	}
	sameRoot := physical != nil && pathkey.EqualPaths(root, receipt.CheckoutRoot) || pathkey.EqualPaths(resolveNearestExistingAncestor(root), receipt.CheckoutRoot)
	if id != receipt.CheckoutID || inc != receipt.Incarnation || !sameRoot {
		return fmt.Errorf("transaction %q does not belong to the selected checkout incarnation", receipt.TransactionID)
	}
	// Only callers selecting the recorded checkout can reach recovery. An
	// actual identity change is then decided under the physical lease, not
	// mistaken for an unauthorized caller or used to change a commit.
	if physical != nil {
		return nil
	}
	if receipt.RootIdentity == "" || gitstate.SamplePathEvidence(receipt.CheckoutRoot).RootIdentity != receipt.RootIdentity {
		return fmt.Errorf("transaction checkout root was replaced or is unavailable")
	}
	return nil
}

func (s *Server) acquireBatchRecovery(ctx context.Context, receipt batchTransactionReceipt, journal ...*physicalBatchJournal) (context.Context, func(), error) {
	var physical *physicalBatchJournal
	if len(journal) != 0 {
		physical = journal[0]
	}
	if err := s.validateBatchCheckout(ctx, receipt, physical); err != nil {
		return ctx, func() {}, err
	}
	if checkoutMutationFromContext(ctx) != nil {
		if physical != nil {
			// Only the owner admitting publication already has the bound
			// frontier. An unrelated lease is not evidence of checkout drift.
			scope, _ := ctx.Value(physicalBatchScopeKey{}).(*physicalBatchScope)
			if scope == nil || scope.journal != physical || scope.released.Load() {
				return ctx, func() {}, errors.New("physical replay requires its checkout recovery lease")
			}
			return ctx, func() {}, physical.validateLease(ctx)
		}
		return ctx, func() {}, nil
	}
	if s.lifecycle == nil {
		return ctx, func() {}, fmt.Errorf("checkout batch recovery requires its checkout coordinator")
	}
	if batchRecoveryBeforeAdmission != nil {
		batchRecoveryBeforeAdmission(ctx)
	}
	ctx = gitcmd.WithClass(ctx, gitcmd.Interactive)
	if physical != nil {
		lease, err := s.lifecycle.BeginPhysicalBatchRecovery(context.WithoutCancel(ctx), physical.Proof)
		if err != nil {
			return ctx, func() {}, err
		}
		proof, ok := lease.PhysicalBatchAuthority()
		if !ok || !lease.PhysicalBatchRecovery() || proof != physical.Proof {
			lease.Close()
			return ctx, func() {}, fmt.Errorf("%w: recovered checkout proof changed", indexer.ErrPhysicalBatchConflict)
		}
		ctx = withCheckoutMutation(ctx, lease, proof.Root)
		ctx, revoke := bindPhysicalBatch(ctx, physical, receipt.Files, true)
		return ctx, func() { revoke(); lease.Close() }, nil
	}
	mutation, err := s.lifecycle.BeginCheckoutRecovery(context.WithoutCancel(ctx), receipt.CheckoutID, receipt.Incarnation, receipt.CheckoutRoot, receipt.RootIdentity, receipt.CheckoutGeneration, receipt.HeadRef, receipt.HeadCommit, receipt.HeadTree)
	if err != nil {
		return ctx, func() {}, err
	}
	ctx = withCheckoutMutation(ctx, mutation, receipt.CheckoutRoot)
	for _, file := range receipt.Files {
		if err := guardCheckoutMutationPath(ctx, file.Path); err != nil {
			mutation.Close()
			return ctx, func() {}, err
		}
	}
	return ctx, mutation.Close, nil
}

func batchCheckoutFiles(receipt batchTransactionReceipt) []indexer.CheckoutBatchFile {
	files := make([]indexer.CheckoutBatchFile, 0, len(receipt.Files))
	for _, file := range receipt.Files {
		files = append(files, indexer.CheckoutBatchFile{Path: file.Path, SHA256: file.AfterSHA256, Absent: file.AfterAbsent})
	}
	return files
}

func verifyBatchAfterImages(ctx context.Context, receipt batchTransactionReceipt) error {
	for _, file := range receipt.Files {
		if err := guardCheckoutMutationPath(ctx, file.Path); err != nil {
			return err
		}
		if file.AfterAbsent {
			if _, err := os.Lstat(file.Path); !os.IsNotExist(err) {
				return fmt.Errorf("batch committed absence changed: %s", file.RelativePath)
			}
		} else {
			bytes, err := readRegularFile(file.Path)
			if err != nil || digestBatchBytes(bytes) != file.AfterSHA256 {
				return fmt.Errorf("batch committed content changed: %s", file.RelativePath)
			}
		}
	}
	return nil
}

type checkoutBatchScheduler interface {
	EnqueueBatchRefresh(context.Context, []indexer.CheckoutBatchFile) (*indexer.CheckoutRefreshTicket, error)
}

func (s *Server) refreshCheckoutBatchGraph(ctx context.Context, state *batchTransactionState, receipt batchTransactionReceipt, admissionErr error) {
	outcome := mutationReindexOutcome{checkoutScoped: true}
	var err error
	if admissionErr != nil {
		outcome.Err = admissionErr
	} else if err = s.validateBatchCheckout(ctx, receipt, state.physical); err != nil {
		outcome.Err = err
	} else {
		// All paths share one completion signal. Reuse a live receipt without
		// acquiring a lease that could block the publication it represents.
		if len(receipt.Files) > 0 && receipt.Files[0].ReindexReceipt != "" {
			var found bool
			outcome, found = s.mutationReceiptState(receipt.Files[0].ReindexReceipt)
			if !found {
				outcome = mutationReindexOutcome{checkoutScoped: true}
			} else if !outcome.checkoutScoped || outcome.checkoutID != receipt.CheckoutID || outcome.checkoutIncarnation != receipt.Incarnation {
				outcome.Err = fmt.Errorf("batch publication receipt does not belong to committed checkout incarnation")
			}
		}
		if outcome.Receipt == "" {
			if checkoutMutationFromContext(ctx) != nil {
				if state.physical != nil {
					err = s.preparePhysicalPublication(context.WithoutCancel(ctx), state.physical, receipt.Files)
				} else {
					err = verifyBatchAfterImages(ctx, receipt)
					if err == nil {
						err = prepareBatchRecovery(ctx)
					}
				}
				if err == nil {
					mutation := checkoutMutationFromContext(ctx)
					scheduler, ok := mutation.mutation.(checkoutBatchScheduler)
					if !ok {
						err = fmt.Errorf("checkout coordinator does not support atomic batch publication")
					} else {
						pin := handoffRequestView(ctx, viewmetrics.HandoffCheckoutRefresh)
						lap := s.beginAcknowledgementLap(ctx, editAckTicketAdmission)
						ticket, ticketErr := scheduler.EnqueueBatchRefresh(context.WithoutCancel(ctx), batchCheckoutFiles(receipt))
						lap.finish()
						err = ticketErr
						if err == nil && (ticket == nil || ticket.Ticket == nil || ticket.CheckoutID != receipt.CheckoutID || ticket.Incarnation != receipt.Incarnation || !pathkey.EqualPaths(ticket.Root, receipt.CheckoutRoot)) {
							err = fmt.Errorf("batch publication ticket does not belong to committed checkout")
						}
						if err != nil {
							pin.release()
						} else {
							tracked := s.trackSessionCheckoutRefreshTicket(ticket, SessionIDFromContext(ctx))
							tracked.pinView(pin)
							outcome = tracked.outcome(true)
						}
					}
				}
			}
			if checkoutMutationFromContext(ctx) == nil && err == nil {
				err = fmt.Errorf("checkout publication has no admitted recovery authority")
			}
			if err != nil {
				outcome.Err = err
			}
		}
	}
	if state.physical != nil && outcome.Receipt == "" && outcome.Err != nil && !errors.Is(outcome.Err, indexer.ErrPhysicalBatchConflict) && !errors.Is(outcome.Err, indexer.ErrCheckoutRefreshSuperseded) {
		// No ticket owns this commit. Leave the durable verdict pending and
		// let identical replay retry admission; status remains observational.
		receipt.Error = outcome.Err.Error()
		state.publish(receipt, true)
		return
	}
	if state.physical != nil {
		receipt.Error = ""
	}
	// Never wait under the checkout cycle lease. The handler releases it when
	// returning; status reads observe the shared ticket's eventual completion.
	receipt.GraphStatus = "pending"
	if outcome.Err != nil || (!outcome.Pending && !outcome.Reindexed) {
		receipt.GraphStatus = "failed"
	} else if outcome.Reindexed {
		receipt.GraphStatus = "fresh"
	}
	for i := range receipt.Files {
		receipt.Files[i].ReindexReceipt, receipt.Files[i].ReindexGeneration = outcome.Receipt, outcome.Generation
	}
	applyBatchPublicationResult(&receipt, "", outcome)
	s.finishBatchPublication(state, receipt)
}

type checkoutBatchAuthority interface {
	BatchAuthority() (int64, string, string, string)
}

func prepareBatchRecovery(ctx context.Context) error {
	if mutation := checkoutMutationFromContext(ctx); mutation != nil {
		if recovery, ok := mutation.mutation.(interface{ PrepareRecovery(context.Context) error }); ok {
			return recovery.PrepareRecovery(context.WithoutCancel(ctx))
		}
	}
	return nil
}

// batchRecoveryBeforeAdmission is a test seam for the cycle/transaction lock order.
var batchRecoveryBeforeAdmission func(context.Context)
