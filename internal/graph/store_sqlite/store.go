// Package store_sqlite is the on-disk, SQLite-backed implementation of
// graph.Store. It uses the pure-Go modernc.org/sqlite driver so the
// binary stays CGO-free on this code path, and satisfies the same
// conformance suite as the in-memory store (see
// internal/graph/storetest).
//
// Hot queries are precompiled as prepared statements in Open and
// closed in Close. Writes serialize through a single Go-side mutex
// because SQLite already serialises writers internally and an explicit
// mutex sidesteps SQLITE_BUSY contention when the conformance suite
// fans out 8 concurrent writers; reads still run concurrently under
// WAL mode.
//
// Meta maps are encoded as JSON (see meta_json.go); an empty / nil Meta
// is stored as NULL so the common case adds no row weight beyond the
// column header.
//
// EdgeIdentityRevisions is tracked in memory (atomic counter) -- it
// mirrors the in-memory store's monotonic "provenance churn" signal
// and does not need to survive process restarts (the in-memory store
// resets it on every New(), so the contract is per-process).
package store_sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"

	_ "modernc.org/sqlite"
)

// storeCore holds the connection pools, prepared statements, caches and
// mutation state of one open SQLite database. Exactly one storeCore exists
// per Open; every Store handle over that database points at it, so they all
// share the same pools, locks and caches.
type generationBulkCheckpointLease uint64

type backgroundCheckpointAttempt struct {
	reclaimInterruption atomic.Uint32 // first consumed cause; counted once by reclaimWALOnce
	ctx                 context.Context
	cancel              context.CancelCauseFunc
	timeoutCancel       context.CancelFunc
	done                chan struct{}
	finishOnce          sync.Once
	// copy is the attempt's paced copy, set before the lane watcher starts
	// (its passes pause only once the attempt marks it pausable).
	copy *walCopyAttempt
	// started and reclaim say what is running, for a waiter that names it.
	started time.Time
	reclaim bool
}

type backgroundCheckpointCoordination struct {
	mu              sync.Mutex
	nextLease       uint64
	generationLease generationBulkCheckpointLease
	boundGeneration int64
	active          *backgroundCheckpointAttempt

	// foregroundGate serializes bulk durability checkpoints. While one holds
	// it, foregroundReserved refuses new background attempts; the WAL copy
	// pacer also reads it (without mu) to stop pausing a pass it would delay.
	foregroundGate     sqliteWriteGate
	foregroundReserved atomic.Bool
}

type storeCore struct {
	symbolSearchErrorCounts symbolSearchErrorCounters

	// payloadInputIdentity is an opaque process-unique value, not an owner handle.
	payloadInputIdentity atomic.Uint64

	firstIndexDrainsMu sync.Mutex
	firstIndexDrains   map[string]graph.FirstIndexDrain

	// repoWork mirrors generation zero's repo_work_outstanding rows. Loaded at
	// Open and updated after every committed write, purge and rekey, all of
	// which hold writeMu; readers take only repoWorkMu, so a status path never
	// queries SQL for them (repo_work_outstanding.go).
	repoWorkMu sync.Mutex
	repoWork   map[repoWorkKey]graph.RepoWork

	// baseFTSPages retains only exact ranked rows keyed by same-transaction
	// global FTS state and mutable base ownership revision.
	baseFTSPages symbolFTSPageCache

	// withdrawn tracks base-corpus repositories that are being removed and must
	// be excluded from unscoped reads until their rows are purged.
	withdrawnMu     sync.Mutex
	withdrawnCounts map[string]int
	withdrawn       atomic.Pointer[withdrawnRepoSet]
	withdrawnEpoch  atomic.Uint64

	// Test-only overrides of fixed real-time budgets. Zero means the
	// production constant; tests set them before the store does any work.
	// See retirementQuantum, wideQuantumBudget, walPressureHold and
	// walLaneHoldCap.
	retirementQuantumOverride time.Duration
	wideQuantumOverride       time.Duration
	walPressureHoldOverride   time.Duration
	walLaneHoldOverride       time.Duration

	// derivedCorrectionEpochs counts finished derived-row corrections per
	// generation (generation id → *atomic.Uint64); see derivation_stamps.go.
	derivedCorrectionEpochs sync.Map
	// closed is set when the owning handle's Close begins, before it emits
	// GenerationInvalidationStoreClosed (Closed).
	closed atomic.Bool
	// walShrinkPending: the WAL reclaim reset a big log in place and its
	// file still has to be shrunk in slices (wal_shrink.go).
	walShrinkPending atomic.Bool
	// A blocked warm producer can own the build lane while awaiting shrink.
	// Its scoped wait permits shrink through that lane; writer demand still wins.
	warmupWALWaiters atomic.Int64
	// walLimitKept: an in-place reset gave up on this fully copied log and
	// left the writer's journal_size_limit lifted; the shrink restores it
	// once the log has restarted (wal_shrink.go).
	walLimitKept atomic.Pointer[walReclaimFrontier]
	// rowCountersReady: generation_row_counts is installed and seeded, so
	// NodeCount / EdgeCount read it (row_counters.go).
	rowCountersReady atomic.Bool
	// rowCountersInstall serialises EnsureRowCounters (the installer and a
	// direct caller must not install over each other).
	rowCountersInstall sync.Mutex
	// sweepBatch is the retirement chunk size learned from the last chunk's
	// time (payload_generation.go, nextSweepBatch); 0 before the first.
	sweepBatch atomic.Int64
	// sweepWALPerRow is the learned WAL bytes per retired row (float64 bits).
	sweepWALPerRow atomic.Uint64
	// wideSweepBatch is the chunk size wide retirement quanta learned
	// (payload_generation_quantum_walk.go).
	wideSweepBatch atomic.Int64
	// retirementPreambles counts full retirement preambles (reference check,
	// fence transaction, seal, writer drain) this store ran; a fenced
	// continuation skips them (RetirePayloadGenerationQuantumFenced).
	retirementPreambles atomic.Int64
	// generationRetired observes finished retirements (OnGenerationRetired).
	generationRetired atomic.Pointer[func(RetiredGeneration)]
	// backgroundCheckpoint coordinates the periodic PASSIVE worker and reclaim
	// with the generation-scoped bulk owner and the final bulk durability
	// checkpoint before any of them touches the physical writer. It lives on
	// the shared core so every AtGeneration handle sees one token.
	backgroundCheckpoint backgroundCheckpointCoordination
	// Interactive, background and catalog readers have separate connection limits.
	// The writer remains capped at one. Memory stores share one max-one
	// handle because independent :memory: connections see different databases.
	db           *sql.DB
	backgroundDB *sql.DB
	catalogDB    *sql.DB
	writerDB     *sql.DB
	// Shared across the base handle and every generation.
	catalogReadEpoch  atomic.Uint64
	catalogRootCache  catalogReadCache[catalogRootKey, []Checkout]
	catalogGraphCache catalogReadCache[string, []DedicatedGraph]
	catalogRouteCache catalogReadCache[string, catalogRouteResult]
	// cohortQueue applies persisted contract cohort rows off the publish and
	// read paths (contract_published_cohort_queue.go).
	cohortQueue contractCohortQueue
	// previewRank is the long-lived graph-preview ranking connection
	// (graph_preview_conn.go), opened on first use and closed with the store.
	previewRank previewRankPool

	// readGate is the common admission point of the on-disk reader pools (nil for
	// in-memory stores, whose single pool has no WAL). The bounded WAL reclaim
	// closes it for a moment so a TRUNCATE checkpoint can reset a log no pool
	// reader holds; see sqliteReadGate and wal_reclaim.go.
	readGate *sqliteReadGate
	// walReclaim holds the reclaim's counters (WALReclaimStats).
	walReclaim walReclaimState
	walPassive walPassiveState
	// Last successful maintenance observation. Status must not issue PRAGMAs.
	freelistSample atomic.Pointer[FreelistSample]
	// walCopy is the reclaim copy's budget and counters (wal_copy_pause.go).
	walCopy walCopyState
	// walBound holds background writers at the write gate while the reclaim
	// resets an over-bound log (wal_background_bound.go).
	walBound walBoundState
	// writerCache sums the writer connection's page-cache counters.
	writerCache writerCacheCounters
	// walReclaimRequestedAt: when a writer refused on the log's size last
	// asked for the reclaim (wal_reclaim_pressure.go), unix nanos.
	walReclaimRequestedAt atomic.Int64
	// chainFold is the store's one stepped fold and the members it holds
	// (chain_fold.go).
	chainFold chainFoldHeld

	// busyRetryTimeout is the whole-transaction contention budget. The zero
	// value selects defaultSQLiteBusyRetryTimeout; tests shorten it to exercise
	// persistent-lock exhaustion deterministically.
	busyRetryTimeout         time.Duration
	busyRetryTimeoutOverride atomic.Int64

	// passiveCheckpointTimeout bounds one periodic PASSIVE checkpoint. The zero
	// value selects walPassiveCheckpointTimeout; tests shorten it to exercise
	// the writer-pool deadline deterministically.
	passiveCheckpointTimeout time.Duration

	// dbPath is the on-disk SQLite file path, retained for size
	// telemetry — the WAL high-water mark surfaces in daemon_health so a
	// runaway -wal is observable rather than silently filling the disk.
	dbPath string

	// edgeTextLoader keeps texts of the edge dictionaries in memory (edge_text_cache.go).
	edgeTextLoader edgeTextLoader

	// builtinSeen records ::builtin:: sentinel targets already materialised
	// as KindBuiltin stub nodes (see graph.BuiltinStubNodes), so warm
	// re-indexes don't re-upsert identical stubs on every batch.
	builtinSeen sync.Map

	// payloadSeals maps a derived payload generation to the write-admission
	// flag every handle over that generation shares, so publishing one
	// generation refuses the next write through every handle that holds it.
	// Keyed by int64 generation; values are *payloadSeal.
	payloadSeals sync.Map

	// resolveLanes maps a derived payload generation to the resolver-
	// coordination mutex every handle over that generation shares. Keyed by
	// int64 generation; values are *sync.Mutex. See ResolveMutex.
	resolveLanes sync.Map

	// publishedLanguageCounts memoizes RepoLanguageCounts of published
	// generations, keyed by publishedLanguageCountKey; values are
	// map[string]int. See PublishedRepoLanguageCounts.
	publishedLanguageCounts sync.Map

	// walReclaimNudged asks the WAL reclaim loop to attempt at its next poll
	// regardless of backoff (a residue drain handed it a busy TRUNCATE).
	walReclaimNudged atomic.Bool
	// walReclaimWake wakes the reclaim loop at a request (RequestWALReclaim)
	// instead of at its next poll; nil while no loop runs.
	walReclaimWake atomic.Pointer[chan struct{}]
	// writeIntents counts all announced mutations, including checkout refresh
	// tickets. WAL cooperation and retirement use this full demand.
	writeIntents atomic.Int32
	// foldWriteIntents counts ordinary AnnounceWrite demand. Checkout tickets
	// may perform CPU work or fold their own chain before needing the writer;
	// their actual gate waiters, rather than the whole ticket, preempt folds.
	foldWriteIntents atomic.Int32
	// intentsSince is when writeIntents last rose from zero (unix nanos, 0
	// while none); intentLeakLogged marks the episode's leak line.
	intentsSince     atomic.Int64
	intentLeakLogged atomic.Bool
	// walDrainHandoffs counts residue drains handed to the reclaim.
	walDrainHandoffs atomic.Int64

	// payloadBuildFlights maps a catalog generation to its sole process-local
	// physical writer. Every handle over this core joins the same rendezvous;
	// entries vanish when the writer completes and are never persisted.
	payloadBuildFlights sync.Map

	// Structural integrity is owned by this logical store. Shadows forward
	// rejected attempts into the same recorder; warnings are rate-limited per
	// Store so independent workspaces never suppress each other's diagnostics.
	structuralIntegrity   graph.StructuralIntegrityMeter
	structuralWriteWarned atomic.Bool
	structuralReadWarned  atomic.Bool

	// preparedSQL registers every statement prepared at Open so the plan
	// fence can EXPLAIN the entire prepared surface against a fixture and
	// reject big-table scans mechanically.
	preparedSQL []string

	// writeMu serialises every mutation. SQLite serialises writers
	// internally; doing the same on the Go side turns SQLITE_BUSY
	// contention into clean lock-wait and keeps the conformance
	// concurrency test predictable.
	writeMu sqliteWriteGate
	// refusedRebinds counts the rebind batches dropped because writeMu stayed
	// contended (RefusedRebinds).
	refusedRebinds atomic.Int64

	// mutationReceipts is guarded only by writeMu, making Begin/End atomic
	// with every durable graph write without another lock-ordering edge.
	mutationReceipts sqliteMutationReceiptState

	// resolveMu is the resolver-coordination mutex returned by
	// ResolveMutex. Held by cross-repo / temporal / external resolver
	// passes to keep their edge mutations from interleaving. Separate
	// from writeMu so the resolver can hold it across multiple writes
	// without blocking unrelated steady-state mutations.
	resolveMu sync.Mutex

	edgeIdentityRevs atomic.Int64
	// edgeIdentityRevsByView is edgeIdentityRevs per view generation
	// (generation id → *atomic.Int64; EdgeIdentityRevisions).
	edgeIdentityRevsByView sync.Map
	// edgeMutationRevision is a coarse monotonic generation for every durable
	// edge payload/topology mutation, including same-key replacements. Resolver
	// liveness snapshots use it to reject stale work after watcher interleaves.
	edgeMutationRevision atomic.Uint64
	// baseEdgeEndpointRevision changes only for committed endpoint-rewrite
	// families on generation zero. Append-only ingest does not restart a
	// bounded shadow retirement, and checkout generations are independent.
	baseEdgeEndpointRevision atomic.Uint64

	// analysisMutationRevision closes the in-process race between loading or
	// computing a persisted whole-graph analysis and a concurrent graph write.
	// analysisGenerationPresent is guarded by writeMu and avoids a redundant cache
	// DELETE on every row after the first fail-closed invalidation.
	analysisMutationRevision  atomic.Uint64
	analysisGenerationPresent bool
	// analysisViewRevisions is the per-view-generation mutation clock
	// (generation id → *atomic.Uint64; AnalysisViewRevision).
	analysisViewRevisions     sync.Map
	constantInputRevisions    sync.Map
	payloadInputAdminRevision atomic.Uint64
	// Contract proof history is dormant until a caller reserves a bounded
	// portion of its existing cache budget. It owns data only, under writeMu.
	contractProjectionHistory  *contractProjectionHistory
	contractProjectionInstance uint64 // scalar process identity, guarded by writeMu
	// analysisLatchRemaining is what the last scoped durable invalidation
	// left for the latch: whether any view still holds a pointer or a
	// building analysis. Guarded by writeMu.
	analysisLatchRemaining bool

	// wiped records that Open dropped an incompatible on-disk DB and
	// recreated it empty (a schema-version mismatch that an in-place ALTER
	// could not satisfy). Surfaced via NeedsRebuild so the daemon forces a
	// full re-index on warm restart instead of an incremental reconcile,
	// rather than relying on the side effect that a total wipe also empties
	// file_mtimes.
	wiped bool

	// WAL-checkpoint loop lifecycle. In WAL mode a COMMIT only appends to
	// the -wal file; pages move into the main DB (and the WAL becomes
	// reusable) at a checkpoint. SQLite's default passive auto-checkpoint
	// reuses the WAL in place and never shrinks the file, so under steady
	// writes with ever-present readers (the pooled connections here, plus
	// any other process holding the store open) the -wal ratchets up to a
	// large high-water mark and stays there. runCheckpointLoop periodically
	// runs `PRAGMA wal_checkpoint(TRUNCATE)` to drain the log into the DB
	// and shrink the file back down. nil for in-memory stores (no WAL).
	stopCheckpoint chan struct{} // closed by Close to stop the loop
	checkpointDone chan struct{} // closed by the loop when it returns
	stopOnce       sync.Once     // makes stopCheckpointLoop idempotent

	// Whole-database maintenance lane (store_compact.go). ANALYZE, VACUUM and
	// TRUNCATE checkpoints are one-per-file actions: no generation owns them,
	// so none of them may be charged to a generation's publish. The lane is
	// the single admission point — maintenanceGate admits one action at a
	// time, and the scheduling fields below coalesce publish requests so a
	// burst of publishes owes at most one further pass.
	//
	// Lock order: the maintenance gate is taken BEFORE writeMu and never
	// after. Every writeMu holder inside this package therefore stays free to
	// finish; nothing that holds the write gate may enter the lane.
	maintenanceGate sqliteWriteGate
	// maintenanceOtherJobs counts lane holders other than the WAL reclaim:
	// while one runs, writers do not wait on the WAL bound (the reclaim could
	// not enter the lane).
	maintenanceOtherJobs atomic.Int32

	// maintenanceCtx is the lane's own lifetime, created with the store and
	// cancelled by Close. It lives on the core deliberately: a scheduled pass
	// outlives the caller that asked for it, so it must not borrow that
	// caller's context — a publish returning must never cancel the maintenance
	// it just requested.
	//
	// maintenanceSignal is the coalescing slot (capacity one) the publish
	// boundaries post to and the lane's worker consumes; maintenanceDone is
	// closed by that worker when it returns, so Close can join it.
	// maintenanceSched guards the ctx/cancel pair, the signal slot's companion
	// owed flag, the running / closed scheduling state and the priority
	// bookkeeping below.
	//
	// maintenancePriority counts the whole-file jobs (VACUUM, TRUNCATE
	// checkpoint) that are waiting for or holding the lane right now, and
	// maintenancePassesActive is the set of pre-emptible passes (the
	// planner-statistics pass, an incremental-vacuum slice) they pre-empt: those jobs
	// sit on latency budgets of their own — CheckpointWAL's is 10 s — while a
	// pass can legitimately hold the token for longer, so a pass yields to
	// them rather than making them defer. maintenancePriorityResume records
	// that the worker declined to start a pass because of one, so the last
	// such job to finish re-posts the signal the worker parked on.
	maintenanceSched          sync.Mutex
	maintenanceCtx            context.Context
	maintenanceCancel         context.CancelFunc
	maintenanceSignal         chan struct{}
	maintenanceDone           chan struct{}
	maintenanceRunning        bool
	maintenanceOwed           bool
	maintenanceClosed         bool
	maintenancePriority       int
	maintenancePriorityResume bool
	maintenancePassesActive   map[*maintenancePassHandle]struct{}

	// maintenanceDrainOwed is the one-slot request for a bounded follow-up
	// TRUNCATE checkpoint, posted by a finalize that measured a WAL above the
	// auto-checkpoint line and consumed by the same worker that runs the
	// statistics pass. It is a separate flag rather than a second signal
	// channel because the worker parks on exactly one slot, and it is
	// coalesced for the same reason the pass request is: two finalizes owe one
	// drain. maintenanceDrainReason names the boundary that asked, for the
	// log line; maintenanceDrainRunning is what the lane's settle point reads
	// so a test (or Close) can tell "drain finished" from "drain not started".
	maintenanceDrainOwed    bool
	maintenanceDrainRunning bool
	maintenanceDrainReason  string

	// Dense-index repair (dense_index_repair.go). denseRepairOwed is the
	// one-slot request the lane worker consumes, posted by a bulk-window exit
	// that left indexes missing or by the backoff timer; denseRepairDelay is
	// the backoff the next retry waits and denseRepairTimer that pending
	// retry. All three are guarded by maintenanceSched. The counters record
	// attempts that reached their DDL, attempts skipped for free space, and
	// completed repairs; denseRepairDiskAvail is a test override of the
	// free-space probe.
	denseRepairOwed          bool
	denseRepairDelay         time.Duration
	denseRepairTimer         *time.Timer
	denseIndexRepairAttempts atomic.Int64
	denseIndexRepairSkips    atomic.Int64
	denseIndexRepairs        atomic.Int64
	denseRepairDiskAvail     atomic.Pointer[func(dir string) (uint64, error)]

	// Lane counters. Requests counts scheduling calls, passes counts lane
	// passes actually started (so a burst of requests collapsing into one
	// pass is observable), jobs counts actions that reached their SQL,
	// deferrals counts actions that gave up short of it — the store never went
	// quiescent inside their budget, the lane token never came free, or a
	// priority job asked a pass to yield — and preemptions counts the passes
	// asked to yield so a whole-file job could have the token.
	//
	// Jobs and deferrals partition every lane entry that got past the
	// coreless check: an entry is counted in exactly one of them, so a pass
	// that yields is a deferral and never also a job.
	maintenanceRequests    atomic.Int64
	maintenancePasses      atomic.Int64
	maintenanceJobs        atomic.Int64
	maintenanceDeferrals   atomic.Int64
	maintenancePreemptions atomic.Int64

	// Follow-up WAL drain counters. Requests counts finalize boundaries that
	// measured a residue above the auto-checkpoint line, drains counts the
	// TRUNCATE checkpoints that actually completed. They differ whenever a
	// drain gave up its bounded attempts against a reader that never left —
	// which is a deferral, not a loss: the residue is still there and the next
	// finalize asks again.
	walDrainRequests atomic.Int64
	walDrains        atomic.Int64

	// publishDrains counts publish windows in flight: a generation that is
	// sealed but whose transition has not committed yet. A whole-file
	// maintenance action waits them out rather than rewriting the file
	// underneath one.
	publishDrains atomic.Int64

	// bundles is the content-addressed package-scoped cache over
	// SearchSymbolBundles: a query serves cached Node + in/out edges for
	// packages whose content fingerprint is unchanged and skips the node
	// + edge fan-out for them. nil until SetBundleFingerprints is first
	// called (the daemon wires it from the analysis pass); a nil cache
	// makes SearchSymbolBundles fall through to the uncached path.
	bundles *bundleCache

	// Bulk-load fast path (graph.BulkLoader). Non-nil only between
	// BeginBulkLoad and FlushBulk, and only on a first/empty cold index.
	// database/sql PRAGMAs are connection-local, so the fast path pins one
	// connection (bulkConn) carrying synchronous=OFF, wal_autocheckpoint=0,
	// and an enlarged page cache and routes every bulk write through it;
	// bulkPrev* hold the values FlushBulk restores before the connection
	// returns to the pool. coordinatedBulkLoad is true while a
	// multi-repository cold parse owns the outer load window. Dense indexes are
	// sealed once at bounded row counts (or the outer final boundary), while
	// the pinned durability/FTS window stays open. All fields are guarded
	// by writeMu.
	bulkConn               *sql.Conn
	bulkPrevSync           int64
	bulkPrevCacheSize      int64
	bulkPrevAutoCheckpoint int64
	coordinatedBulkLoad    bool
	bulkIndexesDeferred    bool
	// generationBulkLoad names the payload generation a generation-scoped bulk
	// window was opened for, or 0 when the pinned connection (if any) belongs
	// to the cold-load fast path instead. It is the flag that keeps the two
	// windows apart: the cold one proves the whole STORE is empty and may
	// therefore drop indexes and durability, while this one proves only that
	// one GENERATION holds no rows and must leave both alone — generation 0's
	// readers and its durable rows are live underneath it. See
	// BeginGenerationBulkLoad.
	generationBulkLoad     int64
	bulkDeferredNodeRows   int64
	bulkDeferredEdgeRows   int64
	bulkCheckpointNodeRows int64
	bulkCheckpointEdgeRows int64
	// bulkRowCheckpointBackoff suppresses only automatic row-cadence attempts
	// after contention makes one bounded checkpoint unproductive. Explicit
	// seal/planner/final checkpoints remain active. Reset at bulk begin/close.
	bulkRowCheckpointBackoff bool
	// These flags mean "bounded FTS maintenance requested" during a
	// coordinated cold load. The historical names are retained to keep the
	// cancellation/Close path stable; normal cold finalization never runs a
	// full optimize.
	deferredFTSOptimize bool
	deferredContentFTS  bool

	// batchVariableLimit is the runtime SQLITE_LIMIT_VARIABLE_NUMBER observed
	// on the active writer connection, capped by the bounded statement policy.
	// It is guarded by writeMu. A variable-limit execution failure lowers the
	// cached value so later batches do not repeat an oversized prepare.
	// cachedVariableLimit mirrors batchVariableLimit atomically so read paths
	// (such as impact edge queries while a withdrawal/purge holds writeMu) can
	// read the bound without contending on writeMu.
	batchVariableLimit  int
	cachedVariableLimit atomic.Int64

	// jsonbIngestBuffers reuses the bounded JSONB and metadata arenas across
	// AddBatch calls. It is guarded by writeMu and trimmed after every batch so
	// one exceptional first row cannot become retained heap.
	jsonbIngestBuffers jsonbIngestBuffers

	// bulkFinalizeObserver is a package-private test/diagnostic hook. It runs
	// synchronously under writeMu on cold paths; live FTS finalize emits after
	// releasing the gate. Cold observers must not call back into Store.
	bulkFinalizeObserver func(bulkFinalizeEvent)
	// bulkSealHook, batchWriteHook, evictWriteHook and aliasDigestHook are
	// SetBulkSealHookForTest's, SetBatchWriteHookForTest's,
	// SetEvictWriteHookForTest's and SetAliasDigestWriteHookForTest's hooks.
	// Per store rather than package-wide so parallel tests that each own a
	// store do not share them.
	bulkSealHook    atomic.Pointer[func(index string) error]
	batchWriteHook  atomic.Pointer[func(nodeRows, edgeRows int) error]
	evictWriteHook  atomic.Pointer[func(fenced bool) error]
	aliasDigestHook atomic.Pointer[func(repo, digest string) error]
	// initialCopyHook is SetInitialCopyHookForTest's hook.
	initialCopyHook atomic.Pointer[func(context.Context)]
	// Live FTS-finalize statement trace for tests; invoked only on those two
	// maintenance calls, never on ordinary graph/edit writes.
	ftsMaintenanceObserver func(string, []any)

	// Planner-statistics freshness ledger (planner_stats_freshness.go). It
	// lives on the core rather than the handle so every AtGeneration view
	// shares one record: sqlite_stat1 describes the physical indexes, which
	// hold every generation's rows, so "when were these statistics last
	// rebuilt" is a property of the database and not of a view.
	//
	// plannerStatsMu guards the five record fields below it. The counters are
	// atomics because the read-only health probe reports them without taking
	// any lock.
	//
	// plannerStatsCursor is where an unfinished cooperative pass stopped; it
	// is what makes a deferred pass resume at the next boundary instead of
	// restarting at the head of its work list.
	plannerStatsMu          sync.Mutex
	plannerStatsLastRefresh time.Time
	plannerStatsLastReason  string
	plannerStatsBaseline    plannerStatsBaseline
	plannerStatsLastAttempt plannerStatsAttempt
	plannerStatsCursor      plannerStatsCursor
	plannerStatsChecks      atomic.Int64
	plannerStatsRefreshes   atomic.Int64

	// plannerStatsRefreshInFlight admits ONE cooperative refresh at a time.
	// The refresh no longer serialises on the write gate — it takes and
	// releases it once per index — so this is what stops two pipeline
	// boundaries from analyzing the same family at once. A caller that loses
	// the claim returns immediately instead of waiting: it holds a wider gate
	// of its own while it waits, and the verdict it would act on is the one
	// already being acted on.
	plannerStatsRefreshInFlight atomic.Bool

	// plannerStatsProbeFailed suppresses the repeated probe-failure log line.
	// The probe runs at every pipeline boundary and on every index_health
	// rebuild, and the failure it reports (a drifted partial-index predicate)
	// is permanent until the DDL changes. Set on the first failure, cleared by
	// the first success after it.
	plannerStatsProbeFailed atomic.Bool

	// plannerStatsGateHolds counts write-gate ACQUISITIONS made by the
	// cooperative refresh loop. The increment MUST stay at the acquisition
	// site — immediately after the TryLock that succeeded, never inside the
	// hold's body or around the loop — because the property it exists to
	// prove is exactly "the gate was taken once per index and released
	// between them". Counted anywhere else, a hold spanning the whole work
	// list would still report one call per index and the test would pass over
	// the regression it is written to catch.
	//
	// It is also how a test observes a RESUMED pass: a pass that restarts at
	// the head of its work list takes the gate for every index again, and one
	// that resumes takes it only for the remainder. No externally observable
	// behaviour reveals either.
	//
	// EVERY acquisition is counted, including the one a completed pass takes
	// after the loop to reload sqlite_schema when it deleted a stale stat row
	// — that hold is bounded like an index hold and is paid for by the same
	// wider gates, so leaving it out would understate the boundary's cost. So
	// the exact count a completed pass reports is len(work), plus one when the
	// pass removed at least one stat row (only a partial critical index whose
	// population has gone empty can do that), and a test asserting an exact
	// number has to know which of the two shapes its fixture produces.
	plannerStatsGateHolds atomic.Int64

	// bulkWindowOpen mirrors (bulkConn != nil || coordinatedBulkLoad) for the
	// one reader that must not take writeMu to ask: the planner-statistics
	// health probe. Written only under writeMu, by syncBulkWindowLocked.
	bulkWindowOpen atomic.Bool

	firstLoadCopy firstLoadCopyState

	// bulkQueryIndexesUnavailable is published before cold-load index removal
	// and survives abort until repair finishes or falls back. Admission must not
	// take writeMu: index rebuilds hold it for seconds or minutes.
	bulkQueryIndexesUnavailable atomic.Bool
	// bulkQueryFallback is guarded by writeMu and lasts until the next cold window.
	bulkQueryFallback      bool
	bulkQueryWindow        atomic.Uint64
	bulkQueryReadyPending  atomic.Bool
	bulkQueryReadyCallback atomic.Pointer[func()]

	// denseIndexesMissing holds the dense indexes a cold bulk window closed
	// without rebuilding (its seal failed, or it was aborted before sealing),
	// in bulkDroppableIndexes order and each with the DDL that builds it; nil
	// when none are owed. Written only under writeMu and replaced, never
	// mutated in place, so the health probe reads it without a lock for the
	// same reason it reads bulkWindowOpen, and the maintenance lane's repair
	// builds from it rather than reading bulkDroppableIndexes itself.
	// Not persisted: Open's createGraphCoreIndexes rebuilds them on restart.
	denseIndexesMissing atomic.Pointer[[]bulkDroppableIndex]

	// Prepared statements (compiled once in Open, closed in Close).
	stmtRefViewAdmission    *sql.Stmt
	stmtAdoptRefView        *sql.Stmt
	stmtSupersedeRefView    *sql.Stmt
	stmtInsertNode          *sql.Stmt
	stmtGetNode             *sql.Stmt
	stmtGetNodeByQual       *sql.Stmt
	stmtFindByName          *sql.Stmt
	stmtFindByNameInRepo    *sql.Stmt
	stmtFileNodes           *sql.Stmt
	stmtRepoNodes           *sql.Stmt
	stmtAllNodes            *sql.Stmt
	stmtGenerationAllNodes  *sql.Stmt
	stmtNodeCount           *sql.Stmt
	stmtGenerationNodeCount *sql.Stmt
	stmtRepoPrefixes        *sql.Stmt
	stmtRepoStatsNodes      *sql.Stmt
	stmtRepoStatsEdges      *sql.Stmt
	stmtRepoNodeCount       *sql.Stmt
	stmtRepoEdgeCount       *sql.Stmt
	stmtAllRepoCountsNodes  *sql.Stmt
	stmtAllRepoCountsEdges  *sql.Stmt
	stmtAllRepoStateCounts  *sql.Stmt
	stmtIndexStateTotals    *sql.Stmt
	stmtStatsByKind         *sql.Stmt
	stmtStatsByLanguage     *sql.Stmt

	stmtInsertEdge          *sql.Stmt
	unresolvedInserts       atomic.Uint64
	stmtOutEdges            *sql.Stmt
	stmtInEdges             *sql.Stmt
	stmtOutEdgesOf          [len(edgeLookupSizes)]*sql.Stmt
	stmtInEdgesOf           [len(edgeLookupSizes)]*sql.Stmt
	stmtRepoEdges           *sql.Stmt
	stmtAllEdges            *sql.Stmt
	stmtGenerationAllEdges  *sql.Stmt
	stmtEdgeCount           *sql.Stmt
	stmtGenerationEdgeCount *sql.Stmt
	stmtRemoveEdge          *sql.Stmt
	stmtUpdateEdgeOrigin    *sql.Stmt
	stmtUpdateEdgeAttrs     *sql.Stmt
	stmtSelectEdgeOrigin    *sql.Stmt
	stmtDeleteEdgeByKey     *sql.Stmt
	stmtEdgeExists          *sql.Stmt

	// contractReceiptWrites is the process-local boundary-receipt write
	// sequence (contract_receipt_stamps.go). It lives on the shared core so a
	// write through any generation handle is visible to every scan.
	contractReceiptWrites contractReceiptWriteSequence
}

