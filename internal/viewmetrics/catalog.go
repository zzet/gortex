package viewmetrics

import "strings"

// The series catalog.
//
// Every series the view lifecycle can emit is declared here with the complete
// vocabulary of each of its labels. Adding a counter is a deliberate edit in
// this file and nowhere else, and a value that is not listed collapses to
// LabelOther — so the number of series this process can ever hold is a
// property of this file rather than of the workload.
//
// Nothing here may carry an identity. Checkout ids, generation ids, ref
// names, paths and view fingerprints are what the log lines at the same seams
// carry; a metric aggregates by family-count, state, slot and reason class.

// Series names. The prefix is the subsystem, the suffix is the unit: _total
// for a counter, _seconds for a duration, and a bare noun for a gauge.
const (
	GitSpawnTotal       = "gitcmd_spawn_total"
	GitWaitSeconds      = "gitcmd_wait_seconds"
	GitWaitBucketsTotal = "gitcmd_wait_buckets_total"

	// StoreReaderInUse is the current number of checked-out readers in a
	// physical SQLite pool.
	StoreReaderInUse = "store_reader_inuse"
	// StoreReaderWaitSeconds records the count and total time of SQLite
	// reader-pool capacity waits as sampled from database/sql.
	StoreReaderWaitSeconds = "store_reader_wait_seconds"

	// Dispatcher admission series have a fixed three-lane vocabulary. Queue
	// bucket counters are disjoint upper bounds in milliseconds, not cumulative.
	MCPDispatchInFlight                = "views_mcp_dispatch_in_flight"
	MCPDispatchQueueDepth              = "views_mcp_dispatch_queue_depth"
	MCPDispatchDraining                = "views_mcp_dispatch_draining"
	MCPDispatchCancelledHeld           = "views_mcp_dispatch_cancelled_held"
	MCPDispatchRefusalsTotal           = "views_mcp_dispatch_refusals_total"
	MCPDispatchReservedSlotsUsed       = "views_mcp_dispatch_reserved_slots_used"
	MCPDispatchReservedAdmissionsTotal = "views_mcp_dispatch_reserved_admissions_total"
	MCPDispatchQueueWaitBucketsTotal   = "views_mcp_dispatch_queue_wait_buckets_total"
	MCPDispatchQueueWaitSeconds        = "views_mcp_dispatch_queue_wait_seconds"

	// SearchRerankAnalysisSkippedBusyTotal counts searches that omitted all analysis
	// ranking signals because an optional read found the store writer busy.
	SearchRerankAnalysisSkippedBusyTotal = "views_search_rerank_analysis_skipped_busy_total"

	// FamilyInventorySeconds is how long enumerating one checkout family's
	// worktrees took, split by whether git answered.
	FamilyInventorySeconds = "views_family_inventory_seconds"
	// FamilyDiscoveryLagSeconds is the gap between observations of a known
	// checkout: how long a reconciliation pass found since the last one wrote
	// it. A first sighting records nothing here; see
	// CheckoutFirstSightingSeconds.
	FamilyDiscoveryLagSeconds = "views_family_discovery_lag_seconds"

	// First-request checkout discovery. One entry per checkout root proves a
	// new worktree, waits for an authorized request, and allocates its
	// identity.
	//
	// CheckoutObservationSeconds is how long one entry ran from its first
	// request to its outcome.
	CheckoutObservationSeconds = "views_checkout_observation_seconds"
	// CheckoutObservationRestartsTotal counts entries that ended on positive
	// invalidation and so must start over; retryable failures never count.
	CheckoutObservationRestartsTotal = "views_checkout_observation_restarts_total"
	// CheckoutObservationGitSpawnsTotal counts the Git processes entries
	// started; divided by CheckoutObservationJobsTotal it is the spawn cost
	// of one discovery.
	CheckoutObservationGitSpawnsTotal = "views_checkout_observation_git_spawns_total"
	// CheckoutObservationJobsTotal counts entries started.
	CheckoutObservationJobsTotal = "views_checkout_observation_jobs_total"
	// CheckoutObservationResumesTotal counts requests that joined an entry
	// still in progress: discovery work continued across requests.
	CheckoutObservationResumesTotal = "views_checkout_observation_resumes_total"
	// CheckoutFirstSightingSeconds is how long a new worktree waited, from the
	// first request in it, until its identity was allocated.
	CheckoutFirstSightingSeconds = "views_checkout_first_sighting_seconds"
	// Families is how many checkout families the last sweep reconciled.
	Families = "views_families"

	// CheckoutTransitionTotal counts lifecycle state changes, by the states
	// moved between and the evidence class that justified the move.
	CheckoutTransitionTotal = "views_checkout_transition_total"
	// AvailabilityClocks and RemovalClocks are how many checkouts currently
	// have each of the two grace clocks running. They are separate series
	// because the two clocks are separate axes: a checkout can be
	// unreachable for an hour without being any closer to being forgotten.
	AvailabilityClocks = "views_checkout_availability_clocks"
	RemovalClocks      = "views_checkout_removal_clocks"

	// CoordinatorCycleTotal counts reconcile cycles by what the cycle did.
	CoordinatorCycleTotal = "views_coordinator_cycle_total"
	// CheckoutRefreshWALTotal counts coalesced interactive refresh attempts, not tickets or writes.
	CheckoutRefreshWALTotal = "views_checkout_refresh_wal_total"
	// CheckoutByteHandoffTotal counts checkout coordinator cycles interrupted or
	// deferred by physical single-file byte mutations, and the turns a cycle got
	// between them.
	CheckoutByteHandoffTotal = "views_checkout_byte_handoff_total"
	// CoordinatorBuildSeconds is how long one slot's build took.
	CoordinatorBuildSeconds = "views_coordinator_build_seconds"
	// ViewBuildAdmissionTotal counts admissions by priority and terminal outcome.
	ViewBuildAdmissionTotal = "views_build_admission_total"
	// ViewBuildQueue is the number of callers waiting for the physical build lane.
	ViewBuildQueue = "views_build_queue"
	// ViewBuildWaitSeconds is how long a queued caller waited for admission or cancellation.
	ViewBuildWaitSeconds = "views_build_wait_seconds"
	// ViewBuildWaitBucketsTotal is ViewBuildWaitSeconds' histogram, by
	// priority: the status payload's build-wait p95 is read off it.
	ViewBuildWaitBucketsTotal = "views_build_wait_buckets_total"

	// MutationRouteWaitTotal counts source mutations that entered the wait
	// for a rebuilding worktree route, by how the wait ended. Its sum is the
	// number of edits that had to wait for their route at all.
	MutationRouteWaitTotal = "views_mutation_route_wait_total"
	// MutationRouteWaitSeconds is how long that wait lasted, and
	// MutationRouteWaitBucketsTotal its histogram.
	MutationRouteWaitSeconds      = "views_mutation_route_wait_seconds"
	MutationRouteWaitBucketsTotal = "views_mutation_route_wait_buckets_total"

	// ReplaceWindowFileLookupTotal counts the store reads a re-index makes to
	// learn which files its structural-replace window covers, by the site
	// that made one. A structural batch takes them from the prior view it
	// already loaded and makes none.
	ReplaceWindowFileLookupTotal = "views_replace_window_file_lookup_total"
	// FreshReadReplaceTotal counts require_fresh relation reads that met a
	// structural-replace window over a file their answer depends on: waited
	// for one to close, replayed an answer one voided, or refused after the
	// replay or the wait ran out.
	FreshReadReplaceTotal = "views_fresh_read_replace_total"

	// RepositoryLaneWaitSeconds is how long a blocking admission waited for a
	// repository's mutation lane, and RepositoryLaneHoldSeconds how long each
	// tenant then held it, both by lane class: the class the tenant was
	// admitted at, not its holder name. Their _buckets_total series are the
	// histograms the status payload reads each p95 off.
	RepositoryLaneWaitSeconds      = "views_repository_lane_wait_seconds"
	RepositoryLaneWaitBucketsTotal = "views_repository_lane_wait_buckets_total"
	RepositoryLaneHoldSeconds      = "views_repository_lane_hold_seconds"
	RepositoryLaneHoldBucketsTotal = "views_repository_lane_hold_buckets_total"
	// RepositoryLanePriorityTotal counts lane grants the priority rule
	// decided: bypass, an interactive waiter granted ahead of at least one
	// queued background waiter; aged, the one grant a background waiter gets
	// after waiting past the aging bound while interactive waiters queue.
	RepositoryLanePriorityTotal = "views_repository_lane_priority_total"
	// Coordinators is how many checkout coordinators the registry holds. A
	// coordinator a transition is driving a rebuild with is running and not
	// registered; the administrative surfaces count those, this level does not.
	Coordinators = "views_coordinators"
	// CheckoutSearcherParkedBytes estimates the index memory held between
	// coordinators for a checkout whose route survives a stop.
	CheckoutSearcherParkedBytes = "views_checkout_searcher_parked_bytes"
	// CoordinatorParksTotal counts coordinators parked: the loop and watcher
	// stopped while the route, the reuse caches and the language servers stay,
	// by why the park happened. CheckoutsParked is how many are parked now,
	// and CheckoutUnparkedTotal how many parked checkouts a use resumed.
	CoordinatorParksTotal = "views_coordinator_parks_total"
	CheckoutsParked       = "views_checkouts_parked"
	CheckoutUnparkedTotal = "views_checkout_unparked_total"
	// IdleScanRunsTotal counts idle-scan passes that ran, and
	// IdleScanSamplesTotal the working-tree samples (git status) they took:
	// a scan over checkouts with nothing to give back takes none.
	IdleScanRunsTotal    = "views_idle_scan_runs_total"
	IdleScanSamplesTotal = "views_idle_scan_samples_total"
	// CheckoutUseWritesTotal counts persisted last-use rows; writes are
	// coalesced to at most one per checkout per minute.
	CheckoutUseWritesTotal = "views_checkout_use_writes_total"
	// CoordinatorCap is the live-coordinator cap the lifecycle resolved from
	// views.max_live_coordinators or the coordinator memory budget. Read
	// against Coordinators it is the overshoot: admission never waits for
	// room, so a level above the cap means nothing was parkable.
	CoordinatorCap = "views_coordinator_cap"

	// GenerationPublishedTotal, GenerationSupersededTotal and
	// GenerationRetiredTotal are the payload generation lifecycle, by who
	// owns the generation.
	GenerationPublishedTotal  = "views_generation_published_total"
	GenerationSupersededTotal = "views_generation_superseded_total"
	GenerationRetiredTotal    = "views_generation_retired_total"
	// GenerationRetireRefusedTotal counts retirements the guard refused, by
	// what was still holding the generation. It is the direct answer to "why
	// does this generation still exist".
	GenerationRetireRefusedTotal = "views_generation_retire_refused_total"
	// GenerationSweepCollectedTotal counts generations a janitor pass
	// collected that an earlier offer could not.
	GenerationSweepCollectedTotal = "views_generation_sweep_collected_total"
	// RetirementQuantaTotal counts committed retirement quantum transactions,
	// and RetirementRowsDeletedTotal the payload rows retirement deleted: the
	// drain's throughput, which the refusal counter above is not.
	RetirementQuantaTotal      = "views_retirement_quanta_total"
	RetirementRowsDeletedTotal = "views_retirement_rows_deleted_total"
	// GenerationRetireOwedTotal counts generations owed to the deferred
	// retirement sweep, by why they became debt: the production side the
	// retired counter is read against.
	GenerationRetireOwedTotal = "views_generation_retire_owed_total"
	// RetirementPassesTotal counts deferred retirement worker passes, and
	// RetirementStandDownTotal the passes and bursts that retired nothing
	// because foreground work, a chain fold or the WAL held them back, by
	// what held them.
	RetirementPassesTotal    = "views_retirement_passes_total"
	RetirementStandDownTotal = "views_retirement_stand_down_total"

	// IncrementalReclaimAttemptsTotal counts incremental freelist reclamation
	// attempts by scheduling mode and terminal outcome.
	IncrementalReclaimAttemptsTotal = "views_incremental_reclaim_attempts_total"
	// IncrementalReclaimDeferralsTotal counts deferred incremental reclamation
	// attempts by fixed deferral reason class.
	IncrementalReclaimDeferralsTotal = "views_incremental_reclaim_deferrals_total"
	// IncrementalReclaimPagesTotal counts logical SQLite pages removed by
	// PRAGMA incremental_vacuum slices (distinct from physical file shrink).
	IncrementalReclaimPagesTotal = "views_incremental_reclaim_pages_total"
	// IncrementalReclaimPhysicalBytesTotal counts measured physical file bytes
	// returned to the filesystem (os.Stat before - after, never inferred).
	IncrementalReclaimPhysicalBytesTotal = "views_incremental_reclaim_physical_bytes_total"

	// The committed-base (dedicated-base) publication family.
	//
	// These six are the measurement evidence for incremental advancement: the
	// generation lifecycle series above say how much payload exists, and these
	// say how it came to exist — whether a committed advance paid for a
	// physical build or re-adopted work that was already there. The ratio
	// between DedicatedBaseClaimTotal{outcome=built} and its reused/coalesced
	// siblings is the literal reuse-vs-rebuild figure; before them the only
	// reuse evidence in the process was CoordinatorCycleTotal{adopted_commit},
	// which the committed-base path never touches.

	// DedicatedBasePublishTotal counts committed-base generations this
	// process published and adopted, by the shape of the generation. A root
	// is self-contained; a delta composes over a parent. A steady state whose
	// roots keep rising is re-rooting rather than advancing.
	DedicatedBasePublishTotal = "views_dedicated_base_publish_total"
	// DedicatedBaseClaimTotal counts committed-base build claims by what the
	// claim actually cost: a physical build, a coalesced join onto somebody
	// else's build, or a re-adoption of the generation that was already
	// active (the zero-catalog-DML replay a warm restart or a same-tree
	// commit takes).
	DedicatedBaseClaimTotal = "views_dedicated_base_claim_total"
	// DedicatedBaseClosureTruncatedTotal counts published committed-base
	// generations whose affected closure hit its dependent or declared cap and
	// was cut. Such a generation is knowingly incomplete, so this is a
	// correctness level rather than a cost one: it must stay at zero.
	DedicatedBaseClosureTruncatedTotal = "views_dedicated_base_closure_truncated_total"
	// DedicatedBasePublicationTotal counts queued publication outcomes — both
	// the ones a daemon start scheduled and the ones a live HEAD movement
	// asked for — by what the publication settled as.
	DedicatedBasePublicationTotal = "views_dedicated_base_publication_total"
	// DedicatedBaseAdvanceTotal counts what the live HEAD-movement observer
	// did with an observation, which is not the same question as what the
	// publication behind it settled as: a repeat observation of the commit
	// that already landed never becomes a publication at all.
	DedicatedBaseAdvanceTotal = "views_dedicated_base_advance_total"
	// DedicatedBaseDrainTotal counts publisher-admission closures by whether
	// shutdown had to wait for admitted actors to finish. A waited close is
	// the shape of a shutdown held open by a running publication.
	DedicatedBaseDrainTotal = "views_dedicated_base_drain_total"

	// DependentRecompositionTotal counts the cohort-staleness signals a
	// committed advance raises for the dependents that key their identities
	// on the moved repository's bytes. It is the fan-out counterpart of
	// DedicatedBasePublishTotal: one advance, N dependents told to recompose.
	DependentRecompositionTotal = "views_dependent_recomposition_total"

	// RefViewSelectionTotal counts ref-view selections by what serving the
	// selector took.
	RefViewSelectionTotal = "views_ref_view_selection_total"
	// RefViewEvictedTotal counts bound-driven evictions by reason. Detaching a
	// selector counts even if its payload survives; without a selector, count
	// the generation when it is retired or queued for retirement.
	RefViewEvictedTotal = "views_ref_view_evicted_total"
	// RefViewProtectedOverBudgetBytes sums per-graph excess indexed bytes
	// protected by warm selectors, their ancestors or durable holds.
	RefViewProtectedOverBudgetBytes = "views_ref_view_protected_over_budget_bytes"
	// RetainedLayerGraceBytes is the indexed excess permitted for recently
	// displaced checkout layers in the last completed retained-layer sweep.
	RetainedLayerGraceBytes = "views_retained_layer_grace_bytes"
	// RefViewDisplacementTotal counts selector moves that displace a payload
	// and moves or detachments that leave it held by another reference.
	// Recovery and child deletion are not selector events.
	RefViewDisplacementTotal = "views_ref_view_displacement_total"

	// MaterializationTotal counts attempts to turn a route or a ref-view
	// generation into a readable view.
	MaterializationTotal = "views_materialization_total"
	// LeasesHeld is how many payload generations live views currently pin.
	LeasesHeld = "views_leases_held"
	// HandoffTotal counts attempts to hand a request's materialized view to
	// work that outlives that request — a detached worker, an admitted
	// publication, a handler the deadline firewall abandoned — by which
	// consumer asked and whether the lease could still be joined.
	HandoffTotal = "views_handoff_total"
	// HandoffsOutstanding is how many handed-off view leases are open right
	// now: detached work still pinning the generations its request read. It
	// is the level paired with HandoffTotal{outcome=joined}, and it must
	// return to zero once every detached worker has released. A level that
	// does not come back down is the observable shape of an unreleased
	// handoff — retirement will keep refusing a generation with nobody left
	// to finish releasing it.
	HandoffsOutstanding = "views_handoffs_outstanding"

	// RequestServedTotal counts requests by the kind of view that answered.
	RequestServedTotal = "views_request_served_total"
	// RequestFallbackTotal counts requests that asked for one view and were
	// answered from another, by the code that explains the substitution.
	RequestFallbackTotal = "views_request_fallback_total"
	// CapabilityRefusedTotal counts requests refused because the view could
	// not serve a capability they required.
	CapabilityRefusedTotal = "views_capability_refused_total"

	// SearchQueryTotal and SearchSourceTotal are the composite-search pair:
	// how many searches ran over a composed view's stack, and how many of
	// the stack's corpora contributed a surviving hit. Read together they
	// answer "which layers served a query".
	SearchQueryTotal  = "views_search_query_total"
	SearchSourceTotal = "views_search_source_total"

	// CheckoutSearcherBuiltTotal and CheckoutSearcherInvalidatedTotal are the
	// per-checkout trigram index: how often one was built over a working
	// tree, and how often a moved working tree made the cached one miss.
	CheckoutSearcherBuiltTotal       = "views_checkout_searcher_built_total"
	CheckoutSearcherInvalidatedTotal = "views_checkout_searcher_invalidated_total"
	// CheckoutSearcherRebuildTotal breaks successful full builds down by reason.
	CheckoutSearcherRebuildTotal = "views_checkout_searcher_rebuild_total"
	// CheckoutSearchers is how many per-checkout trigram indexes the process
	// holds, and CheckoutSearcherReleasesTotal how many were dropped by the
	// idle limit or the searcher cap, by which one.
	CheckoutSearchers             = "views_checkout_searchers"
	CheckoutSearcherReleasesTotal = "views_checkout_searcher_releases_total"

	// LSPWorkspaceTotal counts admissions to the per-checkout language-server
	// workspace cap, by what the admission did.
	LSPWorkspaceTotal = "views_lsp_workspace_total"

	// ProbeAnswerTotal counts path-scoped probe answers by the kind of view
	// that answered and whether it was the path's own.
	ProbeAnswerTotal = "views_probe_answer_total"

	// The contract analysis family: the background attachment worker that
	// turns accepted core inputs into a published contract attachment.
	//
	// ContractAnalysisJobsTotal counts attachment jobs by the mode the job ran
	// in and how it ended. A superseded job names why its inputs moved; a
	// deferred one never ran a job body (it waits on a baseline or acceptance).
	ContractAnalysisJobsTotal = "views_contract_analysis_jobs_total"
	// ContractAnalysisRequestsTotal counts scheduling requests by what the
	// request did: the answer every strict consumer's wait loop starts from.
	ContractAnalysisRequestsTotal = "views_contract_analysis_requests_total"
	// ContractAnalysisCapturesTotal counts the scheduler's census captures of
	// an actor's inputs by result: a capture refused stale waits for the next
	// input epoch, never retries at once.
	ContractAnalysisCapturesTotal = "views_contract_analysis_captures_total"
	// ContractAnalysisFilesTotal counts per-file extractions a job ran, by why
	// the file was extracted. Its cold share is the whole-cohort cost.
	ContractAnalysisFilesTotal = "views_contract_analysis_files_total"
	// ContractAnalysisJobSeconds is how long one job body took, by mode.
	ContractAnalysisJobSeconds = "views_contract_analysis_job_seconds"
	// ContractAnalysisRoundsTotal counts proof rounds and
	// ContractAnalysisIterationsTotal convergence iterations: a job that keeps
	// adding iterations is chasing inputs that do not settle.
	ContractAnalysisRoundsTotal     = "views_contract_analysis_rounds_total"
	ContractAnalysisIterationsTotal = "views_contract_analysis_iterations_total"
	// ContractAnalysisRequeuedTotal counts jobs put back on the queue after a
	// supersession at a key that is still current and unpublished.
	ContractAnalysisRequeuedTotal = "views_contract_analysis_requeued_total"
	// ContractAnalysisUnstampedReadsTotal counts evidence reads whose owner
	// carries no boundary receipt, so no stamp can prove them.
	ContractAnalysisUnstampedReadsTotal = "views_contract_analysis_unstamped_reads_total"
	// ContractAnalysisPredecessorRetiredTotal counts stale answers refused
	// because the attachment they would have served was retired meanwhile.
	ContractAnalysisPredecessorRetiredTotal = "views_contract_analysis_predecessor_retired_total"
	// ContractBaselineTotal counts primary contract baseline admissions and
	// their terminal outcomes.
	ContractBaselineTotal = "views_contract_baseline_total"
	// ContractRepairTotal counts idle repairs of contract inputs that no
	// ordinary save would settle, by what was repaired.
	ContractRepairTotal = "views_contract_repair_total"
	// ContractLinkedJobsTotal counts what the linked-checkout scheduling
	// policy did with a linked worktree's jobs: held back for foreground
	// demand, stopped at a fill checkpoint because demand returned, or
	// started, a strict request's start counted apart.
	ContractLinkedJobsTotal = "views_contract_linked_jobs_total"
)

