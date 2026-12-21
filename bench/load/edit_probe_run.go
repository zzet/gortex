package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/bench/receiptproof"
)

// This cumulative per-edit artifact allowance includes written, pending and
// in-flight JSONL bytes. It is separate from each CLI call's stdout limit.
// It is the default cap and, under any cap, the bound on one encoded row.
const editProbeRawLimit = 16 << 20

// Lossless gate-mode cells keep a long burst of distinct answers whole before
// their evidence is incomplete. An explicit cap replaces either default, but
// is never below the default nor above the maximum.
const editProbeLosslessRawLimit = 64 << 20
const editProbeMaxRawLimit = 256 << 20

func editProbeKnownRawLimit(limit int) bool {
	return limit >= editProbeRawLimit && limit <= editProbeMaxRawLimit
}

var errEditProbeEvidenceIncomplete = errors.New("harness evidence incomplete")

type editProbeReadback struct {
	ExpectedLine    int    `json:"expected_line,omitempty"`
	ExpectedPath    string `json:"expected_path,omitempty"`
	ExpectedID      string `json:"expected_id,omitempty"`
	Kind            string `json:"kind"`
	Latency         Metric `json:"latency_ms"`
	Correct         bool   `json:"correct"`
	Error           string `json:"error"`
	ExpectedOutcome string `json:"expected_outcome,omitempty"`
	Refusal         string `json:"refusal,omitempty"`
	ObservationOnly bool   `json:"observation_only,omitempty"`
	// A linked graph readback answered by the labelled fallback for the
	// checkout's own view while it republishes (editProbeReadbackIsPending):
	// not correct, yet no record error; re-read until exact. Reread marks
	// the re-read row that ended the pending window.
	Pending       bool   `json:"pending,omitempty"`
	PendingReason string `json:"pending_reason,omitempty"`
	Reread        bool   `json:"reread,omitempty"`
	// Attribution only: neither field changes Correct, errors or outcomes.
	Disposition       *editProbeReadbackDisposition `json:"disposition,omitempty"`
	ConcurrentCommits *editProbeCommitWitness       `json:"concurrent_same_file_commits,omitempty"`
	sent, received    time.Time                     // this readback's wire window
}
type editProbeRecord struct {
	patchWaits                  *editProbePatchWaits
	Consumers                   map[string]editConsumerObservation `json:"relation_consumers,omitempty"`
	ConsumerOwnACK              *bool                              `json:"consumer_own_ack,omitempty"`
	Superseded                  *receiptproof.Superseded           `json:"superseded_receipt,omitempty"`
	supersededStatus            *receiptproof.Status
	coalescedStatus             *receiptproof.Coalesced
	functionalUnavailableStatus *receiptproof.FunctionalUnavailable
	tierAfterCommitErr          error
	FunctionalUnavailable       *receiptproof.FunctionalUnavailable  `json:"functional_unavailable_receipt,omitempty"`
	CoalescedFunctional         *receiptproof.Coalesced              `json:"coalesced_functional_receipt,omitempty"`
	SearchACK                   map[string]any                       `json:"search_ack,omitempty"`
	SearchQueuedNS              *int64                               `json:"search_queued_ns,omitempty"`
	SearchQueueWaitNS           *int64                               `json:"search_queue_wait_ns,omitempty"`
	SearchTurnReleasedNS        *int64                               `json:"search_turn_released_ns,omitempty"`
	AdmittedTargetLines         *int                                 `json:"admitted_target_lines,omitempty"`
	MutationTiers               *editProbeLiveTiers                  `json:"mutation_tiers,omitempty"`
	TierAfterCommit             *editProbeTierAfterCommit            `json:"tier_after_commit_ms,omitempty"`
	GateReadback                *Metric                              `json:"t_gate_readback_ms,omitempty"`
	ACKReadbackExact            *bool                                `json:"ack_readback_exact,omitempty"`
	ACKStatus                   string                               `json:"ack_status,omitempty"`
	ACKDiskStatus               string                               `json:"ack_disk_status,omitempty"`
	ACKMutationID               string                               `json:"ack_mutation_id,omitempty"`
	ACKCommitSeq                uint64                               `json:"ack_commit_seq,omitempty"`
	ACKContentSHA256            string                               `json:"ack_content_sha256,omitempty"`
	ProbeMode                   string                               `json:"probe_mode,omitempty"`
	Ordinal                     int                                  `json:"ordinal"`
	Editor                      int                                  `json:"editor,omitempty"`
	Route                       string                               `json:"route,omitempty"`
	CheckoutID                  string                               `json:"checkout_id,omitempty"`
	Marker                      string                               `json:"marker"`
	MutationID                  string                               `json:"mutation_id"`
	PlannedDueNS                int64                                `json:"planned_due_ns"`
	ActivatedNS                 *int64                               `json:"activated_ns"`
	StartedNS                   *int64                               `json:"started_ns"`
	StartLatenessNS             *int64                               `json:"start_lateness_ns"`
	Outcome                     string                               `json:"outcome"`
	Receipt                     string                               `json:"mutation_receipt"`
	Batch                       *editProbeBatchReferences            `json:"batch,omitempty"`
	BatchSet                    *editProbeBatchSetReferences         `json:"batch_set,omitempty"`
	BatchAccounting             *editProbeBatchSetAccounting         `json:"batch_accounting,omitempty"`
	Move                        *editProbeMoveReferences             `json:"move,omitempty"`
	MoveAccounting              *editProbeMoveAccounting             `json:"move_accounting,omitempty"`
	Restart                     *editProbeRestartRecord              `json:"restart,omitempty"`
	NativeWrite                 *editProbeNativeWrite                `json:"native_write,omitempty"`
	NotAdmitted                 string                               `json:"not_admitted,omitempty"` // see editProbeNotAdmitted
	GraphTerminalBasis          string                               `json:"graph_terminal_basis,omitempty"`
	Ack                         Metric                               `json:"t_ack_ms"`
	PhasesMS                    map[string]Metric                    `json:"phases_ms,omitempty"`
	Readback                    Metric                               `json:"t_readback_ms,omitempty"`
	FileGraph                   Metric                               `json:"t_file_graph_ms,omitempty"`
	Relations                   Metric                               `json:"t_relations_ms,omitempty"`
	Search                      Metric                               `json:"t_search_ms,omitempty"`
	Derived                     Metric                               `json:"t_derived_ms,omitempty"`
	Readbacks                   []editProbeReadback                  `json:"readbacks"`
	ReadbackPending             map[string]*editProbeReadbackPending `json:"readback_pending,omitempty"`
	FirstCorrect                map[string]Metric                    `json:"first_correct_ms"`
	Accounting                  editProbeAccounting                  `json:"accounting"`
	PendingReads                int                                  `json:"reads_while_receipt_observed_pending"`
	RedialedCalls               int                                  `json:"redialed_calls,omitempty"` // this edit's calls that went through a re-dial, whatever the clock measured
	RedialNS                    int64                                `json:"redial_ns,omitempty"`      // their time re-opening the session; inside t_ack, t_readback and probe timings
	ExpectedRefusals            int                                  `json:"expected_refusals,omitempty"`
	ProbeErrors                 int                                  `json:"probe_errors"`
	StaleClaimedFresh           bool                                 `json:"stale_claimed_fresh"`
	ExactClaimedIncorrect       int                                  `json:"exact_claimed_incorrect,omitempty"` // see markExactClaimedIncorrect
	PrecommitFreshMismatches    int                                  `json:"precommit_fresh_mismatches_unassessed"`
	GraphTerminal               bool                                 `json:"graph_terminal"`
	GraphTerminalMS             *Metric                              `json:"t_graph_terminal_ms,omitempty"`
	PostWorkloadReceipt         *editProbePostWorkloadReceipt        `json:"post_workload_receipt,omitempty"`
	DeadlineReason              string                               `json:"deadline_reason,omitempty"`
	BusyRefusals                map[string]int                       `json:"busy_refusals,omitempty"`
	EditRefusalRetries          map[string]int                       `json:"edit_refusal_retries,omitempty"`
	ResentEditReplayed          bool                                 `json:"resent_edit_replayed,omitempty"` // see noteResentReplay
	Evidence                    string                               `json:"raw_evidence"`
	EvidenceWriteMS             float64                              `json:"evidence_write_ms"`
	EvidenceEncodeMS            float64                              `json:"evidence_encode_ms"`
	EvidenceCodec               string                               `json:"evidence_codec,omitempty"`
	EvidenceLogicalBytes        int64                                `json:"evidence_logical_jsonl_bytes,omitempty"`
	EvidenceBytes               int                                  `json:"evidence_bytes"`
	EvidenceLimit               int                                  `json:"evidence_limit_bytes"`
	EvidenceFoldedCalls         int                                  `json:"evidence_folded_repeat_calls,omitempty"`
	Errors                      []string                             `json:"errors"`
}
type editProbeReport struct {
	ConsumerBaseline   *editConsumerBaseline        `json:"consumer_baseline,omitempty"`
	ConsumerOwnership  *editConsumerOwnership       `json:"consumer_ownership,omitempty"`
	PhysicalWriteScope *editProbePhysicalWriteScope `json:"physical_write_scope,omitempty"`
	SharedOwners       *editProbeSharedOwnerReport  `json:"shared_owners,omitempty"`
	SearchReadbacks    *searchReadbackAcceptance    `json:"search_readback_acceptance,omitempty"`
	SessionRedials     []editProbeSessionRedials    `json:"session_redials,omitempty"` // only sessions that re-dialed
	Role               string                       `json:"role,omitempty"`
	Plan               editProbePlan                `json:"plan"`
	PlanHash           string                       `json:"plan_sha256"`
	AccountingRequired bool                         `json:"accounting_required"`
	Records            []editProbeRecord            `json:"edits"`
	Summary            *editProbeSummary            `json:"summary,omitempty"`
	OutputModes        editProbeModes               `json:"output_modes,omitempty"`
	Reads              editProbeReads               `json:"reads,omitempty"`
	RestoreMS          Metric                       `json:"restore_batch_ms"`
	Restore            json.RawMessage              `json:"restore_batch"`
	StatsBefore        json.RawMessage              `json:"stats_before"`
	StatsAfter         json.RawMessage              `json:"stats_after"`
	ProjectionBefore   *editProbeProjectionBookend  `json:"projection_before,omitempty"`
	ProjectionAfter    *editProbeProjectionBookend  `json:"projection_after,omitempty"`
	Limitations        []string                     `json:"limitations"`
	// Routed linked-worktree cells only: the summary again per checkout
	// role (primary, worktree), by each record's route.
	SummaryByCheckoutRole map[string]*editProbeSummary `json:"summary_by_checkout_role,omitempty"`
}

// An editor or prober session that re-dialed after it gave up a write. Index
// is the editor number, or the edit ordinal that opened the prober session.
// The re-opened stream is a new daemon session; the calls that failed on the
// old stream keep their original errors in their attempts and evidence.
type editProbeSessionRedials struct {
	Role         string `json:"role"`
	Index        int    `json:"index"`
	Redials      int    `json:"redials"`
	Failed       int    `json:"failed"`        // re-dials that did not open a session
	LimitReached bool   `json:"limit_reached"` // later calls failed with the stream closed
	// Edit records with a call on this session that went through a re-dial
	// (their redialed_calls). A re-dial absorbed outside an edit's calls, such
	// as a setup read, counts in redials but marks no record.
	AffectedRecords int `json:"affected_records"`
}

// How often one editor or prober session may re-dial. Without a re-dial, one
// write that reaches its deadline fails every later call on the session at
// once; each further such write on a re-opened stream costs another re-dial.
const editProbeSessionRedialLimit = 4

type editProbeSession struct {
	role   string
	index  int
	client *socketClient
}

// watchSession lets an editor or prober session re-dial after a write it gave
// up on and keeps it for the report's re-dial rows.
func (r *editProbeRuntime) watchSession(role string, index int, client *socketClient) {
	if client == nil {
		return
	}
	client.allowRedials(editProbeSessionRedialLimit)
	r.sessions = append(r.sessions, editProbeSession{role: role, index: index, client: client})
}

// noteRedialedRecord marks the edit record ordinal as holding a call on
// client that went through a re-dial.
func (r *editProbeRuntime) noteRedialedRecord(client *socketClient, ordinal int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.redialedRecords == nil {
		r.redialedRecords = make(map[*socketClient]map[int]bool)
	}
	if r.redialedRecords[client] == nil {
		r.redialedRecords[client] = make(map[int]bool)
	}
	r.redialedRecords[client][ordinal] = true
}

// finishSessionRedials ends re-dialing with the measured workload, so the
// report holds every re-dial, and returns the sessions that re-dialed. The
// restore batch and closing receipts that follow run without re-dialing.
func (r *editProbeRuntime) finishSessionRedials() []editProbeSessionRedials {
	var rows []editProbeSessionRedials
	for _, session := range r.sessions {
		session.client.allowRedials(0)
		if counts := session.client.redialCounts(); counts.Attempts != 0 || counts.LimitReached {
			r.mu.Lock()
			affected := len(r.redialedRecords[session.client])
			r.mu.Unlock()
			rows = append(rows, editProbeSessionRedials{Role: session.role, Index: session.index, Redials: counts.Attempts, Failed: counts.Failed, LimitReached: counts.LimitReached, AffectedRecords: affected})
		}
	}
	return rows
}

