package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
)

func guardPhysicalJournalDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || pathguard.IsLink(dir, info) {
		return errors.New("unsafe physical transaction directory")
	}
	return nil
}

func physicalBackupPath(r batchTransactionReceipt, f batchTransactionFile) (string, error) {
	dir := batchTransactionDir(r.TransactionID)
	if err := guardPhysicalJournalDir(dir); err != nil {
		return "", err
	}
	if filepath.Base(f.Backup) != f.Backup {
		return "", errors.New("unsafe physical transaction backup path")
	}
	return filepath.Join(dir, f.Backup), nil
}

func verifyPhysicalBackup(r batchTransactionReceipt, f batchTransactionFile) error {
	path, err := physicalBackupPath(r, f)
	if err != nil {
		return err
	}
	_, hash, _, err := inspectPhysicalBatchFile(path)
	if err != nil {
		return err
	}
	if hash != f.BeforeSHA256 {
		return fmt.Errorf("backup hash mismatch for %s", f.RelativePath)
	}
	return nil
}

func (s *Server) preparePhysicalBatch(ctx context.Context, state *batchTransactionState, r *batchTransactionReceipt, buffers map[string]*batchFileBuffer, paths []string) error {
	p := state.physical
	dir := batchTransactionDir(r.TransactionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := guardPhysicalJournalDir(dir); err != nil {
		return err
	}
	if err := s.writeBatchBackups(r, buffers, paths); err != nil {
		return err
	}
	p.Entries = make([]physicalBatchEntry, len(paths))
	for i, f := range r.Files {
		p.Entries[i].Original = buffers[f.Path].physicalID
		if err := verifyPhysicalBackup(*r, f); err != nil {
			return err
		}
	}
	r.Status, r.DiskStatus = "prepared", "unknown"
	if err := s.persistBatchJournal(*r, p); err != nil {
		return err
	}
	state.publish(*r, false)
	for i, f := range r.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.guardPhysicalBatchPath(ctx, f.Path); err != nil {
			return err
		}
		e := &p.Entries[i]
		stage, err := stagePhysicalBatchFile(f.Path, e.Original.Parent, buffers[f.Path].content, f.Mode)
		if err != nil {
			return err
		}
		e.Forward = stage
		s.physicalStep("staged", f.Path)
	}
	if err := s.syncBatchDirectories(batchFileDirectories(r.Files)...); err != nil {
		return err
	}
	s.physicalStep("prepared", "")
	if err := s.verifyPhysicalOriginals(ctx, p, r.Files); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkoutMutationFromContext(ctx).mutation.Prepare(ctx); err != nil {
		return err
	}
	s.physicalStep("after_prepare", "")
	if err := s.verifyPhysicalOriginals(ctx, p, r.Files); err != nil {
		return err
	}
	p.Phase = physicalAuthorized
	if err := s.persistBatchJournal(*r, p); err != nil {
		return err
	}
	s.physicalStep("authorized", "")
	if err := s.verifyPhysicalOriginals(ctx, p, r.Files); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Server) verifyPhysicalOriginals(ctx context.Context, p *physicalBatchJournal, files []batchTransactionFile) error {
	if err := s.requirePhysicalPrefix(ctx, p, files, 0); err != nil {
		return err
	}
	for i, f := range files {
		e := p.Entries[i]
		if err := checkPhysicalBatchStage(f.Path, e.Original.Parent, e.Forward, f.AfterSHA256, f.Mode); err != nil {
			return physicalConflict(err)
		}
	}
	return nil
}

// A pre-authorization failure can leave verified sibling stages that are
// not in the durable prepared record. Never unlink an unproven replacement.
func (s *Server) discardPhysicalStages(ctx context.Context, p *physicalBatchJournal, files []batchTransactionFile) {
	for i, f := range files {
		if i >= len(p.Entries) {
			break
		}
		e := p.Entries[i]
		if !e.Forward.valid() && !e.Restore.valid() {
			continue
		}
		if s.guardPhysicalBatchPath(ctx, f.Path) != nil {
			continue
		}
		if e.Forward.valid() {
			_ = cleanupPhysicalBatchStage(f.Path, e.Original.Parent, e.Forward, f.AfterSHA256, f.Mode)
		}
		if e.Restore.valid() {
			_ = cleanupPhysicalBatchStage(f.Path, e.Original.Parent, e.Restore, f.BeforeSHA256, f.Mode)
		}
	}
}