// Label names.
const (
	LabelOutcome  = "outcome"
	LabelPriority = "priority"
	LabelFrom     = "from"
	LabelTo       = "to"
	LabelEvidence = "evidence"
	LabelSlot     = "slot"
	LabelOwner    = "owner"
	LabelReason   = "reason"
	LabelSweep    = "sweep"
	LabelKind     = "kind"
	LabelCode     = "code"
	LabelCorpus   = "corpus"
	LabelEvent    = "event"
	LabelExact    = "exact"
	LabelConsumer = "consumer"
	LabelShape    = "shape"
	LabelWhy      = "why"
	LabelMode     = "mode"
	LabelResult   = "result"
	LabelPolicy   = "policy"
	LabelClass    = "class"
)

// Contract analysis job modes: a whole-cohort rebuild, a cache fill that
// publishes nothing, or a rebuild of the changed file set.
const (
	ContractModeCold  = "cold"
	ContractModeFill  = "fill"
	ContractModeDelta = "delta"
)

// contractModes is the complete mode vocabulary.
var contractModes = []string{ContractModeCold, ContractModeFill, ContractModeDelta}

// Contract analysis job outcomes. Exactly one is recorded per job. The
// superseded outcomes name why the job's inputs moved before it could publish.
const (
	ContractJobPublished                = "published"
	ContractJobFillContinued            = "fill_continued"
	ContractJobSupersededKeyMoved       = "superseded_key_moved"
	ContractJobSupersededInputsMoving   = "superseded_inputs_moving"
	ContractJobSupersededReadUnsettled  = "superseded_read_unsettled"
	ContractJobSupersededPublishRefused = "superseded_publish_refused"
	ContractJobPreempted                = "preempted"
	ContractJobFailed                   = "failed"
	ContractJobPanic                    = "panic"
	ContractJobDeferred                 = "deferred"
)

