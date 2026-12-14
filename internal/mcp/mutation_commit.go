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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
)

// The commit ledger exists because a tool call has two independent terminal
// states and the transport only ever reported one of them.
//
// boundHandler answers the client when the deadline fires and lets the handler
// keep running (tool_deadline.go). For a read that is harmless. For a write it
// was not: agents.AtomicWriteFile takes no context, so a handler that had
// already reached the rename committed to disk regardless, and the caller was
// told only "treat any side effect as unknown". A client that then retried, or
// fell back to its own editor, applied the same logical change twice.
//
// Every disk commit therefore registers here BEFORE the write and is stamped
// terminal immediately after it. The record outlives the request, so:
//
//   - the abandoned response can name what actually landed instead of guessing
//     (mutationCommitNote, read by boundToolHandler),
//   - a client that lost the response can ask (mutation_status),
//   - a client that supplied a mutation_id gets the original result replayed
//     rather than writing twice.
//
// Disk state and graph state are deliberately separate fields. "The bytes are
// on disk" and "the graph has caught up" are different questions with different
// failure modes, and collapsing them is what made the original error message
// unusable.
const (
	// mutationDiskNotApplied means the handler stopped before the write. This
	// is a guarantee, not a guess: the ledger entry is created ahead of the
	// cancellation check, so a record can only reach this state by taking the
	// branch that skips agents.AtomicWriteFile entirely.
	mutationDiskNotApplied = "not_applied"
	// mutationDiskInFlight means the write was entered but has not reported
	// back. A caller observing this must query rather than retry.
	mutationDiskInFlight = "in_flight"
	// mutationDiskCommitted means the atomic rename returned success.
	mutationDiskCommitted = "committed"
	// mutationDiskFailed means the write was attempted and errored. Nothing was
	// renamed into place, so the target still holds its previous content.
	mutationDiskFailed = "failed"
)

const (
	mutationGraphPending = "pending"
	mutationGraphFresh   = "fresh"
	mutationGraphStale   = "stale"
	mutationGraphFailed  = "failed"
)

const (
	// mutationCommitRetention outlives the transport deadline by a wide margin:
	// a client only learns it needs the receipt after its call was abandoned,
	// and it may spend several turns reasoning before it asks.
	mutationCommitRetention = 30 * time.Minute
	// maxMutationCommits bounds the ledger for a long-lived daemon doing bulk
	// edits. Oldest-first eviction keeps the entries a recovering client is
	// most likely to want.
	maxMutationCommits = 512
	// maxMutationCommitListing caps an unfiltered mutation_status listing.
	maxMutationCommitListing = 20
	// mutationCommitLedgerPathEnv overrides the persisted mutation ledger file.
	mutationCommitLedgerPathEnv = "GORTEX_MUTATION_LEDGER_PATH"
)

// mutationIDParamDescription is shared across the three single-file mutating
// tools for the same reason the physical-evidence blurbs are (mutation_evidence.go):
// the cold tools/list byte ceiling is measured, and three copies of one sentence
// is pure tax.
const mutationIDParamDescription = "Optional idempotency key. Retrying with the same key and the identical edit " +
	"replays the first result instead of writing twice — the safe way to retry an abandoned call. " +
	"A different edit under the same key is refused."

var mutationCommitSequence = epochMutationSequence()

// mutationDiskCommitSequence orders disk commits. It is stamped after the
// rename and before the commit's refresh ticket is admitted, so a fresh
// publication of a larger value captured the path after the smaller one's
// bytes landed.
var mutationDiskCommitSequence atomic.Uint64

// errMutationNotApplied is returned by commitFileMutation when the request was
// cancelled before the disk commit. Callers surface it as a terminal refusal so
// the client knows retrying is safe.
var errMutationNotApplied = errors.New("mutation not applied")

type mutationCommitKind uint8

const (
	physicalMutationCommit mutationCommitKind = iota
	batchAcknowledgementCommit
	// Measurement-only file owner. Durable batch verdicts remain authoritative;
	// this kind cannot enter ordinary commit/replay/pending-source paths.
	batchFileObservationCommit
	moveFileObservationCommit
)

type mutationCommitRecord struct {
	kind                   mutationCommitKind // immutable; zero retains the existing physical-record contract
	mu                     sync.RWMutex
	owner                  *Server
	pendingSourceRecovered bool

	id         string
	ackMode    string
	tool       string
	key        string
	relPath    string
	absPath    string
	repoPrefix string
	graphPath  string
	// fingerprint identifies the logical edit this record was created for. It
	// is only consulted when key != "", to reject a mutation_id reused for a
	// different payload.
	fingerprint string

	disk  string
	graph string
	// commitSeq is the mutationDiskCommitSequence value of the disk commit,
	// zero until committed.
	commitSeq uint64
	// graphRecorded says whether graph carries an outcome or is still the
	// seed beginMutationCommit wrote. The status string cannot answer that on
	// its own: "stale" means both "the reindex reported without confirming an
	// index write" (terminal) and "nothing has reported yet" (in flight), and
	// terminality is the opposite in the two cases.
	graphRecorded bool

	contentSHA256       string
	newSHA              string
	bytesWritten        int
	publicationReceipt  string
	reindexReceipt      string
	reindexGeneration   uint64
	appliedGeneration   uint64
	dirtyGeneration     uint64 // a checkout's routed generation; appliedGeneration stays in the ticket's domain
	checkoutID          string
	checkoutIncarnation string
	checkoutSessionID   string // immutable; only bound checkout reads use it
	errText             string
	graphReason         string

	coalescedByOwnedPublication bool

	startedAt   time.Time
	committedAt time.Time
	// Each physical file commit owns its disk boundary and timing record.
	// Request-wide first-wins stamps cannot identify a second file's write.
	diskWriteStartedAt time.Time
	publication        *indexer.PublicationPhaseRecord
	// Files written by one measured RPC share one acknowledgement, retained
	// only while this record belongs to the bounded ledger. Pending-source
	// evidence can outlive that ownership, so eviction must clear this too.
	acknowledgement *editAcknowledgement
	readRepair      *mutationReadRepairObservation
	// Measurement-only admission witness. Public reindex fields are filled
	// after waiting and deliberately omit Receipt on immediate success.
	readRepairAdmission weak.Pointer[mutationReceipt]
	// Batch observations use this fixed-size owner identity without entering
	// any physical mutation index or durable transaction manifest.
	batchOwner       [32]byte
	batchAfterSHA256 [32]byte
	moveFile         *moveFileObservation
	moveTimingOwner  weak.Pointer[mutationCommitRecord]
	fileProjection   weak.Pointer[projectionEntry]
	fileReason       string
	readbackExact    bool

	// response is the successful tool payload, retained only for records that
	// carry a caller-chosen mutation_id. Without a key there is nothing to
	// replay against, so ordinary edits pay no memory for this.
	response map[string]any
	// Keyed retries may arrive after path release but before the first reply.
	// This bounded record owns their completion signal, never another ledger.
	responseReady chan struct{}
}