func (s *Server) refusePhysicalBatch(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt, err error) batchTransactionReceipt {
	p := state.physical
	if r.Status == "preparing" {
		// Partial backups do not constitute a recoverable file set. Preserve
		// them if recording the refusal also fails.
		partial := r
		r.Files, p.Entries = nil, nil
		result := s.finishBatchTransaction(state, r, "aborted", "unchanged", "not_started", err.Error())
		if result.DiskStatus == "unchanged" {
			_ = s.cleanupBatchBackups(partial)
		}
		return result
	}
	if p.Phase == physicalPrepared {
		s.discardPhysicalStages(ctx, p, r.Files)
		for i := range p.Entries {
			p.Entries[i].Forward = physicalBatchStage{}
		}
	} else if errors.Is(err, indexer.ErrPhysicalBatchConflict) {
		return s.physicalRecoveryError(state, r, err)
	}
	return s.abortPhysicalBatch(ctx, state, r, "unchanged", err.Error())
}

func (s *Server) abortPhysicalBatch(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt, disk, message string) batchTransactionReceipt {
	if disk == "unchanged" && state.physical.Phase == physicalAuthorized {
		if err := s.syncBatchDirectories(batchFileDirectories(r.Files)...); err != nil {
			return state.physicalRetry(err)
		}
	}
	result := s.finishBatchTransaction(state, r, "aborted", disk, "not_started", message)
	if result.Status == "aborted" {
		s.discardPhysicalStages(ctx, state.physical, r.Files)
	}
	return result
}

// A failed rename may nevertheless have installed its stage. Only this one
// additional entry can be ambiguous; the whole ordered set must still prove
// every completed replacement. No attempt ever promotes an editor save.
func (s *Server) physicalWriteFailure(ctx context.Context, state *batchTransactionState, r batchTransactionReceipt, completed int, cause error) batchTransactionReceipt {
	p := state.physical
	prefix, err := s.physicalPrefix(ctx, p, r.Files)
	if err != nil {
		return s.physicalRecoveryError(state, r, err)
	}
	if prefix < completed || prefix > completed+1 {
		return s.physicalRecoveryError(state, r, physicalConflict(cause))
	}
	if prefix == completed && prefix < len(r.Files) {
		f, e := r.Files[prefix], p.Entries[prefix]
		if err := checkPhysicalBatchStage(f.Path, e.Original.Parent, e.Forward, f.AfterSHA256, f.Mode); err != nil {
			return s.physicalRecoveryError(state, r, physicalConflict(err))
		}
	}
	if errors.Is(cause, indexer.ErrPhysicalBatchConflict) {
		return s.physicalRecoveryError(state, r, cause)
	}
	if prefix == 0 {
		return s.abortPhysicalBatch(ctx, state, r, "unchanged", cause.Error())
	}
	return s.rollbackPhysicalBatch(ctx, state, r, prefix, cause.Error())
}

// Both original execution and all-installed replay cross this exact gate.
// A failed directory barrier is still a live write failure. Once we attempt
// the terminal manifest, though, its rename may have succeeded: rollback is
// no longer an option until replay has reconciled the actual durable record.
func (s *Server) recordPhysicalCommit(ctx context.Context, state *batchTransactionState, r *batchTransactionReceipt) bool {
	if err := s.requirePhysicalPrefix(ctx, state.physical, r.Files, len(r.Files)); err != nil {
		s.physicalRecoveryError(state, *r, err)
		return false
	}
	dirs := batchFileDirectories(r.Files)
	var err error
	if r.Recovered {
		err = s.syncBatchDirectories(dirs...)
	} else {
		err = s.syncAcknowledgedBatchDirectories(ctx, dirs...)
	}
	if err != nil {
		if r.Recovered {
			state.physicalRetry(err)
		} else {
			s.physicalWriteFailure(ctx, state, *r, len(r.Files), err)
		}
		return false
	}
	for i := range r.Results {
		r.Results[i].Status = "applied"
	}
	r.Summary = batchSummary(r.Results)
	r.Status, r.DiskStatus, r.GraphStatus, r.Error = "committed", "committed", "pending", ""
	if err := s.persistBatchJournal(*r, state.physical); err != nil {
		state.physicalRetry(fmt.Errorf("could not persist physical batch commit: %w", err))
		return false
	}
	s.physicalStep("committed", "")
	state.publish(*r, false)
	return true
}

func (s *Server) preparePhysicalPublication(ctx context.Context, p *physicalBatchJournal, files []batchTransactionFile) error {
	if err := s.requirePhysicalPrefix(ctx, p, files, len(files)); err != nil {
		return err
	}
	lease, _, _ := physicalBatchLease(ctx)
	if !lease.PhysicalBatchRecovery() {
		return nil
	}
	if err := prepareBatchRecovery(ctx); err != nil {
		return err
	}
	return s.requirePhysicalPrefix(ctx, p, files, len(files))
}
