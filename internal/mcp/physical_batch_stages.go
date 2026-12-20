package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/pathkey"
)

// Plan unpredictable names before exclusive creation. A crash before the
// identity barrier can leave only empty placeholders, never file contents.
// A name without its identity is never authority to remove an entry.
func (p *physicalBatchJournal) planPhysicalStages(n int) {
	p.Reservations = make([]physicalBatchStage, n)
	for i := range p.Reservations {
		p.Reservations[i].Name = newPhysicalStageName()
	}
}

// Reserve the whole set, journal its identities in one durability barrier,
// then populate the very same handles. Neither reservation authorizes a rename.
func (s *Server) stagePhysicalFiles(ctx context.Context, r batchTransactionReceipt, p *physicalBatchJournal, content func(batchTransactionFile) ([]byte, error)) error {
	files := r.Files[:len(p.Reservations)]
	handles := make([]*os.File, len(files))
	defer func() {
		for _, f := range handles {
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.guardPhysicalBatchPath(ctx, f.Path); err != nil {
			return physicalConflict(err)
		}
		stage, handle, err := reservePhysicalBatchStage(f.Path, p.Entries[i].Original.Parent, p.Reservations[i].Name, f.Mode)
		if err != nil {
			return err
		}
		p.Reservations[i], handles[i] = stage, handle
	}
	if err := s.persistBatchJournal(r, p); err != nil {
		return err
	}
	reserved, staged := "reserved", "staged"
	if p.Phase == physicalAuthorized {
		reserved, staged = "restore_reserved", "restore_staged"
	}
	s.physicalStep(reserved, "")
	if err := p.validateLease(ctx); err != nil {
		return err
	}
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := content(f)
		if err != nil {
			return err
		}
		if err := s.guardPhysicalBatchPath(ctx, f.Path); err != nil {
			return physicalConflict(err)
		}
		err = fillPhysicalBatchStage(f.Path, p.Entries[i].Original.Parent, p.Reservations[i], handles[i], data, f.Mode)
		closeErr := handles[i].Close()
		handles[i] = nil
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
		s.physicalStep(staged, f.Path)
	}
	return s.syncBatchDirectories(batchFileDirectories(files)...)
}

// Cleanup is independent of the target's current contents. Never use a
// directory sweep or unlink a basename solely because it was in the journal.
func (s *Server) removePhysicalStages(ctx context.Context, r batchTransactionReceipt, p *physicalBatchJournal, reservationsOnly bool) error {
	if err := p.validateLease(ctx); err != nil {
		return err
	}
	var errs []error
	for i, f := range r.Files {
		e := p.Entries[i]
		remove := func(stage physicalBatchStage, hash string, reserved bool) error {
			if !stage.valid() {
				return nil
			}
			if !mutationPathAdmitted(ctx, pathkey.MutationKey(f.Path)) {
				return fmt.Errorf("stage cleanup requires the lock for %s", f.RelativePath)
			}
			path := filepath.Join(filepath.Dir(f.Path), stage.Name)
			if err := guardCheckoutMutationPath(ctx, path); err != nil {
				return err
			}
			if err := guardGitMetadataMutation(ctx, path); err != nil {
				return err
			}
			if reserved {
				return cleanupPhysicalBatchReservation(f.Path, e.Original.Parent, stage, hash, f.Mode)
			}
			return cleanupPhysicalBatchStage(f.Path, e.Original.Parent, stage, hash, f.Mode)
		}
		if i < len(p.Reservations) {
			hash := f.AfterSHA256
			if p.Phase == physicalAuthorized {
				hash = f.BeforeSHA256
			}
			if err := remove(p.Reservations[i], hash, true); err != nil {
				errs = append(errs, err)
			}
		}
		if !reservationsOnly {
			if err := remove(e.Forward, f.AfterSHA256, false); err != nil {
				errs = append(errs, err)
			}
			if err := remove(e.Restore, f.BeforeSHA256, false); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := s.syncBatchDirectories(batchFileDirectories(r.Files)...); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Server) finishPhysicalBatch(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt, status, disk, message string) batchTransactionReceipt {
	result := s.finishBatchTransaction(state, r, status, disk, "not_started", message)
	if result.Status == status {
		s.physicalStep("terminal", "")
		if err := s.removePhysicalStages(context.WithoutCancel(ctx), result, state.physical, false); err == nil {
			state.stagesCleaned.Store(true)
		}
	}
	return result
}

// Called only by identical replay under recoveryMu, never by status. A
// terminal manifest might have survived a failed sync or a crash before
// cleanup. Preserve the verdict even if we cannot reacquire its checkout.
func (s *Server) resumePhysicalCleanup(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt) {
	if state.stagesCleaned.Load() || len(r.Files) == 0 {
		return
	}
	if batchReceiptCleanupSafe(r) {
		_ = s.cleanupBatchBackups(r)
	}
	ctx, release, err := s.acquireBatchRecovery(ctx, r, state.physical)
	if err != nil {
		return
	}
	defer release()
	ctx, unlock, err := lockPhysicalBatch(ctx, r.Files)
	if err != nil {
		return
	}
	defer unlock()
	if err := s.removePhysicalStages(ctx, r, state.physical, false); err == nil {
		state.stagesCleaned.Store(true)
	}
}
