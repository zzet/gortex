package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// checkoutMutationLifecycle is the request's already-acquired checkout lease.
// Keeping this narrow also lets handler tests prove that neither a primary
// watcher nor a canonical indexer is used for a selected-worktree mutation.
type checkoutMutationLifecycle interface {
	Prepare(context.Context) error
	Refresh(context.Context) (indexer.CheckoutCycle, error)
}

// checkoutMutationScheduler queues publication on the existing coordinator loop.
// The request must return before that loop can acquire the checkout lease.
type checkoutMutationScheduler interface {
	EnqueueRefresh(context.Context, string) (*indexer.CheckoutRefreshTicket, error)
}

type checkoutMutationIdentity interface {
	Identity() (checkoutID, incarnation string)
}

type checkoutMutationContextKey struct{}

type checkoutMutationState struct {
	mutation      checkoutMutationLifecycle
	root          string
	checkoutID    string
	incarnation   string
	committedHash string
	committedPath string
	// Set only at top-level admission for a single-file operation. A batch
	// may reuse commitFileMutation, but one refused file cannot prove that
	// the batch as a whole applied no bytes.
	singleFile bool
}

func withCheckoutMutation(ctx context.Context, mutation checkoutMutationLifecycle, root string) context.Context {
	state := &checkoutMutationState{
		mutation: mutation,
		root:     resolveNearestExistingAncestor(root),
	}
	if identity, ok := mutation.(checkoutMutationIdentity); ok {
		state.checkoutID, state.incarnation = identity.Identity()
	}
	return context.WithValue(ctx, checkoutMutationContextKey{}, state)
}

func checkoutMutationFromContext(ctx context.Context) *checkoutMutationState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(checkoutMutationContextKey{}).(*checkoutMutationState)
	return state
}

// guardCheckoutMutationPath is stricter than read confinement: an absolute
// path naming another indexed checkout is not a valid target for this lease.
// Resolve the nearest existing ancestor too, so a newly created file cannot
// escape through a symlinked parent. The selected root itself may be an alias.
func guardCheckoutMutationPath(ctx context.Context, path string) error {
	state := checkoutMutationFromContext(ctx)
	if state == nil {
		return nil
	}
	if state.mutation == nil {
		return fmt.Errorf("checkout mutation requires an absolute path in its selected working copy")
	}
	return guardCheckoutMutationResolvedRootPath(state.root, path)
}

func guardCheckoutMutationRootPath(root, path string) error {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return fmt.Errorf("checkout mutation requires an absolute path in its selected working copy")
	}
	root = resolveNearestExistingAncestor(root)
	if !filepath.IsAbs(root) {
		return fmt.Errorf("checkout mutation requires an absolute path in its selected working copy")
	}
	return guardCheckoutMutationResolvedRootPath(root, path)
}

func guardCheckoutMutationResolvedRootPath(root, path string) error {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return fmt.Errorf("checkout mutation requires an absolute path in its selected working copy")
	}
	// AtomicWriteFile replaces the named directory entry, not a symlink's
	// target. A link in the primary pointing into this worktree must therefore
	// fail even though the bytes read through it belong to the selected root.
	entry := filepath.Join(resolveNearestExistingAncestor(filepath.Dir(path)), filepath.Base(path))
	if err := guardCheckoutMutationResolvedPath(root, entry, path); err != nil {
		return err
	}
	resolved := resolveNearestExistingAncestor(path)
	if resolved == entry {
		return nil
	}
	return guardCheckoutMutationResolvedPath(root, resolved, path)
}

func guardCheckoutMutationResolvedPath(root, resolved, path string) error {
	if !pathkey.HasPathPrefix(resolved, root) || pathkey.EqualPaths(resolved, root) {
		return fmt.Errorf("checkout mutation target %q is outside selected working copy %q", path, root)
	}
	// A repository nested below the selected checkout has independent dirty
	// state and a different coordinator, even though lexical confinement passes.
	// Use the same path identity for confinement and termination: a case or
	// separator alias must not make the selected root's own .git look nested.
	dir := resolved
	for ; !pathkey.EqualPaths(dir, root); dir = filepath.Dir(dir) {
		if strings.EqualFold(filepath.Base(dir), ".git") {
			return fmt.Errorf("checkout source mutation cannot modify Git metadata: %q", path)
		}
		if pathkey.EqualPaths(dir, filepath.Dir(dir)) {
			return fmt.Errorf("could not verify selected checkout root for mutation target %q", path)
		}
		if dir == resolved {
			continue // Only ancestors, not the source file, can contain a nested .git.
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return fmt.Errorf("checkout mutation target %q belongs to nested checkout %q; select that checkout instead", path, dir)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("could not verify checkout mutation target %q: %w", path, err)
		}
	}
	if dir != root {
		// Identity folding follows the host default, but a particular volume
		// may be case-sensitive. Never grant a lease for /repo access to a
		// physically distinct /REPO merely because their names fold equally.
		selected, selectedErr := os.Stat(root)
		matched, matchedErr := os.Stat(dir)
		if selectedErr != nil || matchedErr != nil || !os.SameFile(selected, matched) {
			return fmt.Errorf("could not verify selected checkout root identity for mutation target %q", path)
		}
	}
	return nil
}