type mutationCommitSnapshot struct {
	AckMode     string `json:"ack_mode,omitempty"`
	Receipt     string `json:"receipt"`
	Tool        string `json:"tool,omitempty"`
	MutationID  string `json:"mutation_id,omitempty"`
	Path        string `json:"path,omitempty"`
	DiskStatus  string `json:"disk_status"`
	GraphStatus string `json:"graph_status"`
	// GraphRecorded is not published on its own; it decides
	// graph_status_terminal and graph_note, which is the form a caller can act
	// on. Ordering matters for the listing: it is filled from the same
	// snapshot the flag is derived from, so the two cannot disagree.
	GraphRecorded       bool   `json:"-"`
	CommitSeq           uint64 `json:"-"`
	ContentSHA256       string `json:"content_sha256,omitempty"`
	NewSHA              string `json:"new_sha,omitempty"`
	BytesWritten        int    `json:"bytes_written,omitempty"`
	Error               string `json:"error,omitempty"`
	Reason              string `json:"reason,omitempty"`
	StartedAt           string `json:"started_at,omitempty"`
	CommittedAt         string `json:"committed_at,omitempty"`
	ReindexReceipt      string `json:"reindex_receipt,omitempty"`
	ReindexGeneration   uint64 `json:"reindex_generation,omitempty"`
	AppliedGeneration   uint64 `json:"applied_generation,omitempty"`
	DirtyGenerationID   uint64 `json:"dirty_generation_id,omitempty"`
	CheckoutID          string `json:"checkout_id,omitempty"`
	CheckoutIncarnation string `json:"checkout_incarnation,omitempty"`
	publicationReceipt  string
	readRepair          *mutationReadRepairObservation

	coalescedByOwnedPublication bool
}