// Store is the SQLite-backed graph.Store implementation. It is a handle over
// a storeCore pinned to one payload view generation: every method reads and
// writes through the embedded core, so the pools, prepared statements, caches
// and write gate are shared by every handle over the same database.
//
// Open returns the owning handle. AtGeneration derives further handles that
// select a payload view; a derived handle must never tear the core down, so
// only the owning handle's Close does any work (see ownsCore).
type Store struct {
	*storeCore

	// viewGen is the payload view generation this handle reads and writes.
	// Generation 0 is the base corpus every store starts with.
	viewGen int64

	// contractPublicationSource is checked per-capture immutable ancestry, not
	// a cached catalog verdict. Ordinary generation derivations discard it.
	contractPublicationSource *contractPublicationSource

	// managedPayloadGeneration requires fresh lifecycle admission for writes.
	// It is immutable per handle, not shared write authority or a seal verdict.
	managedPayloadGeneration bool

	// analysisViewScoped keys this handle's analysis protocol on its view
	// generation's clock (ViewScopedAnalysis).
	analysisViewScoped bool

	// seal is the write-admission flag for viewGen, shared with every other
	// handle over the same generation. It is nil on the base handle, which is
	// never published and therefore never sealed.
	seal *payloadSeal

	// resolveLane is the resolver-coordination mutex for viewGen, shared with
	// every other handle over the same generation. It is nil on the base
	// handle, which coordinates on the core's own mutex.
	resolveLane *sync.Mutex

	// ownsCore marks the single handle Open returned. It gates teardown:
	// pools, prepared statements and the checkpoint loop belong to the core,
	// and closing them from a derived handle would break every other handle
	// still using the same database.
	ownsCore bool

	// readCtx, when set, is the caller's context the whole-store paged reads
	// (NodesByKinds, DeadCodeCandidates) honour between pages: a handle bound
	// with WithReadContext stops such a read within one page of the context
	// ending, and so releases its WAL snapshot. Nil reads with no deadline.
	readCtx context.Context

	// rebindWaits, when set, limits how long this handle's rebinds wait for the
	// writer in total. Other handles keep their full wait.
	rebindWaits *rebindWaitLimit

	// Pool selection belongs to this read binding, never to the shared core.
	backgroundRead bool

	// analysisPaged enables bounded snapshots only for revision-validated analysis.
	// Resolver and ordinary light sequences retain their single-statement reads.
	analysisPaged bool
	// analysisWriteCtx belongs only to a non-owning bound handle, never the
	// shared core or another caller's ordinary store handle.
	analysisWriteCtx context.Context

	// filterWithdrawn opts this handle into base-corpus withdrawn-prefix
	// filtering (WithWithdrawnFilter). The owning handle returned by Open stays
	// raw (filterWithdrawn == false) so indexers, resolvers, DeltaWriter, and
	// teardown planners always read the complete physical graph.
	// allowedWithdrawn exempts specific prefixes admitted before withdrawal
	// began (AllowingWithdrawn).
	filterWithdrawn  bool
	allowedWithdrawn map[string]struct{}
}

// WithReadContext binds paged reads to ctx. AllNodes, AllNodesLight and AllEdges stop early only with graph.WithCancellableScans.
func (s *Store) WithReadContext(ctx context.Context) *Store {
	if s == nil {
		return nil
	}
	bound := *s
	bound.ownsCore = false
	bound.readCtx = ctx
	bound.backgroundRead = ctx != nil && graph.BackgroundReadPoolRequested(ctx)
	return &bound
}

// BindReadContext implements graph.ReadContextBinder.
func (s *Store) BindReadContext(ctx context.Context) graph.Reader {
	return s.WithReadContext(ctx)
}

var _ graph.ReadContextBinder = (*Store)(nil)

// readPool serves projections that accept explicit background admission.
func (s *Store) readPool() *sql.DB {
	if s.backgroundRead {
		return s.backgroundDB
	}
	return s.db
}

// readContext is the handle's bound read context, or Background.
func (s *Store) readContext() context.Context {
	if s != nil && s.readCtx != nil {
		return s.readCtx
	}
	return context.Background()
}

// Most bound readers require complete results even after cancellation.
func (s *Store) scanContext() context.Context {
	if ctx := s.readContext(); graph.CancellableScansRequested(ctx) {
		return ctx
	}
	return context.Background()
}

// coreless reports a handle with nothing behind it: a nil pointer, or a zero
// Store value whose core was never attached. Both used to be inert wherever a
// method guarded on a nil receiver, because every field lived on Store itself.
// Now that the fields live on storeCore, those guards must also cover a nil
// core or the very next field read panics.
func (s *Store) coreless() bool { return s == nil || s.storeCore == nil }

// Compile-time assertion: *Store satisfies graph.Store.
var _ graph.Store = (*Store)(nil)

// The audit path behind `daemon status --exact`. Asserted here because the
// controller reaches it by optional-interface type assertion: if this store
// stopped satisfying it, --exact would quietly fall back to the counters it
// exists to check rather than failing to compile.
var _ graph.RepoMemoryEstimateScanner = (*Store)(nil)

// Runtime planner-statistics freshness. Asserted here for the same reason: the
// indexer, the resolver and the generation publisher reach it by optional-
// interface type assertion, so a signature drift would silently stop
// refreshing statistics instead of failing to build.
var _ graph.PlannerStatsFreshener = (*Store)(nil)

// ResolveMutex returns the resolver-coordination mutex for the generation this
// handle reads and writes. Held by cross-repo / temporal / external resolver
// passes to serialise edge mutations. Separate from writeMu (which protects
// per-statement write serialisation against SQLITE_BUSY) so the resolver can
// hold it across multi-write batches without blocking unrelated steady-state
// mutations on the same store.
//
// The lane is per generation, and that grain is what the passes holding it
// need. A pass takes it for its whole duration — the resolver's inference
// passes, clone detection, capability / test-edge and external-call synthesis
// are all O(graph) and none of them yields — because the mutations it
// interleaves with are mutations of the graph it is reading. Reads and writes
// through a derived handle are strictly generation-scoped: they neither see
// nor touch the layer below, so two generations' passes cannot interleave with
// each other at all, and one database-wide lane would only price a checkout's
// build at every other checkout's — a lane held for as long as somebody else's
// payload takes.
//
// The base corpus keeps the core's own mutex, so every base mutation — watcher
// reindex, reconciliation, the warmup tail's whole-graph passes — still
// serialises exactly as before.
func (s *Store) ResolveMutex() *sync.Mutex {
	if s.resolveLane != nil {
		return s.resolveLane
	}
	return &s.resolveMu
}

// NeedsRebuild reports that Open dropped an incompatible on-disk database and
// recreated it empty, so the daemon's warm-restart path should force a full
// re-index (bypassing an incremental reconcile that would carry stale state)
// — see cmd/gortex.storeNeedsRebuild, the capability probe this satisfies.
func (s *Store) NeedsRebuild() bool { return s.wiped }

// Open opens (or creates) the SQLite database at path, runs the schema
// migration, and prepares hot statements. The DB is opened with WAL
// journaling and synchronous=NORMAL -- the same durability/throughput
// tradeoff every embedded-SQLite app uses for write-heavy workloads.
//
// Pass ":memory:" for an ephemeral in-process database (handy for
// tests when you don't need on-disk persistence).
//
// By default Open will NOT destroy an incompatible on-disk database: if the
// stored schema version requires a rebuild (a newer build's DB, or an older
// one crossing a rebuild migration) it returns ErrSchemaRebuildRequired and
// leaves the file untouched. Pass WithRebuild to permit the drop-and-recreate
// — only a caller that holds exclusive access to the store may do so (see
// WithRebuild).
func Open(path string, opts ...Option) (*Store, error) {
	var o openOptions
	for _, opt := range opts {
		opt(&o)
	}
	return openStore(path, currentSchemaVersion, schemaMigrations, o)
}

// Option configures Open.
type Option func(*openOptions)

type openOptions struct {
	allowRebuild      bool
	migrationObserver MigrationObserver
	// upgradeContext stops a chunked upgrade between or inside its chunks.
	upgradeContext context.Context
	// conversionChunkRows replaces graphConversionChunkRows when it is set.
	conversionChunkRows int
	upgradeBackup       bool
	upgradeHook         upgradeHook
	// diskAvail reports the free bytes on the volume holding a directory.
	// nil means platform.DiskAvailBytes; tests inject a fixed figure.
	diskAvail func(dir string) (uint64, error)
	// Tests inject a reader-open failure without replacing the writer or gate.
	openReadPool func(string, *sqliteReadGate, int) (*sql.DB, error)
}

// WithRebuild permits Open to drop and recreate an on-disk database whose
// schema version is incompatible (a newer build's, or an older one crossing a
// migration that an in-place ALTER cannot satisfy).
//
// The caller MUST hold exclusive cross-process access to the store file —
// removing a SQLite file another process has open silently splits its state.
// The daemon satisfies this: it takes an exclusive flock on <store>.lock for
// the writable on-disk sqlite lifecycle and passes this option only in that
// branch (see serverstack.NewSharedServer / OpenBackend). Without it, a wipe
// plan yields ErrSchemaRebuildRequired and the file is left intact, so a
// caller that does not hold the lock cannot corrupt a live store. An upgrade
// that converts the graph tables needs the same access; without this option
// Open takes <store>.lock itself for as long as it runs, and returns
// ErrStoreInUse when something else holds it.
func WithRebuild() Option { return func(o *openOptions) { o.allowRebuild = true } }

// WithMigrationObserver reports in-place schema migration boundaries while
// Open is reconciling an existing store. The callback is synchronous and must
// return promptly. It is not called when the store is already current.
func WithMigrationObserver(observer MigrationObserver) Option {
	return func(o *openOptions) { o.migrationObserver = observer }
}

// WithUpgradeContext makes a chunked schema upgrade stop when ctx ends. Open
// then fails with the context's error; the work done so far stays, and the
// next Open continues from it.
func WithUpgradeContext(ctx context.Context) Option {
	return func(o *openOptions) { o.upgradeContext = ctx }
}

// withConversionChunkRows makes a graph conversion copy n rows at a time.
func withConversionChunkRows(n int) Option {
	return func(o *openOptions) { o.conversionChunkRows = n }
}

// WithUpgradeBackup makes Open copy an existing store to
// UpgradeBackupPath(path, oldVersion) before the first pending in-place
// schema step runs, when the volume has room for the copy on top of the
// upgrade itself. Without room, or when the copy fails, the backup is
// skipped and the reason reported to the migration observer (or the log);
// the upgrade still runs. An existing backup of the same version is kept.
//
// Like WithRebuild, the caller MUST hold exclusive cross-process access to
// the store: the copy is consistent only because no other process can write
// the store while it is taken.
func WithUpgradeBackup() Option { return func(o *openOptions) { o.upgradeBackup = true } }

// WithOptions applies opts as one option.
func WithOptions(opts ...Option) Option {
	return func(o *openOptions) {
		for _, opt := range opts {
			if opt != nil {
				opt(o)
			}
		}
	}
}

// withUpgradeHook installs the crash-test hook on the schema transition.
func withUpgradeHook(hook upgradeHook) Option {
	return func(o *openOptions) { o.upgradeHook = hook }
}

// withDiskAvail replaces the free-space probe the upgrade precheck uses.
func withDiskAvail(fn func(dir string) (uint64, error)) Option {
	return func(o *openOptions) { o.diskAvail = fn }
}

// ErrSchemaRebuildRequired is returned by Open when an on-disk database needs a
// destructive rebuild but the caller did not pass WithRebuild (i.e. cannot
// prove it holds the store lock).
var ErrSchemaRebuildRequired = errors.New("store_sqlite: on-disk schema is incompatible and must be rebuilt; reopen with WithRebuild while holding the store lock")

// openWith is Open parameterised by the target schema version, migration
// registry, and rebuild permission so tests can drive the baseline / in-place
// / rebuild arms without mutating package globals. Open passes the package
// defaults (currentSchemaVersion, schemaMigrations) and the WithRebuild flag.
const (
	// Each reader can map a SQLite window and grow its own page cache.
	// Bound each pool and expire connections after a quiet period.
	sqliteMaxOpenConns           = 8
	sqliteBackgroundMaxOpenConns = 2
	sqliteCatalogMaxOpenConns    = 2
	sqliteReaderMaxIdleTime      = 5 * time.Minute
)

// catalogReadDB returns the dedicated metadata reader pool so checkout/catalog
// lookups never queue behind long interactive graph queries. In-memory and
// lightweight stores share one handle.
func (s *Store) catalogReadDB() *sql.DB {
	if s.catalogDB != nil {
		return s.catalogDB
	}
	return s.db
}

func openWith(path string, current int, migrations []schemaMigration, allowRebuild bool) (*Store, error) {
	return openStore(path, current, migrations, openOptions{allowRebuild: allowRebuild})
}

func openWithObserver(path string, current int, migrations []schemaMigration, allowRebuild bool, observe MigrationObserver) (*Store, error) {
	return openStore(path, current, migrations, openOptions{allowRebuild: allowRebuild, migrationObserver: observe})
}