// Contract analysis request results: what one scheduling request did.
const (
	ContractRequestAdmitted         = "admitted"
	ContractRequestCoalesced        = "coalesced"
	ContractRequestAttached         = "attached"
	ContractRequestInputsPending    = "inputs_pending"
	ContractRequestBaselineAdmitted = "baseline_admitted"
	ContractRequestRefused          = "refused"
	ContractRequestQueueFull        = "queue_full"
	ContractRequestError            = "error"
)

// Contract analysis capture results.
const (
	ContractCaptureOK    = "ok"
	ContractCaptureStale = "stale"
	ContractCaptureError = "error"
)

// Why a job extracted one file.
const (
	ContractFilesCold     = "cold"
	ContractFilesFill     = "fill"
	ContractFilesDelta    = "delta"
	ContractFilesRetry    = "retry"
	ContractFilesStale    = "stale"
	ContractFilesKeyCheck = "key_check"
	ContractFilesGoMod    = "go_mod"
	ContractFilesRouter   = "router_facts"
)

// Contract baseline outcomes: admission answers and terminal job outcomes.
const (
	ContractBaselineAdmitted  = "admitted"
	ContractBaselineCoalesced = "coalesced"
	ContractBaselineSaturated = "saturated"
	ContractBaselineCurrent   = "current"
	ContractBaselinePublished = "published"
	ContractBaselineRefused   = "refused"
	ContractBaselineFailed    = "failed"
	ContractBaselinePanic     = "panic"
)

