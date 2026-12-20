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

func (s *Server) physicalRecoveryError(state *batchTransactionState, r batchTransactionReceipt, err error) batchTransactionReceipt {
	if errors.Is(err, indexer.ErrPhysicalBatchConflict) {
		return s.finishBatchTransaction(state, r, "recovery_conflict", "conflict", "not_started", err.Error())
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
		p.Phase, p.Entries, p.Installed = proof.Phase, proof.Entries, proof.Installed
		r = disk
		if r.Status != "prepared" {
			if err := s.syncPhysicalManifest(r.TransactionID); err != nil {
				state.physicalRetry(err)
				return
			}
			state.publish(r, true)
			if r.Status == "committed" && r.GraphStatus == "pending" {
				s.refreshBatchGraph(ctx, state)
			} else if batchReceiptCleanupSafe(r) {
				_ = s.cleanupBatchBackups(r)
			}
			return
		}
	default:
	}
	r.Recovered = true
	ctx, release, err := s.acquireBatchRecovery(ctx, r, p)
	if err != nil {
		s.physicalRecoveryError(state, r, err)
		return
	}
	defer release()
	ctx, unlock, err := lockPhysicalBatch(ctx, r.Files)
	if err != nil {
		s.physicalRecoveryError(state, r, err)
		return
	}
	defer unlock()
	prefix, err := s.physicalPrefix(ctx, p, r.Files)
	if err != nil {
		s.physicalRecoveryError(state, r, err)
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
	// Before publishing the intent, only unused private restore stages are
	// disposable. Forward evidence is still needed by the authorized journal.
	defer func() {
		if p.Phase != physicalAuthorized {
			return
		}
		for i, f := range r.Files[:prefix] {
			e := &p.Entries[i]
			if e.Restore.valid() && s.guardPhysicalBatchPath(ctx, f.Path) == nil {
				_ = cleanupPhysicalBatchStage(f.Path, e.Original.Parent, e.Restore, f.BeforeSHA256, f.Mode)
			}
			e.Restore = physicalBatchStage{}
		}
	}()
	for i, f := range r.Files[:prefix] {
		backup, err := physicalBackupPath(r, f)
		if err != nil {
			return physicalConflict(err)
		}
		data, _, _, err := readPhysicalBatchFile(backup)
		if err != nil {
			return physicalConflict(err)
		}
		if digestBatchBytes(data) != f.BeforeSHA256 {
			return physicalConflict(fmt.Errorf("rollback backup changed: %s", f.RelativePath))
		}
		if err := s.guardPhysicalBatchPath(ctx, f.Path); err != nil {
			return physicalConflict(err)
		}
		e := &p.Entries[i]
		stage, err := stagePhysicalBatchFile(f.Path, e.Original.Parent, data, f.Mode)
		if err != nil {
			return err
		}
		e.Restore = stage
		s.physicalStep("restore_staged", f.Path)
	}
	if err := s.syncBatchDirectories(batchFileDirectories(r.Files[:prefix])...); err != nil {
		return err
	}
	if err := s.requirePhysicalPrefix(ctx, p, r.Files, prefix); err != nil {
		return err
	}
	if err := checkPhysicalRestores(r, p, prefix); err != nil {
		return err
	}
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
		if err := checkPhysicalBatchStage(f.Path, e.Original.Parent, e.Restore, f.BeforeSHA256, f.Mode); err != nil {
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
		return s.physicalRecoveryError(state, r, err)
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
			return s.physicalRecoveryError(state, r, err)
		}
		s.physicalStep("restored", f.Path)
	}
	if err := s.requirePhysicalPrefix(ctx, p, r.Files, 0); err != nil {
		return s.physicalRecoveryError(state, r, err)
	}
	// The durability frontier is the entire journal, not just this process's
	// suffix of restores. In particular it remains nonempty after the last one.
	if err := s.syncBatchDirectories(batchFileDirectories(r.Files)...); err != nil {
		return state.physicalRetry(err)
	}
	return s.abortPhysicalBatch(ctx, state, r, "rolled_back", message)
}