// openStore is Open with the target version, the migration registry and the
// resolved options spelled out, so tests can drive any transition without
// mutating package globals.
func openStore(path string, current int, migrations []schemaMigration, o openOptions) (*Store, error) {
	allowRebuild, observe, hook := o.allowRebuild, o.migrationObserver, o.upgradeHook
	// Refuse unsupported newer schemas before a writer connection can change
	// journal mode or checkpoint their WAL. WithRebuild does not override this.
	probe, err := probeStoreSchema(path)
	if err != nil {
		return nil, err
	}
	if err := probe.refuseNewer(current); err != nil {
		return nil, err
	}
	unlock, err := lockStoreForUpgrade(&probe, current, migrations, o)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Size a pending in-place upgrade while the store is still untouched: a
	// refusal here leaves the file byte-identical. The writer handle below
	// re-plans from its own read of the version; this plan only sizes. An
	// upgrade that has started is never refused: part of it is done, what is
	// left cannot be told apart from the whole, and no other version opens the
	// store any more. A disk that does fill up stops it cleanly.
	if probe.upgrading == 0 {
		if space, pending := measureUpgradeSpace(probe, current, planSchemaMigrationWith(probe.stored, current, migrations), o.diskAvail); pending {
			if err := space.refuseShort(); err != nil {
				return nil, err
			}
			if o.upgradeBackup {
				backupBeforeUpgrade(space, observe, hook)
			}
		}
	}

	// Pragmas: WAL + synchronous=NORMAL is the standard write-heavy
	// embedded tradeoff. cache_size(-32768) gives each pooled connection a
	// 32 MiB page cache; temp_store(MEMORY) keeps GROUP BY / ORDER BY scratch
	// off disk; mmap_size(256 MiB) lets reads fault pages straight from the
	// OS page cache instead of copying through SQLite's. These materially
	// speed the resolver/query phases on a large graph.
	//
	// journal_size_limit(64 MiB) caps the -wal high-water mark: after any
	// checkpoint SQLite truncates the WAL back down to this size instead of
	// leaving it at whatever it grew to. Without it the WAL only ratchets
	// up (a passive checkpoint reuses the file in place, never shrinking
	// it), which is how a 535 MB DB ends up with an 11 GB -wal. This bounds
	// the file even between the explicit TRUNCATE checkpoints runCheckpointLoop
	// issues, and even if that loop is not running.
	installSQLiteSleepGauge()
	installWALCopyPause()
	// Best effort: a store that misses the stamp is an ordinary
	// auto_vacuum=NONE store, and any real open failure is reported below.
	_ = stampNewStoreAutoVacuum(path)
	writerDSN := sqliteWriterDSN(path)
	db, err := openSQLiteWriterDB(writerDSN)
	if err != nil {
		return nil, fmt.Errorf("sqlite open: %w", err)
	}
	// The canonical initialization/runtime writer handle owns exactly one
	// physical connection. This matches SQLite's single-writer model and keeps
	// a writer slot available even when every query-pool connection is busy.
	// A separate bounded query pool is opened after schema reconciliation.
	configureWriterPool(db)

	// Recheck on the writer handle before applying schemaSQL, including for
	// shared in-memory stores and a version changed after the read-only probe.
	// Only known older rebuild boundaries may use destructive rebuild authority.
	// The daemon holds an exclusive store.lock around Open and that rebuild.
	stored, err := readUserVersion(db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite read schema version: %w", err)
	}
	conversion, err := readGraphConversion(db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite read graph conversion: %w", err)
	}
	if conversion != nil && stored <= current {
		// An interrupted upgrade stamped its target already; what is left of
		// it is planned from the version it started at.
		stored = conversion.fromVersion
	}
	plan := planSchemaMigrationWith(stored, current, migrations)
	if plan.err != nil {
		_ = db.Close()
		return nil, plan.err
	}
	// A rebuild migration applies to an existing pre-versioning database, but
	// not to the brand-new empty file sql.Open just created. Distinguish those
	// two user_version=0 cases before requiring destructive-rebuild authority.
	// An existing nodes/edges schema may already contain derived topology and
	// must take the conservative rebuild path even when its current row count is
	// zero; absence of both tables is the only safe fresh-store proof.
	if stored == 0 && plan.wipe && !isMemoryPath(path) {
		existing, probeErr := hasGraphStoreTables(db)
		if probeErr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite probe existing graph schema: %w", probeErr)
		}
		if !existing {
			plan = schemaPlan{stamp: true}
		}
	}
	didWipe := false
	if plan.wipe && !isMemoryPath(path) {
		// Refuse the destructive rebuild unless the caller proved it holds
		// exclusive access (WithRebuild). This keeps the file safe even if a
		// future caller reaches a wipe plan without the daemon's store lock.
		if !allowRebuild {
			_ = db.Close()
			return nil, ErrSchemaRebuildRequired
		}
		if err := db.Close(); err != nil {
			return nil, fmt.Errorf("sqlite close for rebuild: %w", err)
		}
		if err := removeStoreFiles(path); err != nil {
			return nil, fmt.Errorf("sqlite rebuild: %w", err)
		}
		_ = stampNewStoreAutoVacuum(path)
		db, err = openSQLiteWriterDB(writerDSN)
		if err != nil {
			return nil, fmt.Errorf("sqlite reopen for rebuild: %w", err)
		}
		configureWriterPool(db)
		didWipe = true
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite schema: %w", err)
	}
	if err := ensureBareOwnerTargetIntent(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite bare owner journal: %w", err)
	}
	// Add the promoted node columns to databases created before they
	// existed (CREATE TABLE IF NOT EXISTS won't alter an existing table).
	// Must run before prepare(), whose node INSERT references the promoted
	// columns too.
	if err := ensureNodeColumns(db, "nodes"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite node columns: %w", err)
	}
	// clone_shingles gained the compact finalized signature/token projection
	// in schema v5. CREATE TABLE IF NOT EXISTS cannot add those columns to a
	// dirty pre-release v5 store, so reconcile them explicitly before any
	// prepared statement or clone pass can touch the sidecar.
	if err := ensureCloneCorpusColumns(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite clone corpus columns: %w", err)
	}
	// nodes.is_stub generated column — see ensureNodeGeneratedColumns for why
	// this is a separate function from ensureNodeColumns above.
	if err := ensureNodeGeneratedColumns(db, "nodes"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite node generated columns: %w", err)
	}
	// Same treatment for an edges table that still has its texts: the upgrade
	// steps below and the conversion read these columns. The current form has
	// all of its columns from the start.
	if text, err := textEdges(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite edge layout: %w", err)
	} else if text {
		if err := ensureEdgeColumns(db, "edges"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite edge columns: %w", err)
		}
	}
	// Backfill the FTS rowid sidecar for databases built before it existed,
	// so the first incremental UpsertSymbolFTS on an already-indexed symbol
	// can do its O(log n) docid delete instead of leaking a duplicate row.
	// One-time; a no-op once the map is populated or the FTS index is empty.
	if err := backfillSymbolFTSRowidMap(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite fts rowid backfill: %w", err)
	}
	// Same one-time compatibility bridge for content rows written before the
	// indexed ownership sidecar existed. Steady-state opens observe a non-empty
	// map and skip the virtual-table scan.
	if err := backfillContentFTSRowidMap(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite content fts rowid backfill: %w", err)
	}

	// Apply any in-place migration steps. The version stamp is deliberately
	// deferred until every migration-dependent postcondition below succeeds:
	// core/sidecar indexes exist and any required analysis invalidation has
	// completed. PRAGMA user_version is the next
	// Open's sole completion marker; publishing it earlier would let a crash or
	// failure in that tail suppress the required repair forever.
	// Fresh and pre-versioning (stored==0) stores run the in-place steps too —
	// they are idempotent and no-op on an empty or already-clean store — so the
	// first in-place migration ships without forcing every non-daemon Open to
	// pass WithRebuild. A wipe plan carries no in-place steps, and after a wipe
	// the store is empty and the daemon's normal indexing repopulates it.
	if plan.stamp {
		upgrade := schemaUpgrade{steps: plan.inPlace, from: stored, version: current, observe: observe, hook: hook,
			ctx: o.upgradeContext, chunkRows: o.conversionChunkRows, resume: conversion, shared: !probe.locked && !o.allowRebuild && !isMemoryPath(path)}
		if err := upgrade.apply(db); err != nil {
			_ = db.Close()
			err = upgradeSpaceError(err, path, stored, current)
			if upgrade.converting {
				err = graphConversionError(err, probe.filename, stored, current)
			}
			return nil, fmt.Errorf("sqlite schema migrate: %w", err)
		}
	}
	// Both index sets are created after the pending steps, for two different
	// reasons. The core indexes because the v16 step rebuilds nodes and edges,
	// and dropping a table takes its indexes with it. The sidecar ones because
	// they span columns a step introduces — view_gen (v15) and the vector
	// ownership columns the v10 rebuild adds. On current and fresh stores both
	// calls are idempotent no-ops.
	if err := createGraphCoreIndexes(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite core index: %w", err)
	}
	// Not in schemaSQL: replacing the edges table fails while a view names it.
	if _, err := db.Exec(edgesTextViewDDL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite edges view: %w", err)
	}
	if _, err := db.Exec(`ANALYZE sqlite_schema`); err != nil { // creates sqlite_stat1
		_ = db.Close()
		return nil, fmt.Errorf("sqlite statistics table: %w", err)
	}
	if err := pinGenerationKeyStats(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite generation key statistics: %w", err)
	}
	if plan.stamp {
		hook.at(upgradeIndexRecreation, current)
	}
	if err := createSidecarIndexes(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite sidecar index: %w", err)
	}
	if current >= contractBoundaryUnacceptedIndexSchemaVersion && !planHasInPlaceVersion(plan.inPlace, contractBoundaryUnacceptedIndexSchemaVersion) {
		tx, err := db.Begin()
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite contract boundary index tx: %w", err)
		}
		if err := createContractBoundaryUnacceptedIndex(tx); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, fmt.Errorf("sqlite contract boundary unaccepted index: %w", err)
		}
		if err := tx.Commit(); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite contract boundary index commit: %w", err)
		}
	}
	// Only a fully known transition whose every step explicitly preserves
	// analysis can retain the active generation (e.g. the additive v41 index).
	// Older/mixed/unknown graph shapes keep conservative invalidation.
	if stored != current && !plan.preservesAnalysis(stored, current) {
		if _, err := db.Exec(`UPDATE analysis_generations SET state = ? WHERE generation_id IN (SELECT generation_id FROM analysis_active_generation)`, analysisGenerationStale); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite stale analysis generation after migration: %w", err)
		}
		if _, err := db.Exec(`DELETE FROM analysis_active_generation`); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite clear active analysis generation after migration: %w", err)
		}
	}
	// The stamp is the final durable schema-transition success marker. Every
	// preceding operation is idempotent, so an interruption before this point
	// leaves the old version and safely retries the transition on the next Open.
	if plan.stamp {
		hook.at(upgradeBeforeStamp, current)
		if err := finishGraphConversion(db, current); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite stamp schema version: %w", err)
		}
	}

	readDB, backgroundDB, catalogDB := db, db, db
	opened := false
	defer func() {
		if !opened {
			_ = closeSQLitePools(readDB, backgroundDB, catalogDB, db)
		}
	}()
	var readGate *sqliteReadGate
	if !isMemoryPath(path) {
		if sqliteReadGateEnabled() {
			readGate = newSQLiteReadGate()
		}
		openReadPool := o.openReadPool
		if openReadPool == nil {
			openReadPool = openSQLiteReadPool
		}
		readDB, err = openReadPool(path, readGate, min(sqliteMaxOpenConns, runtime.NumCPU()))
		if err != nil {
			return nil, fmt.Errorf("sqlite open interactive read pool: %w", err)
		}
		backgroundDB, err = openReadPool(path, readGate, sqliteBackgroundMaxOpenConns)
		if err != nil {
			return nil, fmt.Errorf("sqlite open background read pool: %w", err)
		}
		catalogDB, err = openReadPool(path, readGate, sqliteCatalogMaxOpenConns)
		if err != nil {
			return nil, fmt.Errorf("sqlite open catalog read pool: %w", err)
		}
	}

	// The handle openWith returns owns the core: it is the only one allowed to
	// close the pools and prepared statements. Handles derived later by
	// AtGeneration share this core and leave teardown to this one.
	s := &Store{
		storeCore: &storeCore{
			db: readDB, backgroundDB: backgroundDB, catalogDB: catalogDB, writerDB: db,
			readGate: readGate, dbPath: path, wiped: didWipe,
		},
		ownsCore: true,
	}
	// Initialise the bundle cache at construction so its pointer is
	// never written after Open — concurrent SearchSymbolBundles reads
	// and SetBundleFingerprints writes then race only on the cache's
	// own mutex-guarded maps, not on the Store field. The cache stays
	// inert (every lookup a miss) until the daemon supplies fingerprints.
	s.bundles = newBundleCache()
	s.installWriterCacheCounters()
	if err := s.initAnalysisGenerationState(); err != nil {
		return nil, fmt.Errorf("sqlite analysis generation state: %w", err)
	}
	if err := s.loadRepoWork(); err != nil {
		return nil, fmt.Errorf("sqlite load work-outstanding records: %w", err)
	}
	if err := s.prepare(); err != nil {
		return nil, fmt.Errorf("sqlite prepare: %w", err)
	}
	watchHolds(s.storeCore)
	// A populated store opened without planner statistics would plan blind
	// until its next cold bulk load; backfill sqlite_stat1 once here. The
	// repair ran on a writer connection, so all reader pools are recycled
	// to see the new statistics (see recycleStatsReadPools), and the
	// freshness ledger is stamped so the first runtime check does not pay a
	// second ANALYZE for statistics that were just rebuilt.
	if repaired, reason := healPlannerStats(db); repaired {
		// Stamp first, recycle last, and the reason is the recycle's — not the
		// stamp's. The stamp reads repo_index_state through the READ pool,
		// which checks out a connection that predates the repair and still
		// caches the pre-repair statistics. Running the recycle after it is
		// what retires that connection along with every other one open at
		// this point; ordered the other way round, the stamp's own connection
		// would be the newest idle entry in a pool the recycle had already
		// cleared. Nothing about the counter read itself depends on the
		// order — repo_index_state is not one of the critical indexes.
		s.stampPlannerStatsRefresh(context.Background(), "open_repair:"+reason)
		s.recycleStatsReadPools()
	}
	// In-memory databases have no WAL file to drain, so the periodic
	// checkpoint is pointless there (and would leak a goroutine per
	// short-lived test store). Only run it for on-disk stores.
	if !strings.Contains(path, ":memory:") {
		s.stopCheckpoint = make(chan struct{})
		s.checkpointDone = make(chan struct{})
		go s.runCheckpointLoop(walCheckpointInterval)
		s.startEdgeTextWorker()
	}
	// Start the whole-database maintenance lane with the store rather than with
	// the first publish that needs it — see startMaintenanceLane for why the
	// worker's birthplace matters. Unconditional, unlike the checkpoint loop
	// above: an in-memory store has no WAL to drain, but it does have the one
	// sqlite_stat1 a publish can outgrow. Last, so no failed Open above leaves
	// a worker behind a closed pool.
	s.startMaintenanceLane()
	opened = true
	return s, nil
}

