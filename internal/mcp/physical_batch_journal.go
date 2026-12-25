package mcp

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

const (
	physicalBatchVersion = 2
	physicalPrepared     = "prepared"
	physicalAuthorized   = "write_authorized"
	physicalRollingBack  = "rolling_back"
)

// Only the disk envelope changes version. Neither the response nor a v1
// manifest carries authority to replace or recover physical checkout files.
type physicalBatchEnvelope struct {
	Version   int                     `json:"version"`
	Authority string                  `json:"authority"`
	Receipt   batchTransactionReceipt `json:"receipt"`
	physicalBatchJournal
}

type physicalBatchJournal struct {
	Phase   string                     `json:"phase"`
	Proof   indexer.CheckoutBatchProof `json:"proof"`
	Entries []physicalBatchEntry       `json:"entries,omitempty"`
	// Reservations are not write authority. Prepared records reserve forward
	// stages; authorized records can reserve restores for an installed prefix.
	Reservations []physicalBatchStage `json:"reservations,omitempty"`
	// Length of the installed prefix when rollback was authorized. It stays
	// fixed as the reverse replacements progress, including after the last.
	Installed int `json:"installed,omitempty"`
}

// Entry i belongs to receipt.Files[i]; paths and bytes are never duplicated.
type physicalBatchEntry struct {
	Original physicalBatchID    `json:"original"`
	Forward  physicalBatchStage `json:"forward,omitzero"`
	Restore  physicalBatchStage `json:"restore,omitzero"`
}

func (p *physicalBatchJournal) validate(r batchTransactionReceipt) error {
	if r.TransactionID == "" || r.Version != batchTransactionVersion || r.Fingerprint == "" || !validBatchExpectedSHA256(r.Fingerprint) {
		return errors.New("invalid physical transaction identity or receipt version")
	}
	if id, err := normalizeBatchTransactionID(r.TransactionID); err != nil || id != r.TransactionID {
		return errors.New("invalid physical transaction ID")
	}
	proof := p.Proof
	if !proof.Valid() || r.CheckoutID != proof.CheckoutID || r.Incarnation != proof.Incarnation || r.CheckoutRoot != proof.Root || r.RootIdentity != proof.RootIdentity || r.HeadRef != proof.HeadRef || r.HeadCommit != proof.HeadCommit || r.HeadTree != proof.HeadTree || r.CheckoutGeneration < 0 {
		return errors.New("invalid physical transaction checkout authority")
	}
	n := len(r.Files)
	if n != len(p.Entries) || p.Installed < 0 || p.Installed > n {
		return errors.New("invalid physical transaction entry count")
	}
	switch p.Phase {
	case physicalPrepared, physicalAuthorized:
		if p.Installed != 0 {
			return errors.New("unexpected rollback prefix")
		}
	case physicalRollingBack:
		if p.Installed == 0 {
			return errors.New("missing rollback prefix")
		}
	default:
		return errors.New("invalid physical transaction phase")
	}
	if count := len(p.Reservations); count != 0 {
		if count > n || p.Phase == physicalRollingBack || r.Status == "committed" ||
			(p.Phase == physicalPrepared && count != n) {
			return errors.New("invalid physical batch reservations")
		}
	}
	if !p.validStatus(r) {
		return errors.New("invalid physical transaction verdict")
	}
	if n == 0 {
		if p.Phase == physicalPrepared && r.Status == "aborted" {
			return nil
		} // refusal before a journal was prepared
		return errors.New("empty physical transaction")
	}
	names := make(map[string]bool, n)
	identities := make(map[string]bool, n)
	results := make(map[string]bool, len(r.Results))
	for _, result := range r.Results {
		if result.Op != "edit_file" || result.SymbolID != "" || result.DestinationPath != "" || result.FilePath == "" {
			return errors.New("invalid physical transaction edit")
		}
		results[result.FilePath] = true
	}
	for i, f := range r.Files {
		entry := p.Entries[i]
		if !validPhysicalMember(f, i, proof.Root) || i > 0 && r.Files[i-1].Path >= f.Path || names[f.Path] || !results[f.RelativePath] || strings.TrimSpace(entry.Original.File) == "" || strings.TrimSpace(entry.Original.Parent) == "" || identities[entry.Original.File] {
			return fmt.Errorf("invalid physical transaction target %d", i)
		}
		delete(results, f.RelativePath)
		names[f.Path], identities[entry.Original.File] = true, true
		checkStage := func(stage physicalBatchStage, required, reservation bool) bool {
			if !required {
				return stage == (physicalBatchStage{})
			}
			// A planned name can be durable before its exclusive create. Such
			// a record can never authorize an install or even an unlink.
			if !validPhysicalStageName(stage.Name) {
				return false
			}
			path := filepath.Join(filepath.Dir(f.Path), stage.Name)
			if names[path] {
				return false
			}
			names[path] = true
			if reservation && stage.Identity == "" {
				return true
			}
			if !stage.valid() || identities[stage.Identity] {
				return false
			}
			identities[stage.Identity] = true
			return true
		}
		if !checkStage(entry.Forward, p.Phase != physicalPrepared, false) || !checkStage(entry.Restore, i < p.Installed, false) ||
			(i < len(p.Reservations) && !checkStage(p.Reservations[i], true, true)) {
			return fmt.Errorf("invalid physical transaction stage %d", i)
		}
	}
	if len(results) != 0 {
		return errors.New("unbound physical transaction edits")
	}
	return nil
}