func prepareCheckoutMutation(ctx context.Context, path string) error {
	state := checkoutMutationFromContext(ctx)
	if state == nil {
		return nil
	}
	if err := guardCheckoutMutationPath(ctx, path); err != nil {
		return err
	}
	return state.mutation.Prepare(ctx)
}

func (s *Server) refreshCheckoutMutation(ctx context.Context, path string, state *checkoutMutationState) mutationReindexOutcome {
	outcome := mutationReindexOutcome{checkoutScoped: true}
	if err := guardCheckoutMutationPath(ctx, path); err != nil {
		outcome.Err = err
		return outcome
	}
	if scheduler, ok := state.mutation.(checkoutMutationScheduler); ok {
		// Disk has committed, so caller cancellation must not abandon graph
		// publication. Admission only captures evidence and signals the existing
		// coordinator: never wait here while the handler still holds its lease.
		//
		// That is also why the admitted work needs a lifetime of its own. It
		// runs on the coordinator long after this handler returned and released
		// its view, so join that view's lease on its behalf before admission.
		// The pin rides on the receipt and is dropped when the ticket reports:
		// the generations this request read stay pinned for exactly as long as
		// the detached publication is outstanding, cancellation tail included.
		pin := handoffRequestView(ctx, viewmetrics.HandoffCheckoutRefresh)
		record, interimKey := s.openMutationPhases(ctx, state.checkoutID, path)
		admissionLap := s.beginAcknowledgementLap(ctx, editAckTicketAdmission)
		ticket, err := scheduler.EnqueueRefresh(indexer.WithPublicationRecord(withCommittedWrite(context.WithoutCancel(ctx), state, path), record), path)
		admissionLap.finish()
		if err != nil {
			failMutationPhases(record)
			pin.release()
			outcome.Err = fmt.Errorf("checkout graph refresh admission failed after disk commit: %w", err)
			return outcome
		}
		if ticket == nil || ticket.Ticket == nil || ticket.Ticket.Done == nil || ticket.CheckoutID == "" || ticket.Incarnation == "" {
			// A rejected admission has no completion signal, so nothing would
			// ever release a pin taken for it. An unreleasable pin blocks
			// retirement forever, which is strictly worse than the unpinned
			// window this error already describes, so the handoff is dropped
			// on every rejection path below.
			failMutationPhases(record)
			pin.release()
			outcome.Err = fmt.Errorf("checkout graph refresh admission returned no scoped completion ticket")
			return outcome
		}
		if state.checkoutID != "" && (ticket.CheckoutID != state.checkoutID || ticket.Incarnation != state.incarnation) {
			failMutationPhases(record)
			pin.release()
			outcome.Err = fmt.Errorf("checkout graph refresh ticket does not belong to the committed checkout incarnation")
			return outcome
		}
		if !pathkey.EqualPaths(ticket.Ticket.Path, path) {
			failMutationPhases(record)
			pin.release()
			outcome.Err = fmt.Errorf("checkout graph refresh ticket does not name the committed file")
			return outcome
		}
		if state.committedHash != "" && (!pathkey.EqualPaths(state.committedPath, path) || ticket.ContentHash != state.committedHash) {
			failMutationPhases(record)
			pin.release()
			outcome.Err = fmt.Errorf("%w: checkout file changed after disk commit before publication admission", indexer.ErrCheckoutRefreshSuperseded)
			return outcome
		}
		receipt := s.trackSessionCheckoutRefreshTicket(ticket, SessionIDFromContext(ctx))
		receipt.pinView(pin)
		s.beginMutationPhases(record, interimKey, receipt, ticket)
		return receipt.outcome(true)
	}
	// Embedded adapters without queue support retain their synchronous contract.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.mutationWaitDuration())
	defer cancel()
	cycle, err := state.mutation.Refresh(refreshCtx)
	if err != nil {
		outcome.Err = fmt.Errorf("checkout graph refresh failed after disk commit: %w", err)
		return outcome
	}
	if cycle.Err != nil {
		outcome.Err = fmt.Errorf("checkout graph refresh did not publish an exact view: %w", cycle.Err)
		return outcome
	}
	if cycle.Rescheduled || cycle.Deferred || cycle.DirtyGenerationID <= 0 || cycle.CommitGenerationID <= 0 {
		outcome.Err = fmt.Errorf("checkout graph refresh did not publish an exact view (rescheduled=%t deferred=%t commit_generation=%d dirty_generation=%d)", cycle.Rescheduled, cycle.Deferred, cycle.CommitGenerationID, cycle.DirtyGenerationID)
		return outcome
	}
	outcome.Reindexed = true
	outcome.AppliedGeneration = uint64(cycle.DirtyGenerationID)
	return outcome
}

// withCommittedWrite tells the ticket's capture sample which file this request
// just wrote and the exact bytes it wrote (their SHA-256), so the sample can
// prove that one young file by content instead of paying the git fence for it
// (gitstate.WithKnownWrite). Any other young file still takes the fence.
func withCommittedWrite(ctx context.Context, state *checkoutMutationState, path string) context.Context {
	if state == nil || state.committedHash == "" || !pathkey.EqualPaths(state.committedPath, path) || state.root == "" {
		return ctx
	}
	rel, err := filepath.Rel(state.root, resolveNearestExistingAncestor(path))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ctx
	}
	return gitstate.WithKnownWrite(ctx, rel, state.committedHash)
}