func hasGraphStoreTables(db *sql.DB) (bool, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('nodes','edges')`).Scan(&count)
	return count > 0, err
}

// walCheckpointInterval is how often runCheckpointLoop passively drains WAL
// frames into the main database. PASSIVE never waits for long readers and does
// not shrink the file; explicit/final checkpoints use TRUNCATE instead. One
// minute instead of five: an attempt is a non-blocking TryLock that costs
// nothing when there is nothing to copy, and a shorter interval narrows the
// backlog a later reclaim or close has to drain.
const (
	walCheckpointInterval = time.Minute
	// walCheckpointTimeout bounds explicit maintenance pool acquisition,
	// contention retry, and SQLite execution. Ordinary Close allows slow
	// checkpoint I/O to finish before closing the connection pools.
	walCheckpointTimeout = 10 * time.Second
	// The periodic path is best-effort and one-shot. Its gate acquisition is a
	// non-blocking TryLock; this context only protects an unexpected writer-pool
	// wait or a slow driver call.
	walPassiveCheckpointTimeout = 1 * time.Second
	// A deferred periodic checkpoint must not disappear for another whole
	// interval. Retry promptly, then exponentially cap contention traffic so a
	// long bulk writer or read snapshot cannot create a polling storm.
	walCheckpointRetryInitial = 1 * time.Second
	walCheckpointRetryMax     = 30 * time.Second
)

var errWALCheckpointDeferredBulk = errors.New("store_sqlite: WAL checkpoint deferred while bulk writer is pinned")

type walCheckpointResult struct {
	Busy               int
	WALFrames          int
	CheckpointedFrames int
}

func (r walCheckpointResult) incomplete() bool {
	return r.Busy != 0 || r.CheckpointedFrames < r.WALFrames
}

const sqliteCheckpointBusyTimeoutMillis = 100

func sqliteCheckpointDSN(path string) string {
	// mmap_size(0): checkpoint connections only copy WAL frames back to the
	// main file and gain nothing from a read mapping, while an idle one held
	// until Close (passiveCheckpointer, the reclaim's ckptDB) would keep a
	// Windows MapViewOfFile view alive, and a mapped view makes NTFS refuse
	// (silently, through SQLite's winTruncate) to shrink the file after
	// incremental_vacuum.
	params := fmt.Sprintf("_pragma=busy_timeout(%d)&", sqliteCheckpointBusyTimeoutMillis) +
		sqlitePerConnectionPragmasBase + "&_pragma=mmap_size(0)" +
		"&_pragma=journal_size_limit(67108864)&_pragma=wal_autocheckpoint(0)"
	return sqliteDSN(path, params)
}

// runCheckpointLoop attempts one non-blocking PASSIVE checkpoint per interval.
// Transient deferrals retry on a bounded 1s..30s exponential cadence rather
// than disappearing until the next tick. One reusable timer and
// goroutine-local state prevent retry goroutine/timer storms.
var errGenerationBulkCheckpointCoordination = errors.New("store_sqlite: generation bulk checkpoint coordination")

// beginBackgroundCheckpointAttempt registers the one background checkpoint
// attempt. It is refused (errWALCheckpointDeferredBulk) while a generation
// bulk window holds the lease, (errWALCheckpointInFlight) while another
// attempt runs or a bulk durability checkpoint is reserved, and — for a yielding
// attempt with a build-lane predicate installed — while a mutation cycle holds
// the lane (errWALCheckpointYieldedToCycle); a yielding attempt is also
// cancelled with that cause when a cycle takes the lane (see
// checkpoint_cycle_yield.go).
func (s *Store) beginBackgroundCheckpointAttempt(policy checkpointCyclePolicy) (*backgroundCheckpointAttempt, error) {
	return s.beginCheckpointAttempt(policy, false)
}

func (s *Store) beginCheckpointAttempt(policy checkpointCyclePolicy, reclaim bool) (*backgroundCheckpointAttempt, error) {
	yieldPolicy := policy == checkpointYieldsToCycle || policy == checkpointOverridesLease
	yields := yieldPolicy && s.cycleYieldEnabled()
	overridesLease := policy == checkpointOverridesLease || policy == checkpointOverridesLeaseAndCycle
	if yields && s.buildLaneBusy() {
		return nil, errWALCheckpointYieldedToCycle
	}
	if s.firstLoadCopies(time.Now()) {
		return nil, errWALCheckpointDeferredBulk
	}
	// Let background PASSIVE finish so SQLite can record WAL backfill progress.
	// Shutdown, generation bulk admission and (for a yielding attempt) a
	// mutation cycle cancel the attempt explicitly.
	base, timeoutCancel := context.WithCancel(context.Background())
	ctx, cancel := context.WithCancelCause(base)
	attempt := &backgroundCheckpointAttempt{
		ctx:           ctx,
		cancel:        cancel,
		timeoutCancel: timeoutCancel,
		done:          make(chan struct{}),
		copy:          &walCopyAttempt{},
		started:       time.Now(),
		reclaim:       reclaim,
	}

	if reclaim {
		attempt.ctx = context.WithValue(ctx, walReclaimAttemptKey{}, attempt)
	}

	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	reserved := coordination.foregroundReserved.Load()
	if reserved || (coordination.generationLease != 0 && !overridesLease) || coordination.active != nil {
		refusal := errWALCheckpointDeferredBulk
		if reserved || coordination.generationLease == 0 || overridesLease {
			refusal = errWALCheckpointInFlight
		}
		coordination.mu.Unlock()
		cancel(refusal)
		timeoutCancel()
		return nil, refusal
	}
	coordination.active = attempt
	coordination.mu.Unlock()

	// Capture lifecycle ownership before launching either watcher. A late
	// watcher belongs to this admitted shutdown channel, not a later one.
	stop := s.stopCheckpoint
	// The daemon may install its predicate after this attempt starts. Select
	// the watcher by policy; it checks current enablement on every poll.
	if yieldPolicy {
		go s.watchBuildLane(attempt, stop)
		return attempt, nil
	}
	go func() {
		select {
		case <-stop:
			cancel(context.Canceled)
		case <-attempt.done:
		}
	}()
	return attempt, nil
}

func (s *Store) finishBackgroundCheckpointAttempt(attempt *backgroundCheckpointAttempt) {
	if attempt == nil {
		return
	}
	attempt.finishOnce.Do(func() {
		attempt.timeoutCancel()
		attempt.cancel(context.Canceled)

		coordination := &s.backgroundCheckpoint
		coordination.mu.Lock()
		if coordination.active == attempt {
			coordination.active = nil
		}
		coordination.mu.Unlock()
		close(attempt.done)
	})
}

// reserveForegroundCheckpoint admits one bulk durability checkpoint: it
// refuses new background attempts, then waits for the active one (if any) to
// finish without cancelling it. A background PASSIVE or reclaim pass holds the
// WAL checkpoint lock until it returns, so a TRUNCATE started beside it only
// sees SQLITE_BUSY; cancelling the pass instead would throw away the backfill
// it already copied. The reserved flag also makes the copy pacer stop pausing
// or budgeting that pass, so the wait is the pass's own copy time. It is taken
// before writeMu, so the attempt can still finish its writer-gated steps.
// On error the reservation is not held.
func (s *Store) reserveForegroundCheckpoint(ctx context.Context) error {
	coordination := &s.backgroundCheckpoint
	if err := coordination.foregroundGate.LockContext(ctx); err != nil {
		return err
	}
	coordination.mu.Lock()
	coordination.foregroundReserved.Store(true)
	attempt := coordination.active
	coordination.mu.Unlock()
	if attempt == nil {
		return nil
	}
	select {
	case <-attempt.done:
		return nil
	case <-ctx.Done():
		s.releaseForegroundCheckpoint()
		return ctx.Err()
	}
}

func (s *Store) releaseForegroundCheckpoint() {
	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	coordination.foregroundReserved.Store(false)
	coordination.mu.Unlock()
	coordination.foregroundGate.Unlock()
}

func (s *Store) runBackgroundCheckpointAttempt(run func(context.Context) (complete, retry bool)) (complete, retry bool) {
	return s.runBackgroundCheckpointAttemptWith(checkpointYieldsToCycle, run)
}

// runBackgroundCheckpointAttemptWith is runBackgroundCheckpointAttempt with
// an explicit build-lane policy (checkpoint_cycle_yield.go).
func (s *Store) runBackgroundCheckpointAttemptWith(policy checkpointCyclePolicy, run func(context.Context) (complete, retry bool)) (complete, retry bool) {
	attempt, err := s.beginBackgroundCheckpointAttempt(policy)
	if err != nil {
		return false, true
	}
	defer s.finishBackgroundCheckpointAttempt(attempt)

	complete, retry = run(attempt.ctx)
	if cause := context.Cause(attempt.ctx); errors.Is(cause, errWALCheckpointDeferredBulk) || errors.Is(cause, errWALCheckpointYieldedToCycle) {
		return false, true
	}
	return complete, retry
}

func (s *Store) acquireGenerationBulkCheckpointLease() (generationBulkCheckpointLease, error) {
	return s.acquireGenerationBulkCheckpointLeaseContext(context.Background())
}

func (s *Store) acquireGenerationBulkCheckpointLeaseContext(ctx context.Context) (generationBulkCheckpointLease, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	if coordination.generationLease != 0 {
		coordination.mu.Unlock()
		return 0, errGenerationBulkCheckpointCoordination
	}
	coordination.nextLease++
	if coordination.nextLease == 0 {
		coordination.nextLease++
	}
	lease := generationBulkCheckpointLease(coordination.nextLease)
	coordination.generationLease = lease
	attempt := coordination.active
	if attempt != nil {
		attempt.cancel(errWALCheckpointDeferredBulk)
	}
	coordination.mu.Unlock()

	if attempt == nil {
		return lease, nil
	}
	wait := s.passiveCheckpointWindow()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-attempt.done:
		return lease, nil
	case <-ctx.Done():
		s.releaseGenerationBulkCheckpointLease(lease)
		return 0, ctx.Err()
	case <-timer.C:
		s.releaseGenerationBulkCheckpointLease(lease)
		return 0, fmt.Errorf("%w: background PASSIVE did not stop within %s", errGenerationBulkCheckpointCoordination, wait)
	}
}

func (s *Store) bindGenerationBulkCheckpointLease(lease generationBulkCheckpointLease, generationID int64) bool {
	if lease == 0 || generationID <= 0 {
		return false
	}
	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	defer coordination.mu.Unlock()
	if coordination.generationLease != lease || coordination.boundGeneration != 0 {
		return false
	}
	coordination.boundGeneration = generationID
	return true
}

func (s *Store) takeGenerationBulkCheckpointLease(generationID int64) generationBulkCheckpointLease {
	if generationID <= 0 {
		return 0
	}
	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	defer coordination.mu.Unlock()
	if coordination.boundGeneration != generationID {
		return 0
	}
	lease := coordination.generationLease
	coordination.boundGeneration = 0
	return lease
}

func (s *Store) takeBoundGenerationBulkCheckpointLease() generationBulkCheckpointLease {
	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	defer coordination.mu.Unlock()
	lease := coordination.generationLease
	coordination.boundGeneration = 0
	return lease
}

func (s *Store) releaseGenerationBulkCheckpointLease(lease generationBulkCheckpointLease) bool {
	if lease == 0 {
		return false
	}
	coordination := &s.backgroundCheckpoint
	coordination.mu.Lock()
	defer coordination.mu.Unlock()
	if coordination.generationLease != lease || coordination.boundGeneration != 0 {
		return false
	}
	coordination.generationLease = 0
	// The window held the reclaim off; let it try at its next poll rather
	// than after whatever backoff it was on.
	s.walReclaimNudged.Store(true)
	return true
}

func (s *Store) checkpointWALPassiveBackgroundOutcomeContext(ctx context.Context, db *sql.DB) (complete, retry bool) {
	out := s.passiveCheckpointResultContext(ctx, db)
	return out.complete, out.retry
}

func (s *Store) runCheckpointLoop(interval time.Duration) {
	walPath, pressureBytes := sqliteWALPressureTarget(s.db, s.dbPath, sqliteWALAutoCheckpointPages())
	schedule := newWALCheckpointSchedule(time.Now(), interval, pressureBytes)
	schedule.passive = &s.walPassive
	checkpoint := passiveCheckpointer{store: s}
	// The bounded reclaim runs beside the PASSIVE loop on its own goroutine
	// and is joined by this loop's cleanup, so Close's stopCheckpointLoop
	// still guarantees no checkpoint of either kind is in flight.
	stopReclaim := s.startWALReclaimLoop(walPath)
	stopRowCounters := s.startRowCounterInstaller()
	s.runCheckpointLoopWithAttemptAndCleanup(
		walPressurePollInterval,
		walCheckpointRetryInitial,
		walCheckpointRetryMax,
		func() bool {
			return schedule.attemptYielding(time.Now(), walPath, s.cycleLane(), checkpoint.run)
		},
		func() {
			stopReclaim()
			stopRowCounters()
			checkpoint.close()
		},
	)
}

// checkpointWALPassiveBackgroundOutcome runs a periodic checkpoint on its own
// connection pool. It deliberately does not take writeMu: PASSIVE may copy a
// finite committed WAL snapshot while a writer appends later frames, and a
// large copy must not hold the application's sole writer or write gate.
// Shutdown is the only cancellation boundary so SQLite can durably advance
// nBackfill instead of repeatedly abandoning the same copied prefix.
func (s *Store) checkpointWALPassiveBackgroundOutcome(db *sql.DB) (complete, retry bool) {
	ctx, cancel := context.WithCancel(context.Background())
	queryDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-s.stopCheckpoint:
			cancel()
		case <-queryDone:
		}
	}()

	result, err := checkpointWALOnceOn(ctx, db, "PASSIVE")
	ctxErr := ctx.Err()
	close(queryDone)
	cancel()
	<-watchDone
	if err == nil {
		return true, false
	}
	select {
	case <-s.stopCheckpoint:
		return false, false
	default:
	}
	log.Print(passiveCheckpointReport(result, err, ctxErr))
	return false, shouldRetryPassiveCheckpoint(err, ctxErr)
}

const (
	walPressurePollInterval     = 5 * time.Second
	walPressureUnchangedRecheck = 30 * time.Second
)

type walPressureGate struct {
	thresholdBytes int64
	last           sqliteWALFileState
	lastValid      bool
	lastComplete   time.Time
	deferUntil     time.Time
}

func (g *walPressureGate) due(now time.Time, walPath string) bool {
	if g.thresholdBytes <= 0 || now.Before(g.deferUntil) {
		return false
	}
	state, found, err := readSQLiteWALFileState(walPath)
	if err != nil {
		// A stat failure must not turn pressure control off. The SQL attempt is
		// context-bounded and its own result chooses prompt versus ordinary retry.
		return true
	}
	if !found || state.size <= g.thresholdBytes {
		g.last, g.lastValid = state, found
		return false
	}
	return !g.lastValid || state != g.last || g.lastComplete.IsZero() || now.Sub(g.lastComplete) >= walPressureUnchangedRecheck
}

func (g *walPressureGate) markComplete(now time.Time, walPath string) {
	state, found, err := readSQLiteWALFileState(walPath)
	if err != nil {
		g.lastValid = false
	} else {
		g.last, g.lastValid = state, found
	}
	g.lastComplete = now
	g.deferUntil = time.Time{}
}

type walCheckpointSchedule struct {
	gate         walPressureGate
	interval     time.Duration
	nextPeriodic time.Time
	// cycle is the build-lane deferral episode (checkpoint_cycle_yield.go).
	cycle      cycleDeferral
	stoodAside walReclaimSkipLog
	passive    *walPassiveState // installed only by the real background producer
}

func newWALCheckpointSchedule(now time.Time, interval time.Duration, thresholdBytes int64) walCheckpointSchedule {
	return walCheckpointSchedule{
		gate:         walPressureGate{thresholdBytes: thresholdBytes},
		interval:     interval,
		nextPeriodic: now.Add(interval),
	}
}

// attempt runs a checkpoint only at an ordinary periodic boundary or after the
// WAL crosses its pressure line. An incomplete attempt never marks the file
// snapshot, so a pinned reader gets the existing prompt exponential retry even
// when the WAL's size and mtime do not change.
func (s *walCheckpointSchedule) attempt(now time.Time, walPath string, checkpoint func() (complete, retry bool)) bool {
	return s.attemptYielding(now, walPath, cycleLane{}, func(bool) (bool, bool) { return checkpoint() })
}

// attemptYielding is attempt with the build lane consulted (see
// checkpoint_cycle_yield.go): a due attempt is deferred — without backoff,
// to the next poll — while a mutation cycle holds the lane, until the lane
// has kept it off for the bound without WAL progress and the WAL is above its
// threshold, when one forced (non-yielding, writer-free, paced) PASSIVE runs,
// even over the reclaim's threshold. An attempt a cycle cut short counts
// toward the same bound and does not back off either.
func (s *walCheckpointSchedule) attemptYielding(now time.Time, walPath string, lane cycleLane, checkpoint func(forced bool) (complete, retry bool)) bool {
	if now.Before(s.nextPeriodic) && !s.gate.due(now, walPath) {
		return false
	}
	if owned, policyBytes, threshold := lane.reclaimOwner(walPath); owned && !s.cycle.starvedPast(now, lane) {
		if s.passive != nil {
			s.passive.update(func(st *WALPassiveStats) { st.StoodAsideReclaim++; st.LastOutcome = "stood_aside_reclaim" })
		}
		logPassiveReclaimStandAside(&s.stoodAside, now, policyBytes, threshold)
		// Over the reclaim's threshold the reclaim backfills and resets the
		// log itself; a long PASSIVE here would only hold the one background
		// checkpoint slot and refuse it (checkpoint_lease) for the length of
		// the copy.
		return false
	}
	run, forced := s.cycle.decide(now, lane.busy(), lane.maxDeferral, lane.progressMark, func() bool { return s.gate.over(walPath) })
	if !run {
		lane.noteDeferral()
		if s.passive != nil {
			s.passive.deferred(now, true)
		}
		logCycleDeferral(&s.cycle, now)
		return false
	}
	if forced {
		lane.noteForced()
		logCycleForced(&s.cycle, now)
	}
	if s.passive != nil {
		s.passive.endDeferral(now)
	}
	complete, retry := checkpoint(forced)
	if !complete && !forced && lane.busy() {
		// A cycle took the lane mid-attempt (or refused it at the start):
		// neither a failure nor contention the checkpoint caused.
		s.cycle.yielded(now)
		if s.passive != nil {
			s.passive.deferred(now, false)
		}
		return false
	}
	s.cycle.ran()
	if complete {
		s.gate.markComplete(now, walPath)
		s.nextPeriodic = now.Add(s.interval)
		return false
	}
	if retry {
		return true
	}
	// Permanent driver/I/O errors retain the historical ordinary interval;
	// they neither mark an incomplete WAL as drained nor spin every poll.
	next := now.Add(s.interval)
	s.gate.deferUntil = next
	s.nextPeriodic = next
	return false
}

func (s *Store) runCheckpointLoopWithAttempt(
	interval, retryInitial, retryMax time.Duration,
	attempt func() bool,
) {
	s.runCheckpointLoopWithAttemptAndCleanup(interval, retryInitial, retryMax, attempt, nil)
}

func (s *Store) runCheckpointLoopWithAttemptAndCleanup(
	interval, retryInitial, retryMax time.Duration,
	attempt func() bool,
	cleanup func(),
) {
	defer close(s.checkpointDone)
	if cleanup != nil {
		// Registered after checkpointDone so LIFO defer order closes the
		// checkpoint pool before Close may tear down the main pools.
		defer cleanup()
	}
	if retryInitial <= 0 {
		retryInitial = walCheckpointRetryInitial
	}
	if retryMax < retryInitial {
		retryMax = retryInitial
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	retryDelay := retryInitial
	for {
		select {
		case <-s.stopCheckpoint:
			return
		case <-timer.C:
			// If shutdown and the timer become ready together, prefer shutdown
			// before starting another SQLite call.
			select {
			case <-s.stopCheckpoint:
				return
			default:
			}
			delay := interval
			if attempt() {
				delay = retryDelay
				retryDelay = growWALCheckpointRetry(retryDelay, retryMax)
			} else {
				retryDelay = retryInitial
			}
			timer.Reset(delay)
		}
	}
}

func growWALCheckpointRetry(current, maximum time.Duration) time.Duration {
	if current <= 0 {
		return maximum
	}
	if current >= maximum || current > maximum-current {
		return maximum
	}
	return current * 2
}

func (s *Store) passiveCheckpointWindow() time.Duration {
	if s.passiveCheckpointTimeout > 0 {
		return s.passiveCheckpointTimeout
	}
	return walPassiveCheckpointTimeout
}

// checkpointWALPassive returns true only when the next periodic attempt should
// happen on the prompt retry cadence. Permanent driver/I/O errors remain on the
// ordinary interval; contention, deadlines and measured incomplete drains do
// not silently wait five minutes.
func (s *Store) checkpointWALPassive() bool {
	_, retry := s.checkpointWALPassiveOutcome()
	return retry
}

// checkpointWALPassiveOutcome separates a complete drain from retry policy so
// the pressure gate never treats a partial busy=0 checkpoint as serviced.
func (s *Store) checkpointWALPassiveOutcome() (complete, retry bool) {
	if !s.writeMu.TryLock() {
		log.Printf("store_sqlite: wal checkpoint deferred mode=PASSIVE reason=writer_gate")
		return false, true
	}
	defer s.writeMu.Unlock()
	if s.bulkConn != nil {
		log.Printf("store_sqlite: wal checkpoint deferred mode=PASSIVE reason=bulk_writer")
		return false, true
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.passiveCheckpointWindow())
	defer cancel()

	// Acquire the writer connection separately from running the PRAGMA. A
	// single QueryRowContext folds pool acquisition, execution and scanning
	// into one call, so its deadline cannot tell "never started" from "was
	// running". Only a failure to acquire proves the checkpoint never ran, and
	// that is the case worth reporting as a deferral rather than a result.
	conn, err := s.writerDB.Conn(ctx)
	if err != nil {
		log.Printf("store_sqlite: wal checkpoint deferred mode=PASSIVE reason=writer_busy error=%q", err)
		return false, shouldRetryPassiveCheckpoint(err, ctx.Err())
	}
	defer func() { _ = conn.Close() }()

	result, err := checkpointWALOnceOn(ctx, conn, "PASSIVE")
	if err == nil {
		return true, false
	}
	log.Print(passiveCheckpointReport(result, err, ctx.Err()))
	return false, shouldRetryPassiveCheckpoint(err, ctx.Err())
}

func shouldRetryPassiveCheckpoint(err, ctxErr error) bool {
	return errors.Is(err, errSQLiteCheckpointIncomplete) ||
		errors.Is(err, context.DeadlineExceeded) ||
		ctxErr != nil ||
		isSQLiteBusyErr(err)
}

// passiveCheckpointReport renders the log line for a periodic checkpoint that
// executed and failed. Split out from checkpointWALPassive because the
// ordering it encodes is the whole point and racing a real deadline cannot
// pin it: a checkpoint that returned counters and then blew its window must
// be reported by its counters, not by the deadline.
func passiveCheckpointReport(result walCheckpointResult, err, ctxErr error) string {
	// Measured counters outrank the window. An incomplete checkpoint DID
	// execute and SQLite reported real numbers; that stays a warning even if
	// the window expired right after, because the measurement is trustworthy
	// and the deadline is not what the operator needs to know.
	if errors.Is(err, errSQLiteCheckpointIncomplete) {
		return fmt.Sprintf("store_sqlite: wal checkpoint incomplete mode=PASSIVE busy=%d wal_frames=%d checkpointed_frames=%d error=%q",
			result.Busy, result.WALFrames, result.CheckpointedFrames, err)
	}

	// The PRAGMA started but did not return in the window. Unlike a failure to
	// acquire the writer, it may well have drained frames, so this is not a
	// deferral — and result holds nothing measured, so it must not be printed
	// as counters either.
	if errors.Is(err, context.DeadlineExceeded) || ctxErr != nil {
		return fmt.Sprintf("store_sqlite: wal checkpoint timed out mode=PASSIVE phase=execute error=%q", err)
	}

	// Anything else is a driver/SQLite failure with no usable counters.
	return fmt.Sprintf("store_sqlite: wal checkpoint failed mode=PASSIVE error=%q", err)
}

// CheckpointWAL runs `PRAGMA wal_checkpoint(TRUNCATE)`: it flushes the
// write-ahead log into the main database file and shrinks the -wal back to
// zero. It is the explicit/final maintenance boundary; the timer uses PASSIVE.
// Acquisition and incomplete-checkpoint retries are context bounded and
// serialized with the sole SQLite writer.
//
// A TRUNCATE checkpoint is a whole-file action, so it goes through the
// maintenance lane and can never interleave with a VACUUM rewriting the same
// file. It does NOT wait for the store to go quiescent: the checkpoint is
// serialized against writers by the write gate it already takes and is already
// deferred while a bulk connection is pinned, and its callers (the indexer's
// read boundary, Compact's tail) reach it inside latency budgets that a
// build-length wait would blow. Failing to enter the lane inside
// walCheckpointTimeout is reported as a deferral, which every caller already
// treats as skip-and-continue.
//
// It is a PRIORITY job in that lane, and the reason is the cost of the
// deferral rather than the cost of the checkpoint. This boundary is why the
// indexer's global read passes are not run against a multi-gigabyte WAL (the
// census the caller at internal/indexer/multi.go measures went from ~11 s
// against a checkpointed store to ~533 s against an undrained one), and the
// checkpoint gets ONE 10 s attempt with no retry. The other occupant of the
// lane is the planner-statistics pass, which can hold the token for its pass
// budget plus one index's ANALYZE plus a reload — longer than this budget —
// so admitting the checkpoint behind it would put that 48x boundary behind a
// statistics refresh. Instead the pass yields: runMaintenance marks this job
// priority on entry, which cancels the pass in flight and stops the worker
// starting another until the checkpoint is done. The pass loses nothing
// durable — a cancelled cooperative refresh is a deferral that keeps its
// cursor and resumes at the next boundary.
func (s *Store) CheckpointWAL() error {
	ctx, cancel := context.WithTimeout(context.Background(), walCheckpointTimeout)
	defer cancel()
	return s.runMaintenance(ctx, maintenanceCheckpoint, false, s.checkpointWALWithContext)
}

func (s *Store) checkpointWALWithContext(ctx context.Context) error {
	_, err := s.checkpointWALWithContextResult(ctx)
	return err
}

func (s *Store) checkpointWALWithContextResult(ctx context.Context) (walCheckpointResult, error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return walCheckpointResult{}, err
	}
	defer s.writeMu.Unlock()
	if s.bulkConn != nil {
		return walCheckpointResult{}, errWALCheckpointDeferredBulk
	}
	return s.checkpointWALResult(ctx)
}

// checkpointWAL is retained as the error-only core used by focused tests. The
// caller holds writeMu; checkpointWALWithContextResult is the public-path gate.
func (s *Store) checkpointWAL(ctx context.Context) error {
	_, err := s.checkpointWALResult(ctx)
	return err
}

func (s *Store) checkpointWALResult(ctx context.Context) (walCheckpointResult, error) {
	var result walCheckpointResult
	err := s.withSQLiteBusyRetry(ctx, "wal_checkpoint_truncate", func(attemptCtx context.Context) error {
		var err error
		result, err = s.checkpointWALOnce(attemptCtx, "TRUNCATE")
		return err
	})
	return result, err
}

// walCheckpointQueryer is satisfied by both *sql.DB and *sql.Conn, so a caller
// that needs to separate connection acquisition from checkpoint execution can
// run the PRAGMA on a connection it already holds.
type walCheckpointQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) checkpointWALOnce(ctx context.Context, mode string) (walCheckpointResult, error) {
	return checkpointWALOnceOn(ctx, s.writerDB, mode)
}

// walCheckpointCallObserver, when set by a test, is told every checkpoint
// PRAGMA this package runs: its mode, start and duration. nil in production.
var walCheckpointCallObserver func(mode string, start time.Time, took time.Duration)

// walCheckpointResultObserver records raw checkpoint Scan results for tests.
// A tuple is valid only when scanErr is nil. Nil in production; install before
// Open and restore only after all owned checkpoint/maintenance workers exit.
var walCheckpointResultObserver func(mode string, start time.Time, took time.Duration, result walCheckpointResult, scanErr error)

func checkpointWALOnceOn(ctx context.Context, q walCheckpointQueryer, mode string) (walCheckpointResult, error) {
	// A withdrawn attempt is not a dispatched checkpoint. Refuse before both
	// test observers and the query boundary so late loop iterations cannot
	// report checkpoint work that database/sql will reject without SQL.
	if err := ctx.Err(); err != nil {
		return walCheckpointResult{}, err
	}
	resultObserver := walCheckpointResultObserver
	var observedStart time.Time
	if resultObserver != nil {
		observedStart = time.Now()
	}
	if observe := walCheckpointCallObserver; observe != nil {
		start := time.Now()
		defer func() { observe(mode, start, time.Since(start)) }()
	}
	if deadline, ok := ctx.Deadline(); ok {
		start := time.Now()
		defer func() {
			if over := time.Since(deadline); over > 50*time.Millisecond {
				log.Printf("store_sqlite: wal checkpoint overran its deadline mode=%s overrun=%s elapsed=%s (the WAL and database syncs cannot be interrupted)",
					mode, over.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
			}
		}()
	}
	var result walCheckpointResult
	err := q.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(
		&result.Busy,
		&result.WALFrames,
		&result.CheckpointedFrames,
	)
	if resultObserver != nil {
		resultObserver(mode, observedStart, time.Since(observedStart), result, err)
	}
	if err != nil {
		return result, err
	}
	if result.incomplete() {
		return result, fmt.Errorf("%w: mode=%s busy=%d wal_frames=%d checkpointed_frames=%d", errSQLiteCheckpointIncomplete, mode, result.Busy, result.WALFrames, result.CheckpointedFrames)
	}
	return result, nil
}

// Closed reports whether the owning handle's Close has begun. It lets an
// observer that holds GenerationInvalidation.StoreCore tell an event delivered
// late for a closed core from one for a live core at the same address.
func (c *storeCore) Closed() bool { return c != nil && c.closed.Load() }

// stopCheckpointLoop signals the background loop to exit and waits for it,
// so callers can be sure no checkpoint is in flight before closing s.db.
// Idempotent: safe to call from Close more than once.
func (s *Store) stopCheckpointLoop() {
	s.stopOnce.Do(func() {
		if s.stopCheckpoint != nil {
			close(s.stopCheckpoint)
			<-s.checkpointDone
		}
	})
}

// CoreIdentity returns a comparable token shared by every handle derived from
// the same open database (including AtGeneration views), or nil when coreless.
func (s *Store) CoreIdentity() any {
	if s.coreless() {
		return nil
	}
	return s.storeCore
}

// Closed reports whether the owning handle's Close has begun, for this handle
// and every handle sharing its core (AtGeneration). It turns true before Close
// emits GenerationInvalidationStoreClosed, so a cache that checks it under the
// lock its StoreClosed observer takes never publishes state for a closed
// store after the observer ran. A coreless store is never closed.
func (s *Store) Closed() bool {
	if s.coreless() {
		return false
	}
	return s.closed.Load()
}

// BeginClose tells the store that its owner is about to close it, and that the
// owner first waits for the writers it still has. It closes nothing: it only
// ends the longer wait a rebind has for one of the store's own index builds
// (sqliteWriteGate.lockWithin).
func (s *Store) BeginClose() {
	if !s.coreless() {
		s.writeMu.closing.Store(true)
	}
}

// Close closes every prepared statement and the underlying *sql.DB. It
// first stops the WAL-checkpoint loop and joins the actual store owners.
// By default committed WAL frames remain for the next open; an explicit full
// close-checkpoint policy retains the final TRUNCATE drain.
//
// Only the handle Open returned tears the core down. Closing a handle
// derived by AtGeneration is a no-op that returns nil: the derived handle
// borrows pools and statements it does not own, and closing them would break
// every other handle over the same database.
func (s *Store) Close() (closeErr error) {
	if !s.ownsCore {
		return nil
	}
	// Queued cohort rows are written while the store still accepts writes.
	s.cohortQueue.close(s)
	// Before GenerationInvalidationStoreClosed below: caches keyed by this
	// core stop publishing for it (Closed).
	if !s.coreless() {
		s.closed.Store(true)
	}
	// Detached input values cannot survive this owner's teardown. Invalidate
	// after the pools close, including values sampled while Close was joining
	// its workers. Borrowed handles above leave the shared owner unchanged.
	defer s.payloadInputAdminRevision.Add(1)
	policy := resolveCloseCheckpointPolicy()
	started := time.Now()
	defer func() {
		errText := ""
		if closeErr != nil {
			errText = closeErr.Error()
		}
		log.Printf("store_sqlite: close complete checkpoint_policy=%s duration=%s error=%q", policy.mode(), time.Since(started).Round(time.Millisecond), errText)
	}()
	if policy.warning != "" {
		log.Printf("store_sqlite: close checkpoint policy warning: %s", policy.warning)
	}
	unwatchHolds(s.storeCore)
	forgetFreshFTS(s.storeCore)
	// Writers waiting on the WAL bound proceed before anything is joined;
	// Close's own acquisition of the gate never waits on it.
	s.uninstallWALBound()
	s.stopCheckpointLoop()
	// Join the maintenance lane before anything is torn down: a pass in flight
	// writes through the same pools this method is about to close, and it runs
	// on a goroutine no caller holds. stopMaintenanceLane cancels it and waits
	// for it under its own bound.
	s.stopMaintenanceLane()
	s.stopEdgeTextWorker()
	// Close the preview ranking pool before the final WAL checkpoint so no late
	// preview read can open and pin the log during teardown.
	previewErr := s.previewRank.close()
	emitGenerationInvalidation(GenerationInvalidation{
		StoreCore: s.CoreIdentity(),
		Kind:      GenerationInvalidationStoreClosed,
	})
	// A caller normally ends an outer cold-load window explicitly, but Close is
	// also the last durability boundary on cancellation or startup failure.
	// Flush while the database and pinned connection are still live so a
	// coordinated load can never be silently discarded.
	s.writeMu.Lock()
	var bulkErr error
	hadBulk := s.bulkConn != nil
	if hadBulk {
		if s.deferredFTSOptimize {
			_, _ = s.execActiveWriteLocked(context.Background(), `INSERT INTO symbol_fts(symbol_fts, rank) VALUES('merge', ?)`, coldFTSMergePages)
		}
		if s.deferredContentFTS {
			_, _ = s.execActiveWriteLocked(context.Background(), `INSERT INTO content_fts(content_fts, rank) VALUES('merge', ?)`, coldFTSMergePages)
		}
		s.deferredFTSOptimize = false
		s.deferredContentFTS = false
		s.coordinatedBulkLoad = false
		sealErr := s.sealBulkIndexesLocked("close")
		bulkErr = errors.Join(sealErr, s.closeBulkConnectionLocked())
	}
	// The periodic loop is already joined. Clear any bound or in-flight
	// generation lease while writeMu still protects the physical bulk owner,
	// then release its exact token outside the write gate.
	generationLease := s.takeBoundGenerationBulkCheckpointLease()
	s.writeMu.Unlock()
	s.releaseGenerationBulkCheckpointLease(generationLease)

	var checkpointErr error
	if s.checkpointDone != nil && policy.full { // explicit on-disk final drain
		if hadBulk {
			ctx := context.Background()
			pending := int64(-1)
			if snap, ok := readWALIndexSnapshot(s.dbPath); ok {
				pending = snap.PendingFrames()
			}
			if deadline := policy.deadline(pending); deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, deadline)
				defer cancel()
			}
			checkpointErr = s.checkpointBulkWALContext(ctx)
		} else {
			// This is an explicit full drain, not an interactive checkpoint.
			// A successful filesystem sync can exceed CheckpointWAL's deadline
			// on a busy disk, and a large backlog needs far longer, so the
			// deadline scales with the pending frames (closeCheckpointWAL);
			// withSQLiteBusyRetry still bounds repeated lock contention, and
			// checkpoint errors remain fatal.
			checkpointErr = s.closeCheckpointWAL(policy)
		}
	}
	if s.checkpointDone != nil && !policy.full {
		log.Printf("store_sqlite: close checkpoint skipped policy=skip wal_bytes=%d", walFileSize(s.dbPath+"-wal"))
	}
	stmts := []*sql.Stmt{
		s.stmtRefViewAdmission, s.stmtAdoptRefView, s.stmtSupersedeRefView,
		s.stmtInsertNode, s.stmtGetNode, s.stmtGetNodeByQual,
		s.stmtFindByName, s.stmtFindByNameInRepo,
		s.stmtFileNodes, s.stmtRepoNodes,
		s.stmtAllNodes, s.stmtGenerationAllNodes,
		s.stmtNodeCount, s.stmtGenerationNodeCount, s.stmtRepoPrefixes,
		s.stmtRepoStatsNodes, s.stmtRepoStatsEdges,
		s.stmtRepoNodeCount, s.stmtRepoEdgeCount,
		s.stmtAllRepoCountsNodes, s.stmtAllRepoCountsEdges,
		s.stmtAllRepoStateCounts, s.stmtIndexStateTotals,
		s.stmtStatsByKind, s.stmtStatsByLanguage,
		s.stmtInsertEdge, s.stmtOutEdges, s.stmtInEdges,
		s.stmtRepoEdges,
		s.stmtAllEdges, s.stmtGenerationAllEdges,
		s.stmtEdgeCount, s.stmtGenerationEdgeCount, s.stmtRemoveEdge,
		s.stmtUpdateEdgeOrigin, s.stmtUpdateEdgeAttrs, s.stmtSelectEdgeOrigin, s.stmtDeleteEdgeByKey,
		s.stmtEdgeExists,
	}
	stmts = append(append(stmts, s.stmtOutEdgesOf[:]...), s.stmtInEdgesOf[:]...)
	for _, st := range stmts {
		if st != nil {
			_ = st.Close()
		}
	}
	return errors.Join(bulkErr, checkpointErr, previewErr, closeSQLitePools(s.db, s.backgroundDB, s.catalogDB, s.writerDB))
}

const (
	nodesByKindSQL  = `SELECT ` + lookupNodeCols + ` FROM nodes WHERE kind = ? AND view_gen = ?`
	baseAllNodesSQL = `SELECT ` + lookupNodeCols + ` FROM nodes INDEXED BY nodes_by_generation WHERE view_gen = ? ORDER BY id`
	baseAllEdgesSQL = `SELECT ` + lookupEdgeCols + `
FROM edges INDEXED BY edges_by_generation
WHERE view_gen = ?
ORDER BY id`
	generationAllNodesSQL = `SELECT ` + lookupNodeCols + `
FROM nodes INDEXED BY nodes_by_generation
WHERE view_gen > 0 AND view_gen = ?
ORDER BY id`
	generationNodeCountSQL = `SELECT COUNT(*)
FROM nodes INDEXED BY nodes_by_generation
WHERE view_gen > 0 AND view_gen = ?`
	generationAllEdgesSQL = `SELECT ` + lookupEdgeCols + `
FROM edges INDEXED BY edges_by_generation
WHERE view_gen > 0 AND view_gen = ?
ORDER BY id`
	generationEdgeCountSQL = `SELECT COUNT(*)
FROM edges INDEXED BY edges_by_generation
WHERE view_gen > 0 AND view_gen = ?`
	generationNodesByKindSQL = `SELECT ` + lookupNodeCols + `
FROM nodes INDEXED BY nodes_by_generation
WHERE view_gen > 0 AND view_gen = ? AND kind = ?`
	// edgesByKindSQL reads one kind of one generation (readIndexed).
	edgesByKindSQL = `SELECT ` + lookupEdgeCols + ` FROM edges` + edgesByKindHint + ` WHERE kind = ? AND view_gen = ?`
	// repoPrefixWalkSQL seeks from one non-empty repository prefix of the
	// store to the next, in every generation, and ends with a NULL.
	repoPrefixWalkSQL = `next_prefix(p) AS (
    SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > ''
    UNION ALL
    SELECT (SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > next_prefix.p)
    FROM next_prefix
    WHERE next_prefix.p IS NOT NULL
)`
	// repoPrefixesSQL lists one generation's non-empty repository prefixes.
	// nodes_by_repo_kind is always live and covers (repo_prefix, kind, id,
	// view_gen), so no read loads a node payload. view_gen is the key's last
	// column, so a DISTINCT over the generation's entries read every entry of
	// every generation. The recursive arm instead seeks from one distinct
	// prefix to the next (a loose index scan), and the EXISTS probe reads a
	// prefix's entries only until it meets one of this generation. Only a
	// prefix the generation lacks is read to its end, which the DISTINCT did
	// for every prefix, so the read is never longer than before.
	repoPrefixesSQL = `WITH RECURSIVE ` + repoPrefixWalkSQL + `
SELECT p FROM next_prefix
WHERE p IS NOT NULL
  AND EXISTS (
    SELECT 1 FROM nodes INDEXED BY nodes_by_repo_kind
    WHERE repo_prefix = p AND view_gen = ?
  )`
)

func (s *Store) prepare() error {
	var err error
	prepOn := func(db *sql.DB, out **sql.Stmt, q string) {
		if err != nil {
			return
		}
		var st *sql.Stmt
		st, err = db.Prepare(q)
		if err != nil {
			err = fmt.Errorf("prepare %q: %w", q, err)
			return
		}
		*out = st
	}
	// Every prepared statement is also recorded so the plan fence
	// (TestPreparedStatementPlansNeverScanBigTables) can EXPLAIN the whole
	// prepared surface mechanically. Partial-index misuse against bound
	// parameters slipped through review three independent times as a
	// "convention"; the registry turns the convention into a gate that
	// covers every future statement automatically.
	prep := func(out **sql.Stmt, q string) {
		s.preparedSQL = append(s.preparedSQL, q)
		prepOn(s.db, out, q)
	}
	prepWrite := func(out **sql.Stmt, q string) {
		s.preparedSQL = append(s.preparedSQL, q)
		prepOn(s.writerDB, out, q)
	}

	prepWrite(&s.stmtRefViewAdmission, refViewAdmissionSQL)
	prepWrite(&s.stmtAdoptRefView, adoptRefViewSQL)
	prepWrite(&s.stmtSupersedeRefView, supersedeRefViewSQL)

	// The insert list leads with view_gen; the read list does not, because a
	// scanned row becomes a graph.Node, which carries no generation.
	const nodeCols = lookupNodeCols

	// Never use INSERT OR REPLACE here. SQLite implements REPLACE as
	// DELETE+INSERT; the DELETE fires the nodes->edges ON DELETE CASCADE and
	// silently erases every incident edge when a caller only intends to update
	// node metadata (reach.Lookup does exactly that when publishing its cache).
	// A true UPSERT updates the existing row in place and therefore preserves
	// graph topology.
	prepWrite(&s.stmtInsertNode,
		`INSERT INTO nodes (`+nodeInsertColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`+nodeUpsertClause)
	// Base reads bind the handle's generation as a trailing residual conjunct
	// and keep their established access paths. Whole-generation reads have a
	// second statement for derived handles: it restates view_gen > 0 literally
	// and forces the matching partial index, so a sparse overlay never scans
	// generation zero beside it. SQLite cannot infer a partial-index predicate
	// from the bound view_gen parameter alone.
	//
	// This one is not a residual at all: it probes the nodes PRIMARY KEY
	// exactly, and the conjuncts follow the key order, so the generation
	// completes the seek instead of filtering after it. Without it the same id
	// names one row per generation and the lookup returns whichever the seek
	// reached first.
	prep(&s.stmtGetNode,
		`SELECT `+nodeCols+` FROM nodes WHERE id = ? AND view_gen = ?`)
	// The literal qual_name <> '' conjunct is what makes the partial
	// nodes_by_qual index usable: SQLite cannot prove a bound parameter is
	// non-empty, so without it this statement is a full node scan per call
	// on resolver hot paths (measured against a production store). Every
	// reader of a partial index must restate its predicate literally.
	prep(&s.stmtGetNodeByQual,
		`SELECT `+nodeCols+` FROM nodes WHERE qual_name = ? AND qual_name <> '' AND view_gen = ? ORDER BY id LIMIT 1`)
	prep(&s.stmtFindByName,
		`SELECT `+nodeCols+` FROM nodes WHERE name = ? AND view_gen = ?`)
	prep(&s.stmtFindByNameInRepo,
		`SELECT `+nodeCols+` FROM nodes WHERE name = ? AND repo_prefix = ? AND view_gen = ?`)
	prep(&s.stmtFileNodes,
		`SELECT `+nodeCols+` FROM nodes WHERE file_path = ? AND view_gen = ?`)
	prep(&s.stmtRepoNodes,
		`SELECT `+nodeCols+` FROM nodes WHERE repo_prefix = ? AND view_gen = ?`)
	// The always-live generation index supplies id order within the selected
	// generation and prevents histogram indexes from introducing a payload
	// scan followed by a temporary sort.
	prep(&s.stmtAllNodes, baseAllNodesSQL)
	prep(&s.stmtGenerationAllNodes, generationAllNodesSQL)
	prep(&s.stmtNodeCount,
		`SELECT COUNT(*) FROM nodes WHERE view_gen = ?`)
	prep(&s.stmtGenerationNodeCount, generationNodeCountSQL)
	prep(&s.stmtRepoPrefixes, repoPrefixesSQL)

	prep(&s.stmtRepoStatsNodes,
		`SELECT repo_prefix, kind, language, COUNT(*) FROM nodes WHERE repo_prefix <> '' AND view_gen = ? GROUP BY repo_prefix, kind, language`)
	prep(&s.stmtRepoStatsEdges, baseRepoStatsEdgesSQL)
	prep(&s.stmtRepoNodeCount,
		`SELECT COUNT(*) FROM nodes WHERE repo_prefix = ? AND view_gen = ?`)
	// Select the repository's source IDs before counting edges. A flat join
	// can scan every edge in the generation for each small repository. The
	// explicit outer generation predicate also bounds the bulk-load fallback
	// while the adjacency index is absent. Numbered parameters keep the same
	// (repo prefix, generation) binding contract as the node count above.
	prep(&s.stmtRepoEdgeCount,
		`SELECT COUNT(*) FROM edges
		 WHERE view_gen = ?2 AND from_key IN (SELECT key FROM symbol_ids WHERE text IN (
		     SELECT id FROM nodes WHERE repo_prefix = ?1 AND view_gen = ?2
		 ))`)
	prep(&s.stmtAllRepoCountsNodes,
		`SELECT repo_prefix, COUNT(*) FROM nodes WHERE repo_prefix <> '' AND view_gen = ? GROUP BY repo_prefix`)
	prep(&s.stmtAllRepoCountsEdges, generationRepoStatsEdgesSQL)
	// The counters the indexer persists on the way in. repo_index_state is
	// WITHOUT ROWID, so its primary key IS the table: this reads one row per
	// tracked repo with no scan of nodes or edges.
	prep(&s.stmtAllRepoStateCounts,
		`SELECT repo_prefix, node_count, edge_count FROM repo_index_state WHERE view_gen = ?`)
	// Whole-graph totals summed from the same persisted counters. The
	// leading COUNT(*) lets the reader tell "no counter rows for this
	// view" (fall back to the exact scan) from a genuine zero total.
	prep(&s.stmtIndexStateTotals,
		`SELECT COUNT(*), COALESCE(SUM(node_count),0), COALESCE(SUM(edge_count),0) FROM repo_index_state WHERE view_gen = ?`)

	prep(&s.stmtStatsByKind,
		`SELECT kind, COUNT(*) FROM nodes WHERE view_gen = ? GROUP BY kind`)
	prep(&s.stmtStatsByLanguage,
		`SELECT language, COUNT(*) FROM nodes WHERE view_gen = ? GROUP BY language`)

	const edgeCols = lookupEdgeCols

	prepWrite(&s.stmtInsertEdge,
		`INSERT OR IGNORE INTO edges (`+edgeInsertColumns+`) VALUES `+multiValues(1, edgeInsertParams))
	// The adjacency reads carry an explicit total order. Several callers take
	// the FIRST edge matching a predicate (the semantic enricher's
	// matching-edge lookup, for one), so several edges sharing
	// (from, to, kind) and differing only by source line used to make the
	// choice depend on undefined row order.
	//
	// Both clauses are free: the index walk already yields them, so the
	// planner needs no temp b-tree. edges_by_from_line_kind orders one line's
	// rows by kind; GetOutEdges puts them in id order, which is much cheaper
	// than a sorter carrying whole rows.
	prep(&s.stmtOutEdges,
		boundEdgeSQL(`SELECT id, `+edgeCols+` FROM edges WHERE from_key = (SELECT key FROM symbol_ids WHERE text = ?3) AND view_gen = ?4 ORDER BY line`, "from_key", "?3"))
	prep(&s.stmtInEdges,
		boundEdgeSQL(`SELECT `+edgeCols+` FROM edges WHERE to_key = (SELECT key FROM symbol_ids WHERE text = ?3) AND view_gen = ?4 ORDER BY kind, id`, "to_key", "?3"))
	for i, size := range edgeLookupSizes {
		prep(&s.stmtOutEdgesOf[i], edgeLookupSQL(edgesOfSource, size))
		prep(&s.stmtInEdgesOf[i], edgeLookupSQL(edgesOfTarget, size))
	}
	prep(&s.stmtRepoEdges,
		boundEdgeSQL(`SELECT `+lookupQualifiedEdgeCols+`
		   FROM edges e
		   JOIN symbol_ids source ON source.key = e.from_key
		   JOIN nodes n ON n.id = source.text AND n.view_gen = e.view_gen
		  WHERE n.repo_prefix = ? AND e.view_gen = ?`))
	// The dense, always-live generation index yields insertion order within
	// generation zero. Pin it so adjacency indexes cannot add an export sort.
	prep(&s.stmtAllEdges, boundEdgeSQL(baseAllEdgesSQL))
	prep(&s.stmtGenerationAllEdges, boundEdgeSQL(generationAllEdgesSQL))
	prep(&s.stmtEdgeCount,
		`SELECT COUNT(*) FROM edges WHERE view_gen = ?`)
	prep(&s.stmtGenerationEdgeCount, generationEdgeCountSQL)
	// The edge mutation statements all bind the handle's generation as a
	// trailing residual conjunct: they rewrite or delete rows this handle
	// owns, and an identical edge in another generation belongs to another
	// corpus. The conjunct is appended, never woven into the existing key
	// order, so each statement keeps the index it already sought through.
	prepWrite(&s.stmtRemoveEdge,
		`DELETE FROM edges WHERE from_key = (SELECT key FROM symbol_ids WHERE text = ?) AND to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND kind = ? AND view_gen = ?`)

	prep(&s.stmtSelectEdgeOrigin,
		`SELECT origin FROM edges WHERE `+edgeIdentityMatchSQL)
	prepWrite(&s.stmtUpdateEdgeOrigin,
		`UPDATE edges SET origin = ?, tier = ? WHERE `+edgeIdentityMatchSQL)
	prepWrite(&s.stmtUpdateEdgeAttrs,
		`UPDATE edges SET confidence = ?, confidence_label = ?, origin = ?, tier = ?, meta = ?, resolve_terminal = ?, resolve_terminal_reason = ?, semantic_source = ? WHERE `+edgeIdentityMatchSQL)
	prepWrite(&s.stmtDeleteEdgeByKey,
		`DELETE FROM edges WHERE `+edgeIdentityMatchSQL)
	// This one probes the unique index edges_by_from_line_kind. It
	// answers "would the INSERT OR IGNORE that writes this edge be a no-op",
	// so an identical edge in another generation must not read as present.
	prep(&s.stmtEdgeExists,
		`SELECT 1 FROM edges WHERE `+edgeIdentityMatchSQL+` LIMIT 1`)

	return err
}