func (r *mutationCommitRecord) snapshot() mutationCommitSnapshot {
	if !r.isPhysicalCommit() {
		return mutationCommitSnapshot{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	snap := mutationCommitSnapshot{
		AckMode:             r.ackMode,
		Receipt:             r.id,
		Tool:                r.tool,
		MutationID:          r.key,
		Path:                r.relPath,
		DiskStatus:          r.disk,
		GraphStatus:         r.graph,
		GraphRecorded:       r.graphRecorded,
		CommitSeq:           r.commitSeq,
		ContentSHA256:       r.contentSHA256,
		NewSHA:              r.newSHA,
		BytesWritten:        r.bytesWritten,
		Error:               r.errText,
		Reason:              r.graphReason,
		ReindexReceipt:      r.reindexReceipt,
		publicationReceipt:  r.publicationReceipt,
		ReindexGeneration:   r.reindexGeneration,
		AppliedGeneration:   r.appliedGeneration,
		DirtyGenerationID:   r.dirtyGeneration,
		CheckoutID:          r.checkoutID,
		CheckoutIncarnation: r.checkoutIncarnation,

		coalescedByOwnedPublication: r.coalescedByOwnedPublication,
	}
	if r.readRepair != nil {
		observation := *r.readRepair
		snap.readRepair = &observation
	}
	if !r.startedAt.IsZero() {
		snap.StartedAt = r.startedAt.UTC().Format(time.RFC3339Nano)
	}
	if !r.committedAt.IsZero() {
		snap.CommittedAt = r.committedAt.UTC().Format(time.RFC3339Nano)
	}
	return snap
}

func (r *mutationCommitRecord) diskStatus() string {
	if !r.isPhysicalCommit() {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.disk
}

func (r *mutationCommitRecord) markNotApplied(err error) {
	if !r.isPhysicalCommit() {
		return
	}
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		if r.owner != nil {
			r.owner.retireSettledPendingSource(r)
			r.owner.mutationCommits.persist()
		}
	}()
	r.disk = mutationDiskNotApplied
	r.graph = mutationGraphStale
	r.graphRecorded = true
	if err != nil {
		r.errText = err.Error()
	}
}

func (r *mutationCommitRecord) markFailed(err error) {
	if !r.isPhysicalCommit() {
		return
	}
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		if r.owner != nil {
			r.owner.retireSettledPendingSource(r)
			r.owner.mutationCommits.persist()
		}
	}()
	r.disk = mutationDiskFailed
	r.graph = mutationGraphStale
	r.graphRecorded = true
	if err != nil {
		r.errText = err.Error()
	}
}

func (r *mutationCommitRecord) markCommitted(newSHA string, bytesWritten int) {
	r.markCommittedContent(newSHA, bytesWritten, "")
}

func (r *mutationCommitRecord) markCommittedContent(newSHA string, bytesWritten int, contentSHA256 string) {
	if !r.isPhysicalCommit() {
		return
	}
	r.mu.Lock()
	r.disk = mutationDiskCommitted
	if r.commitSeq == 0 {
		r.commitSeq = mutationDiskCommitSequence.Add(1)
	}
	r.contentSHA256 = contentSHA256
	r.newSHA = newSHA
	r.bytesWritten = bytesWritten
	r.committedAt = time.Now()
	owner := r.owner
	r.mu.Unlock()
	if owner != nil {
		owner.mutationCommits.persist()
	}
}

// recordGraph stamps the graph half of the receipt from the freshness outcome
// the reindex path produced. It never touches the disk half: a failed reindex
// does not un-write a committed file, and conflating the two is the reporting
// bug this ledger exists to fix.
func (r *mutationCommitRecord) recordGraph(outcome mutationReindexOutcome) {
	r.recordGraphForReceipt("", outcome)
}

// An asynchronous observer may apply only to the receipt it sampled. Empty
// expectedReceipt is reserved for the mutation handler binding its outcome.
func (r *mutationCommitRecord) recordGraphForReceipt(expectedReceipt string, outcome mutationReindexOutcome) {
	if !r.isPhysicalCommit() {
		return
	}
	// Keep the binding and the outcome atomic with respect to ledger readers.
	// Eviction already takes these locks in ledger -> record order.
	var ledger *mutationCommitLedger
	if r.owner != nil {
		ledger = &r.owner.mutationCommits
		ledger.mu.Lock()
	}
	r.mu.Lock()
	changed := false
	defer func() {
		r.mu.Unlock()
		if ledger != nil {
			ledger.mu.Unlock()
		}
		if changed && r.owner != nil {
			r.owner.refreshPendingSourceRecord(r)
			r.owner.mutationCommits.persist()
		}
	}()
	if expectedReceipt != "" && (r.reindexReceipt != expectedReceipt ||
		(r.graphRecorded && r.graph != mutationGraphPending)) {
		return
	}
	// Concurrent pollers can hold an earlier pending snapshot after another
	// poller observed completion. Never regress that same ticket to pending.
	if outcome.Pending && r.graphRecorded && r.graph != mutationGraphPending && r.reindexReceipt != "" && r.reindexReceipt == outcome.Receipt {
		return
	}
	changed = true
	r.graph = graphStatusFor(outcome)
	r.graphRecorded = true
	r.graphReason = outcome.graphReason
	if r.reindexReceipt != outcome.Receipt {
		r.pendingSourceRecovered = false
	}
	admission := r.readRepairAdmission.Value()
	var admittedReceipt string
	var admittedGeneration uint64
	if admission != nil {
		admittedReceipt, admittedGeneration = admission.id, admission.generation
	} else if r.readRepair != nil {
		admittedReceipt, admittedGeneration = r.readRepair.requestedReceipt, r.readRepair.requestedGeneration
	}
	compatibleAdmission := admittedGeneration != 0 && admittedGeneration == outcome.Generation &&
		(outcome.Receipt == "" || outcome.Receipt == admittedReceipt) &&
		(outcome.checkoutID == "" || (r.checkoutID == outcome.checkoutID && r.checkoutIncarnation == outcome.checkoutIncarnation))
	if !compatibleAdmission && (admittedGeneration != 0 || r.reindexReceipt != outcome.Receipt || r.reindexGeneration != outcome.Generation ||
		(outcome.checkoutID != "" && (r.checkoutID != outcome.checkoutID || r.checkoutIncarnation != outcome.checkoutIncarnation))) {
		r.readRepair = nil
		r.readRepairAdmission = weak.Pointer[mutationReceipt]{}
	}
	if ledger != nil {
		ledger.unbindFreshnessLocked(r)
		// A detached completion must not resurrect an evicted commit.
		if outcome.Receipt != "" && ledger.byID[r.id] == r {
			ledger.byReindexReceipt[outcome.Receipt] = r
		}
	}
	r.publicationReceipt = ""
	if r.owner != nil && outcome.publicationReceipt != "" {
		if value, found := r.owner.mutationReceipts.Load(outcome.publicationReceipt); found {
			if receipt, ok := value.(*mutationReceipt); ok && receipt.path == r.absPath && receipt.generation == outcome.Generation && receipt.checkoutID == r.checkoutID && receipt.checkoutIncarnation == r.checkoutIncarnation {
				r.publicationReceipt = outcome.publicationReceipt
			}
		}
	}
	r.reindexReceipt = outcome.Receipt
	r.reindexGeneration = outcome.Generation
	r.appliedGeneration, r.dirtyGeneration = outcome.AppliedGeneration, 0
	r.coalescedByOwnedPublication = r.publicationReceipt != "" && outcome.coalescedByOwnedPublication
	if outcome.checkoutScoped {
		// A checkout's result names the dirty generation it routed, while
		// reindex_generation is its ticket's admission sequence. The
		// coordinator completes a ticket only once the routed generation holds
		// that ticket's own committed bytes, so in the ticket's domain the
		// ticket applied itself. Keep both generations in their own domains.
		r.appliedGeneration, r.dirtyGeneration = 0, outcome.AppliedGeneration
		if outcome.AppliedGeneration > 0 {
			r.appliedGeneration = outcome.Generation
		}
	}
	if outcome.checkoutID != "" {
		r.checkoutID = outcome.checkoutID
		r.checkoutIncarnation = outcome.checkoutIncarnation
	}
	// Preserve graph publication errors without changing the disk verdict.
	if outcome.Err != nil {
		r.errText = outcome.Err.Error()
	} else if r.disk == mutationDiskCommitted {
		r.errText = ""
	}
}

func (r *mutationCommitRecord) markSourceRecoveredForReceipt(expectedReceipt string) {
	if !r.isPhysicalCommit() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if expectedReceipt != "" && r.reindexReceipt == expectedReceipt {
		r.pendingSourceRecovered = true
	}
}

// A missing bound ticket is terminal failure unless disk and graph
// reconciliation prove the committed bytes are indexed. The identity/state
// recheck avoids overriding a concurrent rebind or completion.
func (r *mutationCommitRecord) markReceiptLost(id string) {
	r.markReceiptLostWithDetail(id, "")
}

func (r *mutationCommitRecord) markReceiptLostWithDetail(id, detail string) {
	r.setReceiptLost(id, detail, true)
}

func (r *mutationCommitRecord) setReceiptLost(id, detail string, persist bool) bool {
	if !r.isPhysicalCommit() {
		return false
	}
	r.mu.Lock()
	if r.reindexReceipt != id {
		r.mu.Unlock()
		return false
	}
	if r.graph != mutationGraphPending && (r.graph != mutationGraphStale || r.graphRecorded) {
		r.mu.Unlock()
		return false
	}
	r.graph = mutationGraphFailed
	r.graphRecorded = true
	r.graphReason = "receipt_lost"
	if id != "" {
		r.errText = "graph freshness receipt " + id + " is no longer retained"
	} else {
		r.errText = "graph freshness receipt is missing after restart"
	}
	if detail != "" {
		r.errText += "; " + detail
	}
	owner := r.owner
	r.mu.Unlock()
	if persist && owner != nil {
		owner.mutationCommits.persist()
	}
	return true
}

func (r *mutationCommitRecord) markReconciledFromGraph(id string) {
	r.setReconciledFromGraph(id, true)
}

func (r *mutationCommitRecord) setReconciledFromGraph(id string, persist bool) bool {
	if !r.isPhysicalCommit() {
		return false
	}
	r.mu.Lock()
	if r.reindexReceipt != id {
		r.mu.Unlock()
		return false
	}
	if r.graph != mutationGraphPending && (r.graph != mutationGraphStale || r.graphRecorded) {
		r.mu.Unlock()
		return false
	}
	r.graph = mutationGraphFresh
	r.graphRecorded = true
	r.graphReason = "reconciled_from_graph"
	r.errText = ""
	owner := r.owner
	r.mu.Unlock()
	if persist && owner != nil {
		owner.mutationCommits.persist()
	}
	return true
}

func commitRecordMatchesDisk(record *mutationCommitRecord, snap mutationCommitSnapshot) ([]byte, bool, string) {
	if snap.DiskStatus != mutationDiskCommitted {
		return nil, false, "disk commit was not confirmed"
	}
	if snap.NewSHA == "" && snap.ContentSHA256 == "" {
		return nil, false, "record has no committed content SHA"
	}
	record.mu.RLock()
	absPath := record.absPath
	record.mu.RUnlock()
	if absPath == "" {
		return nil, false, "record has no file path"
	}
	data, err := readRegularFile(absPath)
	if err != nil {
		return nil, false, "on-disk file unreadable: " + err.Error()
	}
	if snap.NewSHA != "" && gitBlobSHA(data) != snap.NewSHA {
		return nil, false, "on-disk SHA differs from committed record"
	}
	if snap.ContentSHA256 != "" && sha256Hex(data) != snap.ContentSHA256 {
		return nil, false, "on-disk SHA-256 differs from committed record"
	}
	return data, true, ""
}

// retainResponse stores the successful payload for idempotent replay. Only
// keyed records retain it — see mutationCommitRecord.response.
func (r *mutationCommitRecord) retainResponse(resp map[string]any) {
	if !r.isPhysicalCommit() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.key == "" {
		return
	}
	clone := make(map[string]any, len(resp)+1)
	for key, value := range resp {
		if key == "file_view" {
			continue
		} // the bounded registry alone retains delta strings
		clone[key] = value
	}
	r.response = clone
	r.closeResponseReadyLocked()
}

func (r *mutationCommitRecord) replayResponse() (map[string]any, bool) {
	if !r.isPhysicalCommit() {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.response == nil {
		return nil, false
	}
	clone := make(map[string]any, len(r.response)+1)
	for key, value := range r.response {
		clone[key] = value
	}
	return clone, true
}

func (r *mutationCommitRecord) isPhysicalCommit() bool {
	return r != nil && r.kind == physicalMutationCommit
}

func (r *mutationCommitRecord) isPublicationOwner() bool {
	return r != nil && (r.kind == physicalMutationCommit || r.kind == batchFileObservationCommit)
}

// graphStatusFor collapses a reindex outcome into the graph half of a receipt.
func graphStatusFor(outcome mutationReindexOutcome) string {
	switch {
	case outcome.Err != nil:
		return mutationGraphFailed
	case outcome.Pending:
		return mutationGraphPending
	case outcome.Reindexed:
		return mutationGraphFresh
	default:
		return mutationGraphStale
	}
}

// mutationCommitLedger is the daemon-lifetime store. It is a plain guarded map
// rather than a sync.Map because eviction needs a total order over entries, and
// bounding it matters more here than lock-free reads on a path that already
// performs a filesystem write.
// A distinct batch-only acknowledgement kind shares the same bound, but is
// excluded from every physical/source/replay index and listing. This ledger
// is not a general-purpose timing registry.
type mutationCommitLedger struct {
	mu               sync.Mutex
	persistMu        sync.Mutex
	persistPath      string
	byID             map[string]*mutationCommitRecord
	byKey            map[string]*mutationCommitRecord
	byReindexReceipt map[string]*mutationCommitRecord
	ordered          []*mutationCommitRecord
}

type persistedMutationCommit struct {
	ID                  string    `json:"id"`
	AckMode             string    `json:"ack_mode,omitempty"`
	Tool                string    `json:"tool,omitempty"`
	Key                 string    `json:"key,omitempty"`
	Fingerprint         string    `json:"fingerprint,omitempty"`
	RelPath             string    `json:"rel_path,omitempty"`
	AbsPath             string    `json:"abs_path,omitempty"`
	RepoPrefix          string    `json:"repo_prefix,omitempty"`
	GraphPath           string    `json:"graph_path,omitempty"`
	Disk                string    `json:"disk"`
	Graph               string    `json:"graph"`
	GraphRecorded       bool      `json:"graph_recorded"`
	ContentSHA256       string    `json:"content_sha256,omitempty"`
	NewSHA              string    `json:"new_sha,omitempty"`
	BytesWritten        int       `json:"bytes_written,omitempty"`
	ReindexReceipt      string    `json:"reindex_receipt,omitempty"`
	CheckoutID          string    `json:"checkout_id,omitempty"`
	CheckoutIncarnation string    `json:"checkout_incarnation,omitempty"`
	ErrText             string    `json:"err_text,omitempty"`
	GraphReason         string    `json:"graph_reason,omitempty"`
	StartedAt           time.Time `json:"started_at"`
	CommittedAt         time.Time `json:"committed_at,omitempty"`
}

func (l *mutationCommitLedger) setPersistPath(path string) {
	l.mu.Lock()
	l.persistPath = path
	l.mu.Unlock()
}

func (l *mutationCommitLedger) persist() {
	l.persistMu.Lock()
	defer l.persistMu.Unlock()

	l.mu.Lock()
	path := l.persistPath
	if path == "" {
		l.mu.Unlock()
		return
	}
	now := time.Now()
	l.evictLocked(now)
	records := make([]*mutationCommitRecord, 0, len(l.ordered))
	for _, record := range l.ordered {
		if record.isPhysicalCommit() {
			records = append(records, record)
		}
	}
	l.mu.Unlock()

	entries := make([]persistedMutationCommit, 0, len(records))
	for _, record := range records {
		record.mu.RLock()
		entries = append(entries, persistedMutationCommit{
			ID:                  record.id,
			AckMode:             record.ackMode,
			Tool:                record.tool,
			Key:                 record.key,
			Fingerprint:         record.fingerprint,
			RelPath:             record.relPath,
			AbsPath:             record.absPath,
			RepoPrefix:          record.repoPrefix,
			GraphPath:           record.graphPath,
			Disk:                record.disk,
			Graph:               record.graph,
			GraphRecorded:       record.graphRecorded,
			ContentSHA256:       record.contentSHA256,
			NewSHA:              record.newSHA,
			BytesWritten:        record.bytesWritten,
			ReindexReceipt:      record.reindexReceipt,
			CheckoutID:          record.checkoutID,
			CheckoutIncarnation: record.checkoutIncarnation,
			ErrText:             record.errText,
			GraphReason:         record.graphReason,
			StartedAt:           record.startedAt,
			CommittedAt:         record.committedAt,
		})
		record.mu.RUnlock()
	}

	payload, err := json.Marshal(entries)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = agents.AtomicWriteFile(path, payload, 0o600)
}

func (l *mutationCommitLedger) loadPersisted(owner *Server) int {
	l.mu.Lock()
	path := l.persistPath
	l.mu.Unlock()
	if path == "" {
		return 0
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var entries []persistedMutationCommit
	if err := json.Unmarshal(payload, &entries); err != nil {
		return 0
	}
	now := time.Now()
	loaded := 0
	for _, entry := range entries {
		if entry.ID == "" || (!entry.StartedAt.IsZero() && now.Sub(entry.StartedAt) > mutationCommitRetention) {
			continue
		}
		record := &mutationCommitRecord{
			owner:               owner,
			id:                  entry.ID,
			ackMode:             entry.AckMode,
			tool:                entry.Tool,
			key:                 entry.Key,
			fingerprint:         entry.Fingerprint,
			relPath:             entry.RelPath,
			absPath:             entry.AbsPath,
			repoPrefix:          entry.RepoPrefix,
			graphPath:           entry.GraphPath,
			disk:                entry.Disk,
			graph:               entry.Graph,
			graphRecorded:       entry.GraphRecorded,
			contentSHA256:       entry.ContentSHA256,
			newSHA:              entry.NewSHA,
			bytesWritten:        entry.BytesWritten,
			reindexReceipt:      entry.ReindexReceipt,
			checkoutID:          entry.CheckoutID,
			checkoutIncarnation: entry.CheckoutIncarnation,
			errText:             entry.ErrText,
			graphReason:         entry.GraphReason,
			startedAt:           entry.StartedAt,
			committedAt:         entry.CommittedAt,
		}
		l.put(record)
		loaded++
	}
	return loaded
}

func (l *mutationCommitLedger) put(record *mutationCommitRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byID == nil {
		l.byID = make(map[string]*mutationCommitRecord)
		l.byKey = make(map[string]*mutationCommitRecord)
		l.byReindexReceipt = make(map[string]*mutationCommitRecord)
	}
	l.evictLocked(time.Now())
	l.byID[record.id] = record
	if record.isPhysicalCommit() && record.key != "" {
		l.byKey[record.key] = record
	}
	record.mu.RLock()
	if record.isPhysicalCommit() && record.reindexReceipt != "" {
		l.byReindexReceipt[record.reindexReceipt] = record
	}
	record.mu.RUnlock()
	l.ordered = append(l.ordered, record)
}

// unbindFreshnessLocked requires the ledger lock and the record's read or
// write lock. Another commit may have claimed the same receipt in the interim.
func (l *mutationCommitLedger) unbindFreshnessLocked(record *mutationCommitRecord) {
	if !record.isPublicationOwner() {
		return
	}
	if l.byReindexReceipt[record.reindexReceipt] == record {
		delete(l.byReindexReceipt, record.reindexReceipt)
	}
}

// evictLocked drops expired entries first, then the oldest survivors if the
// ledger is still over its cap.
func (l *mutationCommitLedger) evictLocked(now time.Time) {
	keep := l.ordered[:0]
	for _, record := range l.ordered {
		record.mu.RLock()
		expired := now.Sub(record.startedAt) > mutationCommitRetention
		if expired {
			l.unbindFreshnessLocked(record)
		}
		record.mu.RUnlock()
		if expired {
			record.mu.Lock()
			record.closeResponseReadyLocked()
			record.publication = nil
			record.acknowledgement = nil
			record.readRepair = nil
			record.moveFile = nil
			record.readRepairAdmission = weak.Pointer[mutationReceipt]{}
			record.mu.Unlock()
			delete(l.byID, record.id)
			if record.key != "" && l.byKey[record.key] == record {
				delete(l.byKey, record.key)
			}
			continue
		}
		keep = append(keep, record)
	}
	l.ordered = keep
	for len(l.ordered) >= maxMutationCommits {
		oldest := l.ordered[0]
		l.ordered = l.ordered[1:]
		oldest.mu.Lock()
		l.unbindFreshnessLocked(oldest)
		oldest.closeResponseReadyLocked()
		oldest.publication = nil
		oldest.acknowledgement = nil
		oldest.readRepair = nil
		oldest.moveFile = nil
		oldest.readRepairAdmission = weak.Pointer[mutationReceipt]{}
		oldest.mu.Unlock()
		delete(l.byID, oldest.id)
		if oldest.key != "" && l.byKey[oldest.key] == oldest {
			delete(l.byKey, oldest.key)
		}
	}
}

func (l *mutationCommitLedger) byReceipt(id string) (*mutationCommitRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	record, ok := l.byID[id]
	if !ok || !record.isPhysicalCommit() {
		return nil, false
	}
	return record, ok
}

func (l *mutationCommitLedger) byMutationID(key string) (*mutationCommitRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	record, ok := l.byKey[key]
	if !ok || !record.isPhysicalCommit() {
		return nil, false
	}
	return record, ok
}

func (l *mutationCommitLedger) byFreshnessReceipt(id string) (*mutationCommitRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	record, ok := l.byReindexReceipt[id]
	if !ok || !record.isPhysicalCommit() {
		return nil, false
	}
	return record, ok
}

// recentForPath returns the newest record touching relPath. Path recovery is
// what a client has left when it lost the response entirely and therefore never
// saw a receipt id.
func (l *mutationCommitLedger) recentForPath(relPath string) (*mutationCommitRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.ordered) - 1; i >= 0; i-- {
		record := l.ordered[i]
		if !record.isPhysicalCommit() {
			continue
		}
		record.mu.RLock()
		match := record.relPath == relPath || record.absPath == relPath
		record.mu.RUnlock()
		if match {
			return record, true
		}
	}
	return nil, false
}

// publishedProjection reports whether entry is exactly the projection that a
// recorded physical tool commit published at its own disk-commit sequence.
func (l *mutationCommitLedger) publishedProjection(entry *projectionEntry) bool {
	return l.physicalProjectionRecord(entry) != nil
}

func (l *mutationCommitLedger) physicalProjectionRecord(entry *projectionEntry) *mutationCommitRecord {
	if entry == nil || entry.commitSeq == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.ordered) - 1; i >= 0; i-- {
		record := l.ordered[i]
		if !record.isPhysicalCommit() {
			continue
		}
		record.mu.RLock()
		match := record.commitSeq == entry.commitSeq && record.disk == mutationDiskCommitted &&
			record.fileProjection.Value() == entry
		record.mu.RUnlock()
		if match {
			return record
		}
	}
	return nil
}

// publishedLinkedSymbolProjection binds the live projection to a committed edit
// in the requesting session's exact checkout incarnation.
func (l *mutationCommitLedger) publishedLinkedSymbolProjection(entry *projectionEntry, sessionID, checkoutID, incarnation string) bool {
	if entry.commitSeq == 0 || entry.contentSHA256 == "" || sessionID == "" || incarnation == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.ordered) - 1; i >= 0; i-- {
		record := l.ordered[i]
		if !record.isPhysicalCommit() || record.checkoutSessionID != sessionID {
			continue
		}
		record.mu.RLock()
		match := record.publishedLinkedProjectionLocked(entry, checkoutID, incarnation)
		record.mu.RUnlock()
		if match {
			return true
		}
	}
	return false
}

