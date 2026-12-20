package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/indexer"
)

func lockPhysicalBatch(ctx context.Context, files []batchTransactionFile) (context.Context, func(), error) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	locked, release, err := acquireMutationPaths(wait, paths)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		err = physicalConflict(err)
	}
	return context.WithoutCancel(locked), release, err
}

func (s *Server) physicalRecoveryError(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt, err error) batchTransactionReceipt {
	if errors.Is(err, indexer.ErrPhysicalBatchConflict) {
		// In particular a HEAD change revokes authority to restore even an
		// otherwise proven prefix. Preserve the backups for manual recovery.
		return s.finishPhysicalBatch(ctx, state, r, "recovery_conflict", "conflict", err.Error())
	}
	return state.physicalRetry(err)
}

// recoveryMu serializes all retries. In particular do not rely on the in-memory
// phase after an uncertain rename or sync; a terminal manifest on disk wins.
func (s *Server) recoverPhysicalBatch(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt) {
	p := state.physical
	select {
	case <-state.done:
		disk, proof, found, err := readBatchJournal(r.TransactionID)
		if err != nil {
			state.physicalRetry(err)
			return
		}
		if !found && len(r.Files) == 0 {
			// A refusal before the first durable snapshot can only be aborted.
			p.Phase, p.Entries, p.Installed = physicalPrepared, nil, 0
			s.finishBatchTransaction(state, r, "aborted", "unchanged", "not_started", r.Error)
			return
		}
		if !found || proof == nil || proof.Proof != p.Proof || disk.Fingerprint != state.fingerprint {
			state.physicalRetry(errors.New("physical transaction journal missing or changed"))
			return
		}
		p.Phase, p.Entries, p.Installed, p.Reservations = proof.Phase, proof.Entries, proof.Installed, proof.Reservations
		r = disk
		if r.Status != "prepared" {
			if err := s.syncPhysicalManifest(r.TransactionID); err != nil {
				state.physicalRetry(err)
				return
			}
			state.publish(r, true)
			if r.Status == "committed" && r.GraphStatus == "pending" {
				s.refreshBatchGraph(ctx, state)
			} else {
				s.resumePhysicalCleanup(ctx, state, r)
			}
			return
		}
	default:
	}
	r.Recovered = true
	// Only target writes require the checkout lease. Keep lease-before-lock
	// ordering, but take the locks even on conflict for terminal cleanup.
	var leaseErr error
	if p.Phase != physicalPrepared {
		var release func()
		ctx, release, leaseErr = s.acquireBatchRecovery(ctx, r, p)
		if leaseErr == nil {
			defer release()
		} else if !errors.Is(leaseErr, indexer.ErrPhysicalBatchConflict) {
			state.physicalRetry(leaseErr)
			return
		}
	}
	ctx, unlock, err := lockPhysicalBatch(ctx, r.Files)
	if err != nil {
		s.physicalRecoveryError(ctx, state, r, err)
		return
	}
	defer unlock()
	if p.Phase == physicalPrepared {
		// Even if HEAD moved, this journal never authorized a rename.
		s.abortPhysicalBatch(ctx, state, r, "unchanged", "recovered before write authorization")
		return
	}
	if leaseErr != nil {
		s.physicalRecoveryError(ctx, state, r, leaseErr)
		return
	}
	prefix, err := s.physicalPrefix(ctx, p, r.Files)
	if err != nil {
		s.physicalRecoveryError(ctx, state, r, err)
		return
	}
	switch {
	case p.Phase == physicalRollingBack:
		// Its manifest rename may have completed before a failed sync. Even if
		// no restores remain, never downgrade this to an unchanged abort.
		if err := s.syncPhysicalManifest(r.TransactionID); err != nil {
			state.physicalRetry(err)
			return
		}
		s.rollbackPhysicalBatch(ctx, state, r, prefix, "resumed interrupted physical rollback")
	case len(p.Reservations) > 0:
		// A live directory-sync failure may have selected rollback even
		// when every target was installed. Do not promote it to a commit.
		if prefix != len(p.Reservations) {
			s.physicalRecoveryError(ctx, state, r, physicalConflict(errors.New("rollback reservation prefix changed")))
			return
		}
		s.rollbackPhysicalBatch(ctx, state, r, prefix, "resumed staging physical rollback")
	case prefix == 0:
		s.abortPhysicalBatch(ctx, state, r, "unchanged", "recovered physical transaction before the first replacement")
	case prefix == len(r.Files):
		if s.recordPhysicalCommit(ctx, state, &r) {
			s.refreshBatchGraph(ctx, state)
		}
	default:
		s.rollbackPhysicalBatch(ctx, state, r, prefix, "recovered interrupted physical batch by restoring original bytes")
	}
}