// encodeMeta / decodeMeta live in meta_json.go (JSON codec + the
// metaWire typed DTO + the legacy-gob dual-read fallback).

// -- row scanners ---------------------------------------------------------

type rowScanner interface {
	Scan(...any) error
}

// scanNode is reserved for point lookups backed by sql.Row. database/sql
// rejects sql.RawBytes for Row.Scan because Row closes its cursor before Scan
// returns, so these callers must retain the driver's defensive []byte copy.
func scanNode(scanner rowScanner) (*graph.Node, error) {
	var metaBlob []byte
	return scanNodeWithMeta(scanner, &metaBlob)
}

// scanNodeCursor decodes metadata while the Rows cursor still owns the bytes.
// The decoded map never retains the RawBytes slice beyond Rows.Next.
func scanNodeCursor(scanner rowScanner) (*graph.Node, error) {
	var metaBlob sql.RawBytes
	return scanNodeWithMeta(scanner, &metaBlob)
}

func scanNodeWithMeta[B ~[]byte](scanner rowScanner, metaBlob *B) (*graph.Node, error) {
	var (
		n graph.Node
		p promotedNodeMeta
	)
	err := scanner.Scan(
		&n.ID, &n.Kind, &n.Name, &n.QualName, &n.FilePath,
		&n.StartLine, &n.EndLine, &n.StartColumn, &n.EndColumn, &n.Language,
		&n.RepoPrefix, &n.WorkspaceID, &n.ProjectID,
		&p.sig, &p.vis, &p.doc, &p.external, &p.returnType,
		&p.isAsync, &p.isStatic, &p.isAbstract, &p.isExported, &p.updatedAt,
		&p.dataClass, &p.semanticType, &p.semanticSource, &p.cloneSig,
		&p.entryPoint, &p.entryPointKind, metaBlob,
		&p.searchSig, &p.searchQualName, &p.searchDoc, &p.searchSuppressed, &p.sectionText,
	)
	if err != nil {
		return nil, err
	}
	if len(*metaBlob) > 0 {
		m, derr := decodeMeta([]byte(*metaBlob))
		if derr != nil {
			return nil, derr
		}
		n.Meta = m
	}
	// Restore the promoted columns into Meta. They are authoritative for
	// rows written after the promotion; a NULL column (legacy gob rows)
	// is left alone so the blob-carried value survives.
	restorePromotedMeta(&n, p)
	return &n, nil
}

// scanNodeLight scans the same columns as scanNode minus the trailing meta
// blob — no decodeMeta call, so no JSON/gob parse per row. Promoted columns
// still restore into Meta via restorePromotedMeta, so any caller that only
// reads a promoted key (signature, visibility, ..., semantic_type) sees the
// exact values scanNode would produce; only non-promoted content still
// living in the row's blob is absent. See graph.LightNodeReader: a node
// from this scan must never be round-tripped back through AddNode/AddBatch.
func scanNodeLight(scanner interface {
	Scan(...any) error
}) (*graph.Node, error) {
	var (
		n graph.Node
		p promotedNodeMeta
	)
	err := scanner.Scan(
		&n.ID, &n.Kind, &n.Name, &n.QualName, &n.FilePath,
		&n.StartLine, &n.EndLine, &n.StartColumn, &n.EndColumn, &n.Language,
		&n.RepoPrefix, &n.WorkspaceID, &n.ProjectID,
		&p.sig, &p.vis, &p.doc, &p.external, &p.returnType,
		&p.isAsync, &p.isStatic, &p.isAbstract, &p.isExported, &p.updatedAt,
		&p.dataClass, &p.semanticType, &p.semanticSource, &p.cloneSig,
		&p.entryPoint, &p.entryPointKind,
	)
	if err != nil {
		return nil, err
	}
	restorePromotedMeta(&n, p)
	return &n, nil
}