// liveLinkedProjections lists the projections that committed edits published
// in the exact checkout incarnation, whichever session made them, and that are
// still the live owners of their files. A linked read is admitted to the
// withdrawn working tree only while at least one exists; the same record test
// as the symbol-source fast path decides each one.
func (l *mutationCommitLedger) liveLinkedProjections(checkoutID, incarnation string) []*projectionEntry {
	if checkoutID == "" || incarnation == "" {
		return nil
	}
	var published []*projectionEntry
	l.mu.Lock()
	for i := len(l.ordered) - 1; i >= 0; i-- {
		record := l.ordered[i]
		if !record.isPhysicalCommit() {
			continue
		}
		record.mu.RLock()
		entry := record.fileProjection.Value()
		if record.publishedLinkedProjectionLocked(entry, checkoutID, incarnation) {
			published = append(published, entry)
		}
		record.mu.RUnlock()
	}
	l.mu.Unlock()
	// Liveness reads the registry and stats the file; keep it outside the
	// ledger lock, as the symbol-source path does.
	live := published[:0]
	for _, entry := range published {
		if liveProjectionForAcknowledgement(entry) {
			live = append(live, entry)
		}
	}
	return live
}

// publishedLinkedProjectionLocked reports whether entry is the projection this
// record's committed edit published in the given checkout incarnation, with an
// exact read-back and its graph still pending. The caller holds r.mu.
func (r *mutationCommitRecord) publishedLinkedProjectionLocked(entry *projectionEntry, checkoutID, incarnation string) bool {
	return entry != nil && entry.commitSeq != 0 && entry.contentSHA256 != "" && incarnation != "" &&
		r.commitSeq == entry.commitSeq && r.disk == mutationDiskCommitted &&
		r.checkoutID == checkoutID && r.checkoutIncarnation == incarnation &&
		r.contentSHA256 == entry.contentSHA256 && r.fileProjection.Value() == entry &&
		r.readbackExact && r.graph == mutationGraphPending && r.reindexReceipt != ""
}