type editProbePhysicalWriteScope struct {
	Kind    string `json:"kind"`
	File    string `json:"file"`
	Editors int    `json:"editors"`
}

// This evidence describes admitted physical bindings, never a shared branch
// name. Unknown bindings and separate checkouts retain the strict ACK gate.
func sharedEditProbePhysicalScope(p *privateRun, plan editProbePlan, editors []*socketClient) *editProbePhysicalWriteScope {
	if p == nil || !plan.GateModes || len(p.Repos) != 1 || len(editors) < 2 || len(editors) != plan.Editors || plan.LinkedWorktrees != 0 || len(plan.Routes) != 0 || plan.Kind != "add_intrafile_call" || plan.Tool != "edit.file" || plan.Sender != "" || plan.File == "" {
		return nil
	}
	root, err := os.Stat(p.Repos[0].Path)
	if err != nil || !root.IsDir() {
		return nil
	}
	file, err := os.Stat(filepath.Join(p.Repos[0].Path, filepath.FromSlash(plan.File)))
	if err != nil || !file.Mode().IsRegular() {
		return nil
	}
	for _, editor := range editors {
		if editor == nil || editor.cwd == "" {
			return nil
		}
		boundRoot, rootErr := os.Stat(editor.cwd)
		boundFile, fileErr := os.Stat(filepath.Join(editor.cwd, filepath.FromSlash(plan.File)))
		if rootErr != nil || fileErr != nil || !os.SameFile(root, boundRoot) || !os.SameFile(file, boundFile) {
			return nil
		}
	}
	used := make(map[int]bool)
	for _, step := range plan.Steps {
		target, _ := step.Request.Arguments["target"].(map[string]any)
		if step.Editor < 0 || step.Editor >= len(editors) || step.Route != "" || step.Request.name() != "edit.file" || target["file"] != plan.File {
			return nil
		}
		used[step.Editor] = true
	}
	if len(used) < 2 {
		return nil
	}
	return &editProbePhysicalWriteScope{Kind: "shared_worktree_file", File: plan.File, Editors: len(editors)}
}

type editProbeState struct {
	pairedTransaction                                 *pairedOwnACKTransaction
	mu                                                sync.Mutex
	step                                              editProbeStep
	record                                            editProbeRecord
	client                                            *socketClient
	sink                                              io.WriteCloser
	sinkMu                                            sync.Mutex
	rawBytes                                          int
	rawAccepted                                       int
	rawOracleBytes                                    map[string]int // scoped background probe evidence, under sinkMu
	rawLogicalBytes                                   int64
	rawLimit                                          int // per-edit cap; zero is the default
	losslessEvidence                                  bool
	payloadHistory                                    editProbePayloadHistory
	repeatMu                                          sync.Mutex // repeats only; never held with mu or sinkMu
	repeats                                           editProbeRepeats
	rawPending                                        []byte
	rawWake                                           chan struct{}
	rawClosing                                        bool
	rawDone                                           chan struct{}
	rawOnce                                           sync.Once
	writeNS, encodeNS                                 int64
	sinkErr                                           error
	cancel                                            context.CancelFunc
	pairedContext                                     context.Context // shared per-edit probes; cleared after joined completion
	probes                                            sync.WaitGroup
	started, acknowledged, firstProbeWrite, editWrite time.Time
	dependencyMet                                     time.Time     // a dependency-gated native write may proceed
	nativeDeleteWritten                               chan struct{} // closed after a successful scoped native delete
	pending                                           bool          // counted in the runtime's pending edits
	absenceBefore                                     map[string]bool
	ackReady                                          chan struct{} // closed once a dependent may check this edit: its own ACK is known, or it ended
	ackOnce                                           sync.Once
}

type editProbeRuntime struct {
	sharedMu          sync.Mutex // optional shared report evidence only; never serializes ordinary requests
	sharedBinding     *editProbeSharedBinding
	sharedReport      editProbeSharedOwnerReport
	options           runOptions
	p                 *privateRun
	phase             *Phase
	plan              editProbePlan
	editors           []*socketClient // fixed per ordinal; editors[0] owns run-level controls
	searchTurnsOnce   sync.Once
	searchTurns       map[int]*searchReadbackTurn // acceptance-only per-editor ACK/four-search FIFO
	readers           []*socketClient
	pendingEdits      atomic.Int64 // sent edits whose receipt is not yet observed terminal and whose loop has not ended
	reads             []editProbeRead
	modeCounts        map[string]editProbeModeCounts
	states            []*editProbeState
	original          []byte
	originals         map[string][]byte // routed checkout path -> independently admitted original bytes
	checkoutIDs       map[string]string // linked checkout path -> exact admitted public view identity
	moveOriginal      []byte
	origin            time.Time
	mu                sync.Mutex // Phase.Attempts, reads, mode counts and re-dial marks only; request lifetimes are never serialized
	requireAccounting bool
	finalized         bool
	restarter         editProbeRestarter // restart cell only
	restarted         []*socketClient    // sessions reopened after a restart; closed by close
	sessions          []editProbeSession // editor and prober sessions that may re-dial
	// Per session, the edit records whose calls went through a re-dial; under mu.
	redialedRecords map[*socketClient]map[int]bool
}

func newEditProbeRecord(c Corpus, step editProbeStep) editProbeRecord {
	record := editProbeRecord{ProbeMode: step.ProbeMode, Ordinal: step.Ordinal, Editor: step.Editor, Route: step.Route, Marker: step.Marker, MutationID: step.MutationID, PlannedDueNS: step.DueNS, Outcome: "phase_censored", Ack: unavailable("ms", "edit not sent"), PhasesMS: editProbePhases(nil, "no receipt status observed"), Readback: unavailable("ms", "edit not acknowledged"), Derived: unavailable("ms", "no receipt status observed"), FirstCorrect: make(map[string]Metric), Accounting: editProbeAccounting{State: "not_observed"}, Errors: []string{"scenario never reached edit dispatch"}}
	for _, oracle := range editProbeOracles(c, step) {
		if isEditConsumer(oracle.name) {
			if record.Consumers == nil {
				record.Consumers = make(map[string]editConsumerObservation)
			}
			mode := step.ProbeMode
			if mode == "" {
				mode = c.EditOutput
			}
			if mode == "" {
				mode = "json"
			}
			if editProbeRequestOutput(oracle.call) == "gcx" {
				mode = "gcx"
			}
			record.Consumers[oracle.name] = editConsumerObservation{State: "missing", RequestedMode: mode, SilentStale: unavailable("answers", "no consumer response observed")}
			continue
		}
		record.FirstCorrect[oracle.name] = unavailable("ms", "not observed")
	}
	record.groupTimes()
	return record
}

func (record *editProbeRecord) groupTimes() {
	record.FileGraph = editProbeGroupTime(record.FirstCorrect, "file_graph")
	record.Relations = editProbeGroupTime(record.FirstCorrect, "relations")
	record.Search = editProbeGroupTime(record.FirstCorrect, "search")
}

func newEditProbeReport(plan editProbePlan, c Corpus, required bool) *editProbeReport {
	hash, _ := hashJSON(plan)
	language := "Go"
	if plan.Language == "typescript" {
		language = "TypeScript"
	}
	if plan.Language == "python" {
		language = "Python"
	}
	role := "baseline"
	if required {
		role = "candidate"
	}
	out := &editProbeReport{Role: role, Plan: plan, PlanHash: hash, AccountingRequired: required, RestoreMS: unavailable("ms", "post-window batch not performed"), ProjectionBefore: unobservedProjectionBookend(), ProjectionAfter: unobservedProjectionBookend(), Limitations: []string{fmt.Sprintf("one %s/%s/%s/%s cell only", language, plan.Kind, plan.Tool, strings.ToUpper(plan.Mode)), "per-window numeric checks do not establish 100-edit/reference acceptance", "missing/unsupported B stays in the complete offered denominator", "t_readback/file_graph/relations/search are client times from edit send; t_derived is daemon-clock time from receipt origin and is not additive with them", "tier_after_commit_ms is the daemon's own time from the disk commit to each tier's publication, copied from the last receipt status observed (null while unpublished); it is reported beside the client times and replaces none of them"}}
	if plan.OwnACKReadbackOnly {
		out.AccountingRequired = false
		out.Limitations = []string{"local ACK and immediate same-session file/source only; no graph-terminal, visibility or A/P/B phase qualification",
			"reader overlap is measured while the edit RPC or its own immediate readbacks are in flight"}
	} else if plan.Readers > 0 {
		out.Limitations = append(out.Limitations, "pure reads are classed when issued (no-edit baseline before the edit origin, under edit while any sent edit's receipt is not yet observed terminal, otherwise between edits); an edit without a receipt to observe stays pending until its loop ends, and an edit sent while a read is in flight does not reclass it")
	}
	if plan.Mode == "toon" {
		out.Limitations = append(out.Limitations, "TOON is evaluated from the requested text, never a structured JSON sibling; setup, timing-status and restore controls remain explicit JSON with exact numeric handling", "TOON traversal subgraphs omit JSON total_nodes/full untrimmed total_edges and signature metadata; summaries keep full fields, omitted traversal fields are not synthesized", "complete TOON subgraph checks require explicit nontruncation, exact declared node total and the emitted row census; an omitted full edge-count field is not reported as a measured value")
	}
	if len(plan.Steps) > 0 && plan.Steps[0].ExpectedRefusal {
		out.Limitations = append(out.Limitations, "a relocation refusal cell passes only on the producer's exact scoped refusal with unchanged source and destination bytes and the original symbol present; it has no probes, receipt, phases or restore batch")
	}
	if plan.Mode == "cli" {
		out.Limitations = append(out.Limitations, "CLI oracles run one owned `gortex call --format json` process per request; the edit, readbacks and receipt status stay MCP JSON", "CLI probe cadence is bounded by process start, daemon dial and exit rather than 25 ms, and a probe's start is its process start", "CLI stdout keeps only the first text payload, re-encoded through float64: numbers that cannot be exact and prose wrappers are decode failures, and a tool refusal is a nonzero exit counted as a probe error")
	}
	if plan.Sender != "" {
		out.Limitations = append(out.Limitations, editProbeNativeLimitations(plan.Sender)...)
	}
	if plan.Mode == "compact" {
		out.Limitations = append(out.Limitations, "compact text is requested from read.summary, search.symbols, relations.callers, trace.call_chain and the four opt-in relation consumers; source, editing_context and text probes, readbacks, the edit ACK and timing controls stay JSON", "legacy visibility-oracle compact rows carry no node IDs, edge rows, signatures or freshness fields: they prove the marker's presence only, relation rows prove membership of the traversal answer with a nonzero edge footer but not the edge or its tier, and stale-claimed-fresh is unavailable rather than 0", "an empty compact answer is zero rows; a JSON answer to a compact request, such as not-found guidance, counts as a decode failure")
	}
	if plan.ConsumerProbes {
		out.Limitations = append(out.Limitations, "opt-in relation consumers retain their own attempted/observed/pending/error/missing denominator; pending is not graph completion and unobserved/unsupported silent-stale counts remain unavailable", "unexported dead-code subject requires observed pre-edit membership; no JSON fallback grants compact consumer coverage; default seven first-correct and ACK/accounting predicates are unchanged")
	}
	for _, step := range plan.Steps {
		out.Records = append(out.Records, newEditProbeRecord(c, step))
	}
	return out
}

// The editor's successful handshake owns its checkout. Prefixes are shared by
// linked worktrees and cannot identify a view. A singleton has one unambiguous
// route; with several checkouts an unknown session never inherits the primary.
func (r *editProbeRuntime) repoFor(step editProbeStep) (privateRepo, error) {
	if len(r.p.Repos) == 1 {
		return r.p.Repos[0], nil // standalone receipt collectors need no editor session
	}
	if step.Editor < 0 || step.Editor >= len(r.editors) {
		return privateRepo{}, fmt.Errorf("edit %d has unknown editor %d", step.Ordinal, step.Editor)
	}
	editor := r.editors[step.Editor]
	if editor == nil {
		return privateRepo{}, fmt.Errorf("edit %d has no editor session", step.Ordinal)
	}
	var offered *editProbeRoute
	for i := range r.plan.Routes {
		if r.plan.Routes[i].ID == step.Route {
			offered = &r.plan.Routes[i]
			break
		}
	}
	if len(r.plan.Routes) > 0 && (offered == nil || step.Route == "" || r.plan.Routes[step.Editor%len(r.plan.Routes)].ID != step.Route) || len(r.plan.Routes) == 0 && step.Route != "" {
		return privateRepo{}, errors.New("edit has an unknown or foreign offered route")
	}
	for _, repo := range r.p.Repos {
		if editor.cwd != "" && filepath.Clean(editor.cwd) == filepath.Clean(repo.Path) {
			logicalRepo := repo.Corpus.Label
			if r.plan.LinkedWorktrees > 0 {
				logicalRepo = r.plan.Repo
			}
			if offered != nil && (offered.ID != repo.Corpus.Label || offered.Repo != logicalRepo || offered.Commit != repo.Corpus.Commit || offered.File != repo.Corpus.File) {
				return privateRepo{}, errors.New("editor checkout differs from its offered route pin")
			}
			return repo, nil
		}
	}
	return privateRepo{}, fmt.Errorf("edit %d editor checkout is not a registered route", step.Ordinal)
}