// scanNodeSummary scans the identity/location projection used by whole-graph
// algorithms. It deliberately leaves Meta nil: even promoted docs and
// signatures are unnecessary for adjacency, centrality, communities, and
// concept-name mining, and allocating them once per node dominates large
// SQLite scans.
func scanNodeSummary(scanner interface {
	Scan(...any) error
}) (*graph.Node, error) {
	var n graph.Node
	err := scanner.Scan(
		&n.ID, &n.Kind, &n.Name, &n.QualName, &n.FilePath,
		&n.StartLine, &n.EndLine, &n.StartColumn, &n.EndColumn, &n.Language,
		&n.RepoPrefix, &n.WorkspaceID, &n.ProjectID,
	)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// -- writes ---------------------------------------------------------------

// AddNode inserts or updates a node in place. Idempotent on the id column --
// re-adding the same id with new content does a last-write-wins update while
// preserving incident edge rows, matching the in-memory store's behaviour.
func (s *Store) AddNode(n *graph.Node) {
	if n == nil || n.ID == "" {
		return
	}
	// Cross-daemon proxy nodes are volatile remote-derived state and
	// must never reach disk. The durable writer is the single gate —
	// neither the resolver mint path nor the hydrator carries its own
	// "don't persist" branch. A dropped proxy node is re-minted on
	// demand after a restart.
	if graph.IsProxyNode(n) {
		return
	}
	// Keep the single-node API on the same transaction path as AddBatch so a
	// parser-stamped clone_shingles payload and its node can never diverge.
	s.AddBatch([]*graph.Node{n}, nil)
}

func (s *Store) insertNodeLocked(stmt *sql.Stmt, n *graph.Node) (bool, error) {
	p, blobMeta := extractPromotedMeta(WithoutCloneTransportMeta(n.Meta))
	metaBlob, err := encodeMeta(blobMeta)
	if err != nil {
		return false, err
	}
	res, err := countNodeWrite(stmt.Exec(
		s.viewGen,
		n.ID, string(n.Kind), n.Name, n.QualName, n.FilePath,
		n.StartLine, n.EndLine, n.StartColumn, n.EndColumn, n.Language,
		n.RepoPrefix, n.WorkspaceID, n.ProjectID,
		p.sig, p.vis, p.doc, p.external, p.returnType,
		p.isAsync, p.isStatic, p.isAbstract, p.isExported, p.updatedAt,
		p.dataClass, p.semanticType, p.semanticSource, p.cloneSig,
		p.entryPoint, p.entryPointKind, metaBlob,
		p.searchSig, p.searchQualName, p.searchDoc, p.searchSuppressed, p.sectionText,
	))
	if err != nil {
		return false, err
	}
	changed, err := res.RowsAffected()
	return changed > 0, err
}

// AddEdge inserts an edge. Idempotent on the logical edge key (from,
// to, kind, file_path, line) -- a second AddEdge with the same key is
// a no-op (INSERT OR IGNORE), matching the in-memory store's "stored
// pointer replaced in place" semantics. Origin upgrades on a re-add
// are NOT applied through this path; use SetEdgeProvenance for that
// (matches the in-memory store: AddEdge replaces the *Edge pointer,
// but the conformance suite only verifies dedup-by-key, not pointer
// replacement, and the in-memory store also routes provenance
// upgrades through SetEdgeProvenance).
func (s *Store) AddEdge(e *graph.Edge) {
	if e == nil || graph.IsProxyID(e.From) || graph.IsProxyID(e.To) {
		return
	}
	if graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
		s.recordStructuralEdge(graph.StructuralDropWrite, graph.StructuralPathSQLiteAddEdge, s.structuralWriteRepo(e, nil), e)
		return
	}
	// Route through the set-oriented writer. During a coordinated cold load the
	// single writer connection is pinned; using a prepared statement through
	// database/sql here would wait for a second writer slot. AddBatch reuses the
	// active writer and preserves INSERT OR IGNORE/idempotency semantics.
	s.AddBatch(nil, []*graph.Edge{e})
}

// UnresolvedEdgeInsertions implements graph.UnresolvedInsertionCounter.
func (s *Store) UnresolvedEdgeInsertions() uint64 {
	return s.unresolvedInserts.Load()
}

func (s *Store) insertEdgeLocked(tx *sql.Tx, stmt *sql.Stmt, e *graph.Edge) (bool, error) {
	if graph.IsUnresolvedTarget(e.To) {
		s.unresolvedInserts.Add(1)
	}
	keys, err := internEdgeTexts(context.Background(), tx, []*graph.Edge{e}, false)
	if err != nil {
		return false, err
	}
	args, err := appendEdgeInsertArgs(make([]any, 0, edgeInsertParams), s.viewGen, e, keys)
	if err != nil {
		return false, err
	}
	res, err := countEdgeWrite(stmt.Exec(args...))
	if err != nil {
		return false, err
	}
	changed, err := res.RowsAffected()
	return changed > 0, err
}

// AddBatch inserts nodes and edges in one transaction using bounded multi-row
// statements. This preserves single-row UPSERT/IGNORE semantics while avoiding
// one SQLite execution per corpus row.
func (s *Store) AddBatch(nodes []*graph.Node, edges []*graph.Edge) {
	if _, err := s.addBatchSetOriented(nodes, edges); err != nil {
		panicOnFatal(err)
	}
}

// AddBatchObserved preserves AddBatch behavior and reports a committed node
// change for the requested file only.
func (s *Store) AddBatchObserved(nodes []*graph.Node, edges []*graph.Edge, path string) bool {
	stats, err := s.addBatchSetOrientedContext(context.Background(), nodes, edges, path)
	if err != nil {
		panicOnFatal(err)
		return false
	}
	return stats.targetNodeChanged
}

// AddBatchChecked is the durable, error-returning sibling of AddBatch. It
// preserves the historical Store interface while allowing long-running index
// builds to surface a genuine storage failure (SQLITE_FULL, I/O error, or a
// failed deferred-index seal) without taking down the daemon, instead of the
// void AddBatch path that panics through panicOnFatal.
func (s *Store) AddBatchChecked(nodes []*graph.Node, edges []*graph.Edge) error {
	return s.AddBatchCheckedContext(context.Background(), nodes, edges)
}

// AddBatchCheckedContext keeps the selected payload handle and ordinary batch
// semantics while making admission and SQL observe ctx. An already committed
// batch remains durable; deferred index sealing still completes synchronously.
func (s *Store) AddBatchCheckedContext(ctx context.Context, nodes []*graph.Node, edges []*graph.Edge) error {
	_, err := s.addBatchSetOrientedContext(ctx, nodes, edges, "")
	return wrapStorageError(err)
}

// SetEdgeProvenance mutates an existing edge's origin in-place and
// bumps the identity-revision counter when the origin actually
// changes. Returns true iff a change was applied. Mirrors the
// in-memory store's "delete-then-insert of identity" semantics.
func (s *Store) SetEdgeProvenance(e *graph.Edge, newOrigin string) bool {
	if e == nil {
		return false
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	// Look up the stored origin -- the caller-supplied *Edge may be a
	// detached copy whose Origin already matches newOrigin even though
	// the row still has the old value.
	var storedOrigin string
	row := s.stmtSelectEdgeOrigin.QueryRow(e.From, e.To, string(e.Kind), e.FilePath, e.Line, s.viewGen)
	if err := row.Scan(&storedOrigin); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		panicOnFatal(err)
		return false
	}
	if storedOrigin == newOrigin {
		return false
	}
	if !s.invalidateAnalysisBeforeMutationLocked() {
		return false
	}
	newTier := e.Tier
	if newTier != "" {
		newTier = graph.ResolvedBy(newOrigin)
	}
	if _, err := countEdgeWrite(s.execActiveWriteLocked(context.Background(),
		`UPDATE edges SET origin = ?, tier = ? WHERE `+edgeIdentityMatchSQL,
		newOrigin, newTier, e.From, e.To, string(e.Kind), e.FilePath, e.Line, s.viewGen,
	)); err != nil {
		panicOnFatal(err)
		return false
	}
	// Reflect the change on the caller's struct, mirroring the
	// in-memory store which mutates the in-graph *Edge in place.
	e.Origin = newOrigin
	if e.Tier != "" {
		e.Tier = newTier
	}
	s.noteEdgeIdentityRevisions(1)
	s.finishAnalysisMutationLocked(true)
	return true
}

// PersistEdgeAttributes durably rewrites the mutable attribute columns
// (confidence, confidence_label, origin, tier, meta) of the edge row
// identified by e's full logical key. It is the disk-backend counterpart
// to the in-memory store's "mutate the live *Edge in place" behaviour: a
// pass that confirms an edge's full provenance bundle (not just origin)
// calls this so the confidence / label / meta survive a reload. A missing
// row is a silent no-op (UPDATE ... WHERE matches nothing).
func (s *Store) PersistEdgeAttributes(e *graph.Edge) {
	if e == nil {
		return
	}
	p, blobMeta := extractPromotedEdgeMeta(e.Meta)
	metaBlob, err := encodeMeta(blobMeta)
	if err != nil {
		panicOnFatal(err)
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.invalidateAnalysisBeforeMutationLocked() {
		return
	}
	res, err := countEdgeWrite(s.execActiveWriteLocked(context.Background(),
		`UPDATE edges SET confidence = ?, confidence_label = ?, origin = ?, tier = ?, meta = ?, resolve_terminal = ?, resolve_terminal_reason = ?, semantic_source = ? WHERE `+edgeIdentityMatchSQL,
		e.Confidence, e.ConfidenceLabel, e.Origin, e.Tier, metaBlob,
		p.resolveTerminal, p.resolveTerminalReason, p.semanticSource,
		e.From, e.To, string(e.Kind), e.FilePath, e.Line, s.viewGen,
	))
	if err != nil {
		panicOnFatal(err)
		return
	}
	changed, err := res.RowsAffected()
	if err != nil {
		panicOnFatal(err)
		return
	}
	s.finishAnalysisMutationLocked(changed > 0)
}

// Compile-time assertion: *Store satisfies the batched meta persister.
var _ graph.EdgeMetaBatchPersister = (*Store)(nil)

// PersistEdgeAttributesBatch is the batched form of PersistEdgeAttributes:
// it rewrites the mutable attribute columns (confidence, confidence_label,
// origin, tier, meta) for every edge in the batch. Each transaction covers up
// to reindexChunkSize input rows, while each SQL statement updates up to
// edgeAttributeUpdateChunkSize logical edges through one VALUES relation. A
// row with no matching key is a silent no-op (UPDATE ... WHERE matches
// nothing).
func (s *Store) PersistEdgeAttributesBatch(edges []*graph.Edge) {
	if _, err := s.persistEdgeAttributesBatch(edges); err != nil {
		panicOnFatal(err)
	}
}

// Thirteen bound values are carried per logical edge, plus one trailing
// generation binding for the whole statement. Seventy-five rows use 976 host
// parameters, leaving headroom below SQLite's conservative 999-variable
// limit while collapsing the former one-UPDATE-per-edge loop.
const (
	edgeAttributeUpdateParamsPerRow = 13
	edgeAttributeUpdateChunkSize    = 75
)

type edgeAttributeKey struct {
	from, to, kind, filePath string
	line                     int
}

// persistEdgeAttributesBatch returns the number of set-oriented UPDATE
// statements executed. The count is intentionally internal: focused tests use
// it to lock in the no-N+1 contract without exposing instrumentation through
// graph.Store.
func (s *Store) persistEdgeAttributesBatch(edges []*graph.Edge) (statements int, err error) {
	if len(edges) == 0 {
		return 0, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	for i := 0; i < len(edges); i += reindexChunkSize {
		end := minInt(i+reindexChunkSize, len(edges))
		tx, err := s.beginWrite()
		if err != nil {
			return statements, err
		}
		chunkChanged := false
		for j := i; j < end; j += edgeAttributeUpdateChunkSize {
			batchEnd := minInt(j+edgeAttributeUpdateChunkSize, end)
			query, args, err := edgeAttributeMatchStatement(s.viewGen, edges[j:batchEnd])
			if err != nil {
				_ = tx.Rollback()
				return statements, err
			}
			if len(args) == 0 {
				continue
			}
			res, err := countEdgeWrite(applyEdgeUpdateMatches(tx, query, args, edgeAttributeApplySQL))
			statements++
			if err != nil {
				_ = tx.Rollback()
				return statements, err
			}
			if changed, rowsErr := res.RowsAffected(); rowsErr == nil && changed > 0 {
				chunkChanged = true
			}
		}

		// Attribute updates and durable analysis invalidation commit together.
		// Difference-only UPDATE predicates make RowsAffected an actual-change
		// signal, so an idempotent warm pass keeps its active generation.
		invalidatedAnalysis := false
		if chunkChanged && s.analysisGenerationPresent {
			if err := s.invalidateAnalysisViewTx(tx); err != nil {
				_ = tx.Rollback()
				return statements, err
			}
			invalidatedAnalysis = true
		}
		if err := tx.Commit(); err != nil {
			return statements, err
		}
		if invalidatedAnalysis {
			s.analysisGenerationPresent = s.analysisLatchRemaining
		}
		s.finishAnalysisMutationLocked(chunkChanged)
	}
	return statements, nil
}

// edgeAttributeApplySQL writes the attributes edgeAttributeMatchStatement
// staged.
var edgeAttributeApplySQL = edgeUpdateMatchApplySQL("UPDATE",
	"confidence", "confidence_label", "origin", "tier", "meta",
	"resolve_terminal", "resolve_terminal_reason", "semantic_source")

// edgeAttributeMatchStatement builds the staging statement of one set-oriented
// attribute update (edge_update_matches.go): the edges of one generation whose
// stored attributes differ from the chunk's. Duplicate logical keys within a
// chunk retain their last value, matching the former ordered per-edge loop;
// duplicates across chunks are naturally overwritten by the later statement.
func edgeAttributeMatchStatement(viewGen int64, edges []*graph.Edge) (string, []any, error) {
	updates := make([]*graph.Edge, 0, len(edges))
	positions := make(map[edgeAttributeKey]int, len(edges))
	for _, edge := range edges {
		if edge == nil {
			continue
		}
		key := edgeAttributeKey{
			from: edge.From, to: edge.To, kind: string(edge.Kind),
			filePath: edge.FilePath, line: edge.Line,
		}
		if pos, ok := positions[key]; ok {
			updates[pos] = edge
			continue
		}
		positions[key] = len(updates)
		updates = append(updates, edge)
	}
	if len(updates) == 0 {
		return "", nil, nil
	}

	var values strings.Builder
	values.Grow(len(updates) * len("(?,?,?,?,?,?,?,?,?,?,?,?,?),"))
	args := make([]any, 0, len(updates)*edgeAttributeUpdateParamsPerRow)
	for i, edge := range updates {
		if i > 0 {
			values.WriteByte(',')
		}
		values.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?)")
		promoted, blobMeta := extractPromotedEdgeMeta(edge.Meta)
		metaBlob, err := encodeMeta(blobMeta)
		if err != nil {
			return "", nil, err
		}
		args = append(args,
			edge.Confidence, edge.ConfidenceLabel, edge.Origin, edge.Tier, metaBlob,
			promoted.resolveTerminal, promoted.resolveTerminalReason, promoted.semanticSource,
			edge.From, edge.To, string(edge.Kind), edge.FilePath, edge.Line,
		)
	}
	// The generation rides one bound value for the whole statement, after the
	// per-row VALUES arguments the placeholders above consumed.
	args = append(args, viewGen)

	query := `WITH updates(
		confidence, confidence_label, origin, tier, meta,
		resolve_terminal, resolve_terminal_reason, semantic_source,
		from_id, to_id, kind, file_path, line
	) AS (VALUES ` + values.String() + `)
	INSERT INTO temp.edge_update_matches(edge_id,
		confidence, confidence_label, origin, tier, meta,
		resolve_terminal, resolve_terminal_reason, semantic_source)
	SELECT e.id,
		u.confidence, u.confidence_label, u.origin, u.tier, u.meta,
		u.resolve_terminal, u.resolve_terminal_reason, u.semantic_source
	FROM updates AS u
	CROSS JOIN edges AS e INDEXED BY edges_by_from_line_kind
	  ON e.from_key = (SELECT key FROM symbol_ids WHERE text = u.from_id)
	 AND e.to_key = (SELECT key FROM symbol_ids WHERE text = u.to_id)
	 AND e.kind = u.kind
	 AND e.file_key = (SELECT key FROM edge_paths WHERE text = u.file_path)
	 AND e.line = u.line
	 AND e.view_gen = ?
	WHERE e.confidence IS NOT u.confidence
	   OR e.confidence_label IS NOT u.confidence_label
	   OR e.origin IS NOT u.origin
	   OR e.tier IS NOT u.tier
	   OR e.meta IS NOT u.meta
	   OR e.resolve_terminal IS NOT u.resolve_terminal
	   OR e.resolve_terminal_reason IS NOT u.resolve_terminal_reason
	   OR e.semantic_source IS NOT u.semantic_source`
	return query, args, nil
}

// ReindexEdge updates the stored row after e.To has been mutated from
// oldTo to e.To. Implemented as delete-old + insert-new under the
// same write lock (SQLite's UNIQUE constraint on (from,to,kind,file,
// line) makes "UPDATE to_id" a one-shot, but the delete+insert form
// keeps semantics identical when the new (from,to,...) key happens to
// already exist -- the INSERT OR IGNORE drops the dup, just like the
// in-memory store's bucket-replace).
func (s *Store) ReindexEdge(e *graph.Edge, oldTo string) {
	if e == nil || oldTo == e.To {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.invalidateAnalysisBeforeMutationLocked() {
		return
	}

	// Delete and reinsert are one topology change. Keeping them in one
	// transaction prevents an encoding/insert failure from committing only the
	// delete while both analysis and mutation receipts still describe the old
	// graph as current.
	tx, err := s.beginWrite()
	if err != nil {
		panicOnFatal(err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	receipt := s.prepareSQLiteReindexReceiptTx(tx, []graph.EdgeReindex{{Edge: e, OldTo: oldTo}})
	deleteStmt := tx.Stmt(s.stmtDeleteEdgeByKey)
	defer deleteStmt.Close()
	insertStmt := tx.Stmt(s.stmtInsertEdge)
	defer insertStmt.Close()

	res, err := countEdgeWrite(deleteStmt.Exec(e.From, oldTo, string(e.Kind), e.FilePath, e.Line, s.viewGen))
	if err != nil {
		panicOnFatal(err)
		return
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		panicOnFatal(err)
		return
	}
	inserted, err := s.insertEdgeLocked(tx, insertStmt, e)
	if err != nil {
		panicOnFatal(err)
		return
	}
	receipt.recordInserted(e, inserted)
	if err := tx.Commit(); err != nil {
		panicOnFatal(err)
		return
	}
	committed = true
	changed := deleted > 0 || inserted
	s.finishAnalysisMutationLocked(changed)
	if changed {
		s.publishSQLiteReindexReceiptLocked(receipt)
	}
}

// reindexChunkSize bounds the number of edge re-binds per BEGIN/COMMIT.
// Same shape as the bbolt sibling: large enough to amortise the
// per-tx overhead (BEGIN+COMMIT plus WAL fsync) but small enough that
// the WAL doesn't balloon and a crash mid-batch only loses ≤chunk
// mutations.
const reindexChunkSize = 5000

// errReindexWriterGateContended marks a reindex abandoned because the writer
// gate stayed contended past its bounded window (see reindexEdgesSetOriented).
// Without a limit from the caller, a window in which one of the store's own
// index builds held the gate does not count (sqliteWriteGate.lockWithin).
// It is recoverable by design -- the batch is dropped and its edges are rebound
// by a later resolve pass -- so ReindexEdges swallows it instead of escalating
// through panicOnFatal. The bounded gate exists precisely so a mandatory
// reindex cannot block the store indefinitely; turning that liveness signal
// into a daemon-killing panic (which it did during warmup, when a checkpoint or
// a sibling mutation held writeMu past the window) is strictly worse than
// leaving a few edges unresolved until the next pass.
var errReindexWriterGateContended = errors.New("store_sqlite: reindex writer gate contended")

// ReindexEdges applies resolver re-binds through bounded VALUES relations.
// Each bounded transaction prefetches only the relevant identities through
// variable-safe VALUES relations, frees moving identities before choosing
// destination payloads, and persists only the net final-state differences.
// Stationary destinations keep their payloads (including same-batch refreshes);
// the first mover wins a fresh key. Distinct copied rows that converge at a
// fresh key and then move it again, or reuse an identity an earlier row already
// moved (stored or created earlier in the batch), are not guaranteed to
// converge across stores (see graph.Store.ReindexEdges).
// Transactions hold at most 5000 entries.
// A chain or swap split across transactions can still lose one edge, as before;
// it does not retain the losing mover's payload at a stationary destination.
func (s *Store) ReindexEdges(batch []graph.EdgeReindex) {
	s.ReindexEdgesApplied(batch)
}

// ReindexEdgesApplied reports a dropped writer-gate batch to retry-aware callers.
// Fatal store failures retain ReindexEdges' existing panic contract.
func (s *Store) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.reindexEdgesAppliedWithWindow(batch, 0)
}

// ReindexEdgesTryApplied applies batch using a bounded contention wait window
// (clamped to the store's configured busy retry window) for opportunistic
// background drains. Both writer-gate contention and SQLite busy exhaustion
// return false quietly without escalating to panicOnFatal.
func (s *Store) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	return s.reindexEdgesAppliedWithWindow(batch, maxWait)
}

func (s *Store) reindexEdgesAppliedWithWindow(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	if _, err := s.reindexEdgesSetOrientedWithWindow(batch, maxWait); err != nil {
		if errors.Is(err, errReindexWriterGateContended) || (maxWait > 0 && errors.Is(err, errSQLiteBusyRetryExhausted)) {
			if maxWait <= 0 {
				s.refusedRebinds.Add(1)
				log.Printf("store_sqlite: reindex writer gate contended, dropping %d rebind(s) — a later resolve pass rebinds them: %v", len(batch), err)
			}
			return false
		}
		panicOnFatal(err)
		return false
	}
	return true
}

// RefusedRebinds counts the rebind batches the store dropped because its writer
// stayed busy for longer than a rebind waits. ReindexEdges does not report such
// a batch, so a step that writes through it compares two samples: equal ones
// mean that nothing it rebound was dropped. A batch that gave up at its caller's
// own limit does not count; that caller got the answer.
func (s *Store) RefusedRebinds() int64 {
	if s.coreless() {
		return 0
	}
	return s.refusedRebinds.Load()
}

// SetEdgeProvenanceBatch applies origin promotions through bounded VALUES
// joins and preserves ordered duplicate/change-count semantics.
func (s *Store) SetEdgeProvenanceBatch(batch []graph.EdgeProvenanceUpdate) int {
	changed, _, err := s.setEdgeProvenanceBatchSetOriented(batch)
	if err != nil {
		panicOnFatal(err)
	}
	return changed
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// RemoveEdge deletes every edge between (from, to) with the given
// kind. Returns true iff at least one row was deleted.
func (s *Store) RemoveEdge(from, to string, kind graph.EdgeKind) bool {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.invalidateAnalysisBeforeMutationLocked() {
		return false
	}
	res, err := countEdgeWrite(s.execActiveWriteLocked(context.Background(),
		`DELETE FROM edges WHERE from_key = (SELECT key FROM symbol_ids WHERE text = ?) AND to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND kind = ? AND view_gen = ?`,
		from, to, string(kind), s.viewGen,
	))
	if err != nil {
		panicOnFatal(err)
		return false
	}
	n, err := res.RowsAffected()
	if err != nil {
		panicOnFatal(err)
		return false
	}
	changed := n > 0
	s.finishAnalysisMutationLocked(changed)
	if changed {
		s.markMutationReceiptsIncompleteLocked()
	}
	return changed
}

// EvictFile removes every node anchored to filePath and every edge
// that touches one of those nodes. Returns (nodesRemoved,
// edgesRemoved).
func (s *Store) EvictFile(filePath string) (nodesRemoved, edgesRemoved int) {
	return s.evictByPredicate(evictFilePredicate, filePath, evictThisGeneration)
}

// EvictRepo removes every node in repoPrefix and every edge that
// touches one. Returns (nodesRemoved, edgesRemoved).
//
// DELIBERATE DIVERGENCE from the in-memory Graph.EvictRepo, which treats ""
// as a no-op: here "" is an exact match and really does delete unprefixed
// rows. That is load-bearing today. A single-repo daemon's nodes carry
// repo_prefix="", and Indexer.IndexCtx evicts them by the indexer's own
// (empty) prefix before a warm-restart bulk reload — without the delete,
// the reload lands on top of the previous run's rows and duplicates the
// graph. Aligning the two backends now would reintroduce that.
//
// The divergence expires once every repo carries a prefix: "" then names
// only the synthetic global externals, which no caller should ever bulk
// evict, and this can refuse "" the way PurgeRepo already does.
//
// EvictRepo follows the graph.Store contract: it removes rows only from the
// calling handle's logical generation. Repository administration must call
// EvictRepoAllGenerations (or the sidecar-aware PurgeRepo) explicitly.
func (s *Store) EvictRepo(repoPrefix string) (nodesRemoved, edgesRemoved int) {
	return s.EvictRepoCurrentGeneration(repoPrefix)
}

// EvictRepoCurrentGeneration replaces one generation without invalidating
// immutable base/commit/dirty/ref payloads that share the repository prefix.
func (s *Store) EvictRepoCurrentGeneration(repoPrefix string) (nodesRemoved, edgesRemoved int) {
	return s.evictRepoScope(repoPrefix, evictThisGeneration)
}

// EvictRepoAllGenerations is the destructive fallback for authoritative
// repository removal. Prefer PurgeRepo when the backend sidecars must go too.
// Like PurgeRepo, it refuses an empty prefix because that scope can contain
// shared global externals and solo-repository data.
func (s *Store) EvictRepoAllGenerations(repoPrefix string) (nodesRemoved, edgesRemoved int) {
	if repoPrefix == "" {
		return 0, 0
	}
	nodesRemoved, edgesRemoved, err := s.EvictRepoAllGenerationsChecked(repoPrefix)
	if err != nil {
		panicOnFatal(err)
		return 0, 0
	}
	return nodesRemoved, edgesRemoved
}

// EvictRepoAllGenerationsChecked is the error-returning administrative path.
// It shares the same transaction as the compatibility method but lets durable
// cleanup retain its saga and retry instead of converting a write failure into
// empty counts or a process panic.
func (s *Store) EvictRepoAllGenerationsChecked(
	repoPrefix string,
) (nodesRemoved, edgesRemoved int, err error) {
	if repoPrefix == "" {
		return 0, 0, fmt.Errorf("store_sqlite: all-generation eviction refuses empty repo prefix")
	}
	predicate := evictNonEmptyRepoPredicate
	return s.evictByPredicateResult(predicate, repoPrefix, evictAllGenerations)
}

func (s *Store) evictRepoScope(repoPrefix string, scope evictScope) (nodesRemoved, edgesRemoved int) {
	predicate := evictRepoPredicate
	if repoPrefix != "" {
		// Make the partial nodes_by_repo predicate explicit so SQLite can use
		// that compact index for ordinary named repositories.
		predicate = evictNonEmptyRepoPredicate
	}
	return s.evictByPredicate(predicate, repoPrefix, scope)
}

// -- reads ---------------------------------------------------------------

func (s *Store) GetNode(id string) *graph.Node {
	row := s.stmtGetNode.QueryRow(id, s.viewGen)
	n, err := scanNode(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		panicOnFatal(err)
		return nil
	}
	if w := s.effectiveWithdrawn(); w != nil && w.nodeExcluded(n) {
		return nil
	}
	return n
}

func (s *Store) GetNodeByQualName(qualName string) *graph.Node {
	if qualName == "" {
		return nil
	}
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		q := `SELECT ` + lookupNodeCols + ` FROM nodes WHERE qual_name = ? AND qual_name <> '' AND view_gen = ? AND ` + notIn + ` ORDER BY id LIMIT 1`
		args := append([]any{qualName, s.viewGen}, wArgs...)
		row := s.db.QueryRow(q, args...)
		n, err := scanNode(row)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			panicOnFatal(err)
			return nil
		}
		return n
	}
	row := s.stmtGetNodeByQual.QueryRow(qualName, s.viewGen)
	n, err := scanNode(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		panicOnFatal(err)
		return nil
	}
	return n
}

func (s *Store) FindNodesByName(name string) []*graph.Node {
	return s.queryNodes(s.stmtFindByName, name, s.viewGen)
}

func (s *Store) FindNodesByNameInRepo(name, repoPrefix string) []*graph.Node {
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil
	}
	return s.queryNodes(s.stmtFindByNameInRepo, name, repoPrefix, s.viewGen)
}