// Contract repair kinds: a pending input-state header no save will accept,
// a receipt a failed apply left in flight, reindexed, and one whose
// reindexes kept failing, excluded by a failure envelope.
const (
	ContractRepairPendingHeader = "pending_header"
	ContractRepairStuckReceipt  = "stuck_receipt"
	ContractRepairStuckEnvelope = "stuck_envelope"
)

// Why a coordinator was parked: no use and no uncommitted edit for the idle
// interval, or the least recently used idle coordinator past the
// live-coordinator cap.
const (
	ParkReasonIdle = "idle"
	ParkReasonCap  = "cap"
)

// Linked-checkout contract scheduling policies: start a linked worktree's job
// only once the daemon is idle, at most one at a time and spaced, or at once.
const (
	ContractLinkedIdle      = "idle"
	ContractLinkedThrottled = "throttled"
	ContractLinkedEager     = "eager"
)

// Linked-checkout contract job events. A deferral is counted once per hold,
// however long it lasts; a strict start is a job a waiting caller asked for.
const (
	ContractLinkedDeferred          = "deferred"
	ContractLinkedCheckpointStopped = "checkpoint_stopped"
	ContractLinkedStarted           = "started"
	ContractLinkedStrictStarted     = "strict_started"
)

// Committed-base generation shapes: self-contained, or composed over a parent.
const (
	DedicatedBaseRoot  = "root"
	DedicatedBaseDelta = "delta"
)

// Committed-base claim outcomes — what one claim cost.
//
// Built is the only one that represents physical payload work. Coalesced
// joined a build somebody else was already running (BuildReport.Coalesced).
// Reused is the catalog's adopted-replay path: the observed identity equalled
// the active generation's, so adoption re-confirmed it and wrote nothing.
const (
	DedicatedBaseBuilt     = "built"
	DedicatedBaseCoalesced = "coalesced"
	DedicatedBaseReused    = "reused"
)

// Publication outcomes, as the publisher's recording point sees them. They are
// mutually exclusive and one is recorded per settled publication: a failure, a
// repository nothing was attempted for, a re-adoption, a publication that
// reused a physical build, or one that paid for it.
const (
	PublicationPublished = "published"
	PublicationCoalesced = "coalesced"
	PublicationReadopted = "readopted"
	PublicationSkipped   = "skipped"
	PublicationFailed    = "failed"
)

// Live advancement dispatch outcomes: what the HEAD-movement observer did with
// one observation. Repeat is the accepted-commit memo hit — the commit that
// already landed, observed again — and Refused is an observation that arrived
// after advancement stopped.
const (
	AdvanceDispatched = "dispatched"
	AdvanceRepeat     = "repeat"
	AdvanceRefused    = "refused"
)

// Publisher-admission drain outcomes: whether closing admission completed on
// the spot or left shutdown waiting for admitted actors.
const (
	DrainImmediate = "immediate"
	DrainWaited    = "waited"
)