func (r *editProbeRuntime) calleeFor(repo privateRepo) string {
	if len(r.p.Repos) == 1 {
		return r.plan.Callee
	}
	selected := repo.Corpus.Symbol
	if repo.Corpus.EditKind == "add_crossfile_call" {
		selected = repo.Corpus.EditCallee
	}
	separator := strings.LastIndex(selected, "::")
	if separator < 0 {
		return ""
	}
	return selected[separator+2:]
}

func prepareEditProbe(ctx context.Context, o runOptions, p *privateRun, readers, editors []*socketClient, phase *Phase) (*editProbeRuntime, []*socketClient, error) {
	if o.EditConsumerProbes && (len(p.Repos) != 1 || o.Worktrees != 0 || o.SearchReadbackAcceptance) {
		return nil, nil, errors.New("consumer probes require one standalone primary fixture")
	}
	corpora := make([]Corpus, len(p.Repos))
	for i, repo := range p.Repos {
		corpora[i] = repo.Corpus
	}
	plan, err := planEditProbeRoutes(corpora, o)
	if err != nil {
		return nil, nil, err
	}
	if len(plan.Routes) > 0 && len(plan.Routes) != len(p.Repos) {
		return nil, nil, errors.New("offered edit routes differ from registered private checkout count")
	}
	if len(p.Repos) > 1 {
		for _, repo := range p.Repos {
			c := repo.Corpus
			if plan.Kind != "add_intrafile_call" || plan.Tool != "edit.file" || plan.Mode != "json" || plan.Sender != "" || filepath.Ext(c.File) != ".go" || c.EditSender != "" || c.EditKind != "" && c.EditKind != "add_intrafile_call" || c.EditTool != "" && c.EditTool != "edit.file" || c.EditOutput != "" && c.EditOutput != "json" {
				return nil, nil, errors.New("routed edit-probe runtime currently supports ordinary Go add_intrafile_call/edit.file JSON fixtures only")
			}
		}
	}
	if len(editors) != max(1, plan.Editors) || len(readers) != plan.Readers {
		return nil, nil, fmt.Errorf("edit-and-probe plan has %d fixed editors and %d readers but %d editor and %d reader sessions", max(1, plan.Editors), plan.Readers, len(editors), len(readers))
	}
	r := &editProbeRuntime{options: o, p: p, phase: phase, plan: plan, editors: editors, readers: readers, requireAccounting: !o.editProbeBaseline && !plan.SearchReadbackAcceptance && !plan.OwnACKReadbackOnly}
	for i, editor := range editors {
		r.watchSession("editor", i, editor)
	}
	original, err := os.ReadFile(filepath.Join(p.Repos[0].Path, filepath.FromSlash(plan.File)))
	if err != nil {
		return nil, nil, err
	}
	if err := editProbeWriteAdmission(p.Repos[0].Corpus, original); err != nil {
		return nil, nil, err
	}
	if filepath.Ext(plan.File) == ".ts" {
		valid, _ := editProbeTypeScriptFixture(editProbeCrossFilePlain(p.Repos[0].Corpus, string(original)), "", "")
		if !valid {
			return nil, nil, errors.New("TypeScript cell requires an explicit numeric-function fixture")
		}
	}
	if filepath.Ext(plan.File) == ".py" {
		valid, _ := editProbePythonFixture(editProbeCrossFilePlain(p.Repos[0].Corpus, string(original)), "", "")
		if !valid {
			return nil, nil, errors.New("python cell requires an explicit top-level single-return fixture")
		}
	}
	if strings.Count(string(original), p.Repos[0].Corpus.EditAnchor) != 1 {
		return nil, nil, errors.New("edit-probe anchor must occur exactly once in original fixture")
	}
	for _, step := range plan.Steps {
		if step.BeforeSymbol == "" && strings.Contains(string(original), step.Marker) {
			return nil, nil, errors.New("planned marker already exists before edit")
		}
	}
	r.original = original
	// The search-only profile requires actual immediate search witnesses, not
	// the separate edit gate's full phase accounting. Binary role is unchanged.
	phase.EditProbe = newEditProbeReport(plan, p.Repos[0].Corpus, !o.editProbeBaseline)
	phase.EditProbe.AccountingRequired = r.requireAccounting
	if r.requireAccounting {
		phase.EditProbe.Limitations = append(phase.EditProbe.Limitations, "a typed terminal accounting state (terminal_unavailable_background, terminal_partial_physical, terminal_unavailable_shared_owner) is disclosed in summary.accounting_states / accounting_unavailable, not failed; only accounting that never became terminal fails a record")
	}
	phase.EditProbe.PhysicalWriteScope = sharedEditProbePhysicalScope(p, plan, editors)
	if plan.LinkedWorktrees > 0 {
		phase.EditProbe.Limitations = append(phase.EditProbe.Limitations, "linked immediate graph read-backs may be answered by the labelled base fallback while the checkout republishes (reindex_pending ACK); those are typed pending, re-read on the same session until exact, never counted as incorrect; t_readback_ms then measures the first exact answer; the pending census is in summary.readback_pending")
	}
	if plan.SearchReadbackAcceptance {
		phase.EditProbe.Limitations = append(phase.EditProbe.Limitations, "search-readback acceptance covers immediate content/search correctness only; full A/P/B accounting is diagnostic and unclaimed, missing windows remain unavailable", "one shared setup/diagnostic client; zero per-offer ordinary oracle loops; post-required diagnostics are serial, at most one sample per editor and three calls per sample, within the remaining original phase window and a 1s diagnostic-only cap", "retained owned keep-state clones are NON-PRISTINE, not restored and never reusable as fresh acceptance seeds")
	}
	if len(p.Repos) > 1 {
		r.originals = make(map[string][]byte, len(p.Repos))
		for _, repo := range p.Repos {
			data, readErr := os.ReadFile(filepath.Join(repo.Path, filepath.FromSlash(repo.Corpus.File)))
			if readErr != nil {
				return r, nil, readErr
			}
			if err := editProbeWriteAdmission(repo.Corpus, data); err != nil {
				return r, nil, err
			}
			if strings.Count(string(data), repo.Corpus.EditAnchor) != 1 {
				return r, nil, errors.New("each routed edit-probe anchor must occur exactly once")
			}
			for _, step := range plan.Steps {
				if strings.Contains(string(data), step.Marker) {
					return r, nil, errors.New("planned marker already exists in a routed fixture")
				}
			}
			r.originals[repo.Path] = data
		}
	}
	if plan.LinkedWorktrees > 0 {
		r.checkoutIDs = make(map[string]string, plan.LinkedWorktrees)
		seen := map[string]bool{}
		for _, repo := range p.Repos[1:] {
			var admitted struct {
				View *struct {
					Kind   string `json:"kind"`
					Exact  bool   `json:"exact"`
					Prefix string `json:"repo_prefix"`
					ID     string `json:"checkout_id"`
				} `json:"view"`
			}
			if err := json.Unmarshal(phase.Gate[repo.Corpus.Label+".view"], &admitted); err != nil || admitted.View == nil || !admitted.View.Exact || admitted.View.Kind != "worktree" || admitted.View.Prefix != repo.Prefix || strings.TrimSpace(admitted.View.ID) == "" {
				return r, nil, errors.New("linked checkout has no exact admitted public checkout identity")
			}
			id := admitted.View.ID
			if seen[id] {
				return r, nil, errors.New("linked checkouts share an admitted checkout identity")
			}
			seen[id] = true
			r.checkoutIDs[repo.Path] = id
		}
	}
	if plan.Tool == "refactor.move" {
		r.moveOriginal, err = os.ReadFile(filepath.Join(p.Repos[0].Path, filepath.FromSlash(p.Repos[0].Corpus.EditDestination)))
		if err != nil {
			return r, nil, err
		}
		if string(r.moveOriginal) != p.Repos[0].Corpus.EditDestinationContent {
			return r, nil, errors.New("move destination bytes differ from offered fixture")
		}
	}
	if plan.Sender == editProbeRestart {
		r.restarter = editProbeDaemonRestarter{p: p}
	}
	if p.Repos[0].Corpus.EditKind == "add_crossfile_call" {
		if err := r.admitCrossFileCallee(ctx); err != nil {
			return r, nil, err
		}
	}
	phase.editProbeRuntime = r
	dir := filepath.Join(p.Root, "edit-probe")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return r, nil, err
	}
	var clients []*socketClient
	setup := time.Now()
	for _, step := range plan.Steps {
		repo, err := r.repoFor(step)
		if err != nil {
			return r, nil, err
		}
		record := newEditProbeRecord(repo.Corpus, step)
		record.CheckoutID = r.checkoutIDs[repo.Path]
		record.Outcome = "not_started"
		record.Errors = nil
		state := &editProbeState{step: step, record: record, losslessEvidence: o.LosslessEditProbeEvidence, rawLimit: o.rawEvidenceLimit()}
		r.states = append(r.states, state)
		state.record.Evidence = filepath.Join(dir, fmt.Sprintf("edit-%03d.jsonl", step.Ordinal))
	}
	for _, state := range r.states {
		repo, err := r.repoFor(state.step)
		if err != nil {
			return r, clients, err
		}
		sink, err := os.OpenFile(state.record.Evidence, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return r, clients, err
		}
		state.sink = sink
		state.startRaw()
		if plan.OwnACKReadbackOnly {
			continue // The fixed editor owns the edit and both readbacks.
		}
		if plan.SearchReadbackAcceptance && len(clients) != 0 {
			// One owned setup/diagnostic connection, never one per queued offer.
			state.client = clients[0]
		} else {
			state.client, err = openMCP(ctx, p.Socket, repo.Path)
			if err != nil {
				return r, clients, err
			}
			clients = append(clients, state.client)
			r.watchSession("prober", state.step.Ordinal, state.client)
		}
		// A file created during the run proves its own presence before the
		// paired delete is sent; it cannot be admitted here.
		if state.step.BeforeSymbol != "" && state.step.File == "" {
			req := request{Tool: "read", Operation: "source", Arguments: map[string]any{"operation": "source", "target": map[string]any{"symbol": state.step.BeforeSymbol}, "options": map[string]any{"context_lines": 0}}}
			raw, identity, readErr := state.client.callWithIdentity(ctx, "tools/call", map[string]any{"name": req.Tool, "arguments": dispatchArgs(req, repo)})
			if readErr == nil {
				readErr = checkToolResult(raw)
			}
			proven := readErr == nil && editProbePresenceProof(raw, repo.Corpus, state.step.BeforeSymbol)
			if err := state.emit(map[string]any{"event": "before_presence_admission", "symbol": state.step.BeforeSymbol, "wire_id": identity.ID, "write_started": identity.WriteStarted, "finished": identity.Finished, "payload": raw, "proven": proven}); err != nil {
				return r, clients, err
			}
			if !proven {
				return r, clients, fmt.Errorf("original symbol presence admission failed: %s: %v", state.step.BeforeSymbol, readErr)
			}
			state.absenceBefore = map[string]bool{state.step.BeforeSymbol: true}
		}
	}
	if plan.ConsumerProbes {
		if err := r.admitConsumerBaseline(ctx); err != nil {
			return r, clients, err
		}
	}
	phase.Metrics["edit_probe_session_setup_seconds"] = measured(time.Since(setup).Seconds(), "s")
	phase.Metrics["edit_probe_sessions"] = measured(float64(len(clients)), "sessions")
	phase.Metrics["edit_probe_editor_sessions"] = measured(float64(len(editors)), "sessions")
	if len(readers) > 0 {
		phase.Metrics["edit_probe_reader_sessions"] = measured(float64(len(readers)), "sessions")
	}
	phase.SessionModel = plan.SessionModel
	return r, clients, nil
}

func (s *editProbeState) rawCap() int {
	if s.rawLimit > 0 {
		return s.rawLimit
	}
	return editProbeRawLimit
}