func (s *Server) stagePhysicalRollback(ctx context.Context, r batchTransactionReceipt, p *physicalBatchJournal, prefix int) error {
	if len(p.Reservations) > 0 {
		// We cannot reuse a writer handle across restart. Dispose of the
		// previous attempt's proven reservations before planning new names.
		if err := s.removePhysicalStages(ctx, r, p, true); err != nil {
			return physicalConflict(err)
		}
	}
	p.planPhysicalStages(prefix)
	if err := s.persistBatchJournal(r, p); err != nil {
		return err
	}
	if err := s.stagePhysicalFiles(ctx, r, p, func(f batchTransactionFile) ([]byte, error) {
		backup, err := physicalBackupPath(r, f)
		if err != nil {
			return nil, physicalConflict(err)
		}
		data, _, _, err := readPhysicalBatchFile(backup)
		if err != nil {
			return nil, physicalConflict(err)
		}
		if digestBatchBytes(data) != f.BeforeSHA256 {
			return nil, physicalConflict(fmt.Errorf("rollback backup changed: %s", f.RelativePath))
		}
		return data, nil
	}); err != nil {
		return err
	}
	if err := s.requirePhysicalPrefix(ctx, p, r.Files, prefix); err != nil {
		return err
	}
	if err := checkPhysicalRestores(r, p, prefix); err != nil {
		return err
	}
	for i, stage := range p.Reservations {
		p.Entries[i].Restore = stage
	}
	p.Reservations = nil
	p.Phase, p.Installed = physicalRollingBack, prefix
	if err := s.persistBatchJournal(r, p); err != nil {
		return err
	}
	s.physicalStep("rollback_authorized", "")
	return nil
}

func checkPhysicalRestores(r batchTransactionReceipt, p *physicalBatchJournal, prefix int) error {
	for i, f := range r.Files[:prefix] {
		e := p.Entries[i]
		if err := verifyPhysicalBackup(r, f); err != nil {
			return physicalConflict(err)
		}
		stage := e.Restore
		if p.Phase == physicalAuthorized {
			stage = p.Reservations[i]
		}
		if err := checkPhysicalBatchStage(f.Path, e.Original.Parent, stage, f.BeforeSHA256, f.Mode); err != nil {
			return physicalConflict(err)
		}
	}
	return nil
}

func (s *Server) preparePhysicalRollback(ctx context.Context, r batchTransactionReceipt, p *physicalBatchJournal, prefix int) error {
	if p.Phase != physicalRollingBack {
		if err := s.stagePhysicalRollback(ctx, r, p, prefix); err != nil {
			return err
		}
	}
	if err := s.requirePhysicalPrefix(ctx, p, r.Files, prefix); err != nil {
		return err
	}
	if err := checkPhysicalRestores(r, p, prefix); err != nil {
		return err
	}
	if !r.Recovered || prefix == 0 {
		return nil
	}
	if err := prepareBatchRecovery(ctx); err != nil {
		return err
	}
	if err := s.requirePhysicalPrefix(ctx, p, r.Files, prefix); err != nil {
		return err
	}
	return checkPhysicalRestores(r, p, prefix)
}

func (s *Server) rollbackPhysicalBatch(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt, prefix int, message string) batchTransactionReceipt {
	p := state.physical
	if err := s.preparePhysicalRollback(ctx, r, p, prefix); err != nil {
		return s.physicalRecoveryError(ctx, state, r, err)
	}
	for i := prefix - 1; i >= 0; i-- {
		f := r.Files[i]
		_, err := s.commitFileMutation(ctx, "batch_edit", "", "", f.RelativePath, f.Path, nil, f.Mode, sourceMutationOperation{kind: batchRestoreWrite})
		if err != nil {
			// A failed post-rename verification is ambiguous too. Never discard a
			// remaining restore stage or retry past an unrecognized object.
			remaining, checkErr := s.physicalPrefix(ctx, p, r.Files)
			if checkErr == nil && remaining != i && remaining != i+1 {
				checkErr = physicalConflict(err)
			}
			if checkErr == nil {
				checkErr = checkPhysicalRestores(r, p, remaining)
			}
			if checkErr != nil {
				err = checkErr
			}
			return s.physicalRecoveryError(ctx, state, r, err)
		}
		s.physicalStep("restored", f.Path)
	}
	if err := s.requirePhysicalPrefix(ctx, p, r.Files, 0); err != nil {
		return s.physicalRecoveryError(ctx, state, r, err)
	}
	// The durability frontier is the entire journal, not just this process's
	// suffix of restores. In particular it remains nonempty after the last one.
	if err := s.syncBatchDirectories(batchFileDirectories(r.Files)...); err != nil {
		return state.physicalRetry(err)
	}
	return s.abortPhysicalBatch(ctx, state, r, "rolled_back", message)
}