// Handed-off view consumers: the classes of work a request can leave running
// behind it while still reading the payload it was served. Each names a call
// site's role, never a checkout, a path or a generation.
const (
	// HandoffCheckoutRefresh is publication admitted on a selected checkout's
	// coordinator after a source mutation committed to disk.
	HandoffCheckoutRefresh = "checkout_refresh"
	// HandoffFileMutation is the watcher-scheduled reindex of one mutated
	// file.
	HandoffFileMutation = "file_mutation"
	// HandoffRepositoryIndex is a first index detached from the request that
	// asked for it.
	HandoffRepositoryIndex = "repository_index"
	// HandoffAbandonedHandler is a handler the deadline firewall stopped
	// waiting for while it was still reading its view.
	HandoffAbandonedHandler = "abandoned_handler"
)

// handoffConsumers is the complete consumer vocabulary.
var handoffConsumers = []string{
	HandoffCheckoutRefresh,
	HandoffFileMutation,
	HandoffRepositoryIndex,
	HandoffAbandonedHandler,
}

// Handoff outcomes: the lease was joined, or every holder had already
// released and the handle was truthfully refused.
const (
	HandoffJoined  = "joined"
	HandoffRefused = "refused"
)

// Checkout lifecycle states, as a metric label sees them. They mirror
// store_sqlite's CheckoutState vocabulary; StateNone is the state a checkout
// that does not exist yet — or no longer does — is in, so a transition label
// is never the empty string.
const (
	StateNone                   = "none"
	StateReady                  = "checkout_ready"
	StateAvailabilityGrace      = "availability_grace"
	StateRemovalGrace           = "removal_grace"
	StateUnavailable            = "checkout_unavailable"
	StateReconciling            = "reconciling"
	StateDemoting               = "demoting"
	StateForgetting             = "forgetting_checkout"
	StatePrimaryClosureRetiring = "primary_closure_retiring"
)

// checkoutStates is the complete state vocabulary a transition label uses.
var checkoutStates = []string{
	StateNone,
	StateReady,
	StateAvailabilityGrace,
	StateRemovalGrace,
	StateUnavailable,
	StateReconciling,
	StateDemoting,
	StateForgetting,
	StatePrimaryClosureRetiring,
}

// Evidence classes. They are the classifier's verdict rather than only its
// removal evidence, because "which evidence classified this checkout" has to
// separate the two non-removal verdicts as well.
const (
	EvidencePresent               = "present"
	EvidenceInaccessible          = "inaccessible"
	EvidenceAuthoritativeOmission = "authoritative_omission"
	EvidencePrunableConfirmed     = "prunable_confirmed"
	EvidenceNone                  = "none"
)

// Checkout refresh events under WAL pressure.
const (
	RefreshWALRefused = "refused"
	RefreshWALRetry   = "retry"
)

// Physical byte-mutation handoff events on a checkout coordinator.
const (
	ByteHandoffInterrupted    = "interrupted"
	ByteHandoffDemandDeferred = "demand_deferred"
	ByteHandoffTurn           = "turn"
)

// Coordinator cycle outcomes.
const (
	OutcomeBuiltCommit   = "built_commit"
	OutcomeAdoptedCommit = "adopted_commit"
	OutcomeBuiltDirty    = "built_dirty"
	OutcomeSkipped       = "skipped"
	OutcomeSuperseded    = "superseded"
	OutcomeRescheduled   = "rescheduled"
	OutcomeCASLost       = "cas_lost"
	OutcomeHeadMoved     = "head_moved"
	OutcomeFailed        = "failed"
	// OutcomeDeferred counts cycles held back by warmup or bounded admission
	// capacity. They are not skipped work: opening the gate or the coordinator
	// poll retries them. A sustained count after warmup indicates build-lane
	// saturation rather than a permanently rejected checkout.
	OutcomeDeferred = "deferred"
)

// Physical view-build admission priorities and outcomes. Both vocabularies
// are fixed: no checkout, ref, repository, or path identity enters metrics.
const (
	BuildPriorityInteractive = "interactive"
	BuildPriorityBackground  = "background"
	BuildAdmissionAdmitted   = "admitted"
	BuildAdmissionRejected   = "rejected"
	BuildAdmissionCanceled   = "canceled"
)

// Route-wait outcomes: the route came back, the wait ran out of its share of
// the request's deadline, the request was cancelled, or re-selection failed
// with something other than the route still being built.
const (
	RouteWaitRouted    = "routed"
	RouteWaitTimedOut  = "timed_out"
	RouteWaitCancelled = "cancelled"
	RouteWaitError     = "error"
)

// Sites that read the store for a replace window's files: a single-file
// re-index, and a delete-then-add rename batch.
const (
	ReplaceWindowSiteIndexFile   = "index_file"
	ReplaceWindowSiteRenameBatch = "rename_batch"
)

// Fresh-read replace outcomes.
const (
	FreshReadReplaceWaited   = "waited"
	FreshReadReplaceReplayed = "replayed"
	FreshReadReplaceRefused  = "refused"
)

// Repository lane classes: the class a tenant was admitted at. Interactive
// is work an edit waits on — the point patch, or the coalesced set, of a
// generation an MCP edit ticket owns, and a reconcile pass carrying a source
// edit. Background is every other tenant: external file events, directory
// scans, coalesced reconciles, deferred passes, Git finalize, contract
// baseline and repair, topology, enrichment and janitors.
const (
	LaneClassInteractive = "interactive"
	LaneClassBackground  = "background"
)

// Repository lane priority outcomes (RepositoryLanePriorityTotal).
const (
	LanePriorityBypass = "bypass"
	LanePriorityAged   = "aged"
)

// Build slots.
const (
	SlotCommit = "commit"
	SlotDirty  = "dirty"
)

// Generation owners.
const (
	OwnerCheckout = "checkout"
	OwnerRefView  = "ref_view"
)

// Reasons a checkout text searcher was rebuilt and installed.
const (
	CheckoutRebuildFirstUse         = "first_use"
	CheckoutRebuildCommitMoved      = "commit_moved"
	CheckoutRebuildCommitMovedAlias = "commit_moved_alias"
	CheckoutRebuildCommitMovedLarge = "commit_moved_large"
	CheckoutRebuildNoManifest       = "no_manifest"
)

// Retire refusal reasons. They name what was still holding the generation,
// which is exactly the set of things the retire guard checks.
const (
	RefusedRouted  = "routed"
	RefusedBased   = "based"
	RefusedLeased  = "leased"
	RefusedMissing = "missing"
	RefusedError   = "error"
	// RetireYielded and RetirePreempted label an attempt that stopped with
	// work left on purpose rather than one that was refused: a bounded pass
	// that committed and yielded on its budget, and one a waiting writer or
	// the caller's deadline cut. Neither is an error.
	RetireYielded   = "yielded"
	RetirePreempted = "preempted"
)

// Why a generation became retirement debt: a torn or failed build's output, a
// layer a route, a reuse cache or a fold released, or one the sweep's catalog
// scan found with no live owner.
const (
	OwedTorn       = "torn"
	OwedFailed     = "failed"
	OwedReleased   = "released"
	OwedDiscovered = "discovered"
)

// What held a deferred retirement pass or burst back. The foreground reasons
// name the foreground work in flight; the rest are an edit cycle on the
// build lane, an interactive writer, too little idle since the last
// foreground work, a chain fold, and the WAL pause.
var retirementStandDownReasons = []string{
	"edit_cycle", "interactive_write", "edit_idle", "chain_fold", "wal_pause",
	"foreground_interactive_build", "foreground_checkout_cycle",
	"foreground_checkout_mutation", "foreground_checkout_transition",
	"foreground_refresh_ticket", "foreground_demand",
}