func (s *editProbeState) emit(value any) error {
	started := time.Now()
	if s.losslessEvidence {
		s.sinkMu.Lock()
	}
	var data []byte
	var logicalBytes int
	var err error
	if s.losslessEvidence {
		data, logicalBytes, err = s.payloadHistory.encode(value)
	} else {
		data, logicalBytes, err = encodeEditProbeEvidence(value, false)
	}
	if err != nil {
		if s.losslessEvidence {
			s.sinkMu.Unlock()
		}
		return fmt.Errorf("%w: encode: %v", errEditProbeEvidenceIncomplete, err)
	}
	if !s.losslessEvidence {
		s.sinkMu.Lock()
	}
	defer func() { s.encodeNS += time.Since(started).Nanoseconds(); s.sinkMu.Unlock() }()
	if s.sinkErr != nil {
		return s.sinkErr
	}
	if s.rawClosing {
		return fmt.Errorf("%w: raw writer already closing", errEditProbeEvidenceIncomplete)
	}
	if limit := s.rawCap(); len(data)+1 > editProbeRawLimit || s.rawAccepted+len(data)+1 > limit {
		// Preserve only first-refusal scalar facts in the existing error path.
		// The rejected payload is never queued or counted against accepted bytes.
		row, _ := value.(map[string]any)
		event, _ := row["event"].(string)
		purpose, _ := row["purpose"].(string)
		wireID, payloadBytes := "unavailable", -1
		if id, known := row["wire_id"].(int64); known {
			wireID = strconv.FormatInt(id, 10)
		}
		if payload, known := row["payload"].(json.RawMessage); known {
			payloadBytes = len(payload)
		}
		s.sinkErr = fmt.Errorf("%w: per-edit raw evidence limit exceeded: limit_bytes=%d row_limit_bytes=%d accepted_bytes=%d written_bytes=%d queued_bytes=%d attempted_encoded_bytes=%d payload_bytes=%d event=%q purpose=%q wire_id=%s", errEditProbeEvidenceIncomplete, limit, editProbeRawLimit, s.rawAccepted, s.rawBytes, len(s.rawPending), len(data)+1, payloadBytes, event, purpose, wireID)
		return s.sinkErr
	}
	// Pending and in-flight payloads share the total per-edit byte cap. A
	// burst of small rows need not wait for the writer's next timeslice.
	s.rawPending = append(s.rawPending, data...)
	s.rawPending = append(s.rawPending, '\n')
	s.rawAccepted += len(data) + 1
	if s.rawOracleBytes != nil {
		row, _ := value.(map[string]any)
		purpose, _ := row["purpose"].(string)
		if oracle, background := strings.CutPrefix(purpose, "oracle:"); background {
			s.rawOracleBytes[oracle] += len(data) + 1
		} else if row["event"] == "probe" {
			oracle, _ := row["oracle"].(string)
			s.rawOracleBytes[oracle] += len(data) + 1
		}
	}
	s.rawLogicalBytes += int64(logicalBytes)
	if s.losslessEvidence {
		if purpose, payload, ok := evidencePayload(value); ok {
			s.payloadHistory.remember(purpose, payload)
		}
	}
	select {
	case s.rawWake <- struct{}{}:
	default: // Wake already pending; these bytes are still owned above.
	}
	return nil
}

// One owned writer per edit keeps persistence off response/probe timing paths.
// All pending/in-flight bytes share the per-edit cap; exhaustion fails evidence.
func (s *editProbeState) startRaw() {
	s.rawWake, s.rawDone = make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(s.rawDone)
		failed := false
		for range s.rawWake {
			for {
				s.sinkMu.Lock()
				data := s.rawPending
				s.rawPending = nil
				s.sinkMu.Unlock()
				if len(data) == 0 {
					break
				}
				if failed {
					continue // Never credit bytes after a failed write.
				}
				start := time.Now()
				n, err := s.sink.Write(data)
				if err == nil && n != len(data) {
					err = io.ErrShortWrite
				}
				s.sinkMu.Lock()
				s.writeNS += time.Since(start).Nanoseconds()
				s.rawBytes += n
				if err != nil {
					s.sinkErr = errors.Join(s.sinkErr, fmt.Errorf("%w: raw write: %v", errEditProbeEvidenceIncomplete, err))
					failed = true
				}
				s.sinkMu.Unlock()
			}
		}
	}()
}

func (s *editProbeState) finishRaw() {
	if s.rawWake != nil {
		s.rawOnce.Do(func() {
			s.sinkMu.Lock()
			s.rawClosing = true
			close(s.rawWake)
			s.sinkMu.Unlock()
		})
		<-s.rawDone
	}
}

func editProbeOffset(at, origin time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Sub(origin).Nanoseconds()
}

type editProbeCaller struct {
	runtime *editProbeRuntime
	state   *editProbeState
	client  *socketClient
	purpose string
	request request
	last    wireCallIdentity
	role    string
}

func (c *editProbeCaller) responseReturnedAt() time.Time { return c.last.Finished }

// lastCallRedial is the re-dial time and mark of the caller's latest call,
// when that call started at or after since, so an attempt never takes an
// earlier attempt's mark.
func (c *editProbeCaller) lastCallRedial(since time.Time) (time.Duration, bool) {
	if c.last.Started.Before(since) {
		return 0, false
	}
	return c.last.Redial, c.last.Redialed
}

func (c *editProbeCaller) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	var onWriteStart func(time.Time)
	if c.purpose == "edit" {
		onWriteStart = func(at time.Time) {
			c.state.mu.Lock()
			if c.state.editWrite.IsZero() {
				c.state.editWrite = at
			}
			c.state.mu.Unlock()
		}
	}
	if transaction := c.state.pairedTransaction; transaction != nil && (c.purpose == "readback:file" || c.purpose == "readback:source") {
		onWriteStart = func(at time.Time) { transaction.observeReadWrite(strings.TrimPrefix(c.purpose, "readback:"), at) }
	}
	data, identity, err := c.client.callWithWriteObserver(ctx, method, params, onWriteStart)
	c.last = identity
	c.state.mu.Lock()
	if c.purpose == "edit" && c.state.editWrite.IsZero() && !identity.WriteStarted.IsZero() {
		c.state.editWrite = identity.WriteStarted
	}
	if strings.HasPrefix(c.purpose, "oracle:") && !identity.WriteStarted.IsZero() && (c.state.firstProbeWrite.IsZero() || identity.WriteStarted.Before(c.state.firstProbeWrite)) {
		c.state.firstProbeWrite = identity.WriteStarted
	}
	if identity.Redialed {
		c.state.record.RedialedCalls++
		c.state.record.RedialNS += identity.Redial.Nanoseconds()
	}
	c.state.mu.Unlock()
	if identity.Redialed {
		c.runtime.noteRedialedRecord(c.client, c.state.step.Ordinal)
	}
	if err == nil {
		if expected := c.expectedAbsence(data, identity); expected != nil {
			err = expected
		}
	}
	row := map[string]any{"event": "rpc", "purpose": c.purpose, "tool": c.request.name(), "wire_id": identity.ID, "call_start_ns": editProbeOffset(identity.Started, c.runtime.origin), "write_start_ns": editProbeOffset(identity.WriteStarted, c.runtime.origin), "write_end_ns": editProbeOffset(identity.WriteFinished, c.runtime.origin), "reply_delivered_ns": editProbeOffset(identity.ReplyDelivered, c.runtime.origin), "call_end_ns": editProbeOffset(identity.Finished, c.runtime.origin), "output_mode": editProbeRequestOutput(c.request), "payload": data}
	if identity.Redialed {
		row["redialed"] = true
		if identity.Redial > 0 {
			row["redial_ns"] = identity.Redial.Nanoseconds()
		}
	}
	if err != nil {
		row["error"] = err.Error()
		if expected, ok := err.(*editProbeExpectedAbsence); ok {
			row["expected_outcome"] = "symbol_absent"
			row["expected_symbol"] = expected.symbol
		}
	}
	if evidenceErr := c.state.emitOrHold(ctx, c.purpose, row); evidenceErr != nil {
		return data, errors.Join(err, evidenceErr)
	}
	return data, err
}

func editProbeRetrySleep(seed int64, ordinal, stream int) func(context.Context, time.Duration) error {
	rng := rand.New(rand.NewPCG(uint64(seed)^uint64(ordinal+1)*0x9e3779b97f4a7c15, uint64(stream+1)^0x8ebc6af09c88c6e3))
	return func(ctx context.Context, delay time.Duration) error {
		// Independent per logical call; backoff never consumes arrival RNG state.
		jitter := time.Duration(rng.Int64N(int64(delay/2) + 1))
		return waitContext(ctx, delay+jitter)
	}
}

// editProbeBackoffCeiling is the longest wait editProbeRetrySleep takes for
// delay: the delay plus at most half again as jitter.
func editProbeBackoffCeiling(delay time.Duration) time.Duration {
	return delay + delay/2
}

func (r *editProbeRuntime) perform(ctx context.Context, s *editProbeState, client *socketClient, req request, purpose, role string, stream int) (json.RawMessage, wireCallIdentity, error) {
	data, identity, _, err := r.performObserved(ctx, s, client, req, purpose, role, stream)
	return data, identity, err
}

func (r *editProbeRuntime) performObserved(ctx context.Context, s *editProbeState, client *socketClient, req request, purpose, role string, stream int) (json.RawMessage, wireCallIdentity, []Attempt, error) {
	repo, routeErr := r.repoFor(s.step)
	if routeErr != nil {
		return nil, wireCallIdentity{}, nil, routeErr
	}
	if len(r.p.Repos) > 1 && (client == nil || filepath.Clean(client.cwd) != filepath.Clean(repo.Path)) {
		return nil, wireCallIdentity{}, nil, errors.New("edit-probe request session belongs to another checkout")
	}
	budget := r.options.Deadline
	if strings.HasPrefix(purpose, "oracle:") || purpose == "status" {
		budget = min(budget, editProbeReadBudget)
	}
	if end, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(end))
	}
	caller := &editProbeCaller{runtime: r, state: s, client: client, purpose: purpose, request: req, role: role}
	data, attempts, err := callEditProbeTool(ctx, caller, req, dispatchArgs(req, repo), role, 0, s.step.Ordinal, stream, budget, editProbeRetrySleep(r.options.Seed, s.step.Ordinal, stream))
	s.countRefusalRetries(purpose, attempts)
	if purpose == "edit" && err == nil && len(attempts) > 1 {
		s.noteResentReplay(data, editProbeRequestOutput(req), r.plan.Tool)
	}
	r.mu.Lock()
	r.phase.Attempts = append(r.phase.Attempts, attempts...)
	r.mu.Unlock()
	s.countBusy(purpose, attempts)
	if purpose == "edit" && err != nil {
		if refusal := editProbeNotAdmitted(attempts); refusal != "" {
			s.mu.Lock()
			s.record.NotAdmitted = refusal
			s.mu.Unlock()
		}
	}
	evidenceErr := s.emitOrHold(ctx, purpose, map[string]any{"event": "logical_call", "purpose": purpose, "tool": req.name(), "attempts": attempts})
	if evidenceErr != nil {
		return data, caller.last, attempts, errors.Join(err, evidenceErr)
	}
	return data, caller.last, attempts, err
}

func (s *editProbeState) noteProbeStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := !s.started.IsZero() && !s.record.GraphTerminal
	if pending {
		s.record.PendingReads++
	}
	return pending
}

func (r *editProbeRuntime) activateProbeState(step editProbeStep, cancel context.CancelFunc) *editProbeState {
	s := r.states[step.Ordinal]
	s.mu.Lock()
	at := time.Since(r.origin).Nanoseconds()
	s.record.ActivatedNS, s.cancel = &at, cancel
	s.mu.Unlock()
	return s
}

func (r *editProbeRuntime) observeProbe(s *editProbeState, oracle editProbeOracle, sent time.Time, data json.RawMessage, identity wireCallIdentity, err error, pending bool) error {
	row, observeErr := r.observeProbeRow(s, oracle, sent, data, identity, err, pending)
	if observeErr != nil || row == nil {
		return observeErr
	}
	return s.emit(row)
}