func (s *Store) GetFileNodes(filePath string) []*graph.Node {
	return s.GetFileNodesContext(context.Background(), filePath)
}

// GetFileNodesContext is the deadline-aware file lookup used by bounded MCP
// localization. QueryContext covers both pool acquisition and SQLite execution,
// so a busy store cannot extend a request beyond its context budget.
func (s *Store) GetFileNodesContext(ctx context.Context, filePath string) []*graph.Node {
	return s.queryNodesContext(ctx, s.stmtFileNodes, filePath, s.viewGen)
}

func (s *Store) GetRepoNodes(repoPrefix string) []*graph.Node {
	return s.GetRepoNodesContext(context.Background(), repoPrefix)
}

// GetRepoNodesContext is GetRepoNodes for graph.RepoNodesContext.
func (s *Store) GetRepoNodesContext(ctx context.Context, repoPrefix string) []*graph.Node {
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil
	}
	return s.queryNodesContext(ctx, s.stmtRepoNodes, repoPrefix, s.viewGen)
}

func (s *Store) GetRepoNodesByLanguage(repoPrefix, language string) []*graph.Node {
	if language == "" {
		return nil
	}
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil
	}
	return s.queryNodesSQL(
		`SELECT `+lookupNodeCols+` FROM nodes WHERE repo_prefix = ? AND language = ? AND view_gen = ? ORDER BY id`,
		repoPrefix, language, s.viewGen,
	)
}

func (s *Store) AllNodes() []*graph.Node {
	stmt := s.stmtAllNodes
	if s.viewGen > baseViewGeneration {
		stmt = s.stmtGenerationAllNodes
	}
	return s.queryNodesContext(s.scanContext(), stmt, s.viewGen)
}

func (s *Store) queryNodes(stmt *sql.Stmt, args ...any) []*graph.Node {
	return s.queryNodesContext(context.Background(), stmt, args...)
}

func (s *Store) queryNodesContext(ctx context.Context, stmt *sql.Stmt, args ...any) []*graph.Node {
	w := s.effectiveWithdrawn()
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		n, err := scanNodeCursor(rows)
		if err != nil {
			if ctx.Err() != nil {
				return out
			}
			panicOnFatal(err)
			return out
		}
		if w != nil && w.nodeExcluded(n) {
			continue
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil && ctx.Err() == nil {
		panicOnFatal(err)
	}
	return out
}

// GetRepoNonContentNodes is the graph.NonContentNodeReader fast path: a
// SQL-level enumeration that drops CONTENT (data_class="content") section
// nodes, so the code-oriented passes never materialise a content-heavy
// repo's hundreds of thousands of sections. data_class is a promoted node
// column for rows written by the flat codec; legacy JSON rows (no column)
// fall back to json_extract, guarded by json_valid so the flat / gob blobs
// — which are not JSON — are skipped without error. The NULL-safe
// `IS NOT 'content'` keeps every node whose data_class is absent or carries
// any other value. An empty repoPrefix spans all repos.
func (s *Store) GetRepoNonContentNodes(repoPrefix string) []*graph.Node {
	if repoPrefix != "" {
		if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
			return nil
		}
	}
	const filter = `COALESCE(data_class, CASE WHEN json_valid(CAST(meta AS TEXT)) THEN json_extract(CAST(meta AS TEXT), '$.data_class') END) IS NOT 'content'`
	if repoPrefix == "" {
		return s.scanNodeQuery(`SELECT `+lookupNodeCols+` FROM nodes WHERE `+filter+` AND view_gen = ?`, s.viewGen)
	}
	return s.scanNodeQuery(`SELECT `+lookupNodeCols+` FROM nodes WHERE repo_prefix = ? AND `+filter+` AND view_gen = ?`, repoPrefix, s.viewGen)
}

// AllNodesLight implements graph.NodeLightScanner with the identity/location
// projection only. Whole-graph analyses avoid both the opaque metadata blob and
// promoted docs/signatures, so returned nodes always have nil Meta.
func (s *Store) AllNodesLight() []*graph.Node {
	ctx := s.scanContext()
	q := `SELECT ` + lookupNodeSummaryCols + ` FROM nodes WHERE view_gen = ?`
	args := []any{s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		q += ` AND ` + notIn
		args = append(args, wArgs...)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		n, err := scanNodeSummary(rows)
		if err != nil {
			if ctx.Err() != nil {
				return out
			}
			panicOnFatal(err)
			return out
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil && ctx.Err() == nil {
		panicOnFatal(err)
	}
	return out
}

// GetRepoNodesLight omits the opaque meta column for repo-scoped callers that
// only need promoted structural fields. This keeps an already-enriched repo's
// metadata blobs out of the driver and decoder hot path.
func (s *Store) GetRepoNodesLight(repoPrefix string) []*graph.Node {
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil
	}
	rows, err := s.db.Query(`SELECT `+lookupNodeColsLight+` FROM nodes WHERE repo_prefix = ? AND view_gen = ?`, repoPrefix, s.viewGen)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		n, err := scanNodeLight(rows)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
	return out
}

// scanNodeQuery runs an ad-hoc node SELECT (columns = lookupNodeCols) and
// scans its rows into nodes — for the few non-hot enumerations that need a
// WHERE clause the prepared statements don't cover.
func (s *Store) scanNodeQuery(query string, args ...any) []*graph.Node {
	w := s.effectiveWithdrawn()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		n, err := scanNodeCursor(rows)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		if w != nil && w.nodeExcluded(n) {
			continue
		}
		out = append(out, n)
	}
	// A driver failure part-way through ends the cursor exactly like a clean
	// exhaust, so without this check a repo-wide node scan can come back
	// silently truncated and read as complete.
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
	return out
}

func (s *Store) GetOutEdges(nodeID string) []*graph.Edge {
	read := s.newEdgeReader()
	var (
		rows *sql.Rows
		err  error
	)
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q := read.sql(`SELECT id, ` + lookupEdgeCols + ` FROM edges WHERE from_key = (SELECT key FROM symbol_ids WHERE text = ?) AND view_gen = ? AND ` + edgePred + ` ORDER BY line`)
		rows, err = s.db.Query(q, append([]any{nodeID, s.viewGen}, wArgs...)...)
	} else {
		symbols, paths := read.bounds()
		rows, err = s.stmtOutEdges.Query(symbols, paths, nodeID, s.viewGen)
	}
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	type idEdge struct {
		id   int64
		edge *graph.Edge
	}
	var found []idEdge
	scanner := analysisEdgePageScanner{rows: rows}
	for rows.Next() {
		edge, err := read.scan(&scanner)
		if err != nil {
			panicOnFatal(err)
			break
		}
		if edge != nil {
			found = append(found, idEdge{scanner.id, edge})
		}
	}
	panicOnFatal(rows.Err())
	if len(found) == 0 {
		return nil
	}
	// The statement orders by line only. Its index has kind before the row id,
	// and an ORDER BY that adds id would carry every column of every row through
	// a sorter.
	slices.SortFunc(found, func(a, b idEdge) int {
		return cmp.Or(cmp.Compare(a.edge.Line, b.edge.Line), cmp.Compare(a.id, b.id))
	})
	out := make([]*graph.Edge, len(found))
	for i := range found {
		out[i] = found[i].edge
	}
	return out
}

// EdgeExists reports whether an edge with exactly this identity is present --
// (from, to, kind, file_path, line) is the edges UNIQUE key, so this is a
// single indexed point lookup: no row decode, no Meta gob, no per-edge
// allocation, unlike GetOutEdges. The resolver's liveness guard
// (edgeStillLive) calls this once per applied edge on the cold/full pass; the
// difference from scanning + gob-decoding all of `from`'s out-edges is a
// dominant share of resolve cost on a large graph.
func (s *Store) EdgeExists(from, to string, kind graph.EdgeKind, filePath string, line int) bool {
	var one int
	var err error
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q := `SELECT 1 FROM edges WHERE ` + edgeIdentityMatchSQL + ` AND ` + edgePred + ` LIMIT 1`
		args := append([]any{from, to, string(kind), filePath, line, s.viewGen}, wArgs...)
		err = s.db.QueryRow(q, args...).Scan(&one)
	} else {
		err = s.stmtEdgeExists.QueryRow(from, to, string(kind), filePath, line, s.viewGen).Scan(&one)
	}
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		panicOnFatal(err)
		return false
	}
	return true
}

func (s *Store) GetInEdges(nodeID string) []*graph.Edge {
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q := `SELECT ` + lookupEdgeCols + ` FROM edges WHERE to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND view_gen = ? AND ` + edgePred + ` ORDER BY kind, id`
		args := append([]any{nodeID, s.viewGen}, wArgs...)
		return s.queryEdgesSQL(q, args...)
	}
	return s.queryEdges(s.stmtInEdges, nodeID, s.viewGen)
}

// GetOutEdgesForNodes fetches the out-edges of many nodes in one batched query
// (chunked) instead of a round-trip per node. The single-file resolve path
// walks every node of the edited file, which is an N+1 query storm on a disk
// backend; this collapses it to one query per chunk. Edges are grouped by
// their from_id; nodes with no out-edges are absent from the map.
func (s *Store) GetOutEdgesForNodes(ids []string) map[string][]*graph.Edge {
	out := s.GetOutEdgesByNodeIDs(ids)
	if out == nil {
		out = make(map[string][]*graph.Edge)
	}
	return out
}

func (s *Store) AllEdges() []*graph.Edge {
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q := `SELECT ` + lookupEdgeCols + ` FROM edges WHERE view_gen = ? AND ` + edgePred
		args := append([]any{s.viewGen}, wArgs...)
		return s.queryEdgesSQLContext(s.scanContext(), q, args...)
	}
	stmt := s.stmtAllEdges
	if s.viewGen > baseViewGeneration {
		stmt = s.stmtGenerationAllEdges
	}
	return s.queryEdgesContext(s.scanContext(), stmt, s.viewGen)
}

// GetRepoEdges returns every edge whose source node has the given
// RepoPrefix. The pre-Store idiom — GetRepoNodes(r) followed by
// GetOutEdges(n.ID) per node — was O(repo_nodes) prepared-statement
// invocations, which on a multi-repo workspace dominated the
// per-repo extractor passes. A single JOIN over edges/nodes keyed
// on n.repo_prefix runs as one prepared statement and hits the
// existing repo_prefix index.
func (s *Store) GetRepoEdges(repoPrefix string) []*graph.Edge {
	if repoPrefix == "" {
		return nil
	}
	if w := s.effectiveWithdrawn(); w != nil {
		if w.has(repoPrefix) {
			return nil
		}
		toPred, wArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		q := `SELECT ` + lookupQualifiedEdgeCols + `
		   FROM nodes n
		   CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
		  WHERE n.repo_prefix = ? AND n.view_gen = ? AND ` + toPred
		args := append([]any{repoPrefix, s.viewGen}, wArgs...)
		return s.queryEdgesSQL(q, args...)
	}
	return s.queryEdges(s.stmtRepoEdges, repoPrefix, s.viewGen)
}

// queryEdges runs a boundEdgeSQL statement.
func (s *Store) queryEdges(stmt *sql.Stmt, args ...any) []*graph.Edge {
	return s.queryEdgesContext(context.Background(), stmt, args...)
}

func (s *Store) queryEdgesContext(ctx context.Context, stmt *sql.Stmt, args ...any) []*graph.Edge {
	read := s.newEdgeReader()
	symbols, paths := read.bounds()
	rows, err := stmt.QueryContext(ctx, append([]any{symbols, paths}, args...)...)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []*graph.Edge
	for rows.Next() {
		e, err := read.scan(rows)
		if err != nil {
			if ctx.Err() != nil {
				return out
			}
			panicOnFatal(err)
			return out
		}
		if e == nil {
			continue
		}
		out = append(out, e)
	}
	// A driver failure part-way through the cursor ends the loop exactly like
	// a clean exhaust. Without this check the caller would receive a silently
	// truncated slice and treat it as the complete result.
	if err := rows.Err(); err != nil && ctx.Err() == nil {
		panicOnFatal(err)
	}
	return out
}

// -- counts and stats -----------------------------------------------------

func (s *Store) NodeCount() int {
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE view_gen = ? AND `+notIn, append([]any{s.viewGen}, wArgs...)...).Scan(&n); err != nil {
			panicOnFatal(err)
			return 0
		}
		return n
	}
	if n, ok := s.countFromCounters("nodes"); ok {
		return n
	}
	stmt := s.stmtNodeCount
	if s.viewGen > baseViewGeneration {
		stmt = s.stmtGenerationNodeCount
	}
	var n int
	if err := stmt.QueryRow(s.viewGen).Scan(&n); err != nil {
		panicOnFatal(err)
		return 0
	}
	return n
}

func (s *Store) EdgeCount() int {
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM edges WHERE view_gen = ? AND `+edgePred, append([]any{s.viewGen}, wArgs...)...).Scan(&n); err != nil {
			panicOnFatal(err)
			return 0
		}
		return n
	}
	if n, ok := s.countFromCounters("edges"); ok {
		return n
	}
	stmt := s.stmtEdgeCount
	if s.viewGen > baseViewGeneration {
		stmt = s.stmtGenerationEdgeCount
	}
	var n int
	if err := stmt.QueryRow(s.viewGen).Scan(&n); err != nil {
		panicOnFatal(err)
		return 0
	}
	return n
}

func (s *Store) Stats() graph.GraphStats {
	st := graph.GraphStats{
		ByKind:     map[string]int{},
		ByLanguage: map[string]int{},
	}
	w := s.effectiveWithdrawn()
	// The transaction-maintained physical row counters include derived writes
	// and unowned nodes. Repo index-state counts describe an earlier index pass.
	var nodes, edges int
	var ok bool
	if w == nil {
		var err error
		nodes, edges, ok, err = s.countsFromRowCountersContext(context.Background())
		if err != nil {
			panicOnFatal(err)
			return st
		}
	}
	if !ok {
		nodes, edges = s.NodeCount(), s.EdgeCount()
	}
	st.TotalNodes, st.TotalEdges = nodes, edges

	var rows *sql.Rows
	var err error
	if w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		rows, err = s.db.Query(`SELECT kind, COUNT(*) FROM nodes WHERE view_gen = ? AND `+notIn+` GROUP BY kind`, append([]any{s.viewGen}, wArgs...)...)
	} else {
		rows, err = s.stmtStatsByKind.Query(s.viewGen)
	}
	if err != nil {
		panicOnFatal(err)
		return st
	}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			_ = rows.Close()
			panicOnFatal(err)
			return st
		}
		st.ByKind[kind] = n
	}
	// Same treatment as a Scan failure above: Close reports the driver's
	// close error, so without Err a scan that died mid-flight returns a
	// short histogram indistinguishable from a real one.
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		panicOnFatal(err)
		return st
	}
	_ = rows.Close()

	if w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		rows, err = s.db.Query(`SELECT language, COUNT(*) FROM nodes WHERE view_gen = ? AND `+notIn+` GROUP BY language`, append([]any{s.viewGen}, wArgs...)...)
	} else {
		rows, err = s.stmtStatsByLanguage.Query(s.viewGen)
	}
	if err != nil {
		panicOnFatal(err)
		return st
	}
	for rows.Next() {
		var lang string
		var n int
		if err := rows.Scan(&lang, &n); err != nil {
			_ = rows.Close()
			panicOnFatal(err)
			return st
		}
		st.ByLanguage[lang] = n
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		panicOnFatal(err)
		return st
	}
	_ = rows.Close()
	return st
}

func (s *Store) RepoStats() map[string]graph.GraphStats {
	out, err := s.RepoStatsContext(context.Background())
	panicOnFatal(err)
	return out
}

// RepoStatsContext aggregates authoritative rows under the request's lifetime.
// Partial results are never published as a successful snapshot.
func (s *Store) RepoStatsContext(ctx context.Context) (map[string]graph.GraphStats, error) {
	w := s.effectiveWithdrawn()
	out := map[string]graph.GraphStats{}
	rows, err := s.stmtRepoStatsNodes.QueryContext(ctx, s.viewGen)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var repo, kind, lang string
		var n int
		if err := rows.Scan(&repo, &kind, &lang, &n); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if w != nil && w.has(repo) {
			continue
		}
		st, ok := out[repo]
		if !ok {
			st = graph.GraphStats{ByKind: map[string]int{}, ByLanguage: map[string]int{}}
		}
		st.TotalNodes += n
		st.ByKind[kind] += n
		st.ByLanguage[lang] += n
		out[repo] = st
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if w != nil {
		notIn, nArgs := w.notInSQL("n.repo_prefix")
		toPred, tArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		q := `SELECT n.repo_prefix, COUNT(*)
		  FROM nodes n
		  CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
		 WHERE n.repo_prefix <> '' AND n.view_gen = ? AND ` + notIn + ` AND ` + toPred + `
		 GROUP BY n.repo_prefix`
		args := make([]any, 0, 1+len(nArgs)+len(tArgs))
		args = append(args, s.viewGen)
		args = append(args, nArgs...)
		args = append(args, tArgs...)
		rows, err = s.db.QueryContext(ctx, q, args...)
	} else {
		rows, err = s.repoEdgeCountsStmt(ctx).QueryContext(ctx, s.viewGen)
	}
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var repo string
		var n int
		if err := rows.Scan(&repo, &n); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if repo == "" || (w != nil && w.has(repo)) {
			continue // the source is missing, belongs to no repository, or is withdrawn
		}
		st, ok := out[repo]
		if !ok {
			st = graph.GraphStats{ByKind: map[string]int{}, ByLanguage: map[string]int{}}
		}
		st.TotalEdges = n
		out[repo] = st
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	return out, nil
}

func (s *Store) RepoPrefixes() []string {
	w := s.effectiveWithdrawn()
	rows, err := s.stmtRepoPrefixes.Query(s.viewGen)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			panicOnFatal(err)
			return out
		}
		if w != nil && w.has(p) {
			continue
		}
		out = append(out, p)
	}
	// A short prefix list feeds repo scoping and orphan purging, so a
	// truncated scan must not pass for the whole set.
	panicOnFatal(rows.Err())
	return out
}

// -- provenance verification ---------------------------------------------

// EdgeIdentityRevisions counts the provenance-bearing edge-identity changes
// visible to this handle's view: those committed at its generation plus those
// at the base generation (every view composes over it). A change in another
// generation — a worktree's layer — leaves it unchanged, so an analysis over
// the base view (the incremental Leiden cache) is not forced into a full
// recompute by a worktree edit. EdgeIdentityRevisionsAll is the whole store's
// count.
func (s *Store) EdgeIdentityRevisions() int {
	if s.coreless() {
		return 0
	}
	n := s.edgeIdentityCounter(s.viewGen).Load()
	if s.viewGen != baseViewGeneration {
		n += s.edgeIdentityCounter(baseViewGeneration).Load()
	}
	return int(n)
}

// EdgeIdentityRevisionsAll is the whole store's count of edge-identity
// changes, whatever the handle.
func (s *Store) EdgeIdentityRevisionsAll() int {
	return int(s.edgeIdentityRevs.Load())
}

func (s *Store) edgeIdentityCounter(g int64) *atomic.Int64 {
	if v, ok := s.edgeIdentityRevsByView.Load(g); ok {
		return v.(*atomic.Int64)
	}
	v, _ := s.edgeIdentityRevsByView.LoadOrStore(g, &atomic.Int64{})
	return v.(*atomic.Int64)
}

// noteEdgeIdentityRevisions records n edge-identity changes committed through
// this handle, on the whole-store count and on its generation's.
func (s *Store) noteEdgeIdentityRevisions(n int64) {
	s.edgeIdentityRevs.Add(n)
	s.edgeIdentityCounter(s.viewGen).Add(n)
}

// VerifyEdgeIdentities is a no-op for the SQL backend: the in-memory
// store's invariant is "the same *Edge pointer lives in both
// adjacency views". The SQL store has a single row per edge, so the
// invariant is trivially satisfied -- no walk can find a divergence
// to report.
func (s *Store) VerifyEdgeIdentities() error { return nil }

// -- memory estimation (advisory) ----------------------------------------