// publishedVersion reports whether entry is the projection a recorded physical
// tool commit published, or a checked read copy of that commit's version: the
// copy keeps the commit's sequence and its raw-byte SHA-256, and the record is
// for the same file. A copy is checked against the record itself, because the
// projection it replaced may already be gone. Matching contentSHA256 proves the
// copy names the recorded bytes only because an entry's rawHash and
// contentSHA256 come from the same bytes (see projectionEntry); the caller's
// disk check against rawHash then ties the file on disk to the record.
func (l *mutationCommitLedger) publishedVersion(entry *projectionEntry) bool {
	if entry == nil || entry.sourceCommitSeq == 0 {
		return false
	}
	if entry.commitSeq != 0 {
		return l.publishedProjection(entry)
	}
	if entry.contentSHA256 == "" {
		return false
	}
	matched, absPath := false, ""
	l.mu.Lock()
	for i := len(l.ordered) - 1; i >= 0; i-- {
		record := l.ordered[i]
		if !record.isPhysicalCommit() {
			continue
		}
		record.mu.RLock()
		sequence := record.commitSeq
		if sequence == entry.sourceCommitSeq {
			matched = record.disk == mutationDiskCommitted && record.contentSHA256 == entry.contentSHA256
			absPath = record.absPath
		}
		record.mu.RUnlock()
		if sequence == entry.sourceCommitSeq {
			break
		}
	}
	l.mu.Unlock()
	return matched && absPath != "" && pathkey.MutationKey(absPath) == entry.key
}