// observeProbeRow updates the record and returns the probe row for the caller
// to write. A relation consumer writes its own row and returns none.
func (r *editProbeRuntime) observeProbeRow(s *editProbeState, oracle editProbeOracle, sent time.Time, data json.RawMessage, identity wireCallIdentity, err error, pending bool) (map[string]any, error) {
	if isEditConsumer(oracle.name) {
		return nil, r.observeConsumer(s, oracle, data, identity, err)
	}
	repo, routeErr := r.repoFor(s.step)
	if routeErr != nil {
		return nil, routeErr
	}
	ended := identity.Finished
	if !identity.WriteStarted.IsZero() {
		sent = identity.WriteStarted
	}
	body, decodeErr := decodeEditProbeOutput(data, r.probeOutput(oracle, s.step), oracle.call.name())
	absence, exactRefusal := err.(*editProbeExpectedAbsence)
	expectedAbsence := oracle.call.ExpectedAbsentSymbol != "" && exactRefusal && absence.symbol == repo.Prefix+"/"+oracle.call.ExpectedAbsentSymbol
	correct := expectedAbsence || err == nil && decodeErr == nil && editProbeCorrect(oracle.name, body, repo.Corpus, s.step, r.calleeFor(repo))
	fresh := decodeErr == nil && editProbeClaimsFresh(body)
	stale, precommit := false, false
	s.mu.Lock()
	postACK := !s.acknowledged.IsZero() && !sent.Before(s.acknowledged)
	if expectedAbsence {
		s.record.ExpectedRefusals++
	} else if err != nil {
		s.record.ProbeErrors++
	}
	if correct {
		switch {
		case s.nativeDeleteWritten != nil && !s.nativeDeleteProbeCanScore(sent, r.origin):
			// A budgeted native delete can only score a call sent after its write.
		case s.step.Deleted && s.step.After != nil && (s.dependencyMet.IsZero() || sent.Before(s.dependencyMet)):
			// A native delete probes from its own activation but is sent only
			// once its create completed; until then an absence answer says
			// only that the created file is not visible yet.
		case s.started.IsZero() || ended.IsZero() || ended.Before(s.started):
			s.record.Errors = append(s.record.Errors, "marker visible before its own edit")
		case s.step.Deleted && s.step.Sender == "" && (s.editWrite.IsZero() || identity.WriteStarted.IsZero() || identity.WriteStarted.Before(s.editWrite)):
			// Like source absence, a collection can prove deletion only if
			// the request was sent at or after the edit wire start.
		case s.record.FirstCorrect[oracle.name].Value == nil:
			s.record.FirstCorrect[oracle.name] = measured(float64(ended.Sub(s.started))/float64(time.Millisecond), "ms")
		}
	}
	// Failed calls cannot attest stale content. A summary can also explicitly
	// omit the requested subject from its budgeted collection.
	mismatch := err == nil && !correct && fresh
	omitted := mismatch && oracle.name == "summary" && r.plan.Kind == "add_intrafile_call" &&
		s.step.File == "" && editProbeSummaryOmittedByBudget(body, repo.Corpus.File, s.step.Marker)
	if omitted && postACK && s.record.FirstCorrect[oracle.name].Value == nil {
		const reason = "summary proof unavailable: requested subject omitted by output budget"
		if !slices.Contains(s.record.Errors, reason) {
			s.record.Errors = append(s.record.Errors, reason)
		}
	}
	if mismatch && !omitted {
		if !s.acknowledged.IsZero() && !sent.Before(s.acknowledged) {
			s.record.StaleClaimedFresh, stale = true, true
		} else {
			s.record.PrecommitFreshMismatches++
			precommit = true
		}
	}
	s.mu.Unlock()
	r.countMode(r.probeOutput(oracle, s.step), err == nil || expectedAbsence, err != nil || decodeErr == nil, fresh, stale, precommit)
	r.countGateMode(s.step, r.probeOutput(oracle, s.step), oracle.call.name(), err == nil || expectedAbsence, decodeErr == nil, fresh, stale, precommit, correct, postACK)
	return map[string]any{"event": "probe", "oracle": oracle.name, "requested_mode": r.stepProbeMode(s.step), "output_mode": r.probeOutput(oracle, s.step), "start_ns": editProbeOffset(sent, r.origin), "end_ns": editProbeOffset(ended, r.origin), "correct": correct, "claims_fresh": fresh, "receipt_observed_pending": pending}, nil
}

func editProbeSummaryOmittedByBudget(body map[string]any, file, marker string) bool {
	if body["_truncated_by_budget"] != true || file == "" || marker == "" {
		return false
	}
	for _, key := range []string{"file_path", "path"} {
		if value, present := body[key]; present {
			path, ok := value.(string)
			if !ok || !editProbeFixturePath(path, file) {
				return false
			}
		}
	}
	nodes, ok := body["nodes"].([]any)
	original, originalErr := strconvEditProbeUint(body["_original_count_nodes"])
	returned, returnedErr := strconvEditProbeUint(body["_max_returned_nodes"])
	if !ok || originalErr != nil || returnedErr != nil || returned != uint64(len(nodes)) || original <= returned {
		return false
	}
	for _, value := range nodes {
		row, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for _, key := range []string{"file_path", "path"} {
			if value, present := row[key]; present {
				path, ok := value.(string)
				if !ok || !editProbeFixturePath(path, file) {
					return false
				}
			}
		}
		id, _ := row["id"].(string)
		if path, _, scoped := strings.Cut(id, "::"); scoped && !editProbeFixturePath(path, file) {
			return false
		}
		name, _ := row["name"].(string)
		if name == marker || strings.HasSuffix(id, "::"+marker) {
			return false // A visible wrong identity remains an observable error.
		}
	}
	return true
}

// Activation only starts owned loops and returns. It never waits for a probe
// RPC/result; a blocked prober cannot shift this or any other edit's due time.
func (r *editProbeRuntime) activate(ctx context.Context, step editProbeStep) {
	probeCtx, cancel := context.WithCancel(ctx)
	state := r.activateProbeState(step, cancel)
	if !r.plan.SearchReadbackAcceptance && !r.plan.OwnACKReadbackOnly {
		r.probe(probeCtx, cancel, state)
	}
}

func (r *editProbeRuntime) probe(probeCtx context.Context, cancel context.CancelFunc, s *editProbeState) {
	repo, err := r.repoFor(s.step)
	if err != nil {
		s.mu.Lock()
		s.record.Errors = append(s.record.Errors, err.Error())
		s.mu.Unlock()
		cancel()
		return
	}
	corpus := repo.Corpus
	corpus.EditOutput = r.stepProbeMode(s.step)
	oracles := editProbeOracles(corpus, s.step)
	oracleBudget := 0
	var deleteWritten chan struct{}
	if len(oracles) != 0 && !r.plan.GateModes && corpus.EditOutput == "toon" && (s.step.Deleted || corpus.EditKind == "change_signature") {
		// Share half the edit spool among the background oracles, leaving
		// headroom for in-flight answers, the ACK, readbacks and receipts.
		oracleBudget = s.rawCap() / (2 * len(oracles))
		s.sinkMu.Lock()
		s.rawOracleBytes = make(map[string]int, len(oracles))
		s.sinkMu.Unlock()
		if s.step.Sender == "delete_file" && s.step.AfterEvent == "first_correct" {
			deleteWritten = make(chan struct{})
			s.mu.Lock()
			s.nativeDeleteWritten = deleteWritten
			s.mu.Unlock()
		}
	}
	for index, oracle := range oracles {
		if r.plan.GateModes && r.stepProbeMode(s.step) != "compact" && !isEditConsumer(oracle.name) {
			oracle.call.Arguments = copyJSON(oracle.call.Arguments)
			oracle.call.Arguments["require_fresh"] = true
		}
		budget := oracleBudget
		if isEditConsumer(oracle.name) {
			budget = 0
		}
		s.probes.Go(func() {
			if r.pollOracle(probeCtx, s, oracle, 10+index, budget, deleteWritten) != nil {
				cancel()
			}
		})
	}
}