// Sweep lanes: whose backlog a collection came off.
const (
	SweepCheckout = "checkout"
	SweepRefView  = "ref_view"
)

// Incremental freelist reclamation scheduling modes.
const (
	ReclaimModeBoot    = "boot"
	ReclaimModeDrain   = "drain"
	ReclaimModePending = "pending"
)

// Incremental freelist reclamation terminal outcomes.
const (
	ReclaimOutcomeReclaimed = "reclaimed"
	ReclaimOutcomeTruncated = "truncated"
	ReclaimOutcomeDeferred  = "deferred"
	ReclaimOutcomeSkipped   = "skipped"
	ReclaimOutcomeCanceled  = "canceled"
	ReclaimOutcomeError     = "error"
)

// Incremental freelist reclamation deferral reasons.
const (
	ReclaimDeferBootPending        = "boot_pending"
	ReclaimDeferInFlight           = "in_flight"
	ReclaimDeferForegroundPressure = "foreground_pressure"
	ReclaimDeferQuietWindow        = "quiet_window"
	ReclaimDeferBuildPressure      = "build_pressure"
	ReclaimDeferPageReuse          = "page_reuse"
	ReclaimDeferBusy               = "busy"
	ReclaimDeferWALBudget          = "wal_budget"
	ReclaimDeferTruncateBusy       = "truncate_busy"
	ReclaimDeferProbeFailed        = "probe_failed"
)

// Ref-view selection outcomes. Every selection reports exactly one of ready,
// adopted, building, deferred, coalesced or failed; reclaimed is the extra
// note a selection makes when it took over a build claim a dead worker left
// behind, and is followed by whichever of the six that selection went on to be.
//
// Deferred is a building answer with a cause: warmup has not admitted the pass,
// or bounded admission closed its claim so the next selection can retry. A
// warmup-deferred token is worth polling; a capacity-deferred result has no
// token because that attempt is already closed.
const (
	RefViewReady     = "ready"
	RefViewAdopted   = "adopted"
	RefViewBuilding  = "building"
	RefViewDeferred  = "deferred"
	RefViewCoalesced = "coalesced"
	RefViewReclaimed = "reclaimed"
	RefViewFailed    = "failed"
)

// Ref-view payload disposition after a selector moves or is detached.
const (
	RefViewDisplaced       = "displaced"
	RefViewHeldByReference = "held_by_reference"
)

// Ref-view eviction reasons: which retention bound decided it.
const (
	EvictedStale     = "stale"
	EvictedOverCount = "over_count"
	EvictedOverBytes = "over_bytes"
)

// View kinds. They are the three shapes a request can be answered from, and
// the same vocabulary a path-scoped probe answers with.
const (
	ViewBase     = "base"
	ViewWorktree = "worktree"
	ViewRef      = "ref"
	ViewUnrouted = "unrouted"
	// ViewWorktreePending is a linked worktree read answered while a checkout
	// mutation holds the route pending: the working tree it withdrew, with the
	// session's acknowledged edits projected on top. It is a RequestServedTotal
	// value only; materialization still counts it as a worktree view.
	ViewWorktreePending = "worktree_pending"
)

// Plain success/failure, for series whose only question is whether the step
// completed.
const (
	OutcomeOK    = "ok"
	OutcomeError = "error"
)

// How a first-request discovery entry ended: an identity found, nothing to
// discover, a stale proof, cancellation, or another error.
const (
	ObservationOutcomeFound    = "found"
	ObservationOutcomeNone     = "none"
	ObservationOutcomeStale    = "stale"
	ObservationOutcomeCanceled = "canceled"
	ObservationOutcomeError    = "error"
)

// Probe answer exactness.
const (
	AnswerExact    = "exact"
	AnswerFallback = "fallback"
)

// Search corpora: the two composite lanes a composed view stacks.
const (
	CorpusSymbol  = "symbol"
	CorpusContent = "content"
)

// Language-server workspace admission events.
const (
	WorkspaceAcquired = "acquired"
	WorkspaceReused   = "reused"
	WorkspaceEvicted  = "evicted"
	WorkspaceStarved  = "starved"
)

// Checkout searcher release reasons: unused past the idle limit, or the least
// recently used one past the searcher cap.
const (
	SearcherReleaseIdle = "idle"
	SearcherReleaseCap  = "cap"
)

// ViewErrorCodes is the fallback-reason vocabulary: the stable wire codes
// graphview produces. It is restated here rather than imported because the
// packages that emit these counters are the ones graphview itself is built
// under, and a metrics registry that imported the view layer could not be
// used from inside it. A drift test pins the two lists together.
var ViewErrorCodes = []string{
	"invalid_view_selector",
	"ref_not_commit",
	"selector_conflict",
	"selector_out_of_scope",
	"ref_not_available_locally",
	"view_building",
	"view_read_only",
	"capability_unavailable",
	"required_capability_incomplete",
	"checkout_inaccessible",
	"no_primary",
	"primary_not_ready",
	"source_object_missing",
}

// FallbackReasonCode extracts the stable code from a fallback reason.
//
// A rider's reason is written for a human and can carry detail after the code
// — a build token, a checkout state — which is exactly the kind of unbounded
// tail a label may not hold. The code is the leading token up to the first
// colon; anything the vocabulary does not know is clamped by the registry
// itself, so this only has to find the token.
func FallbackReasonCode(reason string) string {
	if i := strings.IndexByte(reason, ':'); i >= 0 {
		reason = reason[:i]
	}
	return strings.TrimSpace(reason)
}

// catalog declares every series. It is the allow-list: a name absent from it
// records nothing.
var dispatchLaneLabel = labelSpec{name: "lane", values: []string{"mutating", "fast", "slow"}}
var gitClassLabel = labelSpec{name: "class", values: []string{"interactive", "background"}}
var storeReaderPoolLabel = labelSpec{name: "pool", values: []string{"interactive", "background", "catalog"}}
var dispatchWaitOutcomeLabel = labelSpec{name: "outcome", values: []string{"admitted", "refused", "cancelled"}}
var buildPriorityLabel = labelSpec{name: LabelPriority, values: []string{BuildPriorityInteractive, BuildPriorityBackground}}
var laneClassLabel = labelSpec{name: LabelClass, values: []string{LaneClassInteractive, LaneClassBackground}}