func (l *mutationCommitLedger) recent(limit int) []*mutationCommitRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit <= 0 || limit > len(l.ordered) {
		limit = len(l.ordered)
	}
	out := make([]*mutationCommitRecord, 0, limit)
	for i := len(l.ordered) - 1; i >= 0 && len(out) < limit; i-- {
		if l.ordered[i].isPhysicalCommit() {
			out = append(out, l.ordered[i])
		}
	}
	return out
}

// mutationCommitNote is the per-request channel between a mutating handler and
// the deadline wrapper that may answer for it. boundHandler installs one on
// every call context; only handlers that reach a disk commit ever write to it.
type mutationCommitNote struct {
	mu      sync.Mutex
	records []*mutationCommitRecord
}

type mutationCommitNoteKey struct{}

func withMutationCommitNote(ctx context.Context) (context.Context, *mutationCommitNote) {
	note := &mutationCommitNote{}
	return context.WithValue(ctx, mutationCommitNoteKey{}, note), note
}

func mutationCommitNoteFrom(ctx context.Context) *mutationCommitNote {
	note, _ := ctx.Value(mutationCommitNoteKey{}).(*mutationCommitNote)
	return note
}

func (n *mutationCommitNote) observe(record *mutationCommitRecord) {
	if n == nil || !record.isPhysicalCommit() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.records = append(n.records, record)
}

// mutationCommitVerdict is what the deadline wrapper reports. It is read at
// abandon time from a handler that is still running, so it is deliberately
// conservative: anything short of a confirmed terminal state reads as unknown.
type mutationCommitVerdict struct {
	// Status is one of "", "not_applied", "unknown", or "committed".
	Status    string                   `json:"disk_status"`
	Snapshots []mutationCommitSnapshot `json:"mutations,omitempty"`
}

func (n *mutationCommitNote) verdict() mutationCommitVerdict {
	if n == nil {
		return mutationCommitVerdict{}
	}
	n.mu.Lock()
	records := append([]*mutationCommitRecord(nil), n.records...)
	n.mu.Unlock()
	if len(records) == 0 {
		return mutationCommitVerdict{}
	}
	verdict := mutationCommitVerdict{Status: mutationDiskNotApplied}
	for _, record := range records {
		snap := record.snapshot()
		verdict.Snapshots = append(verdict.Snapshots, snap)
		switch snap.DiskStatus {
		case mutationDiskCommitted:
			verdict.Status = mutationDiskCommitted
		case mutationDiskInFlight:
			if verdict.Status != mutationDiskCommitted {
				verdict.Status = mutationDiskInFlight
			}
		}
	}
	return verdict
}

// beginMutationCommit registers an in-flight disk commit and publishes it to
// the request's note. It must be called before the cancellation check that
// guards the write, so that a record exists for every path on which a write is
// still reachable.
func (s *Server) beginMutationCommit(ctx context.Context, tool, mutationID, fingerprint, relPath, absPath string) *mutationCommitRecord {
	repoPrefix, graphPath := s.mutationCommitGraphTarget(relPath, absPath)
	record := &mutationCommitRecord{
		owner:       s,
		ackMode:     string(s.sourceAckPolicy(ctx).mode),
		id:          fmt.Sprintf("commit-%d", mutationCommitSequence.Add(1)),
		tool:        tool,
		key:         mutationID,
		fingerprint: fingerprint,
		relPath:     relPath,
		absPath:     absPath,
		repoPrefix:  repoPrefix,
		graphPath:   graphPath,
		disk:        mutationDiskInFlight,
		// Seed, not an outcome: graphRecorded stays false until something
		// reports back, and that is what makes the difference visible.
		graph:           mutationGraphStale,
		startedAt:       time.Now(),
		acknowledgement: editAcknowledgementFrom(ctx, s),
	}
	if mutationID != "" {
		record.responseReady = make(chan struct{})
	}
	if state := checkoutMutationFromContext(ctx); state != nil {
		record.checkoutID = state.checkoutID
		record.checkoutIncarnation = state.incarnation
		record.checkoutSessionID = SessionIDFromContext(ctx)
	}
	s.pendingSourceFiles.register(record)
	s.mutationCommits.put(record)
	mutationCommitNoteFrom(ctx).observe(record)
	return record
}

type sourceMutationOperationKind uint8

const sourceWrite sourceMutationOperationKind = 0

const (
	batchForwardWrite sourceMutationOperationKind = iota + 1
	batchForwardRemove
	batchRestoreWrite
	batchRestoreRemove
	sourceRemove
	sourceCohortWrite
)

// This private descriptor selects ordinary prepared source I/O or a durable
// batch's existing terminal authority. Journal/backup metadata never enters
// this boundary. Batch observation belongs exclusively to forward I/O.
type sourceMutationOperation struct {
	kind        sourceMutationOperationKind
	observation *mutationCommitRecord
	projection  *preparedFileProjection
}

