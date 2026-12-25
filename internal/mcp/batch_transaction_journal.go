package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
)

const batchTransactionDirEnv = "GORTEX_BATCH_TRANSACTION_DIR"

func batchTransactionRoot() string {
	if root := os.Getenv(batchTransactionDirEnv); root != "" {
		return filepath.Clean(root)
	}
	return filepath.Join(daemon.StateDir(), "batch-transactions")
}

func batchTransactionDir(transactionID string) string {
	sum := sha256.Sum256([]byte(transactionID))
	return filepath.Join(batchTransactionRoot(), hex.EncodeToString(sum[:16]))
}

func batchManifestPath(transactionID string) string {
	return filepath.Join(batchTransactionDir(transactionID), "manifest.json")
}

func digestBatchBytes(content []byte) string {
	return sha256Hex(content)
}

func (s *Server) persistBatchManifest(receipt batchTransactionReceipt) error {
	return s.persistBatchJournal(receipt, nil)
}

func (s *Server) persistBatchJournal(receipt batchTransactionReceipt, physical *physicalBatchJournal) error {
	if receipt.TransactionID == "" {
		return nil
	}
	path := batchManifestPath(receipt.TransactionID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var manifest any = receipt
	if physical != nil {
		if err := guardPhysicalJournalDir(dir); err != nil {
			return err
		}
		if err := physical.validate(receipt); err != nil {
			return err
		}
		manifest = physicalBatchEnvelope{physicalBatchVersion, "physical", receipt, *physical}
	}
	payload, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := s.batchDurability().writeFile(path, payload, 0o600); err != nil {
		return err
	}
	// The transaction directory sync persists backup and manifest renames;
	// syncing its parent persists creation of a new transaction directory.
	return s.syncBatchDirectories(dir, filepath.Dir(dir))
}

func readBatchManifest(transactionID string) (batchTransactionReceipt, bool, error) {
	receipt, _, found, err := readBatchJournal(transactionID)
	return receipt, found, err
}

func readBatchJournal(transactionID string) (batchTransactionReceipt, *physicalBatchJournal, bool, error) {
	payload, err := platform.ReadFile(batchManifestPath(transactionID))
	if errors.Is(err, os.ErrNotExist) {
		return batchTransactionReceipt{}, nil, false, nil
	}
	if err != nil {
		return batchTransactionReceipt{}, nil, false, err
	}
	// Decode the flat v1 receipt in one pass as before. Only v2 may carry
	// a nested receipt; changing its version cannot turn it into a v1 replay.
	var disk struct {
		batchTransactionReceipt
		Authority string                   `json:"authority"`
		Receipt   *batchTransactionReceipt `json:"receipt"`
		physicalBatchJournal
	}
	if err := json.Unmarshal(payload, &disk); err != nil {
		return batchTransactionReceipt{}, nil, false, fmt.Errorf("decode transaction manifest: %w", err)
	}
	receipt := disk.batchTransactionReceipt
	var physical *physicalBatchJournal
	switch disk.Version {
	case batchTransactionVersion:
		if disk.Authority != "" || disk.Receipt != nil || disk.Phase != "" || disk.Entries != nil || disk.Reservations != nil || disk.Installed != 0 || disk.Proof.CheckoutID != "" {
			return batchTransactionReceipt{}, nil, false, errors.New("unexpected authority in v1 transaction manifest")
		}
	case physicalBatchVersion:
		if disk.Authority != "physical" || disk.Receipt == nil || disk.TransactionID != "" {
			return batchTransactionReceipt{}, nil, false, errors.New("invalid physical transaction envelope")
		}
		receipt, physical = *disk.Receipt, &disk.physicalBatchJournal
		if err := physical.validate(receipt); err != nil {
			return batchTransactionReceipt{}, nil, false, err
		}
	default:
		return batchTransactionReceipt{}, nil, false, fmt.Errorf("unsupported transaction manifest version %d", disk.Version)
	}
	if receipt.TransactionID != transactionID {
		return batchTransactionReceipt{}, nil, false, fmt.Errorf("transaction manifest identity mismatch")
	}
	return receipt, physical, true, nil
}

func existingBatchTransactionAction(state *batchTransactionState) string {
	state.mu.RLock()
	prepared := state.receipt.Status == "prepared"
	state.mu.RUnlock()
	if prepared {
		select {
		case <-state.done:
			return "recover"
		default:
		}
	}
	return "existing"
}

func (s *Server) loadOrCreateBatchTransaction(ctx context.Context, transactionID, fingerprint string) (*batchTransactionState, string, error) {
	if value, ok := s.batchTransactions.Load(transactionID); ok {
		state, valid := value.(*batchTransactionState)
		if !valid {
			return nil, "", fmt.Errorf("invalid transaction state for %q", transactionID)
		}
		if fingerprint != "" && state.fingerprint != fingerprint {
			return nil, "", fmt.Errorf("transaction_id %q is already bound to a different edit payload", transactionID)
		}
		if err := s.validateBatchCheckout(ctx, state.snapshot(), state.physical); err != nil {
			return nil, "", err
		}
		return state, existingBatchTransactionAction(state), nil
	}

	persisted, physical, found, err := readBatchJournal(transactionID)
	if err != nil {
		return nil, "", err
	}
	if found {
		if err := s.validateBatchCheckout(ctx, persisted, physical); err != nil {
			return nil, "", err
		}
		if fingerprint != "" && persisted.Fingerprint != fingerprint {
			return nil, "", fmt.Errorf("transaction_id %q is already bound to a different edit payload", transactionID)
		}
		var uncertain bool
		if persisted.Status == "prepared" {
			persisted.DiskStatus = "unknown"
		} else if physical != nil && (persisted.Status != "committed" || persisted.CompletedAt == nil) {
			// A terminal rename may have succeeded but its sync failed in
			// the previous process. A recorded publication already implies
			// an earlier successful disk barrier; otherwise re-establish it.
			if err := s.syncPhysicalManifest(transactionID); err != nil {
				uncertain = true
				persisted.Status, persisted.DiskStatus, persisted.GraphStatus = "prepared", "unknown", "not_started"
				persisted.CompletedAt, persisted.Error = nil, err.Error()
				persisted.Results, persisted.Summary = nil, nil
			}
		}
		terminal := uncertain || persisted.Status != "prepared" && (persisted.Status != "committed" || persisted.GraphStatus != "pending")
		state := &batchTransactionState{
			physical:    physical,
			fingerprint: persisted.Fingerprint,
			done:        make(chan struct{}),
			receipt:     persisted,
		}
		if terminal {
			state.doneOnce.Do(func() { close(state.done) })
		}
		actual, loaded := s.batchTransactions.LoadOrStore(transactionID, state)
		if loaded {
			existing := actual.(*batchTransactionState)
			if fingerprint != "" && existing.fingerprint != fingerprint {
				return nil, "", fmt.Errorf("transaction_id %q is already bound to a different edit payload", transactionID)
			}
			if err := s.validateBatchCheckout(ctx, existing.snapshot(), existing.physical); err != nil {
				return nil, "", err
			}
			return existing, existingBatchTransactionAction(existing), nil
		}
		if uncertain {
			return state, "existing", nil
		}
		if persisted.Status == "prepared" {
			return state, "recover", nil
		}
		if persisted.Status == "committed" && persisted.GraphStatus == "pending" {
			return state, "refresh_graph", nil
		}
		return state, existingBatchTransactionAction(state), nil
	}
	// A failed journal read (or a journal disappearing between lookups)
	// cannot turn a catalog-only continuation into a new primary edit.
	if fingerprint == "" || ctx.Value(batchContinuationKey{}) != nil {
		return nil, "", fmt.Errorf("transaction %q not found", transactionID)
	}
	if control := checkoutControlFromContext(ctx); control != nil && checkoutMutationFromContext(ctx) == nil {
		// This request was let in as a replay of a known transaction, without a
		// mutation lease. The transaction has since been refused and forgotten,
		// so running the batch here would write unprotected.
		return nil, "", errors.New(s.refuseCheckoutMutation(ctx, control.Checkout.CheckoutID, fmt.Errorf(
			"%w: transaction %q was refused before it wrote; send it again", indexer.ErrCheckoutMutationRouteMoved, transactionID)))
	}
	receipt := batchTransactionReceipt{
		AckMode: string(s.sourceAckPolicy(ctx).mode),
		Version: batchTransactionVersion, TransactionID: transactionID, Fingerprint: fingerprint,
		Status: "preparing", DiskStatus: "unchanged", GraphStatus: "not_started", StartedAt: time.Now().UTC(),
	}
	if mutation := checkoutMutationFromContext(ctx); mutation != nil {
		receipt.CheckoutID, receipt.Incarnation, receipt.CheckoutRoot = mutation.checkoutID, mutation.incarnation, mutation.root
		if authority, ok := mutation.mutation.(checkoutBatchAuthority); ok {
			receipt.CheckoutGeneration, receipt.HeadRef, receipt.HeadCommit, receipt.HeadTree = authority.BatchAuthority()
		}
		if lease, proof, ok := physicalBatchLease(ctx); ok {
			if lease.PhysicalBatchRecovery() || !proof.Valid() || !pathkey.EqualPaths(mutation.root, proof.Root) || mutation.checkoutID != proof.CheckoutID || mutation.incarnation != proof.Incarnation {
				return nil, "", errors.New("physical batch requires its original checkout lease")
			}
			physical = &physicalBatchJournal{Phase: physicalPrepared, Proof: proof}
			receipt.CheckoutRoot, receipt.RootIdentity = proof.Root, proof.RootIdentity
		} else {
			receipt.RootIdentity = gitstate.SamplePathEvidence(mutation.root).RootIdentity
		}
	}
	state := &batchTransactionState{physical: physical, fingerprint: fingerprint, done: make(chan struct{}), receipt: receipt}
	actual, loaded := s.batchTransactions.LoadOrStore(transactionID, state)
	if loaded {
		existing := actual.(*batchTransactionState)
		if existing.fingerprint != fingerprint {
			return nil, "", fmt.Errorf("transaction_id %q is already bound to a different edit payload", transactionID)
		}
		if err := s.validateBatchCheckout(ctx, existing.snapshot(), existing.physical); err != nil {
			return nil, "", err
		}
		return existing, existingBatchTransactionAction(existing), nil
	}
	return state, "execute", nil
}

func (s *Server) prepareBatchJournal(receipt *batchTransactionReceipt, buffers map[string]*batchFileBuffer, orderedPaths []string) error {
	if err := s.writeBatchBackups(receipt, buffers, orderedPaths); err != nil {
		return err
	}
	receipt.Status, receipt.DiskStatus, receipt.GraphStatus = "prepared", "unchanged", "not_started"
	return s.persistBatchManifest(*receipt)
}

func (s *Server) writeBatchBackups(receipt *batchTransactionReceipt, buffers map[string]*batchFileBuffer, orderedPaths []string) error {
	dir := batchTransactionDir(receipt.TransactionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	files := make([]batchTransactionFile, 0, len(orderedPaths))
	for i, path := range orderedPaths {
		buffer := buffers[path]
		if !buffer.existenceSet {
			return fmt.Errorf("batch buffer existence state is unset for %s", buffer.relPath)
		}
		existsBefore, existsAfter := buffer.existsBefore, buffer.existsAfter
		file := batchTransactionFile{
			Path: path, RelativePath: buffer.relPath, Mode: buffer.mode,
			BeforeAbsent: !existsBefore, AfterAbsent: !existsAfter,
		}
		if existsBefore {
			backupName := fmt.Sprintf("before-%04d.bin", i)
			backupPath := filepath.Join(dir, backupName)
			if err := s.batchDurability().writeFile(backupPath, buffer.original, 0o600); err != nil {
				return fmt.Errorf("write backup for %s: %w", buffer.relPath, err)
			}
			file.BeforeSHA256 = digestBatchBytes(buffer.original)
			file.Backup = backupName
		}
		if existsAfter {
			file.AfterSHA256 = digestBatchBytes(buffer.content)
		}
		files = append(files, file)
		// Keep the receipt aware of every completed backup so an error on a
		// later file still cleans the already-durable partial journal.
		receipt.Files = files
	}
	return nil
}

func readBatchBackup(receipt batchTransactionReceipt, file batchTransactionFile) ([]byte, error) {
	if file.Backup == "" || filepath.Base(file.Backup) != file.Backup {
		return nil, fmt.Errorf("invalid backup name for %s", file.RelativePath)
	}
	payload, err := platform.ReadFile(filepath.Join(batchTransactionDir(receipt.TransactionID), file.Backup))
	if err != nil {
		return nil, err
	}
	if digestBatchBytes(payload) != file.BeforeSHA256 {
		return nil, fmt.Errorf("backup hash mismatch for %s", file.RelativePath)
	}
	return payload, nil
}

func classifyBatchFiles(files []batchTransactionFile) (before, after, unknown []batchTransactionFile, err error) {
	for _, file := range files {
		content, readErr := readRegularFile(file.Path)
		if errors.Is(readErr, os.ErrNotExist) {
			switch {
			case file.BeforeAbsent:
				before = append(before, file)
			case file.AfterAbsent:
				after = append(after, file)
			default:
				unknown = append(unknown, file)
				if err == nil {
					err = fmt.Errorf("%s is unexpectedly absent", file.RelativePath)
				}
			}
			continue
		}
		if readErr != nil {
			unknown = append(unknown, file)
			if err == nil {
				err = fmt.Errorf("read %s: %w", file.RelativePath, readErr)
			}
			continue
		}
		digest := digestBatchBytes(content)
		switch {
		case !file.BeforeAbsent && digest == file.BeforeSHA256:
			before = append(before, file)
		case !file.AfterAbsent && digest == file.AfterSHA256:
			after = append(after, file)
		default:
			unknown = append(unknown, file)
			if err == nil {
				err = fmt.Errorf("%s has neither the before nor after transaction state", file.RelativePath)
			}
		}
	}
	return before, after, unknown, err
}

func (s *Server) rollbackBatchReceipt(receipt batchTransactionReceipt, ctx context.Context) (string, error) {
	// Prove the entire original recovery set before restoring any file. The
	// transaction still owns rollback and durability; no per-file ordinary
	// commit record may advertise a partial restore as source authority.
	for _, file := range receipt.Files {
		if !mutationPathAdmitted(ctx, pathkey.MutationKey(file.Path)) {
			return "recovery_conflict", fmt.Errorf("%w: rollback source path is not held for mutation", errMutationNotApplied)
		}
		if err := guardCheckoutMutationPath(ctx, file.Path); err != nil {
			return "recovery_conflict", err
		}
	}
	_, after, unknown, classifyErr := classifyBatchFiles(receipt.Files)
	if len(unknown) > 0 {
		return "recovery_conflict", fmt.Errorf("rollback refused unknown disk state: %w", classifyErr)
	}
	for _, file := range after {
		if file.BeforeAbsent {
			if _, err := s.commitFileMutation(ctx, "batch_edit", "", "", file.RelativePath, file.Path, nil, 0, sourceMutationOperation{kind: batchRestoreRemove}); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "recovery_conflict", fmt.Errorf("remove rollback-created %s: %w", file.RelativePath, err)
			}
			continue
		}
		backup, err := readBatchBackup(receipt, file)
		if err != nil {
			return "recovery_conflict", fmt.Errorf("load rollback backup for %s: %w", file.RelativePath, err)
		}
		if _, err := s.commitFileMutation(ctx, "batch_edit", "", "", file.RelativePath, file.Path, backup, file.Mode, sourceMutationOperation{kind: batchRestoreWrite}); err != nil {
			return "recovery_conflict", fmt.Errorf("restore %s: %w", file.RelativePath, err)
		}
	}
	if len(after) > 0 {
		dirs := batchFileDirectories(after)
		if err := s.syncBatchDirectories(dirs...); err != nil {
			return "recovery_conflict", fmt.Errorf("persist rollback: %w", err)
		}
	}
	before, _, unknown, verifyErr := classifyBatchFiles(receipt.Files)
	if len(unknown) > 0 || len(before) != len(receipt.Files) {
		if verifyErr == nil {
			verifyErr = fmt.Errorf("not every file matches its before hash")
		}
		return "recovery_conflict", fmt.Errorf("rollback verification failed: %w", verifyErr)
	}
	return "aborted", nil
}

func (s *Server) recoverBatchTransaction(ctx context.Context, state *batchTransactionState) {
	state.recoveryMu.Lock()
	defer state.recoveryMu.Unlock()
	receipt := state.snapshot()
	if receipt.Status != "prepared" {
		return
	}
	if state.physical != nil {
		s.recoverPhysicalBatch(context.WithoutCancel(ctx), state, receipt)
		return
	}
	if receipt.CheckoutID != "" {
		var release func()
		var err error
		ctx, release, err = s.acquireBatchRecovery(ctx, receipt)
		if err != nil {
			receipt.Error = err.Error()
			state.publish(receipt, true)
			return
		}
		defer release()
	}
	paths := make([]string, 0, len(receipt.Files))
	for _, file := range receipt.Files {
		paths = append(paths, file.Path)
	}
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	recoveryCtx, release, err := acquireMutationPaths(recoveryCtx, paths)
	if err != nil {
		s.finishBatchTransaction(state, receipt, "recovery_conflict", "conflict", "not_started", "could not acquire recovery locks: "+err.Error())
		return
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	before, after, unknown, classifyErr := classifyBatchFiles(receipt.Files)
	if receipt.CheckoutID != "" && receipt.HeadCommit == "" && len(before) != len(receipt.Files) {
		s.finishBatchTransaction(state, receipt, "recovery_conflict", "conflict", "not_started", "prepared checkout journal has no pre-write HEAD authority and disk is not unchanged")
		return
	}
	switch {
	case len(unknown) > 0:
		receipt.Recovered = true
		s.finishBatchTransaction(state, receipt, "recovery_conflict", "conflict", "not_started", "recovery refused unknown disk state: "+classifyErr.Error())
	case len(after) == len(receipt.Files):
		receipt.Recovered = true
		if err := s.syncBatchDirectories(batchFileDirectories(receipt.Files)...); err != nil {
			s.finishBatchTransaction(state, receipt, "recovery_conflict", "conflict", "not_started", "could not persist recovered commit: "+err.Error())
			return
		}
		for i := range receipt.Results {
			receipt.Results[i].Status = "applied"
		}
		receipt.Summary = batchSummary(receipt.Results)
		receipt.Status, receipt.DiskStatus, receipt.GraphStatus = "committed", "committed", "pending"
		receipt.Error = ""
		// ACK can return while graph admission is blocked. A fresh server must
		// be able to verify the recovered disk verdict without that worker.
		if err := s.persistBatchManifest(receipt); err != nil {
			prepared := state.snapshot()
			prepared.DiskStatus = "unknown"
			prepared.Error = "could not persist recovered commit: " + err.Error()
			state.publish(prepared, true)
			return
		}
		state.publish(receipt, false)
		s.refreshBatchGraphReleasing(ctx, state, release)
		release = nil // graph admission took ownership of the frontier
	case len(before) == len(receipt.Files):
		receipt.Recovered = true
		s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", "recovered prepared transaction before commit")
	default:
		if err := prepareBatchRecovery(recoveryCtx); err != nil {
			receipt.Error = err.Error()
			state.publish(receipt, true)
			return
		}
		status, rollbackErr := s.rollbackBatchReceipt(receipt, recoveryCtx)
		receipt.Recovered = true
		message := "recovered interrupted mixed commit by restoring original bytes"
		if rollbackErr != nil {
			message = rollbackErr.Error()
		}
		diskStatus := "rolled_back"
		if status == "recovery_conflict" {
			diskStatus = "conflict"
		}
		s.finishBatchTransaction(state, receipt, status, diskStatus, "not_started", message)
	}
}

func batchReceiptCleanupSafe(receipt batchTransactionReceipt) bool {
	switch receipt.DiskStatus {
	case "committed", "unchanged", "rolled_back":
		return true
	default:
		return false
	}
}

// forgetBatchJournal removes a transaction that wrote nothing, so its ID can be
// used again. The manifest goes first and durably: it alone decides whether the
// transaction exists.
func (s *Server) forgetBatchJournal(receipt batchTransactionReceipt) error {
	manifest := batchManifestPath(receipt.TransactionID)
	dir := filepath.Dir(manifest)
	if err := s.batchDurability().removeFile(manifest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.syncBatchDirectories(dir); err != nil {
		return err
	}
	_ = s.cleanupBatchBackups(receipt)
	_ = os.Remove(dir)
	return nil
}

func (s *Server) cleanupBatchBackups(receipt batchTransactionReceipt) error {
	dir := batchTransactionDir(receipt.TransactionID)
	ops := s.batchDurability()
	removed := false
	var firstErr error
	for _, file := range receipt.Files {
		if file.Backup == "" || filepath.Base(file.Backup) != file.Backup {
			continue
		}
		err := ops.removeFile(filepath.Join(dir, file.Backup))
		switch {
		case err == nil:
			removed = true
		case errors.Is(err, os.ErrNotExist):
		default:
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if removed {
		if err := s.syncBatchDirectories(dir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