func (r *editProbeRuntime) pollOracle(ctx context.Context, s *editProbeState, oracle editProbeOracle, stream, budget int, deleteWritten <-chan struct{}) error {
	ticker := time.NewTicker(editProbePeriod)
	defer ticker.Stop()
	if r.repeatFoldable(s, oracle) {
		defer func() { _ = s.flushRepeat("oracle:" + oracle.name) }() // A failed write is the spool's own error.
	}

	phase := ""
	if deleteWritten != nil {
		phase = "pre_write"
	}
	preLimit, postBaseline := budget/2, 0
	for ctx.Err() == nil {
		if phase == "pre_write" {
			select {
			case <-deleteWritten:
				// Charge the entire previous poll to its starting phase.
				postBaseline = s.oracleEvidenceBytes(oracle.name)
				budget -= preLimit
				phase = "post_write"
			default:
			}
		}
		if err := r.probeOnce(ctx, s, oracle, stream); err != nil {
			return err
		}
		if budget > 0 {
			used := s.oracleEvidenceBytes(oracle.name) - postBaseline
			if phase == "pre_write" && used >= preLimit {
				if err := s.emit(map[string]any{"event": "oracle_budget_paused", "oracle": oracle.name, "phase": phase, "accepted_bytes": used, "limit_bytes": preLimit}); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return nil
				case <-deleteWritten:
					ticker.Reset(editProbePeriod)
					continue
				}
			}
			if phase != "pre_write" && used >= budget {
				return s.stopAtOracleBudget(oracle.name, phase, used, budget)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

// The caller holds s.mu and has enabled phased native delete polling.
func (s *editProbeState) nativeDeleteProbeCanScore(sent, origin time.Time) bool {
	select {
	case <-s.nativeDeleteWritten:
		return sent.Sub(origin).Nanoseconds() >= *s.record.NativeWrite.EndNS
	default:
		return false
	}
}

func (s *editProbeState) oracleEvidenceBytes(oracle string) int {
	s.sinkMu.Lock()
	defer s.sinkMu.Unlock()
	return s.rawOracleBytes[oracle]
}

const editProbeOracleBudgetReason = "background oracle evidence budget reached"

// Stop only between polls so every completed observation stays in the spool.
// A single oversized reply is still subject to the normal hard edit cap.
func (s *editProbeState) stopAtOracleBudget(oracle, phase string, used, budget int) error {
	row := map[string]any{"event": "oracle_budget_reached", "oracle": oracle, "accepted_bytes": used, "limit_bytes": budget}
	if phase != "" {
		row["phase"] = phase
	}
	err := s.emit(row)
	s.mu.Lock()
	if s.record.FirstCorrect[oracle].Value == nil {
		s.record.FirstCorrect[oracle] = unavailable("ms", editProbeOracleBudgetReason)
	}
	s.mu.Unlock()
	return err
}

func editProbeVisibility(firstCorrect map[string]Metric) (allCorrect, finished bool) {
	allCorrect, finished = true, true
	for _, observed := range firstCorrect {
		if observed.Value == nil {
			allCorrect = false
			finished = finished && observed.Reason == editProbeOracleBudgetReason
		}
	}
	return allCorrect, finished
}

func (r *editProbeRuntime) repeatFoldable(s *editProbeState, oracle editProbeOracle) bool {
	return r.stepProbeMode(s.step) != "cli" && !isEditConsumer(oracle.name)
}

// probeOnce sends one background probe and records it. An error means its
// evidence could not be written and the oracle's loop stops.
func (r *editProbeRuntime) probeOnce(probeCtx context.Context, s *editProbeState, oracle editProbeOracle, stream int) error {
	purpose := "oracle:" + oracle.name
	foldable := r.repeatFoldable(s, oracle)
	sent := time.Now()
	pending := s.noteProbeStart()
	callCtx := probeCtx
	var held *editProbeHeldRows
	if foldable {
		var err error
		if held, err = s.repeatHold(purpose); err != nil {
			return err
		}
		if held != nil {
			callCtx = context.WithValue(probeCtx, editProbeHeldRowsKey{}, held)
		}
	}
	var data json.RawMessage
	var identity wireCallIdentity
	var err error
	if r.stepProbeMode(s.step) == "cli" {
		data, identity, err = r.performCLI(callCtx, s, oracle.call, purpose, stream)
	} else {
		data, identity, err = r.perform(callCtx, s, s.client, oracle.call, purpose, "probe", stream)
	}
	row, observeErr := r.observeProbeRow(s, oracle, sent, data, identity, err, pending)
	if observeErr != nil || row == nil {
		return observeErr
	}
	if foldable {
		return s.settleRepeat(held, purpose, data, err, row)
	}
	return s.emit(row)
}

func (s *editProbeState) stopProbes() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.probes.Wait()
}
func (r *editProbeRuntime) beginEdit(ctx context.Context, step editProbeStep) (*editProbeState, context.Context, context.CancelFunc, time.Time) {
	s := r.states[step.Ordinal]
	started := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, r.options.Deadline)
	s.mu.Lock()
	s.started = started
	ns := started.Sub(r.origin).Nanoseconds()
	late := ns - step.DueNS
	s.record.StartedNS = &ns
	s.record.StartLatenessNS = &late
	s.record.Outcome = "in_flight"
	if r.plan.GateModes {
		initial := r.original
		if len(r.p.Repos) > 1 {
			initial = nil
			if repo, err := r.repoFor(step); err == nil {
				initial = r.originals[repo.Path]
			}
		}
		if initial != nil {
			lines := bytes.Count(initial, []byte{'\n'})
			if len(initial) > 0 && initial[len(initial)-1] != '\n' {
				lines++
			}
			s.record.AdmittedTargetLines = &lines
		}
	}
	if s.record.ActivatedNS == nil {
		s.record.Errors = append(s.record.Errors, "missing pre-edit activation")
	}
	s.mu.Unlock()
	return s, callCtx, cancel, started
}

// A sent edit is pending for read classification until its receipt is first
// observed terminal, or until its loop ends without that (a failed edit, or a
// native write, which has no receipt).
func (r *editProbeRuntime) markPending(s *editProbeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pending {
		s.pending = true
		r.pendingEdits.Add(1)
	}
}

func (r *editProbeRuntime) settlePending(s *editProbeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.settlePendingLocked(s)
}

// The caller holds s.mu.
func (r *editProbeRuntime) settlePendingLocked(s *editProbeState) {
	if s.pending {
		s.pending = false
		r.pendingEdits.Add(-1)
	}
}

// Each edit and its own immediate readbacks use the ordinal's fixed editor;
// probes and receipt status stay on that edit's separate prober session.
func (r *editProbeRuntime) editorFor(step editProbeStep) *socketClient {
	return r.editors[step.Editor]
}

// The run-level receipt after the workload goes through editor 0, which a
// restart cell reopened on the restarted daemon: the scenario's first session
// may belong to the killed one.
func editProbeReceiptClient(phase *Phase, clients []*socketClient) *socketClient {
	if phase.editProbeRuntime != nil {
		return phase.editProbeRuntime.editors[0]
	}
	return clients[0]
}

func (r *editProbeRuntime) doEdit(ctx context.Context, step editProbeStep) {
	release, admitted := r.waitSearchReadbackTurn(ctx, step)
	if !admitted {
		return
	}
	defer release() // Error/cancellation before the fourth witness still drains.
	if step.Sender != "" {
		r.doNativeWrite(ctx, step)
		return
	}
	if r.plan.Sender == editProbeRestart {
		r.doRestartEdit(ctx, step)
		return
	}
	s, callCtx, cancel, started := r.beginEdit(ctx, step)
	r.markPending(s)
	defer r.settlePending(s)
	defer s.signalAck()
	defer s.stopProbes()
	defer cancel()
	ack, identity, err := r.perform(callCtx, s, r.editorFor(step), step.Request, "edit", "workload", 0)
	r.finishEditAfterACK(ctx, callCtx, s, step, started, ack, identity, err)
}

// The paired dispatcher can start this owned continuation on this build's own
// ACK, without a barrier on its partner. Standalone retains the same order.
func (r *editProbeRuntime) finishEditAfterACK(ctx, callCtx context.Context, s *editProbeState, step editProbeStep, started time.Time, ack json.RawMessage, identity wireCallIdentity, err error) {
	if step.ExpectedRefusal {
		r.finishRefusal(ctx, callCtx, s, step, started, ack, identity, err)
		return
	}
	if err != nil {
		s.mu.Lock()
		switch code := editProbeDeclinedResend(err); {
		case ctx.Err() != nil:
			s.record.Outcome = "phase_censored"
		case code != "":
			// The product refused the edit and no re-send could be answered
			// in time: the record ends on that refusal at its deadline.
			s.record.Outcome, s.record.DeadlineReason = "product_deadline", code
		default:
			s.record.Outcome = "edit_error"
		}
		s.record.Errors = append(s.record.Errors, err.Error())
		s.mu.Unlock()
		return
	}
	body, err := decodeEditProbeOutput(ack, editProbeRequestOutput(step.Request), r.plan.Tool)
	if err != nil {
		s.mu.Lock()
		s.record.Outcome = "invalid_ack"
		s.record.Errors = append(s.record.Errors, err.Error())
		s.mu.Unlock()
		return
	}
	if r.plan.GateModes || r.plan.OwnACKReadbackOnly {
		s.mu.Lock()
		if exact, ok := body["readback_exact"].(bool); ok {
			s.record.ACKReadbackExact = &exact
		}
		s.record.ACKStatus, _ = body["status"].(string)
		s.record.ACKDiskStatus, _ = body["disk_status"].(string)
		s.record.ACKMutationID, _ = body["mutation_id"].(string)
		s.record.ACKCommitSeq, _ = strconvEditProbeUint(body["commit_seq"])
		s.record.ACKContentSHA256, _ = body["content_sha256"].(string)
		if r.plan.ConsumerProbes {
			acknowledged := s.record
			acknowledged.Receipt, _ = body["mutation_receipt"].(string)
			own := editConsumerOwnedACK(step, acknowledged, body)
			s.record.ConsumerOwnACK = &own
		}
		s.mu.Unlock()
	}
	receipt, _ := body["mutation_receipt"].(string)
	if r.plan.OwnACKReadbackOnly && (body["ack_mode"] != "local" || body["mutation_id"] != step.MutationID || receipt == "" || identity.Finished.IsZero()) {
		s.mu.Lock()
		s.record.Outcome = "invalid_ack"
		s.record.Errors = append(s.record.Errors, "local ACK identity or response endpoint unavailable")
		s.mu.Unlock()
		return
	}
	var move *editProbeMoveReferences
	var batch *editProbeBatchReferences
	var batchOffered []byte
	var batchSet *editProbeBatchSetReferences
	var batchIntents []editProbeBatchIntentMember
	if r.plan.Tool == "edit.batch" {
		changes, _ := step.Request.Arguments["changes"].([]any)
		if len(changes) > 1 {
			transaction, intents, requestErr := editProbeBatchSetIntent(step.Request, r.p.Repos[0].Path, r.p.Repos[0].Prefix)
			if requestErr == nil {
				refs, ackErr := decodeEditProbeBatchSetAcknowledgement(body, transaction, intents, strconv.FormatInt(identity.ID, 10))
				requestErr = ackErr
				if ackErr == nil {
					refs.OriginalNoRequireFresh = originalBatchNoRequireFresh(step.Request)
					batchSet = &refs
					batchIntents = intents
				}
			}
			if requestErr != nil {
				s.mu.Lock()
				s.record.Outcome = "invalid_ack"
				s.record.Errors = append(s.record.Errors, requestErr.Error())
				s.mu.Unlock()
				return
			}
		} else {
			transaction, offered, requestErr := editProbeBatchIntent(step.Request)
			if requestErr == nil {
				refs, ackErr := decodeEditProbeBatchAcknowledgement(body, transaction, r.p.Repos[0].File, filepath.ToSlash(filepath.Join(r.p.Repos[0].Prefix, r.plan.File)), offered)
				requestErr = ackErr
				if ackErr == nil {
					refs.OriginalNoRequireFresh = originalBatchNoRequireFresh(step.Request)
					batch = &refs
					batchOffered = offered
				}
			}
			if requestErr != nil {
				s.mu.Lock()
				s.record.Outcome = "invalid_ack"
				s.record.Errors = append(s.record.Errors, requestErr.Error())
				s.mu.Unlock()
				return
			}
		}
	}

	if step.Relocated {
		refs, moveErr := decodeEditProbeMoveAcknowledgement(body, r.p.Repos[0].Prefix+"/"+step.BeforeSymbol, r.p.Repos[0].Prefix+"/"+step.TargetSymbol, r.movePaths())
		if moveErr != nil {
			s.mu.Lock()
			s.record.Outcome = "invalid_ack"
			s.record.Errors = append(s.record.Errors, moveErr.Error())
			s.mu.Unlock()
			return
		}
		move = &refs
	}
	s.mu.Lock()
	if r.plan.SearchReadbackAcceptance {
		// Retain only this response's owned metadata; do not encode, hash or
		// perform another read before the first semantic search witness.
		s.record.SearchACK = make(map[string]any, 5)
		for _, key := range []string{"ack_mode", "content_sha256", "readback_exact", "file_view", "graph_status_hint"} {
			if value, present := body[key]; present {
				s.record.SearchACK[key] = value
			}
		}
	}
	s.record.Receipt = receipt
	if batchSet != nil {
		s.record.BatchSet = batchSet
		s.record.Receipt = ""
		s.record.MutationID = ""
	}
	if batch != nil {
		s.record.Batch = batch
		if batch.TransactionError != "" {
			s.record.Errors = append(s.record.Errors, batch.TransactionError)
		}
		s.record.Receipt = ""
		s.record.MutationID = ""
	}
	if move != nil {
		s.record.Move = move
		s.record.Receipt, s.record.MutationID = "", ""
		s.record.Accounting = editProbeAccounting{State: "not_applicable_direct_move"}
		s.record.PhasesMS = editProbePhases(nil, "relocation reports per-file move accounting, not one receipt's phases_ms")
		s.record.Derived = unavailable("ms", "relocation reports per-file move accounting, not one receipt's timeline")
	}
	if receipt == "" && batch == nil && batchSet == nil && move == nil {
		s.record.Errors = append(s.record.Errors, "ACK mutation receipt unavailable")
	} else if !identity.Finished.IsZero() {
		s.record.Ack = measured(float64(identity.Finished.Sub(started))/float64(time.Millisecond), "ms")
		s.acknowledged = identity.Finished
	}
	s.mu.Unlock()
	s.signalAck()
	readbackKinds := []string{"file", "source"}
	if r.plan.SearchReadbackAcceptance {
		readbackKinds = []string{"search_visible", "text", "old_search_absent", "old_text_absent"}
	} else if r.plan.GateModes {
		readbackKinds = []string{"source", "file", "summary", "search_visible", "text"}
	}
	if !r.plan.SearchReadbackAcceptance && step.BeforeSymbol != "" && !step.Deleted && step.TargetSymbol == "" {
		readbackKinds = append(readbackKinds, "old_source_absent")
	}
	if step.Relocated {
		readbackKinds = append(readbackKinds, "old_source_absent", "source_file_after_move")
	}
	readbackEnd, readbacksCorrect := r.immediateReadbacks(callCtx, s, step, readbackKinds, nil, body)
	// The agent has its edit back once every required immediate readback kind
	// has answered exactly and correctly on its own session: a pending kind
	// counts at its first exact correct reply.
	s.mu.Lock()
	s.record.Readback = unavailable("ms", "immediate readback missing or incorrect")
	if readbacksCorrect {
		s.record.Readback = measured(float64(readbackEnd.Sub(started))/float64(time.Millisecond), "ms")
	}
	if s.pairedTransaction != nil {
		s.pairedTransaction.finish(ctx, callCtx, readbackEnd, readbacksCorrect && len(s.record.Errors) == 0)
	}
	if r.plan.SearchReadbackAcceptance || r.plan.OwnACKReadbackOnly {
		// These profiles end the transaction after the required immediate readbacks.
		// Background visibility and phase observations belong to the ordinary mode.
		if r.plan.SearchReadbackAcceptance && !searchReadbackObjectACK(s.record.SearchACK) {
			s.record.Errors = append(s.record.Errors, "exact local search ACK unavailable")
		}
		if ctx.Err() != nil {
			s.record.Outcome = "phase_censored"
		} else if callCtx.Err() != nil {
			s.record.Outcome = "product_deadline"
			s.record.DeadlineReason = editProbeDeadlineReadbacks
		} else if readbacksCorrect && len(s.record.Errors) == 0 {
			s.record.Outcome = "complete"
		} else {
			s.record.Outcome = "diagnostic_failure"
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	var wait *editProbeReceiptWait // only the ordinary receipt loop attributes its deadline
	if move != nil {
		r.collectMoveEvidence(callCtx, s, *move, identity.ID)
	} else if batchSet != nil {
		r.collectBatchSetEvidence(callCtx, s, *batchSet, batchIntents)
	} else if batch != nil {
		r.collectBatchEvidence(callCtx, s, *batch, batchOffered)
	} else {
		options := map[string]any{"mutation_id": step.MutationID}
		if receipt != "" {
			options = map[string]any{"receipt": receipt}
		}
		statusReq := request{Tool: "change", Operation: "receipt", Arguments: map[string]any{"operation": "receipt", "options": options}}
		wait = &editProbeReceiptWait{entered: callCtx.Err() == nil}
		var settle editProbeAccountingSettle
		for callCtx.Err() == nil {
			raw, statusIdentity, statusErr := r.perform(callCtx, s, s.client, statusReq, "status", "probe", 200)
			s.mu.Lock()
			s.record.supersededStatus = nil // Only the latest status call may supply evidence.
			s.record.coalescedStatus = nil
			s.record.functionalUnavailableStatus = nil
			s.mu.Unlock()
			if errors.Is(statusErr, errEditProbeEvidenceIncomplete) {
				break
			}
			if statusErr == nil {
				if status, decodeErr := decodeEditProbeResult(raw); decodeErr == nil {
					if expected := s.record.CheckoutID; expected != "" && status["checkout_id"] != expected {
						s.mu.Lock()
						s.record.Errors = append(s.record.Errors, "status checkout identity does not match the admitted linked view")
						s.mu.Unlock()
						break // Foreign terminal/accounting fields cannot settle this edit.
					}
					if status["mutation_id"] != step.MutationID {
						s.mu.Lock()
						s.record.Errors = append(s.record.Errors, "status mutation identity mismatch")
						s.mu.Unlock()
						break
					}
					countedNoWait := editProbeCountedNoWait(body, status, r.plan.Tool, step.MutationID, s.record.CheckoutID)
					accounting := r.accountingForStatus(callCtx, status, receipt, r.plan.Tool, countedNoWait)
					s.mu.Lock()
					s.record.Accounting = accounting
					s.record.supersededStatus = supersededStatus(status, raw, statusIdentity.ID)
					s.record.coalescedStatus = coalescedFunctionalStatus(status, raw, statusIdentity.ID, accounting)
					s.record.functionalUnavailableStatus = functionalUnavailableStatus(status, raw, statusIdentity.ID, accounting)
					s.record.PhasesMS = editProbePhases(status, "status exposes no phases_ms")
					if r.plan.sixRepoTopology() {
						s.record.patchWaits = readEditProbePatchWaits(status, step.Route, step.MutationID, receipt)
					}
					s.record.Derived = editProbeDerived(status)
					s.record.MutationTiers = editProbeStatusTiers(status)
					if s.record.MutationTiers != nil && s.record.MutationTiers.State == "invalid" {
						s.record.Errors = append(s.record.Errors, "invalid live tier observation: "+s.record.MutationTiers.Reason)
					}
					// Each status replaces the daemon tier latency, so the record keeps the last one observed.
					s.record.TierAfterCommit, s.record.tierAfterCommitErr = editProbeStatusTierAfterCommit(status)
					s.record.GraphTerminal = status["graph_status_terminal"] == true
					if s.record.GraphTerminal {
						r.settlePendingLocked(s)
						s.noteGraphTerminalLocked(statusIdentity.Finished)
					}
					all, probesFinished := editProbeVisibility(s.record.FirstCorrect)
					terminal := s.record.GraphTerminal
					qualifiedCandidate := s.record.coalescedStatus != nil || s.record.functionalUnavailableStatus != nil
					qualifiedTiers := s.record.MutationTiers
					consumersDone := editConsumersFinished(s.record.Consumers)
					if terminal && status["graph_status"] != "fresh" {
						s.record.Errors = append(s.record.Errors, "terminal graph status is not fresh")
					}
					s.mu.Unlock()
					if terminal && status["graph_status"] != "fresh" {
						break
					}
					coverage := consumersDone && r.gateModeComplete(step)
					*wait = editProbeReceiptWait{entered: true, observed: true, terminal: terminal, allCorrect: all, coverage: coverage, qualified: qualifiedCandidate, freshTiers: coalescedFreshTiers(qualifiedTiers)}
					if coverage && editProbeFinishedWithQualification(terminal, probesFinished, r.requireAccounting, accounting, qualifiedCandidate, qualifiedTiers) {
						break
					}
					// A deadline now would be attributed to accounting alone.
					if settle.unsettled(editProbeDeadlineReason(*wait) == editProbeDeadlineAccounting, accounting) {
						s.mu.Lock()
						s.record.Accounting.Reasons = append(slices.Clip(s.record.Accounting.Reasons), editProbeAccountingUnsettledReason)
						s.mu.Unlock()
						break
					}
				}
			}
			if waitContext(callCtx, editProbePeriod) != nil {
				break
			}
		}
	}
	gateComplete := r.gateModeComplete(step)
	s.mu.Lock()
	if !gateComplete {
		s.record.Errors = append(s.record.Errors, "assigned post-ACK gate coverage unavailable")
	}
	if s.record.tierAfterCommitErr != nil {
		// The last status the loop decoded, which is not the final poll when
		// that poll failed to decode or the call itself failed.
		s.record.Errors = append(s.record.Errors, "last decoded receipt status: "+s.record.tierAfterCommitErr.Error())
	}
	if s.firstProbeWrite.IsZero() || s.editWrite.IsZero() || !s.firstProbeWrite.Before(s.editWrite) {
		s.record.Errors = append(s.record.Errors, "no actual prober wire start before edit wire")
	}
	for name, value := range s.record.FirstCorrect {
		if value.Value == nil {
			s.record.Errors = append(s.record.Errors, "first-correct oracle unavailable: "+name)
		}
	}
	if !s.record.GraphTerminal && (move == nil || r.requireAccounting || !movePublicFactsComplete(s.record)) {
		s.record.Errors = append(s.record.Errors, "graph receipt terminal unavailable")
	}
	if r.requireAccounting && move != nil && (s.record.MoveAccounting == nil || !editProbeMoveAccountingComplete(*s.record.MoveAccounting)) {
		s.record.Errors = append(s.record.Errors, "move shared A/per-file write/direct accounting unavailable")
	}
	if message, failed := editProbeAccountingRecordError(s.record.Accounting); r.requireAccounting && move == nil && failed {
		s.record.Errors = append(s.record.Errors, message)
	}
	if s.record.StaleClaimedFresh {
		s.record.Errors = append(s.record.Errors, "stale answer explicitly claimed fresh after acknowledgement")
	}
	if ctx.Err() != nil {
		s.record.Outcome = "phase_censored"
	} else if callCtx.Err() != nil {
		s.record.Outcome = "product_deadline"
		if wait != nil {
			s.record.DeadlineReason = editProbeDeadlineReason(*wait)
		}
	} else if len(s.record.Errors) == 0 {
		s.record.Outcome = "complete"
	} else {
		s.record.Outcome = "diagnostic_failure"
	}
	s.mu.Unlock()
}

func editProbeReadbackRequest(file string, step editProbeStep, kind string) request {
	target := map[string]any{"file": file}
	if kind == "file" && step.Relocated {
		target["file"] = step.DestinationFile
	}
	if kind == "source" {
		symbol := file + "::" + step.Marker
		if step.TargetSymbol != "" {
			symbol = step.TargetSymbol
		}
		target = map[string]any{"symbol": symbol}
	}
	return request{Tool: "read", Operation: kind, Arguments: map[string]any{"operation": kind, "target": target}}
}

// Immediate same editing session, with no sleep/receipt/freshness barrier.
// Observation-only kinds are recorded but neither gate the readback time nor
// fail the record. ack is the edit's decoded ACK, or nil where no ACK can
// document a pending linked publication; only an ACK that does lets a graph
// readback answered by the labelled fallback for the checkout's own view be
// pending and re-read until exact (editProbeReadbackIsPending).
func (r *editProbeRuntime) immediateReadbacks(callCtx context.Context, s *editProbeState, step editProbeStep, readbackKinds []string, observeOnly map[string]bool, ack map[string]any) (time.Time, bool) {
	repo, err := r.repoFor(step)
	if err != nil {
		s.mu.Lock()
		s.record.Errors = append(s.record.Errors, err.Error())
		s.mu.Unlock()
		return time.Time{}, false
	}
	readbackEnd, readbacksCorrect := time.Time{}, true
	file := repo.Corpus.File
	if step.File != "" {
		file = step.File
	}
	s.mu.Lock()
	checkoutID, started := s.record.CheckoutID, s.started
	s.mu.Unlock()
	pendingACK := editProbeLinkedPendingACK(ack, step.MutationID, checkoutID)
	sinceEdit := func(at time.Time) Metric {
		if at.IsZero() || started.IsZero() || at.Before(started) {
			return unavailable("ms", "reply endpoint unavailable")
		}
		return measured(float64(at.Sub(started))/float64(time.Millisecond), "ms")
	}
	for index, kind := range readbackKinds {
		req := editProbeReadbackRequest(file, step, kind)
		if kind == "search_visible" || kind == "text" {
			operation := "symbols"
			if kind == "text" {
				operation = "text"
			}
			req = request{Tool: "search", Operation: operation, Arguments: map[string]any{"operation": operation, "query": step.Marker}}
		}
		if kind == "source" && step.TargetSymbol != "" {
			req.Arguments["options"] = map[string]any{"context_lines": 0}
		}
		if kind == "old_source_absent" || kind == "source" && step.Deleted {
			req.Operation = "source"
			req.ExpectedAbsentSymbol = step.BeforeSymbol
			req.Arguments = map[string]any{"operation": "source", "target": map[string]any{"symbol": step.BeforeSymbol}}
		}
		if kind == "source_file_after_move" {
			req.Operation = "file"
			req.Arguments["operation"] = "file"
		}
		searchWitness := r.plan.SearchReadbackAcceptance && (kind == "search_visible" || kind == "text" || kind == "old_search_absent" || kind == "old_text_absent")
		if searchWitness {
			req = searchReadbackRequest(kind, repo, step)
		}
		req = editProbeWithOutput(req, r.plan.Mode)
		read := func() (editProbeReadback, time.Time, wireCallIdentity, error) {
			begin := time.Now()
			raw, identity, readErr := r.perform(callCtx, s, r.editorFor(step), req, "readback:"+kind, "readback", 100+index)
			payload, decodeErr := decodeEditProbeOutput(raw, editProbeRequestOutput(req), req.name())
			back := editProbeReadback{Kind: kind, Latency: unavailable("ms", "response endpoint unavailable"), Correct: readErr == nil && decodeErr == nil && editProbeCorrect(kind, payload, repo.Corpus, step, r.calleeFor(repo))}
			if searchWitness {
				back.ExpectedLine = step.ExpectedSearchLine
				back.ExpectedPath = repo.Prefix + "/" + repo.Corpus.File
				back.ExpectedID = back.ExpectedPath + "::" + step.Marker
				back.Correct = readErr == nil && decodeErr == nil && exactSearchReadback(kind, payload, repo, step, r.calleeFor(repo))
				var refused *rpcError
				if errors.As(readErr, &refused) {
					back.Refusal = refused.Message
				}
			}
			if !identity.Finished.IsZero() {
				back.Latency = measured(float64(identity.Finished.Sub(begin))/float64(time.Millisecond), "ms")
			}
			back.Disposition = editProbeReadbackDispositionOf(kind, raw, payload, readErr, decodeErr)
			back.sent, back.received = identity.WriteStarted, identity.Finished
			if back.sent.IsZero() && !back.received.IsZero() {
				back.sent = begin
			}
			absence, exactRefusal := readErr.(*editProbeExpectedAbsence)
			if req.ExpectedAbsentSymbol != "" && exactRefusal && absence.symbol == repo.Prefix+"/"+req.ExpectedAbsentSymbol {
				back.Correct = true
				back.ExpectedOutcome = "symbol_absent"
				back.Refusal = absence.message
			} else {
				if readErr != nil {
					back.Error = readErr.Error()
				} else if decodeErr != nil {
					back.Error = decodeErr.Error()
				}
			}
			back.ObservationOnly = observeOnly[kind]
			return back, begin, identity, readErr
		}
		back, begin, identity, readErr := read()
		back.Pending = editProbeReadbackIsPending(back, checkoutID, pendingACK)
		if back.Pending {
			back.PendingReason = back.Disposition.FallbackReason
		}
		if s.pairedTransaction != nil {
			s.pairedTransaction.observeRead(req, begin, identity, back, readErr, callCtx.Err())
		}
		s.mu.Lock()
		if r.plan.GateModes && index == 0 {
			metric := unavailable("ms", "first same-editor symbol-source readback endpoint missing or incorrect")
			if back.Correct && !identity.Finished.IsZero() && !s.started.IsZero() && !identity.Finished.Before(s.started) {
				metric = measured(float64(identity.Finished.Sub(s.started))/float64(time.Millisecond), "ms")
			}
			s.record.GateReadback = &metric
		}
		s.record.Readbacks = append(s.record.Readbacks, back)
		if !back.Correct && !back.ObservationOnly && !back.Pending {
			s.record.Errors = append(s.record.Errors, "immediate "+kind+" readback incorrect")
		}
		s.mu.Unlock()
		if back.ObservationOnly {
			continue
		}
		correct, finished := back.Correct && !identity.Finished.IsZero(), identity.Finished
		if back.Pending {
			correct, finished = r.rereadPendingReadback(callCtx, s, kind, back, identity.Finished, checkoutID, sinceEdit, read)
		}
		readbacksCorrect = readbacksCorrect && correct
		if finished.After(readbackEnd) {
			readbackEnd = finished
		}
		if r.plan.SearchReadbackAcceptance && index == 3 && kind == "old_text_absent" {
			r.releaseSearchReadbackTurn(step)
		}
	}
	return readbackEnd, readbacksCorrect
}

// rereadPendingReadback re-issues a pending kind's identical request on the
// same editor session every editProbePeriod until the rider is exact for the
// checkout's own view, the reply leaves the pending contract, or the edit's
// deadline expires. Only the exact reply is scored and recorded as a second
// row; identical pending replies are counted, and every call keeps its own
// spool rows. It reports whether the exact reply was correct and its finish.
func (r *editProbeRuntime) rereadPendingReadback(callCtx context.Context, s *editProbeState, kind string, first editProbeReadback, firstFinished time.Time, checkoutID string, sinceEdit func(time.Time) Metric, read func() (editProbeReadback, time.Time, wireCallIdentity, error)) (bool, time.Time) {
	pending := &editProbeReadbackPending{PendingReason: first.PendingReason, FirstPending: sinceEdit(firstFinished), FirstExact: unavailable("ms", "no exact answer before the edit's deadline")}
	s.mu.Lock()
	if s.record.ReadbackPending == nil {
		s.record.ReadbackPending = make(map[string]*editProbeReadbackPending)
	}
	s.record.ReadbackPending[kind] = pending
	s.mu.Unlock()
	for waitContext(callCtx, editProbePeriod) == nil {
		back, _, identity, readErr := read()
		if readErr != nil && callCtx.Err() != nil {
			break // The deadline ended the re-read: the readback stays outstanding.
		}
		s.mu.Lock()
		pending.Rereads++
		switch {
		case editProbeRiderPending(back.Disposition, checkoutID):
			s.mu.Unlock()
			continue
		case editProbeRiderExact(back.Disposition, checkoutID):
			correct := back.Correct && !identity.Finished.IsZero()
			back.Reread = true
			pending.FirstExact, pending.FirstExactCorrect = sinceEdit(identity.Finished), &correct
			s.record.Readbacks = append(s.record.Readbacks, back)
			if !correct {
				s.record.Errors = append(s.record.Errors, kind+" readback incorrect after view published")
			}
			s.mu.Unlock()
			return correct, identity.Finished
		default:
			back.Reread = true
			s.record.Readbacks = append(s.record.Readbacks, back)
			s.record.Errors = append(s.record.Errors, kind+" readback left the pending contract: "+editProbeRiderDeparture(back))
			s.mu.Unlock()
			return false, identity.Finished
		}
	}
	return false, time.Time{}
}

func (r *editProbeRuntime) run(ctx context.Context) error {
	budget, err := r.plan.budget(r.options.Deadline, 1)
	if err != nil {
		return err
	}
	captureReceipt(ctx, r.p, r.editors[0], r.phase)
	before, statsErr := r.stats(ctx)
	r.phase.EditProbe.StatsBefore = before
	if statsErr != nil {
		return statsErr
	}
	r.phase.EditProbe.ProjectionBefore = r.projectionBookend(ctx)
	// Pure readers start with the phase; the offered edits keep their own
	// schedule relative to an origin after the no-edit window.
	r.phase.Started = time.Now()
	r.origin = r.phase.Started.Add(time.Duration(r.plan.NoEditWindow))
	measuredCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	readCtx, stopReads := context.WithCancel(measuredCtx)
	var readers sync.WaitGroup
	r.startReaders(readCtx, &readers)
	err = runEditProbeArrivals(measuredCtx, r.plan, r.origin, r.activate, r.doEdit, waitContext)
	stopReads()
	readers.Wait()
	if r.plan.SearchReadbackAcceptance {
		r.collectSearchAcceptanceDiagnostics(measuredCtx)
	}
	finished := r.finish()
	after, statsErr := r.stats(measuredCtx)
	r.phase.EditProbe.StatsAfter = after
	r.phase.EditProbe.ProjectionAfter = r.projectionBookend(ctx)
	return errors.Join(err, finished, statsErr)
}

func (r *editProbeRuntime) finish() error {
	var failures []error
	if r.finalized {
		return nil
	}
	r.finalized = true
	for _, s := range r.states {
		s.stopProbes()
		_ = s.flushRepeats() // A failed write is recorded as the spool's error.
		s.finishRaw()
	}
	r.phase.EditProbe.SharedOwners = r.finishSharedOwners()
	r.attributeConcurrentCommits()
	r.phase.EditProbe.Records = nil
	guards := r.supersededGuards()
	for _, s := range r.states {
		s.stopProbes()
		s.finishRaw()
		s.mu.Lock()
		s.pairedContext = nil
		if s.record.Outcome == "not_started" {
			s.record.Outcome = "phase_censored"
			s.record.Errors = append(s.record.Errors, "planned edit never dispatched")
		}
		if s.record.Outcome == "complete" && len(s.record.Errors) != 0 {
			// A coupled partner can lose evidence after this continuation's
			// own result completed, but before all paired probes are joined.
			s.record.Outcome = "diagnostic_failure"
		}
		record := s.record
		s.mu.Unlock()
		markExactClaimedIncorrect(&record)
		invalidateSharedAccounting(&record, r.phase.EditProbe.SharedOwners, r.requireAccounting)
		record.groupTimes()
		record.EvidenceFoldedCalls = s.foldedRepeats()
		s.sinkMu.Lock()
		sinkErr := s.sinkErr
		record.EvidenceWriteMS = float64(s.writeNS) / 1e6
		record.EvidenceEncodeMS = float64(s.encodeNS) / 1e6
		record.EvidenceBytes, record.EvidenceLimit = s.rawBytes, s.rawCap()
		if s.losslessEvidence {
			record.EvidenceCodec = editProbeLosslessCodec
			record.EvidenceLogicalBytes = s.rawLogicalBytes
		}
		s.sinkMu.Unlock()
		if sinkErr != nil {
			record.Outcome = "harness_evidence_incomplete"
			record.Errors = append(record.Errors, sinkErr.Error())
		}
		classified := false
		if candidate := record.supersededStatus; candidate != nil && guards[candidate.Key] != nil {
			proof := &receiptproof.Superseded{Status: *candidate, Guard: *guards[candidate.Key]}
			classified = classifySupersededRecord(&record, r.phase.EditProbe.PhysicalWriteScope, proof)
		}
		if !classified {
			classified = classifyCoalescedFunctionalRecord(&record, r.phase.EditProbe.PhysicalWriteScope)
		}
		if !classified {
			classified = classifyFunctionalUnavailableRecord(&record, r.phase.EditProbe.PhysicalWriteScope)
		}
		r.phase.EditProbe.Records = append(r.phase.EditProbe.Records, record)
		if editConsumersFailure(record.Consumers) {
			failures = append(failures, fmt.Errorf("edit %d: relation consumer observations incomplete, unsupported or incorrect", record.Ordinal))
		}
		if record.Outcome != "complete" && !classified || len(record.Errors) > 0 {
			failures = append(failures, fmt.Errorf("edit %d: %s (%s)", record.Ordinal, record.Outcome, strings.Join(record.Errors, "; ")))
		}
	}
	for _, step := range r.plan.Steps[len(r.states):] {
		record := newEditProbeRecord(r.p.Repos[0].Corpus, step)
		r.phase.EditProbe.Records = append(r.phase.EditProbe.Records, record)
		failures = append(failures, fmt.Errorf("edit %d: setup never completed", step.Ordinal))
	}
	finishEditProbeMetrics(r.phase)
	r.phase.EditProbe.Summary = summarizeEditProbe(r.phase.EditProbe.Records, r.plan.Seed)
	r.phase.EditProbe.SummaryByCheckoutRole = summarizeEditProbeByCheckoutRole(r.plan, r.phase.EditProbe.Records, r.plan.Seed)
	r.phase.EditProbe.ConsumerOwnership = summarizeEditConsumerOwnership(r.plan, max(1, len(r.editors)), r.phase.EditProbe.Records)
	if r.plan.sixRepoTopology() {
		appendEditProbeTopologyWaits(r.phase, r.plan.Seed)
	}
	r.phase.EditProbe.SearchReadbacks = summarizeSearchReadbacks(r.plan, r.phase.EditProbe.Records)
	r.phase.EditProbe.SessionRedials = r.finishSessionRedials()
	if r.phase.EditProbe.SearchReadbacks != nil && !r.phase.EditProbe.SearchReadbacks.Pass {
		failures = append(failures, errors.New("immediate search readback acceptance incomplete or incorrect"))
	}
	r.mu.Lock()
	r.phase.EditProbe.Reads = summarizeEditProbeReads(r.reads, r.plan.Seed)
	selected := r.plan.Mode
	if r.plan.GateModes {
		selected = "gate"
	}
	r.phase.EditProbe.OutputModes = editProbeOutputCoverage(selected, r.modeCounts)
	r.mu.Unlock()
	return errors.Join(failures...)
}

// The typed offered records retain failed/missing/censored ACKs. They must not
// be converted to the legacy scalar WriteMS zero or a never-visible success.
func finishEditProbeMetrics(phase *Phase) {
	var ack, visible []float64
	phase.NeverSeen, phase.Censored = 0, 0
	for _, record := range phase.EditProbe.Records {
		if record.Ack.Value != nil {
			ack = append(ack, *record.Ack.Value)
		}
		if value := record.FirstCorrect["search_visible"].Value; value != nil {
			visible = append(visible, *value)
		}
		if record.Outcome == "phase_censored" {
			phase.Censored++
		}
		if record.Outcome == "product_deadline" && record.Ack.Value != nil && record.FirstCorrect["search_visible"].Value == nil {
			phase.NeverSeen++
		}
	}
	phase.EditLatency, phase.Visibility = distribution(ack, "ms"), distribution(visible, "ms")
}

func (r *editProbeRuntime) close() error {
	var failures []error
	if !r.finalized {
		failures = append(failures, r.finish())
	}
	for _, s := range r.states {
		s.stopProbes()
		s.finishRaw()
		if s.sink != nil {
			failures = append(failures, s.sink.Close())
		}
	}
	for _, client := range r.restarted {
		failures = append(failures, client.Close())
	}
	return errors.Join(failures...)
}

func (r *editProbeRuntime) restore(ctx context.Context) error {
	if r.plan.OwnACKReadbackOnly {
		// Normal shutdown removes the fresh owned clone; no restore mutation is sent.
		r.phase.EditProbe.RestoreMS = unavailable("ms", "owned clone discarded after local ACK cell")
		r.phase.EditProbe.Restore = json.RawMessage(`{"status":"owned_clone_discard_on_stop","restored":false}`)
		return nil
	}
	if r.plan.SearchReadbackAcceptance && r.options.KeepState {
		r.phase.EditProbe.RestoreMS = unavailable("ms", "not restored: owned non-pristine search-acceptance clone retained")
		r.phase.EditProbe.Restore = json.RawMessage(`{"status":"preserved_owned_non_pristine_keep_state","restored":false,"fresh_seed_reuse_allowed":false}`)
		return nil
	}
	if len(r.plan.Steps) > 0 && r.plan.Steps[0].ExpectedRefusal {
		return r.confirmRefusalUnchanged()
	}
	if r.plan.Sender == editProbeCreateDelete {
		return r.restoreCreatedFiles(ctx)
	}
	// Do not race unknown/uncompleted source effects with a cleanup rewrite.
	// A receipt the workload left pending is read once more first.
	r.repollPendingReceipts(ctx)
	for _, record := range r.phase.EditProbe.Records {
		if record.BatchSet != nil {
			return errors.New("multi-file batch restore unsupported: complete original baselines are not retained")
		}
		if record.NativeWrite != nil || record.Restart != nil && record.Restart.DiskHasMarker {
			continue // A native write ended before its record did; a killed daemon's committed write is on disk.
		}
		if record.NotAdmitted != "" && record.Receipt == "" && record.Batch == nil && record.Move == nil {
			continue // The product refused this edit before admission; no file changed.
		}
		terminal := record.GraphTerminal || record.PostWorkloadReceipt.terminal()
		if (record.Receipt == "" && record.Batch == nil && record.BatchSet == nil && record.Move == nil) || (!terminal && (record.Move == nil || r.requireAccounting || !movePublicFactsComplete(record))) {
			return errors.New("restore batch unavailable while mutation outcome is unknown/pending")
		}
	}
	if len(r.p.Repos) > 1 {
		return r.restoreRoutes(ctx)
	}
	current, err := os.ReadFile(filepath.Join(r.p.Repos[0].Path, filepath.FromSlash(r.plan.File)))
	if err != nil {
		return err
	}
	unchanged := string(current) == string(r.original)
	var currentDestination []byte
	if r.plan.Tool == "refactor.move" {
		currentDestination, err = os.ReadFile(filepath.Join(r.p.Repos[0].Path, filepath.FromSlash(r.p.Repos[0].Corpus.EditDestination)))
		if err != nil {
			return err
		}
		unchanged = unchanged && string(currentDestination) == string(r.moveOriginal)
	}
	if unchanged {
		// The source bytes, and a move's destination bytes, already equal
		// their originals, as when every edit was refused before admission.
		// The product refuses a rewrite whose old and new bytes match, so
		// none is sent.
		r.phase.EditProbe.RestoreMS = unavailable("ms", "no restore write: bytes already equal the original")
		r.phase.EditProbe.Restore = json.RawMessage(`{"status":"unchanged","write_sent":false}`)
		return nil
	}
	// A terminal batch authorizes restoring only its retained owned after-image.
	// The public conditional transaction still checks these bytes again at write time.
	if r.plan.Tool == "edit.batch" {
		var last *editProbeBatchReferences
		for _, record := range r.phase.EditProbe.Records {
			if record.Batch != nil {
				last = record.Batch
			}
		}
		if last == nil || last.TransactionID == "" || last.Observation == "" || last.Acknowledgement == "" ||
			last.Path != filepath.Join(r.p.Repos[0].Path, filepath.FromSlash(r.plan.File)) ||
			last.RelativePath != r.p.Repos[0].Prefix+"/"+r.plan.File ||
			last.AfterSHA256 != fmt.Sprintf("%x", sha256.Sum256(current)) {
			return errors.New("batch restore refused: retained source identity or owned after-image differs")
		}
	}
	changes := []any{map[string]any{"op": "edit_file", "path": r.p.Repos[0].Prefix + "/" + r.plan.File, "old_string": string(current), "new_string": string(r.original)}}
	if r.plan.Tool == "refactor.move" {
		destination := r.p.Repos[0].Corpus.EditDestination
		changes = append(changes, map[string]any{"op": "edit_file", "path": r.p.Repos[0].Prefix + "/" + destination, "old_string": string(currentDestination), "new_string": string(r.moveOriginal)})
	}
	if err := r.restoreBatch(ctx, changes); err != nil {
		return err
	}
	restored, err := os.ReadFile(filepath.Join(r.p.Repos[0].Path, filepath.FromSlash(r.plan.File)))
	if err != nil {
		return err
	}
	if string(restored) != string(r.original) {
		return errors.New("timed public restore batch did not restore original bytes")
	}
	if r.plan.Tool == "refactor.move" {
		destination, readErr := os.ReadFile(filepath.Join(r.p.Repos[0].Path, filepath.FromSlash(r.p.Repos[0].Corpus.EditDestination)))
		if readErr != nil {
			return readErr
		}
		if string(destination) != string(r.moveOriginal) {
			return errors.New("timed public restore batch did not restore destination bytes")
		}
	}
	return nil
}

func (r *editProbeRuntime) stats(ctx context.Context) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := r.editors[0].call(ctx, "resources/read", map[string]any{"uri": "gortex://stats"})
	if err != nil {
		return data, err
	}
	return textPayload(data, "contents")
}