// perRowByteEstimate is a deliberately rough per-row byte cost --
// the disk backend doesn't have an in-memory footprint to report, so
// the contract (per Store interface comment) is "return what you can
// compute and callers treat the result as advisory". The conformance
// test only checks NodeCount.
const (
	perNodeByteEstimate = 256
	perEdgeByteEstimate = 128
)

func (s *Store) RepoMemoryEstimate(repoPrefix string) graph.RepoMemoryEstimate {
	var est graph.RepoMemoryEstimate
	w := s.effectiveWithdrawn()
	if w != nil && w.has(repoPrefix) {
		return est
	}
	var n, e int
	if err := s.stmtRepoNodeCount.QueryRow(repoPrefix, s.viewGen).Scan(&n); err != nil {
		panicOnFatal(err)
		return est
	}
	if w != nil {
		toPred, wArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		q := `SELECT COUNT(*)
		  FROM nodes n
		  CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
		 WHERE n.repo_prefix = ? AND n.view_gen = ? AND ` + toPred
		if err := s.db.QueryRow(q, append([]any{repoPrefix, s.viewGen}, wArgs...)...).Scan(&e); err != nil {
			panicOnFatal(err)
			return est
		}
	} else if err := s.stmtRepoEdgeCount.QueryRow(repoPrefix, s.viewGen).Scan(&e); err != nil {
		panicOnFatal(err)
		return est
	}
	est.NodeCount = n
	est.EdgeCount = e
	est.NodeBytes = uint64(n) * perNodeByteEstimate
	est.EdgeBytes = uint64(e) * perEdgeByteEstimate
	return est
}

// AllRepoMemoryEstimates reports per-repo node/edge counts and their byte
// estimates.
//
// It reads the counters the indexer already persists in repo_index_state
// rather than re-deriving them from the corpus. The GROUP BY this replaced
// was measured at 10.7s warm and 27.8s cold on a 9.4 GB store — 6.9s over
// nodes plus a nodes-to-edges join — against 0.00s for the 29-row counter
// read that produces the same numbers. Both plans were already covering;
// the cost was touching every node and every edge to recount what the
// indexer had counted on the way in.
//
// The counters are exact for every repo the indexer has written: measured
// against a full scan of a live 606k-node store, four of five sampled repos
// matched exactly and the fifth differed by 2 rows in 30,819. Drift is
// reconciled by ScanRepoMemoryEstimates, which `daemon status --exact`
// runs and persists.
//
// Repos absent from repo_index_state contribute nothing. In practice that
// is the empty prefix and the synthetic external-call bucket, neither of
// which is a tracked repo and neither of which the per-repo status table
// renders.
func (s *Store) AllRepoMemoryEstimates() map[string]graph.RepoMemoryEstimate {
	w := s.effectiveWithdrawn()
	out := map[string]graph.RepoMemoryEstimate{}
	rows, err := s.stmtAllRepoStateCounts.Query(s.viewGen)
	if err != nil {
		panicOnFatal(err)
		return out
	}
	for rows.Next() {
		var repo string
		var nodeCount, edgeCount int
		if err := rows.Scan(&repo, &nodeCount, &edgeCount); err != nil {
			_ = rows.Close()
			panicOnFatal(err)
			return out
		}
		if w != nil && w.has(repo) {
			continue
		}
		out[repo] = repoMemEstimateFor(nodeCount, edgeCount)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		panicOnFatal(err)
		return map[string]graph.RepoMemoryEstimate{}
	}
	_ = rows.Close()
	return out
}

// repoMemEstimateFor turns a node/edge count into the estimate shape. The
// byte figures are counts times a fixed per-record estimate, which is what
// the corpus scan produced too — only the counts ever came from the store.
func repoMemEstimateFor(nodeCount, edgeCount int) graph.RepoMemoryEstimate {
	return graph.RepoMemoryEstimate{
		NodeCount: nodeCount,
		NodeBytes: uint64(nodeCount) * perNodeByteEstimate,
		EdgeCount: edgeCount,
		EdgeBytes: uint64(edgeCount) * perEdgeByteEstimate,
	}
}

// The always-live repo/kind index includes the WITHOUT ROWID primary key.
// Driving from it groups in repo order and seeks outgoing edges, avoiding a
// wide node lookup per edge and a temporary GROUP BY tree. Leave the edge
// index unpinned so the prepared statement survives bulk index drops;
// repoEdgeCountsStmt selects it only while a generation-first adjacency key
// is present.
const baseRepoStatsEdgesSQL = `SELECT n.repo_prefix, COUNT(*)
	FROM nodes n INDEXED BY nodes_by_repo_kind
	CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND n.view_gen = e.view_gen
	WHERE n.repo_prefix > '' AND n.view_gen = ?
	GROUP BY n.repo_prefix`

// A small overlay should not scan all generations of the repo/kind index. The edges
// are counted per source first, in the order of their index, and each source is
// looked up once by its key. That lookup is a subquery, not a join: for a joined
// table SQLite may first fill a Bloom filter from all its rows, here every node of
// every generation, if the statistics expect more lookups than there are nodes.
// Edges whose source is missing, or belongs to no repository, are counted under the
// empty name, which the readers skip.
const generationRepoStatsEdgesSQL = `SELECT COALESCE((SELECT n.repo_prefix
		FROM nodes n INDEXED BY ` + nodesPrimaryKeyIndexName + `
		WHERE n.view_gen = ?1 AND n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key)), ''), SUM(e.links)
	FROM (SELECT from_key, COUNT(*) AS links
		FROM edges INDEXED BY edges_by_from_to
		WHERE view_gen = ?1
		GROUP BY from_key) e
	GROUP BY 1`

func (s *Store) repoEdgeCountsStmt(ctx context.Context) *sql.Stmt {
	// The repo-leading scan visits nodes in every generation. Use it only
	// when base has edges, there are at least as many base edges as nodes
	// to visit, and a generation-first outgoing edge index exists (without
	// one, stale stats can turn the join into a nested generation scan).
	// The counters choose the plan only; both statements count exact rows.
	if s.viewGen == baseViewGeneration && s.rowCountersReady.Load() {
		var dense bool
		err := s.db.QueryRowContext(ctx, `SELECT edges > 0
			AND edges >= (SELECT SUM(nodes) FROM `+rowCountsTable+`)
			AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'index' AND tbl_name = 'edges'
				AND name IN ('edges_by_from', 'edges_by_from_line_kind'))
			FROM `+rowCountsTable+` WHERE view_gen = ?`, s.viewGen).Scan(&dense)
		if isNoSuchTableErr(err) {
			s.rowCountersReady.Store(false)
		} else if err == nil && dense {
			return s.stmtRepoStatsEdges
		}
	}
	return s.stmtAllRepoCountsEdges
}

// ScanRepoMemoryEstimates recomputes the per-repo estimates from the stored
// nodes and edges, ignoring the persisted counters. This is the expensive
// path AllRepoMemoryEstimates used to be: on a 9.4 GB store it is tens of
// seconds. It exists so `daemon status --exact` can answer "are the counters
// telling the truth" and heal them, not to serve routine status polls.
//
// The caller owns the deadline. There is no internal budget: a partial
// count is not a stale answer, it is a wrong one, so a scan that cannot
// finish returns the context error instead of a short map.
func (s *Store) ScanRepoMemoryEstimates(ctx context.Context) (map[string]graph.RepoMemoryEstimate, error) {
	w := s.effectiveWithdrawn()
	nodes, err := s.scanRepoCounts(ctx, s.stmtAllRepoCountsNodes)
	if err != nil {
		return nil, err
	}
	var edges map[string]int
	if w != nil {
		notIn, nArgs := w.notInSQL("n.repo_prefix")
		toPred, tArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		q := `SELECT n.repo_prefix, COUNT(*)
		  FROM nodes n
		  CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
		 WHERE n.repo_prefix <> '' AND n.view_gen = ? AND ` + notIn + ` AND ` + toPred + `
		 GROUP BY n.repo_prefix`
		args := make([]any, 0, 1+len(nArgs)+len(tArgs))
		args = append(args, s.viewGen)
		args = append(args, nArgs...)
		args = append(args, tArgs...)
		rows, qErr := s.db.QueryContext(ctx, q, args...)
		if qErr != nil {
			if ctx.Err() == nil {
				panicOnFatal(qErr)
			}
			return nil, qErr
		}
		edges = map[string]int{}
		for rows.Next() {
			var repo string
			var n int
			if scanErr := rows.Scan(&repo, &n); scanErr != nil {
				_ = rows.Close()
				if ctx.Err() == nil {
					panicOnFatal(scanErr)
				}
				return nil, scanErr
			}
			edges[repo] = n
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			if ctx.Err() == nil {
				panicOnFatal(rErr)
			}
			return nil, rErr
		}
		_ = rows.Close()
	} else {
		edges, err = s.scanRepoCounts(ctx, s.repoEdgeCountsStmt(ctx))
		if err != nil {
			return nil, err
		}
	}
	out := make(map[string]graph.RepoMemoryEstimate, len(nodes))
	for repo, n := range nodes {
		if w != nil && w.has(repo) {
			continue
		}
		out[repo] = repoMemEstimateFor(n, edges[repo])
	}
	for repo, e := range edges {
		if w != nil && w.has(repo) {
			continue
		}
		if _, ok := nodes[repo]; !ok {
			out[repo] = repoMemEstimateFor(0, e)
		}
	}
	return out, nil
}

// scanRepoCounts runs one COUNT … GROUP BY repo_prefix scan to completion.
// A scan cut short by the caller's deadline is an error, never a short map.
func (s *Store) scanRepoCounts(ctx context.Context, stmt *sql.Stmt) (map[string]int, error) {
	rows, err := stmt.QueryContext(ctx, s.viewGen)
	if err != nil {
		if ctx.Err() == nil {
			panicOnFatal(err)
		}
		return nil, err
	}
	out := map[string]int{}
	for rows.Next() {
		var repo string
		var n int
		if err := rows.Scan(&repo, &n); err != nil {
			_ = rows.Close()
			if ctx.Err() == nil {
				panicOnFatal(err)
			}
			return nil, err
		}
		if repo != "" { // what belongs to no repository is in no count
			out[repo] = n
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		if ctx.Err() == nil {
			panicOnFatal(err)
		}
		return nil, err
	}
	return out, nil
}

// ReconcileRepoCounters rewrites the persisted per-repo counters from a
// scan result, healing drift between what the indexer recorded and what the
// corpus actually holds. Only the counts are touched: the freshness columns
// (indexed SHA, dirty bit, workspace fingerprint, extractor versions) describe
// the index pass that produced the rows and must survive an audit that did not
// re-index anything.
//
// Repos present in the scan but absent from repo_index_state are skipped
// rather than invented — the empty prefix and the synthetic external-call
// bucket are not tracked repos, and a row here would make them render as one.
func (s *Store) ReconcileRepoCounters(scanned map[string]graph.RepoMemoryEstimate) error {
	for repo, est := range scanned {
		st, found, err := s.GetRepoIndexState(repo)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if st.NodeCount == est.NodeCount && st.EdgeCount == est.EdgeCount {
			continue
		}
		st.NodeCount = est.NodeCount
		st.EdgeCount = est.EdgeCount
		if err := s.SetRepoIndexState(st); err != nil {
			return err
		}
	}
	return nil
}

// -- helpers --------------------------------------------------------------

// panicOnFatal turns truly catastrophic SQLite errors (closed DB,
// schema mismatch, disk-full at insert time) into a panic so callers
// see them, while letting expected sql.ErrNoRows / busy / no-affected
// callers stay quiet. The graph.Store interface deliberately does not
// surface errors -- it mirrors the in-memory store's "everything
// succeeds" contract -- so a fatal storage failure cannot be ignored.
//
// Caller contract: on a teardown-race error panicOnFatal RETURNS rather than
// panicking, so a caller that keeps using the query result after it returns
// MUST nil-check first. `rows, err := db.Query(...); panicOnFatal(err)` leaves
// rows == nil on a swallowed error, and the subsequent rows.Close() /
// rows.Next() would SIGSEGV — the aggregator reads early-return their empty
// value on nil rows for exactly this reason. In one line: fatal panics; a
// teardown-race read returns empty.
func panicOnFatal(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	// A closed statement / database / connection is a teardown race, not
	// data corruption: Close() shuts the store (daemon shutdown, restart,
	// or store swap) while an in-flight reader -- e.g. a deferred
	// parallel-enrich goroutine still holding a cached *sql.Stmt -- runs a
	// query. Crashing the whole daemon over a benign shutdown race is
	// strictly worse than the read returning empty (or a winding-down write
	// being dropped), so treat these as non-fatal.
	if errors.Is(err, sql.ErrConnDone) || isStoreClosedErr(err) {
		return
	}
	// Keep sealed lifecycle refusals and actual SQLite full-volume and I/O
	// failures typed so index/build and watcher recovery recognize them
	// without absorbing other panics. A full disk can surface as either code.
	if errors.Is(err, ErrPayloadGenerationSealed) || isSQLiteFullFailure(err) || isSQLiteIOFailure(err) {
		panic(&StorageError{err: err})
	}
	panic(fmt.Errorf("store_sqlite: %w", err))
}

// isStoreClosedErr reports whether err is the database/sql sentinel for a
// closed prepared statement or a closed database -- string-matched because
// database/sql does not export these as typed errors.
func isStoreClosedErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "statement is closed") ||
		strings.Contains(msg, "database is closed")
}

// -- predicate-shaped reads ---------------------------------------------
//
// Each method runs one indexed SELECT and streams rows back via the
// iter.Seq[T] yield callback. Stops cleanly when yield returns false.
// Heavier than the equivalent bolt path (sql parsing + driver row
// materialisation) but cuts the resolver's wasted full-table scans
// down to "match-only" cardinality, which is the whole point.

// All three predicate iterators here MATERIALISE the query result
// into a slice before yielding, then iterate the slice. This avoids
// a deadlock peculiar to the SQLite backend's single-connection
// pool: a streaming rows-cursor holds THE connection, and any
// callback in the yield body that re-enters the store (e.g. GetNode
// to resolve an edge's caller) blocks forever waiting on the same
// connection. Materialise-then-yield releases the connection before
// the body runs, so re-entrant store calls work.
//
// The "predicate-shaped" win still holds: the indexed SELECT only
// fetches matching rows, not the whole table. We give up streaming
// memory savings (we still build a Go slice of *Edge / *Node) but
// keep the structural advantage that the row count flowing through
// scanEdge is proportional to the result, not the table.

// EdgesByKind reads the handle's generation of one kind. Default handles keep a
// single-statement snapshot; a handle bound through BindAnalysisPages reads page
// by page (edgeKindPages) so no read snapshot is held across a whole kind.
func (s *Store) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	if s.analysisPaged {
		return func(yield func(*graph.Edge) bool) {
			s.yieldEdgesOfKind(kind, yield)
		}
	}
	return func(yield func(*graph.Edge) bool) {
		q := edgesByKindSQL
		args := []any{string(kind), s.viewGen}
		if w := s.effectiveWithdrawn(); w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			q += ` AND ` + edgePred
			args = append(args, wArgs...)
		}
		out, err := readIndexed(q, func(query string) ([]*graph.Edge, error) {
			return s.queryEdgesSQLChecked(query, args...)
		})
		if err != nil {
			panicOnFatal(err)
			return
		}
		for _, e := range out {
			if !yield(e) {
				return
			}
		}
	}
}

// NodesByKind is EdgesByKind for nodes.
func (s *Store) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		out := s.queryNodesSQL(nodesByKindSQL, string(kind), s.viewGen)
		for _, n := range out {
			if !yield(n) {
				return
			}
		}
	}
}

// EdgesWithUnresolvedTarget yields edges whose target is an unresolved stub
// in either form graph.IsUnresolvedTarget recognises. Filters on the
// is_unresolved column rather than matching the target's text in SQL: the
// partial index's lookups land in ascending rowid order, unlike a
// target-ordered index's.
//
// Gate-owned fn-value placeholders (graph.FnValuePlaceholderMarker,
// `unresolved::fnvalue::<name>`) are excluded on top of is_unresolved: the
// master resolver can never bind them, so they are pure pending-set bloat here
// (a live store held millions). The bare form is dropped by the range predicate,
// whose end ':;' is one past the marker (';' == ':'+1); the multi-repo
// COPY-rewrite form is dropped by the NOT LIKE, matching IsFnValuePlaceholder's
// infix shape.
func (s *Store) EdgesWithUnresolvedTarget() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		scan, err := s.BeginUnresolvedEdgeScan(context.Background())
		if err != nil {
			return
		}
		var afterID int64
		for {
			page, err := s.ReadUnresolvedEdgePage(context.Background(), scan, afterID, 2048, 16<<20)
			if err != nil {
				return
			}
			for _, e := range page.Edges {
				if !yield(e) {
					return
				}
			}
			if page.Exhausted || page.NextID <= afterID {
				return
			}
			afterID = page.NextID
		}
	}
}

// queryEdgesSQL runs an edge-shaped SELECT, materialises the rows
// into a slice, and closes the rows-cursor before returning —
// releasing the underlying sql.Conn so the predicate-iterator's
// callback body is free to make re-entrant store calls without
// deadlocking on the MaxOpenConns=1 pool. Companion to the existing
// queryEdges helper that takes a *sql.Stmt; this one takes a raw
// SQL string so the predicate iterators can pass inline queries.
//
// Statement-level, row-level, and cursor-level failures all go through
// panicOnFatal: a teardown-race read still degrades to what was materialised,
// but a real storage failure is raised instead of being handed back as an
// empty or short slice the caller cannot tell from a genuinely small result.
// A row that will not decode ends the scan for the same reason a driver error
// does — skipping it hands back a result that is short by exactly the rows
// that were corrupt, which is the one failure a caller cannot detect.
func (s *Store) queryEdgesSQL(q string, args ...any) []*graph.Edge {
	out, err := s.queryEdgesSQLChecked(q, args...)
	if err != nil {
		panicOnFatal(err)
		return out
	}
	return out
}

func (s *Store) queryEdgesSQLContext(ctx context.Context, q string, args ...any) []*graph.Edge {
	read := s.newEdgeReader()
	rows, err := readIndexed(read.sql(q), func(q string) (*sql.Rows, error) {
		return s.db.QueryContext(ctx, q, args...)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		panicOnFatal(err)
		return nil
	}
	out, err := read.all(rows)
	if err != nil && ctx.Err() == nil {
		panicOnFatal(err)
	}
	return out
}

func (s *Store) queryEdgesSQLChecked(q string, args ...any) ([]*graph.Edge, error) {
	read := s.newEdgeReader()
	rows, err := readIndexed(read.sql(q), func(q string) (*sql.Rows, error) { return s.db.Query(q, args...) })
	if err != nil {
		return nil, err
	}
	return read.all(rows)
}

// all scans and closes rows. It returns the edges before an error.
func (r *edgeReader) all(rows *sql.Rows) ([]*graph.Edge, error) {
	defer func() { _ = rows.Close() }()
	var out []*graph.Edge
	for rows.Next() {
		e, err := r.scan(rows)
		if err != nil {
			return out, err
		}
		if e == nil {
			continue
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// queryNodesSQL is the node-shaped sibling of queryEdgesSQL, with the same
// error contract.
func (s *Store) queryNodesSQL(q string, args ...any) []*graph.Node {
	w := s.effectiveWithdrawn()
	rows, err := s.db.Query(q, args...)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		n, err := scanNodeCursor(rows)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		if n == nil || (w != nil && w.nodeExcluded(n)) {
			continue
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
	return out
}

// lookupChunkSize bounds the IN-list parameter count per SQL query.
// SQLite's default SQLITE_MAX_VARIABLE_NUMBER is 32766 in modern
// builds, but staying well under that keeps query plans stable and
// avoids surprising the parser on monster lists.
const lookupChunkSize = 5000

// GetNodesByIDs collapses N per-id SELECTs into ⌈N/chunk⌉ queries of the
// form `SELECT … FROM nodes INDEXED BY sqlite_autoindex_nodes_1 WHERE id IN
// (?, ?, …) AND view_gen = ?` (see nodesByIDSource). The resolver fires
// hundreds of thousands of these on a large pass; chunking turns hundreds of
// seconds into single-digit seconds.
func (s *Store) GetNodesByIDs(ids []string) map[string]*graph.Node {
	if len(ids) == 0 {
		return nil
	}
	if s.readCtx != nil {
		nodes, err := s.GetNodesByIDsContext(s.readCtx, ids)
		if err != nil {
			analysisProjectionReadError(s.readCtx, err)
			return nil
		}
		return nodes
	}
	// Dedupe + skip empty up front to keep the chunk loop honest.
	seen := make(map[string]struct{}, len(ids))
	uniq := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	out := make(map[string]*graph.Node, len(uniq))
	const nodeCols = lookupNodeCols
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		placeholders := strings.Repeat(",?", len(chunk))[1:]
		q := `SELECT ` + nodeCols + ` FROM ` + nodesByIDSource + ` WHERE id IN (` + placeholders + `) AND view_gen = ?`
		args := make([]any, 0, len(chunk)+1)
		for _, id := range chunk {
			args = append(args, id)
		}
		args = append(args, s.viewGen)
		for _, n := range s.queryNodesSQL(q, args...) {
			if n != nil {
				out[n.ID] = n
			}
		}
	}
	return out
}

// FindNodesByNames collapses N per-name FindNodesByName queries into
// one `SELECT … FROM nodes WHERE name IN (…)` plus an in-Go bucket
// by name. The (name) index makes the SELECT seek-driven, and the
// caller sees the same map[name][]*Node it would have built by
// calling FindNodesByName N times.
func (s *Store) FindNodesByNames(names []string) map[string][]*graph.Node {
	results, _ := s.findNodesByNames(context.Background(), names, false)
	return results
}

// FindNodesByNamesContext keeps the batched exact-name lookup cancellable.
func (s *Store) FindNodesByNamesContext(ctx context.Context, names []string) (map[string][]*graph.Node, error) {
	result, err := s.findNodesByNames(ctx, names, true)
	return checkedSymbolRead(s, ctx, result, err)
}

func (s *Store) findNodesByNames(ctx context.Context, names []string, checked bool) (map[string][]*graph.Node, error) {
	if len(names) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(names))
	uniq := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		uniq = append(uniq, name)
	}
	out := make(map[string][]*graph.Node, len(uniq))
	const nodeCols = lookupNodeCols
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		placeholders := strings.Repeat(",?", len(chunk))[1:]
		q := `SELECT ` + nodeCols + ` FROM nodes WHERE name IN (` + placeholders + `) AND view_gen = ?`
		args := make([]any, 0, len(chunk)+1)
		for _, name := range chunk {
			args = append(args, name)
		}
		args = append(args, s.viewGen)
		var nodes []*graph.Node
		if checked {
			var err error
			nodes, err = s.queryNodesSQLContext(ctx, q, args...)
			if err != nil {
				return nil, err
			}
		} else {
			nodes = s.queryNodesSQL(q, args...)
		}
		for _, n := range nodes {
			if n == nil {
				continue
			}
			out[n.Name] = append(out[n.Name], n)
		}
	}
	return out, nil
}

// -- BulkLoader implementation -------------------------------------------

// BeginBulkLoad / FlushBulk (the graph.BulkLoader bracket) live in
// bulk_load.go. The bracket exists so the indexer's in-memory shadow
// swap activates — the resolver and its post-resolve passes run against
// an in-memory *Graph at nanosecond latency, and the final drain dumps
// the resolved graph to sqlite in one shot. On a first/empty cold index
// the bracket additionally engages a bulk-persist fast path (dropped
// secondary indexes + synchronous=OFF on a pinned connection).