var catalog = map[string]spec{
	MCPDispatchInFlight:                {kind: kindGauge, labels: []labelSpec{dispatchLaneLabel}},
	MCPDispatchQueueDepth:              {kind: kindGauge, labels: []labelSpec{dispatchLaneLabel}},
	MCPDispatchDraining:                {kind: kindGauge, labels: []labelSpec{dispatchLaneLabel}},
	MCPDispatchCancelledHeld:           {kind: kindGauge, labels: []labelSpec{dispatchLaneLabel}},
	MCPDispatchRefusalsTotal:           {kind: kindCounter, labels: []labelSpec{dispatchLaneLabel}},
	MCPDispatchReservedSlotsUsed:       {kind: kindGauge},
	MCPDispatchReservedAdmissionsTotal: {kind: kindCounter},
	MCPDispatchQueueWaitSeconds:        {kind: kindDuration, labels: []labelSpec{dispatchLaneLabel, dispatchWaitOutcomeLabel}},
	GitSpawnTotal:                      {kind: kindCounter, labels: []labelSpec{gitClassLabel}},
	GitWaitSeconds:                     {kind: kindDuration, labels: []labelSpec{gitClassLabel}},
	GitWaitBucketsTotal:                {kind: kindCounter, labels: []labelSpec{gitClassLabel, {name: "bucket_ms", values: gitWaitBucketLabels()}}},
	MCPDispatchQueueWaitBucketsTotal:   {kind: kindCounter, labels: []labelSpec{dispatchLaneLabel, dispatchWaitOutcomeLabel, {name: "bucket_ms", values: []string{"1ms", "5ms", "10ms", "25ms", "50ms", "100ms", "250ms", "500ms", "1000ms", "2500ms", "5000ms", "10000ms", "30000ms", "inf"}}}},

	StoreReaderInUse:       {kind: kindGauge, labels: []labelSpec{storeReaderPoolLabel}},
	StoreReaderWaitSeconds: {kind: kindDuration, labels: []labelSpec{storeReaderPoolLabel}},

	SearchRerankAnalysisSkippedBusyTotal: {kind: kindCounter},
	FamilyInventorySeconds: {kind: kindDuration, labels: []labelSpec{
		{name: LabelOutcome, values: []string{OutcomeOK, OutcomeError}},
	}},
	FamilyDiscoveryLagSeconds: {kind: kindDuration},
	Families:                  {kind: kindGauge},

	CheckoutObservationSeconds: {kind: kindDuration, labels: []labelSpec{
		{name: LabelOutcome, values: []string{ObservationOutcomeFound, ObservationOutcomeNone, ObservationOutcomeStale, ObservationOutcomeCanceled, ObservationOutcomeError}},
	}},
	CheckoutObservationRestartsTotal:  {kind: kindCounter},
	CheckoutObservationGitSpawnsTotal: {kind: kindCounter},
	CheckoutObservationJobsTotal:      {kind: kindCounter},
	CheckoutObservationResumesTotal:   {kind: kindCounter},
	CheckoutFirstSightingSeconds:      {kind: kindDuration},

	CheckoutTransitionTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelFrom, values: checkoutStates},
		{name: LabelTo, values: checkoutStates},
		{name: LabelEvidence, values: []string{
			EvidencePresent, EvidenceInaccessible,
			EvidenceAuthoritativeOmission, EvidencePrunableConfirmed, EvidenceNone,
		}},
	}},
	AvailabilityClocks: {kind: kindGauge},
	RemovalClocks:      {kind: kindGauge},

	CoordinatorCycleTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{
			OutcomeBuiltCommit, OutcomeAdoptedCommit, OutcomeBuiltDirty,
			OutcomeSkipped, OutcomeSuperseded, OutcomeRescheduled,
			OutcomeCASLost, OutcomeHeadMoved, OutcomeFailed, OutcomeDeferred,
		}},
	}},
	CheckoutRefreshWALTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelEvent, values: []string{RefreshWALRefused, RefreshWALRetry}},
	}},
	CheckoutByteHandoffTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelEvent, values: []string{ByteHandoffInterrupted, ByteHandoffDemandDeferred, ByteHandoffTurn}},
	}},
	CoordinatorBuildSeconds: {kind: kindDuration, labels: []labelSpec{
		{name: LabelSlot, values: []string{SlotCommit, SlotDirty}},
	}},
	ViewBuildAdmissionTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelPriority, values: []string{BuildPriorityInteractive, BuildPriorityBackground}},
		{name: LabelOutcome, values: []string{
			BuildAdmissionAdmitted, BuildAdmissionRejected, BuildAdmissionCanceled,
		}},
	}},
	ViewBuildQueue: {kind: kindGauge, labels: []labelSpec{
		{name: LabelPriority, values: []string{BuildPriorityInteractive, BuildPriorityBackground}},
	}},
	ViewBuildWaitSeconds:      {kind: kindDuration, labels: []labelSpec{buildPriorityLabel}, histogram: ViewBuildWaitBucketsTotal},
	ViewBuildWaitBucketsTotal: {kind: kindCounter, labels: []labelSpec{buildPriorityLabel, waitBucketLabel}},

	MutationRouteWaitTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{RouteWaitRouted, RouteWaitTimedOut, RouteWaitCancelled, RouteWaitError}},
	}},
	MutationRouteWaitSeconds:      {kind: kindDuration, histogram: MutationRouteWaitBucketsTotal},
	MutationRouteWaitBucketsTotal: {kind: kindCounter, labels: []labelSpec{waitBucketLabel}},
	ReplaceWindowFileLookupTotal: {kind: kindCounter, labels: []labelSpec{
		{name: "site", values: []string{ReplaceWindowSiteIndexFile, ReplaceWindowSiteRenameBatch}},
	}},
	FreshReadReplaceTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{FreshReadReplaceWaited, FreshReadReplaceReplayed, FreshReadReplaceRefused}},
	}},

	RepositoryLaneWaitSeconds:      {kind: kindDuration, labels: []labelSpec{laneClassLabel}, histogram: RepositoryLaneWaitBucketsTotal},
	RepositoryLaneWaitBucketsTotal: {kind: kindCounter, labels: []labelSpec{laneClassLabel, waitBucketLabel}},
	RepositoryLaneHoldSeconds:      {kind: kindDuration, labels: []labelSpec{laneClassLabel}, histogram: RepositoryLaneHoldBucketsTotal},
	RepositoryLaneHoldBucketsTotal: {kind: kindCounter, labels: []labelSpec{laneClassLabel, waitBucketLabel}},
	RepositoryLanePriorityTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{LanePriorityBypass, LanePriorityAged}},
	}},

	Coordinators:                {kind: kindGauge},
	CheckoutSearcherParkedBytes: {kind: kindGauge},
	CoordinatorParksTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{ParkReasonIdle, ParkReasonCap}},
	}},
	CheckoutsParked:        {kind: kindGauge},
	CheckoutUnparkedTotal:  {kind: kindCounter},
	IdleScanRunsTotal:      {kind: kindCounter},
	IdleScanSamplesTotal:   {kind: kindCounter},
	CheckoutUseWritesTotal: {kind: kindCounter},
	CoordinatorCap:         {kind: kindGauge},

	GenerationPublishedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOwner, values: []string{OwnerCheckout, OwnerRefView}},
	}},
	GenerationSupersededTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOwner, values: []string{OwnerCheckout, OwnerRefView}},
	}},
	GenerationRetiredTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOwner, values: []string{OwnerCheckout, OwnerRefView}},
	}},
	GenerationRetireRefusedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{
			RefusedRouted, RefusedBased, RefusedLeased, RefusedMissing, RefusedError,
			RetireYielded, RetirePreempted,
		}},
	}},
	GenerationSweepCollectedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelSweep, values: []string{SweepCheckout, SweepRefView}},
	}},
	RetirementQuantaTotal:      {kind: kindCounter},
	RetirementRowsDeletedTotal: {kind: kindCounter},
	GenerationRetireOwedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelWhy, values: []string{OwedTorn, OwedFailed, OwedReleased, OwedDiscovered}},
	}},
	RetirementPassesTotal: {kind: kindCounter},
	RetirementStandDownTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: retirementStandDownReasons},
	}},
	IncrementalReclaimAttemptsTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelMode, values: []string{ReclaimModeBoot, ReclaimModeDrain, ReclaimModePending}},
		{name: LabelOutcome, values: []string{
			ReclaimOutcomeReclaimed, ReclaimOutcomeTruncated, ReclaimOutcomeDeferred,
			ReclaimOutcomeSkipped, ReclaimOutcomeCanceled, ReclaimOutcomeError,
		}},
	}},
	IncrementalReclaimDeferralsTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{
			ReclaimDeferBootPending, ReclaimDeferInFlight, ReclaimDeferForegroundPressure,
			ReclaimDeferQuietWindow, ReclaimDeferBuildPressure, ReclaimDeferPageReuse,
			ReclaimDeferBusy, ReclaimDeferWALBudget, ReclaimDeferTruncateBusy,
			ReclaimDeferProbeFailed,
		}},
	}},
	IncrementalReclaimPagesTotal:         {kind: kindCounter},
	IncrementalReclaimPhysicalBytesTotal: {kind: kindCounter},

	DedicatedBasePublishTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelShape, values: []string{DedicatedBaseRoot, DedicatedBaseDelta}},
	}},
	DedicatedBaseClaimTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{
			DedicatedBaseBuilt, DedicatedBaseCoalesced, DedicatedBaseReused,
		}},
	}},
	DedicatedBaseClosureTruncatedTotal: {kind: kindCounter},
	DedicatedBasePublicationTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{
			PublicationPublished, PublicationCoalesced, PublicationReadopted,
			PublicationSkipped, PublicationFailed,
		}},
	}},
	DedicatedBaseAdvanceTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{
			AdvanceDispatched, AdvanceRepeat, AdvanceRefused,
		}},
	}},
	DedicatedBaseDrainTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{DrainImmediate, DrainWaited}},
	}},
	DependentRecompositionTotal: {kind: kindCounter},

	RefViewSelectionTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{
			RefViewReady, RefViewAdopted, RefViewBuilding, RefViewDeferred,
			RefViewCoalesced, RefViewReclaimed, RefViewFailed,
		}},
	}},
	RefViewDisplacementTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{RefViewDisplaced, RefViewHeldByReference}},
	}},
	RefViewEvictedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{EvictedStale, EvictedOverCount, EvictedOverBytes}},
	}},

	RefViewProtectedOverBudgetBytes: {kind: kindGauge},
	RetainedLayerGraceBytes:         {kind: kindGauge},

	MaterializationTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelKind, values: []string{ViewWorktree, ViewRef}},
		{name: LabelOutcome, values: []string{OutcomeOK, OutcomeError}},
	}},
	LeasesHeld: {kind: kindGauge},
	HandoffTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelConsumer, values: handoffConsumers},
		{name: LabelOutcome, values: []string{HandoffJoined, HandoffRefused}},
	}},
	HandoffsOutstanding: {kind: kindGauge, labels: []labelSpec{
		{name: LabelConsumer, values: handoffConsumers},
	}},

	RequestServedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelKind, values: []string{ViewBase, ViewWorktree, ViewRef, ViewWorktreePending}},
	}},
	RequestFallbackTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: ViewErrorCodes},
	}},
	CapabilityRefusedTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelCode, values: []string{
			"capability_unavailable", "required_capability_incomplete",
		}},
	}},

	SearchQueryTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelCorpus, values: []string{CorpusSymbol, CorpusContent}},
	}},
	SearchSourceTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelCorpus, values: []string{CorpusSymbol, CorpusContent}},
	}},

	CheckoutSearcherBuiltTotal:       {kind: kindCounter},
	CheckoutSearcherInvalidatedTotal: {kind: kindCounter},
	CheckoutSearcherRebuildTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{
			CheckoutRebuildFirstUse, CheckoutRebuildCommitMoved, CheckoutRebuildCommitMovedAlias,
			CheckoutRebuildCommitMovedLarge, CheckoutRebuildNoManifest,
		}},
	}},
	CheckoutSearchers: {kind: kindGauge},
	CheckoutSearcherReleasesTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{SearcherReleaseIdle, SearcherReleaseCap}},
	}},

	LSPWorkspaceTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelEvent, values: []string{
			WorkspaceAcquired, WorkspaceReused, WorkspaceEvicted, WorkspaceStarved,
		}},
	}},

	ProbeAnswerTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelKind, values: []string{ViewBase, ViewWorktree, ViewUnrouted}},
		{name: LabelExact, values: []string{AnswerExact, AnswerFallback}},
	}},

	ContractAnalysisJobsTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelMode, values: contractModes},
		{name: LabelOutcome, values: []string{
			ContractJobPublished, ContractJobFillContinued, ContractJobSupersededKeyMoved,
			ContractJobSupersededInputsMoving, ContractJobSupersededReadUnsettled,
			ContractJobSupersededPublishRefused, ContractJobPreempted,
			ContractJobFailed, ContractJobPanic, ContractJobDeferred,
		}},
	}},
	ContractAnalysisRequestsTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelResult, values: []string{
			ContractRequestAdmitted, ContractRequestCoalesced, ContractRequestAttached,
			ContractRequestInputsPending, ContractRequestBaselineAdmitted,
			ContractRequestRefused, ContractRequestQueueFull, ContractRequestError,
		}},
	}},
	ContractAnalysisCapturesTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelResult, values: []string{ContractCaptureOK, ContractCaptureStale, ContractCaptureError}},
	}},
	ContractAnalysisFilesTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelReason, values: []string{
			ContractFilesCold, ContractFilesFill, ContractFilesDelta, ContractFilesRetry,
			ContractFilesStale, ContractFilesKeyCheck, ContractFilesGoMod, ContractFilesRouter,
		}},
	}},
	ContractAnalysisJobSeconds: {kind: kindDuration, labels: []labelSpec{
		{name: LabelMode, values: contractModes},
	}},
	ContractAnalysisRoundsTotal:             {kind: kindCounter},
	ContractAnalysisIterationsTotal:         {kind: kindCounter},
	ContractAnalysisRequeuedTotal:           {kind: kindCounter},
	ContractAnalysisUnstampedReadsTotal:     {kind: kindCounter},
	ContractAnalysisPredecessorRetiredTotal: {kind: kindCounter},
	ContractBaselineTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelOutcome, values: []string{
			ContractBaselineAdmitted, ContractBaselineCoalesced, ContractBaselineSaturated,
			ContractBaselineCurrent, ContractBaselinePublished, ContractBaselineRefused,
			ContractBaselineFailed, ContractBaselinePanic,
		}},
	}},
	ContractRepairTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelKind, values: []string{ContractRepairPendingHeader, ContractRepairStuckReceipt, ContractRepairStuckEnvelope}},
	}},
	ContractLinkedJobsTotal: {kind: kindCounter, labels: []labelSpec{
		{name: LabelPolicy, values: []string{ContractLinkedIdle, ContractLinkedThrottled, ContractLinkedEager}},
		{name: LabelEvent, values: []string{
			ContractLinkedDeferred, ContractLinkedCheckpointStopped, ContractLinkedStarted, ContractLinkedStrictStarted,
		}},
	}},
}