func validPhysicalMember(f batchTransactionFile, i int, root string) bool {
	if !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path || !pathkey.HasPathPrefix(f.Path, root) || pathkey.EqualPaths(f.Path, root) {
		return false
	}
	if f.BeforeAbsent || f.AfterAbsent || f.Mode != f.Mode.Perm() || f.Backup != fmt.Sprintf("before-%04d.bin", i) {
		return false
	}
	return f.BeforeSHA256 != "" && f.AfterSHA256 != "" && validBatchExpectedSHA256(f.BeforeSHA256) && validBatchExpectedSHA256(f.AfterSHA256)
}

func (p *physicalBatchJournal) validStatus(r batchTransactionReceipt) bool {
	if r.Status != "committed" && r.GraphStatus != "not_started" {
		return false
	}
	switch r.Status {
	case "prepared":
		return r.DiskStatus == "unknown" && r.CompletedAt == nil
	case "aborted":
		if p.Phase == physicalRollingBack {
			return r.DiskStatus == "rolled_back"
		}
		return r.DiskStatus == "unchanged"
	case "recovery_conflict":
		return r.DiskStatus == "conflict"
	case "committed":
		return p.Phase == physicalAuthorized && r.DiskStatus == "committed" && (r.GraphStatus == "pending" || r.GraphStatus == "fresh" || r.GraphStatus == "failed")
	default:
		return false
	}
}

func (s *Server) syncPhysicalManifest(id string) error {
	dir := batchTransactionDir(id)
	if err := guardPhysicalJournalDir(dir); err != nil {
		return err
	}
	return s.syncBatchDirectories(dir, filepath.Dir(dir))
}

// A retryable result must not inherit applied edits or a terminal timestamp
// from a manifest whose replacement may have succeeded but not been synced.
func (state *batchTransactionState) physicalRetry(err error) batchTransactionReceipt {
	r := state.snapshot()
	r.Status, r.DiskStatus, r.GraphStatus = "prepared", "unknown", "not_started"
	r.Error = err.Error()
	state.publish(r, true)
	return r
}

func (s *Server) physicalStep(step, path string) {
	if ops := s.batchDurabilityOverride; ops != nil && ops.physicalStep != nil {
		ops.physicalStep(step, path)
	}
}