// commitFileMutation is the single guarded disk-commit primitive for the
// single-file mutating tools. Every caller gets three things it did not have
// before: a refusal when the request is already dead, a durable receipt, and a
// note the deadline wrapper can read if it answers first.
func (s *Server) commitFileMutation(
	ctx context.Context,
	tool, mutationID, fingerprint, relPath, absPath string,
	data []byte,
	perm os.FileMode,
	operations ...sourceMutationOperation,
) (*mutationCommitRecord, error) {
	remove := len(operations) == 1 && operations[0].kind == sourceRemove
	ordinarySource := len(operations) == 0 || len(operations) == 1 && (remove || operations[0].kind == sourceWrite || operations[0].kind == sourceCohortWrite)
	if !ordinarySource {
		// Branch before beginMutationCommit: it registers ordinary source
		// authority even before markCommitted. The durable transaction is the
		// sole authority for forward effects and restoration alike.
		if len(operations) != 1 {
			return nil, fmt.Errorf("%w: invalid source operation", errMutationNotApplied)
		}
		operation := operations[0]
		if !mutationPathAdmitted(ctx, pathkey.MutationKey(absPath)) {
			return nil, fmt.Errorf("%w: batch source path is not held for mutation", errMutationNotApplied)
		}
		if err := guardCheckoutMutationPath(ctx, absPath); err != nil {
			return nil, err
		}
		// No cancellation or per-file Prepare here: the coordinator has crossed
		// its existing commit boundary and must reach a durable terminal state.
		ops := s.batchDurability()
		switch operation.kind {
		case batchForwardWrite:
			// Planning confined this path; re-check at the write so a link
			// swapped in between cannot carry the forward write outside. A
			// refusal here is a failed write the batch already rolls back.
			if err := s.guardMutationWithinRepo(ctx, absPath, false); err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			target, err := agentWriteTarget(ctx, absPath)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			writer := ops.writeFile
			if s.batchWriteOverride != nil {
				writer = s.batchWriteOverride
			}
			// The observation ledger keys on the admitted path; only the
			// I/O itself goes to the re-checked target.
			writer = s.observedBatchFileWriter(operation.observation, writeFileAt(target, writer))
			return nil, s.writeAcknowledgedBatchFile(ctx, writer, absPath, data, perm)
		case batchForwardRemove:
			target, err := agentWriteTarget(ctx, absPath)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			remover := ops.removeFile
			if s.batchRemoveOverride != nil {
				remover = s.batchRemoveOverride
			}
			return nil, s.removeAcknowledgedBatchFile(ctx, remover, target)
		case batchRestoreWrite:
			// Rollback must not write through a directory swapped for an
			// outward link mid-batch either; a refused restore is reported
			// and the path left as it is.
			if err := s.guardMutationWithinRepo(ctx, absPath, false); err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			target, err := agentWriteTarget(ctx, absPath)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			return nil, ops.writeFile(target, data, perm)
		case batchRestoreRemove:
			if err := s.guardMutationWithinRepo(ctx, absPath, true); err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			target, err := agentWriteTarget(ctx, absPath)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
			}
			return nil, ops.removeFile(target)
		default:
			return nil, fmt.Errorf("%w: invalid batch source operation", errMutationNotApplied)
		}
	}
	record := s.beginMutationCommit(ctx, tool, mutationID, fingerprint, relPath, absPath)
	if s.mutationPreCommitHook != nil {
		s.mutationPreCommitHook(record)
	}
	// The cancellation gate. Before this line no bytes can have been written,
	// so refusing here is the "cancellation guarantees no mutation" half of the
	// contract. After it the window is one atomic rename wide, and that window
	// is exactly what the in_flight receipt covers.
	if err := ctx.Err(); err != nil {
		record.markNotApplied(err)
		return record, fmt.Errorf("%w: %w", errMutationNotApplied, err)
	}
	if !mutationPathAdmitted(ctx, pathkey.MutationKey(absPath)) {
		err := fmt.Errorf("%w: source path is not held for mutation", errMutationNotApplied)
		record.markNotApplied(err)
		return record, err
	}
	if err := s.guardMutationWithinRepo(ctx, absPath, remove); err != nil {
		err = fmt.Errorf("%w: %w", errMutationNotApplied, err)
		record.markNotApplied(err)
		return record, err
	}
	// UTF-16 sources refuse every write (#846): the indexer decodes them for
	// extraction, so their symbols are discoverable and every tool that
	// writes from graph positions — present or future — funnels here.
	// Splicing UTF-8 into NUL-interleaved bytes corrupts the file; the
	// refusal names the encoding and the re-encode escape hatch.
	if !remove {
		if err := guardUTF16SourceWrite(tool, relPath, absPath); err != nil {
			record.markNotApplied(err)
			return record, err
		}
	}
	if err := prepareCheckoutMutation(ctx, absPath); err != nil {
		record.markNotApplied(err)
		refusal := fmt.Errorf("%w: %w", errMutationNotApplied, err)
		// Prepare is also used by multi-file callers. Publish only here, at
		// a proven single-file no-bytes boundary, never from the lease itself.
		// The lifecycle additionally requires its authenticated active-lease
		// proof and current identity/revision; a generic Stale is insufficient.
		if singleFilePrecommitRefusal(ctx, tool) && s.lifecycle != nil && s.lifecycle.RecordCheckoutMutationRefusal(ctx, err) {
			return record, &nativeCheckoutPrecommitRefusal{err: refusal}
		}
		return record, refusal
	}
	// Preparing may wait for durable route invalidation. Cancellation during
	// that wait still guarantees that this handler has not written any bytes.
	if err := ctx.Err(); err != nil {
		record.markNotApplied(err)
		return record, fmt.Errorf("%w: %w", errMutationNotApplied, err)
	}
	var prepared *preparedFileProjection
	var baseline *plannedSource
	if remove || len(operations) == 0 || operations[0].projection == nil {
		baseline = captureFileViewBaseline(ctx, absPath)
	}
	if remove {
		prepared = s.buildRemovalProjection(ctx, relPath, absPath)
	} else {
		if len(operations) == 1 {
			prepared = operations[0].projection
		}
		if prepared == nil {
			if s.indexer == nil && s.multiIndexer == nil {
				// There is no parser call to observe. Keep the explicit
				// projection refusal without fabricating a parse-gate lap.
				prepared, _ = s.buildFileProjection(ctx, absPath, data)
			} else {
				s.noteAcknowledgementParser(ctx, "source_projection")
				lap := s.beginAcknowledgementLap(ctx, editAckParseGate)
				prepared, _ = s.buildFileProjection(ctx, absPath, data)
				lap.finish()
			}
		}
		if prepared.key != pathkey.MutationKey(absPath) || prepared.rawHash != blake3.Sum256(data) {
			err := fmt.Errorf("%w: prepared source identity changed", errMutationNotApplied)
			record.markNotApplied(err)
			return record, err
		}
	}
	if prepared.entry != nil && prepared.entry.fileView == nil {
		s.prepareFileViewEvidence(ctx, prepared, baseline, data)
	}
	// A bounded projection may have waited. Recheck cancellation and the live
	// captured path proof before the first byte effect, never after writing.
	if err := ctx.Err(); err != nil {
		record.markNotApplied(err)
		return record, fmt.Errorf("%w: %w", errMutationNotApplied, err)
	}
	if !mutationPathAdmitted(ctx, pathkey.MutationKey(absPath)) {
		err := fmt.Errorf("%w: source identity changed during preparation", errMutationNotApplied)
		record.markNotApplied(err)
		return record, err
	}
	if err := guardCheckoutMutationPath(ctx, absPath); err != nil {
		record.markNotApplied(err)
		return record, err
	}
	// Admission refused Git metadata and agent configuration for the path as
	// it resolved then; check the resolved target again now, and write to it.
	target, err := agentWriteTarget(ctx, absPath)
	if err != nil {
		err = fmt.Errorf("%w: %w", errMutationNotApplied, err)
		record.markNotApplied(err)
		return record, err
	}
	record.mu.Lock()
	record.diskWriteStartedAt = time.Now()
	record.mu.Unlock()
	indexer.StampPublicationPhase(ctx, indexer.PublicationDiskWriteStarted)
	diskLap := s.beginAcknowledgementLap(ctx, editAckDiskWrite)
	var writeErr error
	if remove {
		writeErr = platform.RemoveFile(target)
		if errors.Is(writeErr, os.ErrNotExist) {
			writeErr = nil
		}
	} else {
		writeErr = agents.AtomicWriteFile(target, data, perm)
	}
	diskLap.finish() // actual call end, before committed-hash/receipt bookkeeping
	if err := writeErr; err != nil {
		record.markFailed(err)
		return record, err
	}
	contentSHA256 := ""
	if !remove {
		// One actual raw-byte SHA256, shared by physical receipt and
		// checkout publication identity. The graph's BLAKE3 is separate.
		contentSHA256 = prepared.contentSHA256
		if contentSHA256 == "" {
			// Compatibility for explicitly modeled preparations: production
			// preparations already hash their actual candidate bytes once.
			sum := sha256.Sum256(data)
			contentSHA256 = hex.EncodeToString(sum[:])
		}
	}
	if state := checkoutMutationFromContext(ctx); state != nil {
		state.committedHash = contentSHA256
		state.committedPath = absPath
	}
	if remove {
		record.markCommitted("", 0)
	} else {
		record.markCommittedContent(gitBlobSHA(data), len(data), contentSHA256)
	}
	if len(operations) == 1 && operations[0].kind == sourceCohortWrite {
		record.mu.Lock()
		record.fileReason = "frontier_not_published"
		record.mu.Unlock()
	} else {
		s.publishCommittedFileProjection(ctx, record, prepared)
	}
	return record, nil
}

// writeFileAt returns writer redirected to target, whatever path it is
// called with; the identity when target is empty.
func writeFileAt(target string, writer func(string, []byte, os.FileMode) error) func(string, []byte, os.FileMode) error {
	if target == "" {
		return writer
	}
	return func(_ string, data []byte, perm os.FileMode) error {
		return writer(target, data, perm)
	}
}

// nativeCheckoutPrecommitRefusal is private to the guarded no-bytes branch.
// Wrapping preserves both the durable receipt's cancellation semantics and
// errors.Is for the original typed refusal.
type nativeCheckoutPrecommitRefusal struct{ err error }

func (e *nativeCheckoutPrecommitRefusal) Error() string { return e.err.Error() }
func (e *nativeCheckoutPrecommitRefusal) Unwrap() error { return e.err }

func singleFilePrecommitRefusal(ctx context.Context, tool string) bool {
	state := checkoutMutationFromContext(ctx)
	if state == nil || !state.singleFile || state.committedPath != "" || ctx.Err() != nil {
		return false
	}
	switch tool {
	case "edit_file", "write_file", "edit_symbol":
		return true
	default:
		return false
	}
}

// mutationNotAppliedMessage is the terminal refusal for a write that was
// cancelled before it started. It says "nothing changed" plainly, because that
// is the one case where a client may retry without checking anything.
func mutationNotAppliedMessage(what string, record *mutationCommitRecord, err error) string {
	message := fmt.Sprintf(
		"%s cancelled before the disk commit — nothing was written and the file is unchanged (disk_status=not_applied, receipt=%s): %v. "+
			"Retrying is safe.",
		what, record.id, err)
	var refused *nativeCheckoutPrecommitRefusal
	if errors.As(err, &refused) {
		message = checkoutMutationRecoveryMessage(strings.TrimSuffix(message, "."), err, true)
	}
	return message
}

// attachMutationCommit puts the disk half of the receipt on a success payload.
// The graph half rides on the same response via attachMutationFreshness.
func attachMutationCommit(resp map[string]any, record *mutationCommitRecord) {
	if !record.isPhysicalCommit() {
		return
	}
	resp["ack_mode"] = record.ackMode
	resp["mutation_receipt"] = record.id
	resp["disk_status"] = record.diskStatus()
	record.attachFileProjection(resp)
	if record.key != "" {
		resp["mutation_id"] = record.key
	}
}

// mutationFingerprint identifies one logical mutation. It is only ever compared
// against another fingerprint stored under the same caller-chosen mutation_id,
// so it does not need to be globally unique — it needs to catch a key reused
// for a different edit.
func mutationFingerprint(mutationID, tool string, parts ...string) string {
	if mutationID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tool + "\x00" + strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// replayMutation resolves a caller-supplied mutation_id against the ledger.
//
// Reusing a key with the SAME payload replays the original result instead of
// writing again — this is what makes a retry after an abandoned call safe.
// Reusing it with a DIFFERENT payload is a caller bug and is refused rather
// than silently treated as a new edit, matching atomic_batch_edit.
func (s *Server) replayMutation(mutationID, fingerprint string) (map[string]any, string, bool) {
	if mutationID == "" {
		return nil, "", false
	}
	record, ok := s.mutationCommits.byMutationID(mutationID)
	if !ok {
		return nil, "", false
	}
	record.mu.RLock()
	storedFingerprint := record.fingerprint
	disk := record.disk
	record.mu.RUnlock()
	if storedFingerprint != fingerprint {
		return nil, fmt.Sprintf(
			"mutation_id %q was already used for a different edit — reuse it only to retry the identical mutation, or choose a new id",
			mutationID), true
	}
	if disk != mutationDiskCommitted {
		// A prior attempt under this key did not commit. Nothing to replay:
		// let the caller through so the edit can actually land.
		return nil, "", false
	}
	resp, ok := record.replayResponse()
	if !ok {
		snap := record.snapshot()
		encoded, _ := json.Marshal(snap)
		return nil, fmt.Sprintf(
			"mutation_id %q already committed but its response was not retained; query mutation_status for the receipt: %s",
			mutationID, encoded), true
	}
	return s.renderMutationReplay(record, resp)
}

func (s *Server) renderMutationReplay(record *mutationCommitRecord, resp map[string]any) (map[string]any, string, bool) {
	// The disk verdict and receipt remain historical. File-view facts are
	// live observations and cannot be replayed after another commit replaced
	// the registry entry. Refresh only those scalars on this response clone.
	delete(resp, "file_reason")
	s.refreshPendingSourceRecord(record)
	snap := record.snapshot()
	id := snap.ReindexReceipt
	if id == "" {
		id = snap.publicationReceipt
	}
	if outcome, found := s.mutationReceiptState(id); found {
		if snap.ReindexReceipt == "" {
			outcome.Receipt = ""
		}
		attachMutationFreshnessFields(resp, outcome)
	} else {
		attachMutationTierState(resp, indexer.MutationTierState{})
		delete(resp, "reindex_pending")
		delete(resp, "syntax_health")
		resp["graph_status"] = snap.GraphStatus
		resp["reindexed"] = snap.GraphStatus == mutationGraphFresh
	}
	record.attachFileProjection(resp)
	resp["replayed"] = true
	resp["ack_mode"] = record.ackMode
	resp["mutation_receipt"] = record.id
	return resp, "", true
}

// mutationCommitListing renders records for the mutation_status tool.
func mutationCommitListing(records []*mutationCommitRecord) []mutationCommitSnapshot {
	out := make([]mutationCommitSnapshot, 0, len(records))
	for _, record := range records {
		out = append(out, record.snapshot())
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	return out
}
