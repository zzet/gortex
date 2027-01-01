package indexer

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"weak"

	"github.com/gortexhq/fswatcher/v2"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/resolver"
)

// ChangeKind describes the type of filesystem change.
type ChangeKind string

const (
	ChangeCreated  ChangeKind = "created"
	ChangeModified ChangeKind = "modified"
	ChangeDeleted  ChangeKind = "deleted"
	ChangeRenamed  ChangeKind = "renamed"
)

// GraphChangeEvent is emitted after a successful graph patch.
//
// RepoPrefix names the repository whose watcher produced the event.
// MultiWatcher merges the per-repo histories into one feed, and FilePath is
// absolute, so without this field a merged row carries no attribution a
// consumer can filter on. It is empty in single-repo mode, where the lone
// Indexer keeps an empty prefix.
type GraphChangeEvent struct {
	FilePath       string     `json:"file_path"`
	RepoPrefix     string     `json:"repo_prefix,omitempty"`
	Kind           ChangeKind `json:"kind"`
	Classification string     `json:"classification,omitempty"`
	NodesAdded     int        `json:"nodes_added"`
	NodesRemoved   int        `json:"nodes_removed"`
	EdgesAdded     int        `json:"edges_added"`
	EdgesRemoved   int        `json:"edges_removed"`
	Timestamp      time.Time  `json:"timestamp"`
	DurationMs     int64      `json:"duration_ms"`
}

// MutationTicket identifies one admitted file mutation and resolves when the
// graph has applied this generation or a newer coalesced generation.
type MutationTicket struct {
	Path       string
	Generation uint64
	Done       <-chan MutationResult
	// PublicationRecord is optional, immutable admission metadata. Native
	// events have none. The watcher binds it before waking work; the existing
	// consumer of Done records completion, never a second channel reader.
	PublicationRecord *PublicationPhaseRecord `json:"-"`
	tierMu            sync.RWMutex
	tiers             MutationTierState
}

// mutationWaiter owns only outstanding ticket state. Publication metadata is
// released with the same completion/stop paths as its existing result channel;
// it is not a separate tracing registry or completed-history collection.
type mutationWaiter struct {
	sharedInvocation   *sharedSetInvocation
	ticket             *MutationTicket
	tool               bool
	native             bool
	landed             bool        // body applied; a parked catch-up completes it
	enqueued           os.FileInfo // the file when the ticket was issued
	issued             time.Time
	done               chan MutationResult
	publication        *PublicationPhaseRecord
	schedulingEntered  time.Time
	backgroundEligible bool
	timerObservation   *canonicalPointTimer
}

// MutationResult is the terminal graph-freshness result for a ticket.
type MutationResult struct {
	RequestedGeneration uint64
	AppliedGeneration   uint64
	Reindexed           bool
	Err                 error
	// DerivedFanout is the completeness fact for the BOUNDED DERIVED passes
	// that ran while this mutation was applied. It is strictly additive and
	// answers a different question from Reindexed: Reindexed says the graph
	// read these bytes, DerivedFanout says whether the derived work OVER those
	// bytes — the affected-by re-resolution that rebinds the changed symbol's
	// dependants — finished. A truncated pass leaves the files it names
	// holding edges and persisted reference facts derived against the
	// pre-edit shape, and before this field nothing outside the daemon's own
	// logs could tell that apart from a complete pass.
	DerivedFanout DerivedFanoutCompleteness

	// CoalescedByOwnedPublication means a later same-path point publication
	// completed under its own ticket, covering this earlier waiter.
	CoalescedByOwnedPublication bool
}

// DerivedFanoutCompleteness carries one mutation's bounded-derived-pass
// completeness fact out to the caller that asked for the mutation.
//
// Observed is the discriminator and it is NOT redundant with Complete. It is
// true only when a bounded derived pass APPLIED ITS BOUND while this mutation
// was being patched (affected_by.go observeDerivedFanoutPass). The zero value
// therefore means "this mutation did not measure the fan-out" and covers every
// path that never ran the pass: an admission failure, a FAILED patch, a storm
// batch, a checkout refresh, a metadata-only commit, and a repository whose
// global passes are deferred. Reporting any of those as "complete" would be
// the exact lie the bounded pass's completeness fact exists to prevent, so a
// consumer renders nothing unless Observed is true.
type DerivedFanoutCompleteness struct {
	Observed bool `json:"observed"`
	// Complete is true when every bounded derived pass that ran inside the
	// observed window refreshed everything it was supposed to.
	Complete bool `json:"complete"`
	// Dropped is the number of DISTINCT files those passes left holding a
	// stale resolution, unioned across passes
	// (graph.MutationReceipt.DroppedFanoutFiles).
	Dropped int `json:"dropped,omitempty"`
	// Passes names the cut passes, sorted, so a consumer can say WHICH derived
	// work was bounded rather than only that some was.
	Passes []string `json:"passes,omitempty"`
}

// DerivedFanoutFromReceipt lowers the receipt axis a bounded pass writes
// (graph.MutationReceipt.FanoutTruncations) into the fact a mutation caller
// reads. A receipt that was genuinely observed and carries no truncation is a
// complete fan-out, which is a positive answer, not an absent one.
func DerivedFanoutFromReceipt(receipt graph.MutationReceipt) DerivedFanoutCompleteness {
	fanout := DerivedFanoutCompleteness{
		Observed: true,
		Complete: receipt.DerivedFanoutComplete(),
	}
	if fanout.Complete {
		return fanout
	}
	fanout.Dropped = receipt.DroppedFanoutFiles()
	for _, fact := range receipt.FanoutTruncations {
		if fact.Pass != "" && fact.Dropped > 0 {
			fanout.Passes = append(fanout.Passes, fact.Pass)
		}
	}
	sort.Strings(fanout.Passes)
	return fanout
}

// SymbolChangeCallback is called when symbols change during file re-indexing.
// It receives the file path, old symbols (before eviction), and new symbols (after re-index).
type SymbolChangeCallback func(filePath string, oldSymbols, newSymbols []*graph.Node)

// symbolChangeNotification freezes one callback and its payload while a graph
// mutation is still admitted. The callback itself is dispatched only after the
// repository lane has been released, so a callback may safely re-enter an
// indexing API for the same repository.
type symbolChangeNotification struct {
	callback   SymbolChangeCallback
	filePath   string
	oldSymbols []*graph.Node
	newSymbols []*graph.Node
}

// Watcher keeps the knowledge graph in live sync with the filesystem.
type Watcher struct {
	// indexer is the original lane carrier. MultiWatcher installs currentIndexer
	// so a long-lived watcher selects the currently registered Indexer only after
	// this stable per-repository lane admits the mutation.
	indexer        *Indexer
	currentIndexer func() *Indexer
	fsw            fswatcher.Watcher
	fsCancel       context.CancelFunc
	config         config.WatchConfig
	// degradedNoFsnotify is set when Start skipped or fell back from the native
	// fsnotify backend, relying on the adaptive poller + git hooks instead.
	// Guarded by backendMu once Start runs; test fixtures that never call Start
	// may set it directly before Stop.
	degradedNoFsnotify bool
	backendMu          sync.Mutex
	loopStarted        bool
	fallbackPollerOnly bool
	fallbackPermanent  bool
	fallbackReason     string
	fallbackSince      time.Time
	fallbackRetryCount int
	fallbackNextRetry  time.Time
	fallbackRetrying   bool
	retryLoopActive    bool
	fallbackRetryWG    sync.WaitGroup
	// Lock-free watch status snapshot for health and status probes.
	// statusMu serializes snapshot rebuilds without ever being held while
	// holding backendMu or degradedMu, or across callbacks/I/O.
	statusMu       sync.Mutex
	statusSnap     atomic.Pointer[RepoWatchStatus]
	statusChangeCb atomic.Pointer[func()]
	excludes       *excludes.Matcher
	// currentExcludePatterns is installed by MultiWatcher for its configured
	// repository. ConfigManager returns immutable, shared policy snapshots.
	currentExcludePatterns     func() []string
	currentIncludePatterns     func() []string
	excludePolicyIncludes      []string
	excludePolicyMu            sync.Mutex
	excludePolicyPatterns      []string
	excludePolicyMatcher       *excludes.Matcher
	excludePolicyReused        bool        // the backend filter reuses the matcher; a check is scheduled
	excludePolicyCheck         *time.Timer // that check; guarded by mu, holds one asyncWork token
	events                     chan GraphChangeEvent
	history                    []GraphChangeEvent
	historyMu                  sync.Mutex
	pending                    map[string]*time.Timer
	pendingGeneration          map[string]uint64
	mutationWaiters            map[string]map[uint64]mutationWaiter
	failedPaths                map[string]MutationTierState // retained failures only; guarded by mu
	heldNative                 map[string]ChangeKind        // native echoes awaiting outstanding tool receipts; guarded by mu
	mutationEchoesAttached     uint64
	mutationSuperseded         uint64
	mutationWaitersLater       uint64
	observedMutationGeneration map[string]uint64 // lazy index into outstanding waiters, not timing history
	nextGeneration             uint64
	// mutationRetryDelayFn and pointMutationPatch are deterministic test seams.
	// Production retries use mutationRetryBackoff and the complete point pipeline.
	mutationRetryDelayFn   func(int) time.Duration
	pointMutationPatch     func(string, ChangeKind, uint64) error
	mutationBeforeComplete func(string, uint64)
	mutationTimerArmed     func(time.Duration) // test hook: actual point/storm timer argument
	mu                     sync.Mutex
	stopping               bool
	asyncWork              sync.WaitGroup
	stopCtx                context.Context
	cancelStop             context.CancelFunc
	treeReindex            func(context.Context) (*IndexResult, error)
	readAhead              pointReadAhead
	catchupDrain           // finishes parked catch-ups (watcher_catchup.go)
	// patchMu serialises per-path patchGraph invocations so the
	// post-patch reach rebuild (which scans every Node.Meta) cannot
	// race with another debounced patch's IndexFile / EvictFile /
	// detectClonesAndEmitEdges, all of which mutate the same Meta
	// maps unprotected. Storm-mode uses patchGraphNoResolve (driven
	// from a single goroutine in drainStorm) and bypasses this lock.
	patchMu sync.Mutex
	logger  *zap.Logger
	done    chan struct{}
	watcherMutationAdmission
	stopped          chan struct{}
	stoppedOnce      sync.Once
	symbolChangeCb   SymbolChangeCallback
	symbolChangeCbMu sync.RWMutex
	sourceEventCb    func(string)
	sourceEventCbMu  sync.RWMutex

	// Degraded-watch state: set when the OS can't fully cover the tree —
	// inotify watch exhaustion (ENOSPC) or FD exhaustion (EMFILE/ENFILE).
	// degradedReason is the operator-facing explanation (surfaced as a
	// whole-index "frozen" banner on read tools); degradedLogged makes the
	// operator log warning fire exactly once; degradedCb (optional) pushes the
	// notice onto the daemon's health channel. Guarded by degradedMu.
	degradedMu     sync.RWMutex
	degradedReason string
	degradedLogged bool
	degradedCb     func(reason string)

	// The event loop acknowledges startup and relation-read barriers here.
	probeWaiters sync.Map
	relations    relationJournal
	relationWake chan struct{} // guarded by mu; lazy, shared by waiting strict reads
	// initialReplayProbeWritten is a test seam fired after the Darwin startup
	// barrier creates a marker inside a watched root. nil in production.
	initialReplayProbeWritten func(string)
	// initialReplayDrainStarted and initialReplayMarkerCreating are test seams
	// for writes at the two Darwin startup ordering boundaries. nil in
	// production.
	initialReplayDrainStarted   func()
	initialReplayMarkerCreating func(string)
	// mutationBeforeAdmission and pointMutationClaimed expose the two point
	// mutation lifecycle boundaries to deterministic shutdown tests.
	mutationBeforeAdmission  func()
	pointMutationClaimed     func(string)
	stopAdmissionClosed      func()
	startFailureBeforeSignal func()
	// newBackend and startup/retry timing seams let tests drive Start's
	// readiness wait and background promotion deterministically without
	// multi-second sleeps. Zero/nil in production.
	newBackend              func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error)
	newBackendWithReady     func(ready chan struct{}, opts ...fswatcher.WatcherOpt) (fswatcher.Watcher, error)
	backendReadyTimeout     time.Duration
	pollerHeadSHATimeout    time.Duration
	nativeRetryInitialDelay time.Duration
	nativeRetryMaxDelay     time.Duration
	nativeRetryJitterFn     func(time.Duration) time.Duration
	nativeRetryHook         func(attempt int, err error)
	nativePromoteSem        chan struct{}
	slowWatchMountFn        func(string) bool
	confirmProbeWritten     func(string)
	startupBarrierMode      startupBarrierKind
	beforePromoteCommit     func()
	afterPromoteCommit      func()

	// Storm-mode state. Guarded by stormMu so the hot per-file
	// debounce path (mu) doesn't contend with rate-tracking.
	stormMu                     sync.Mutex
	eventTimes                  []time.Time // sliding window of recent event timestamps
	stormQueue                              // paths of file events
	stormEdits                  stormQueue  // paths of edit sets; an edit set never waits for the other two queues
	stormRedos                  stormQueue  // edit sets that failed and wait for their backoff
	stormStopped                bool        // Stop has closed storm admission
	sharedOwnerLegacyFinalizing func(time.Time)
	sharedOwnerBeforeProjection func(time.Time)
	stormWork                   sync.WaitGroup      // scheduled/running timer callbacks
	stormDrained                func(int)           // test hook: batch drained; batch size arg
	stormBeforeLock             func()              // test hook: immediately before repository-lane admission
	batchReindex                watcherBatchReindex // one bounded batch; MultiWatcher installs shared catch-up
	discoverReindex             watcherBatchReindex // additive directory discovery with the same complete tail
	// pointReindexRaw runs the complete exact-path pipeline after the watcher
	// already owns the repository lane. MultiWatcher installs its raw tail here.
	pointReindexRaw func(string, *PublicationStamps) (*IndexResult, error)

	// watchRoots are the roots of the latest backend. Its filter runs on
	// the backend's goroutines.
	watchRoots atomic.Pointer[[]watchRoot]

	// poller is the adaptive-interval fallback that re-checks git
	// HEAD movement and tracked-file mtimes on a timer, catching the
	// changes the fsnotify backend misses (inotify watch exhaustion,
	// network filesystems, dropped events). Created in Start and torn
	// down in Stop alongside the fsnotify backend. nil when the
	// per-repo watcher is disabled via WatchConfig.Enabled.
	poller *Poller

	// reconcileMu guards the overflow-driven full-tree reconcile.
	// reconcilePending keeps one worker in flight; reconcileGeneration advances
	// for every overflow / dropped-event signal so a signal arriving during a
	// tree walk produces one coalesced follow-up pass. The kernel inotify queue
	// can overflow (EventOverflow) or the backend can drop events
	// under backpressure (the Dropped() channel), and either means we
	// may have lost a change with no path to re-index. Without this the
	// lost event waits on the up-to-1h janitor. reconcileFn is a test
	// seam: nil in production (the real full-tree coordinator runs).
	reconcileMu         sync.Mutex
	reconcilePending    bool
	reconcileGeneration uint64
	reconcileDone       chan struct{} // closed when the worker in flight exits
	reconcileFn         func()
	reconcilePace       reconcilePace

	// pendingScanDirs coalesces newly-created directories awaiting a
	// scoped subtree re-index — the new-subdir race (see enqueueDirScan).
	// dirScanActive guards a single in-flight drainer goroutine; scanFn
	// is a test seam, nil in production (the real IncrementalReindexPaths
	// runs). All three are guarded by reconcileMu.
	pendingScanDirs map[string]struct{}
	dirScanActive   bool
	scanFn          func(map[string]struct{})

	// pendingReresolve coalesces files the shape-degradation guard flagged
	// for a forced scoped re-resolve (see enqueueReresolve). reresolveActive
	// guards a single in-flight drainer; reresolveFn is a test seam, nil in
	// production (the real ReresolveFileScoped runs). All three are guarded
	// by reconcileMu.
	pendingReresolve map[string]struct{}
	reresolveActive  bool
	reresolveFn      func(map[string]struct{})
}

const (
	maxHistory             = 1000
	mutationRetryBaseDelay = 100 * time.Millisecond
	mutationRetryMaxDelay  = 5 * time.Second
	maxPointRebindRetries  = 2
)

func retryableMutationError(err error) bool {
	var committed interface{ Committed() bool }
	if errors.As(err, &committed) && committed.Committed() {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, resolver.ErrReindexWriteRefused)
}

func mutationRetryBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return mutationRetryBaseDelay
	}
	delay := mutationRetryBaseDelay
	for n := 1; n < attempt; n++ {
		if delay >= mutationRetryMaxDelay/2 {
			return mutationRetryMaxDelay
		}
		delay *= 2
	}
	if delay > mutationRetryMaxDelay {
		return mutationRetryMaxDelay
	}
	return delay
}

func (w *Watcher) mutationRetryDelay(attempt int) time.Duration {
	if w.mutationRetryDelayFn != nil {
		return w.mutationRetryDelayFn(attempt)
	}
	return mutationRetryBackoff(attempt)
}

var (
	errMutationSuperseded    = errors.New("mutation generation superseded")
	errPatchLandedSuperseded = fmt.Errorf("mutation patch landed: %w", errMutationSuperseded)
	errMutationPatchAborted  = errors.New("mutation patch aborted")
	errWatcherStopped        = errors.New("watcher stopped before mutation completed")
	errWatcherIndexerMissing = errors.New("watcher repository indexer is no longer registered")
	// errStartupBarrierIncomplete marks a Darwin startup barrier that was
	// established — the markers were written and published — but never
	// observed its own tail. It separates a liveness fault, where the right
	// answer is to degrade and keep watching, from a setup fault such as an
	// unwritable root, which stays fail-closed.
	errStartupBarrierIncomplete = errors.New("watcher: startup marker barrier incomplete")
)

// WatchMode describes how a repository's file watcher is currently tracking changes.
type WatchMode string

const (
	WatchModeLive            WatchMode = "live"
	WatchModePoller          WatchMode = "poller"
	WatchModePollerPermanent WatchMode = "poller_permanent"
	WatchModeFailed          WatchMode = "failed"
)

type startupBarrierKind uint8

const (
	startupBarrierPlatformDefault startupBarrierKind = iota
	startupBarrierDarwinMarkers
	startupBarrierProbeConfirm
)

// RepoWatchStatus summarizes the live-vs-poller state of one repository's watcher.
type RepoWatchStatus struct {
	Prefix         string    `json:"prefix"`
	Mode           WatchMode `json:"mode"`
	PollerFallback bool      `json:"poller_fallback,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	FallbackSince  time.Time `json:"fallback_since,omitempty"`
	RetryCount     int       `json:"retry_count,omitempty"`
	NextRetryAt    time.Time `json:"next_retry_at,omitempty"`
	Retrying       bool      `json:"retrying,omitempty"`
	// A full check for strict relation reads does not degrade ordinary reads.
	StrictRelationFallbackReason string `json:"strict_relation_fallback_reason,omitempty"`
}

// A stable random tag distinguishes this process's delayed cleanup events
// from files left by other watchers, even after PID reuse.
var watcherProbePrefix = fmt.Sprintf("%s%d-%d-", probeMarker, os.Getpid(), rand.Uint64())
var watcherProbeSeq atomic.Uint64

func nextProbeBase(index int) string {
	return fmt.Sprintf("%s%d-%d", watcherProbePrefix, watcherProbeSeq.Add(1), index)
}

// Startup barrier & background live-watcher promotion defaults.
const (
	// defaultStartupBarrierTimeout is the flat 5s initial startup readiness
	// and ordering-barrier timeout when no override is configured. Initial
	// Start never exceeds this bound even in large multi-repo installs; slow
	// repositories fall back to the adaptive poller and use the scaled budget
	// during background promotion instead.
	defaultStartupBarrierTimeout = 5 * time.Second
	// maxAdaptiveStartupBarrierTimeout caps the automatic load-scaled budget
	// used during background live-watcher promotion.
	maxAdaptiveStartupBarrierTimeout = 30 * time.Second
	// adaptivePeerStep adds modest headroom per additional concurrent
	// promotion slot allowed by the shared promotion semaphore.
	adaptivePeerStep = 500 * time.Millisecond
	// adaptiveFileStep adds bounded headroom for large trees during background
	// promotion so a large monorepo gets modest extra room without saturating
	// the ceiling.
	adaptiveFileChunkSize = 10_000
	adaptiveFileStep      = 1 * time.Second
	maxAdaptiveFileBump   = 10 * time.Second

	// Background promotion retry backoff after falling back to the poller.
	defaultNativeRetryInitialDelay = 30 * time.Second
	defaultNativeRetryMaxDelay     = 10 * time.Minute

	// Darwin marker barrier re-probe backoff: if the first probe races
	// FSEvents stream registration under load or on /var/folders, re-probing
	// completes the barrier without waiting out the full timeout.
	darwinMarkerReprobeInitial = 500 * time.Millisecond
	darwinMarkerReprobeMax     = 4 * time.Second
)

// startupBarrierTimeoutOverride parses GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT
// when explicitly set to a valid positive Go duration.
func startupBarrierTimeoutOverride() (time.Duration, bool) {
	raw := os.Getenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// startupBarrierTimeout returns the startup-barrier budget.
// GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT overrides it with any positive Go
// duration ("15s", "60s", "500ms") for installs whose backend startup or
// FSEvents delivery is slower than the default allows — a very large tree,
// many concurrently watched repos, a busy machine, or a network volume.
// An unparseable or non-positive value keeps the default.
func startupBarrierTimeout() time.Duration {
	if d, ok := startupBarrierTimeoutOverride(); ok {
		return d
	}
	return defaultStartupBarrierTimeout
}

// adaptivePromotionBarrierTimeout scales the background live-watcher promotion
// budget for the promotion concurrency bound (semaphore width) and large
// repository trees when no explicit override is configured.
func adaptivePromotionBarrierTimeout(concurrency, fileCount int) time.Duration {
	d := defaultStartupBarrierTimeout
	if concurrency > 1 {
		d += time.Duration(concurrency-1) * adaptivePeerStep
	}
	if fileCount > 0 {
		fileBump := time.Duration(fileCount/adaptiveFileChunkSize) * adaptiveFileStep
		if fileBump > maxAdaptiveFileBump {
			fileBump = maxAdaptiveFileBump
		}
		d += fileBump
	}
	if d < defaultStartupBarrierTimeout {
		return defaultStartupBarrierTimeout
	}
	if d > maxAdaptiveStartupBarrierTimeout {
		return maxAdaptiveStartupBarrierTimeout
	}
	return d
}

func (w *Watcher) promotionPeerCount() int {
	if w.nativePromoteSem != nil {
		if n := cap(w.nativePromoteSem); n > 0 {
			return n
		}
	}
	return 1
}

func (w *Watcher) trackedFileCount() int {
	idx := w.currentMutationIndexer()
	if idx == nil {
		idx = w.indexer
	}
	if idx == nil {
		return 0
	}
	idx.mtimeMu.RLock()
	fileCount := len(idx.fileMtimes)
	idx.mtimeMu.RUnlock()
	return fileCount
}

func (w *Watcher) promotionAdaptiveBarrierBudget() time.Duration {
	return adaptivePromotionBarrierTimeout(w.promotionPeerCount(), w.trackedFileCount())
}

func (w *Watcher) startupBackendReadyTimeout() time.Duration {
	if w.backendReadyTimeout > 0 {
		return w.backendReadyTimeout
	}
	if d, ok := startupBarrierTimeoutOverride(); ok {
		// On Darwin, sub-second env overrides (such as "1ns" in marker-barrier
		// tests) target the FSEvents ordering marker barrier rather than
		// FSEventStreamCreate/Start itself; keep the 5s floor for stream
		// creation while honoring all >=1s overrides for both phases.
		if !w.usesDarwinMarkerBarrier() || d >= time.Second {
			return d
		}
	}
	return defaultStartupBarrierTimeout
}

func (w *Watcher) startupMarkerBarrierTimeout() time.Duration {
	if d, ok := startupBarrierTimeoutOverride(); ok {
		return d
	}
	if w.backendReadyTimeout > 0 {
		return w.backendReadyTimeout
	}
	return defaultStartupBarrierTimeout
}

func (w *Watcher) promotionBackendReadyTimeout() time.Duration {
	if w.backendReadyTimeout > 0 {
		return w.backendReadyTimeout
	}
	if d, ok := startupBarrierTimeoutOverride(); ok {
		if !w.usesDarwinMarkerBarrier() || d >= time.Second {
			return d
		}
	}
	return w.promotionAdaptiveBarrierBudget()
}

func (w *Watcher) promotionMarkerBarrierTimeout() time.Duration {
	if d, ok := startupBarrierTimeoutOverride(); ok {
		return d
	}
	if w.backendReadyTimeout > 0 {
		return w.backendReadyTimeout
	}
	return w.promotionAdaptiveBarrierBudget()
}

func (w *Watcher) usesDarwinMarkerBarrier() bool {
	switch w.startupBarrierMode {
	case startupBarrierDarwinMarkers:
		return true
	case startupBarrierProbeConfirm:
		return false
	default:
		return runtime.GOOS == "darwin"
	}
}

func (w *Watcher) isSlowWatchMount(path string) bool {
	if w.slowWatchMountFn != nil {
		return w.slowWatchMountFn(path)
	}
	return slowWatchMount(path)
}

func nextRetryDelay(delay, maxDelay time.Duration) time.Duration {
	if delay <= 0 {
		return maxDelay
	}
	if delay >= maxDelay/2 {
		return maxDelay
	}
	return delay * 2
}

// jitterRetryDelay spreads background promotion wakeups uniformly across
// [0.8*d, 1.2*d] (±20%) so repositories that fell back together do not retry
// as a synchronized herd.
func jitterRetryDelay(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	span := d / 5
	if span <= 0 {
		return d
	}
	offset := time.Duration(rand.Int64N(2*int64(span)+1)) - span
	return d + offset
}

func (w *Watcher) applyNativeRetryJitter(d time.Duration) time.Duration {
	if w.nativeRetryJitterFn != nil {
		return w.nativeRetryJitterFn(d)
	}
	return jitterRetryDelay(d)
}

func (w *Watcher) isStopping() bool {
	w.mu.Lock()
	stopping := w.stopping
	w.mu.Unlock()
	return stopping
}

func backendPartialCount(fsw fswatcher.Watcher) int64 {
	if fsw == nil {
		return 0
	}
	return fsw.Stats().EventsPartial
}

// probeMarker is the prefix of handshake-probe filenames
// (see confirmBackendWatchActive and reconcileInitialReplayThroughMarkers)
// and used by handleEvent to absorb their create/remove events without
// touching the indexer.
const probeMarker = ".gortex-watcher-handshake-"

// NewWatcher creates a Watcher for the given indexer.
//
// cfg.Exclude is expected to carry the full effective pattern list (from
// ConfigManager.EffectiveExclude). If it is empty — e.g. a direct caller
// that bypasses ConfigManager — the watcher falls back to the builtin
// baseline so the obvious non-source dirs stay ignored.
func NewWatcher(idx *Indexer, cfg config.WatchConfig, logger *zap.Logger) (*Watcher, error) {
	debounce := cfg.DebounceMs
	if debounce <= 0 {
		debounce = 150
	}
	cfg.DebounceMs = debounce

	// Storm-mode defaults — high enough that a repo producing normal save
	// traffic stays on the per-file path. Tri-state: a negative threshold
	// is the explicit opt-out, zero means "unset" and takes the default.
	// Batching is the default because the per-file path arms one timer,
	// and so one goroutine, per changed path.
	switch {
	case cfg.StormThreshold < 0:
		cfg.StormThreshold = 0
	case cfg.StormThreshold == 0:
		cfg.StormThreshold = config.DefaultStormThreshold()
	}
	if cfg.StormWindowMs <= 0 {
		cfg.StormWindowMs = 500
	}
	if cfg.StormQuietPeriodMs <= 0 {
		cfg.StormQuietPeriodMs = 500
	}

	patterns := cfg.Exclude
	if len(patterns) == 0 {
		patterns = excludes.Builtin
	}

	stopCtx, cancelStop := context.WithCancel(context.Background())
	return &Watcher{
		stopCtx:           stopCtx,
		cancelStop:        cancelStop,
		indexer:           idx,
		config:            cfg,
		excludes:          excludes.NewWithIncludes(patterns, cfg.Include),
		events:            make(chan GraphChangeEvent, 64),
		pending:           make(map[string]*time.Timer),
		pendingGeneration: make(map[string]uint64),
		stormQueue:        stormQueue{stormBatch: make(map[string]ChangeKind), stormGenerations: make(map[string]uint64)},
		logger:            logger,
		done:              make(chan struct{}),
		stopped:           make(chan struct{}),
	}, nil
}

// currentMutationIndexer returns the currently registered per-repository
// Indexer for a MultiWatcher-owned watcher. Standalone watchers have no
// registry indirection and continue to use their construction-time Indexer.
func (w *Watcher) currentMutationIndexer() *Indexer {
	if w.currentIndexer != nil {
		return w.currentIndexer()
	}
	return w.indexer
}

// cloneSymbolChangeNodes detaches callback payloads from graph-owned node and
// metadata maps. Graph swaps may reuse or update those objects as soon as the
// repository lane opens for the next mutation.
func cloneSymbolChangeNodes(nodes []*graph.Node) []*graph.Node {
	if nodes == nil {
		return nil
	}
	cloned := make([]*graph.Node, len(nodes))
	for i, node := range nodes {
		if node == nil {
			continue
		}
		copyNode := *node
		if node.Meta != nil {
			copyNode.Meta = make(map[string]any, len(node.Meta))
			for key, value := range node.Meta {
				copyNode.Meta[key] = cloneSymbolChangeMeta(value)
			}
		}
		cloned[i] = &copyNode
	}
	return cloned
}

func cloneSymbolChangeMeta(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(typed))
		for key, nested := range typed {
			cloned[key] = cloneSymbolChangeMeta(nested)
		}
		return cloned
	case map[string]string:
		cloned := make(map[string]string, len(typed))
		for key, nested := range typed {
			cloned[key] = nested
		}
		return cloned
	case []any:
		cloned := make([]any, len(typed))
		for i, nested := range typed {
			cloned[i] = cloneSymbolChangeMeta(nested)
		}
		return cloned
	case []string:
		return append([]string(nil), typed...)
	case []int:
		return append([]int(nil), typed...)
	default:
		return value
	}
}

func (w *Watcher) captureSymbolChange(
	pending *symbolChangeNotification,
	filePath string,
	oldSymbols, newSymbols []*graph.Node,
) {
	if pending == nil {
		return
	}
	w.symbolChangeCbMu.RLock()
	callback := w.symbolChangeCb
	w.symbolChangeCbMu.RUnlock()
	if callback == nil {
		return
	}
	*pending = symbolChangeNotification{
		callback:   callback,
		filePath:   filePath,
		oldSymbols: cloneSymbolChangeNodes(oldSymbols),
		newSymbols: cloneSymbolChangeNodes(newSymbols),
	}
}

func (pending *symbolChangeNotification) dispatch() {
	if pending == nil || pending.callback == nil {
		return
	}
	pending.callback(pending.filePath, pending.oldSymbols, pending.newSymbols)
}

type nativeStartKind int

const (
	nativeStartOK nativeStartKind = iota
	nativeStartTimedOut
	nativeStartExhausted
	nativeStartHardErr
	nativeStartStopped
)

type nativeStartOutcome struct {
	kind              nativeStartKind
	err               error
	fsw               fswatcher.Watcher
	cancel            context.CancelFunc
	startupAccepted   chan bool
	barrierIncomplete bool
	barrierErr        error
	partialCoverage   bool
	bufferedEvents    []fswatcher.WatchEvent
	bufferedOverflow  bool
}

func (o *nativeStartOutcome) abort() {
	if o == nil {
		return
	}
	if o.startupAccepted != nil {
		select {
		case o.startupAccepted <- false:
		default:
		}
	}
	if o.cancel != nil {
		o.cancel()
	}
	if o.fsw != nil {
		o.fsw.Close()
	}
}

func (w *Watcher) startNativeAttempt(
	absPaths []string,
	readyTimeout, barrierTimeout time.Duration,
	promoting bool,
) nativeStartOutcome {
	ready := make(chan struct{})
	// Own the events and dropped channels, so that the library never closes
	// them: loop() ends on its own stop signal, and a stopped backend is
	// reported by the goroutine below. The sizes are the library's defaults.
	droppedSize := max(fswatcher.DefaultBufferSize/fswatcher.MaxDroppedBufferRatio, fswatcher.MinDroppedBuffer)
	fswEvents := make(chan fswatcher.WatchEvent, fswatcher.DefaultBufferSize)
	fswDropped := make(chan fswatcher.WatchEvent, droppedSize)

	opts := []fswatcher.WatcherOpt{
		// Deliver events at once. Our per-file debounce and storm mode
		// decide which of them belong together.
		fswatcher.WithCooldown(0),
		// Drop the library's own logging chatter; we surface what we
		// care about through our own logger.
		fswatcher.WithSeverity(fswatcher.SeverityError),
		// Block Start until the OS-level streams are actually live.
		// Without this the first events after Start race against
		// stream registration and silently disappear.
		fswatcher.WithReadyChannel(ready),
		// We own the channels (see above).
		fswatcher.WithCustomChannels(fswEvents, fswDropped),
		// Report .gitignore, .github and other hidden paths too. The exclude
		// rules decide which of them count.
		fswatcher.WithHidden(),
	}
	filter := &watcherExcludeFilter{w: w}
	roots := make([]watchRoot, 0, len(absPaths))
	for _, absPath := range absPaths {
		root := newWatchRoot(absPath, w.indexer.rootPath)
		roots = append(roots, root)
		// Hand the backend our exclude matcher so events under ignored
		// trees — .git, node_modules, vendor, target — are dropped at the
		// source instead of crossing the event channel, the aggregator and
		// the storm counter only for handleEvent to discard them. An npm
		// install or a branch checkout is mostly this traffic.
		//
		// This does not reduce the inotify watch count on Linux: the
		// backend's recursive walk adds a watch per subdirectory without
		// consulting the filter (fswatcher watcher_linux_inotify.go), and
		// the filter is applied only on the event path. Skipping excluded
		// folders in that walk would cut the count.
		opts = append(opts, fswatcher.WithPath(root.reported, fswatcher.WithPathFilter(filter)))
	}
	w.watchRoots.Store(&roots)

	var (
		fsw fswatcher.Watcher
		err error
	)
	switch {
	case w.newBackendWithReady != nil:
		fsw, err = w.newBackendWithReady(ready, opts...)
	case w.newBackend != nil:
		fsw, err = w.newBackend(opts...)
	default:
		fsw, err = fswatcher.New(opts...)
	}
	if err != nil {
		return nativeStartOutcome{kind: nativeStartHardErr, err: err}
	}

	ctx, cancel := context.WithCancel(context.Background())
	watchErr := make(chan error, 1)
	// Watch may return while startup is deciding how to finish.
	// Only an accepted native backend can report a runtime failure.
	startupAccepted := make(chan bool, 1)
	out := nativeStartOutcome{
		fsw:             fsw,
		cancel:          cancel,
		startupAccepted: startupAccepted,
	}

	go func() {
		err := fsw.Watch(ctx)
		watchErr <- err
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		if accepted := <-startupAccepted; !accepted {
			return
		}
		select {
		case <-w.done:
			return
		default:
		}
		// The accepted native backend is no longer running. We own the
		// event channels precisely so the library never closes them, which
		// means loop() cannot notice — it just parks in its select and the
		// watcher stays alive and deaf. Nothing else observes this, so
		// without a degraded reason here the graph quietly ages while the
		// daemon keeps reporting the repository watched.
		//
		// Defer to a reason already on record: the errno-specific ones name
		// the sysctl or ulimit to raise, which this generic notice would
		// otherwise overwrite with strictly less for the operator to act on.
		if w.DegradedReason() != "" {
			return
		}
		w.markDegraded(
			"the native file watcher stopped — live edits are no longer reaching the graph; restart the daemon to resume watching (the adaptive poller covers some changes)",
			"watcher: backend stopped — the watcher is deaf until the daemon restarts",
			err,
		)
	}()

	// Wait for the backend to become ready or fail fast on early
	// initialisation errors (e.g. an inotify add returning ENOSPC).
	readyTimer := time.NewTimer(readyTimeout)
	select {
	case <-ready:
		if !readyTimer.Stop() {
			select {
			case <-readyTimer.C:
			default:
			}
		}
	case <-w.done:
		if !readyTimer.Stop() {
			select {
			case <-readyTimer.C:
			default:
			}
		}
		out.abort()
		return nativeStartOutcome{kind: nativeStartStopped, err: errWatcherStopped}
	case err := <-watchErr:
		if !readyTimer.Stop() {
			select {
			case <-readyTimer.C:
			default:
			}
		}
		out.abort()
		if isInotifyExhausted(err) || isFDExhausted(err) {
			return nativeStartOutcome{kind: nativeStartExhausted, err: err}
		}
		return nativeStartOutcome{kind: nativeStartHardErr, err: err}
	case <-readyTimer.C:
		out.abort()
		return nativeStartOutcome{
			kind: nativeStartTimedOut,
			err:  fmt.Errorf("watcher: backend did not become ready within %s", readyTimeout),
		}
	}

	// On Linux, inotify_add_watch can succeed on the root directory while
	// hitting ENOSPC on subdirectories (recording EventsPartial > 0 instead of
	// failing Watch). Never treat a partially covered candidate as a clean
	// promotion recovery — abort it so we release its watches and keep the
	// actionable fs.inotify.max_user_watches degraded warning intact.
	if partial := backendPartialCount(fsw); partial > 0 {
		if promoting {
			out.abort()
			return nativeStartOutcome{
				kind: nativeStartExhausted,
				err:  fmt.Errorf("watcher: inotify watch limit reached on %d subdirectories: %w", partial, syscall.ENOSPC),
			}
		}
		out.partialCoverage = true
	}

	// FSEvents reports its stream as "started" before its startup replay has
	// drained. Synthetic exists events and genuine writes are indistinguishable,
	// so collect (never discard) the quiet-window prefix, then merge it with the
	// ordered marker tail. Persisted file receipts remove unchanged replay paths
	// in one batch query; genuine writes are reconciled before Start returns.
	if w.usesDarwinMarkerBarrier() {
		initialReplay, err := w.drainInitialReplayFrom(fsw, 150*time.Millisecond)
		if err == nil {
			err = w.reconcileInitialReplayThroughMarkersFrom(fsw, absPaths, barrierTimeout, promoting, initialReplay)
		}
		if err != nil {
			if errors.Is(err, errWatcherStopped) {
				out.abort()
				return nativeStartOutcome{kind: nativeStartStopped, err: errWatcherStopped}
			}
			// A barrier that could never be established — an unwritable root —
			// is a setup fault the operator must see, so it stays fail-closed.
			if !errors.Is(err, errStartupBarrierIncomplete) {
				out.abort()
				return nativeStartOutcome{kind: nativeStartHardErr, err: err}
			}
			// During background promotion from the adaptive poller, keep the
			// poller running until FSEvents actually completes its handshake;
			// during initial Start, keep the live stream and degrade loudly.
			if promoting {
				out.abort()
				return nativeStartOutcome{kind: nativeStartTimedOut, err: err}
			}
			out.barrierIncomplete = true
			out.barrierErr = err
		}
	} else {
		// On Linux, fswatcher closes its ready channel as soon as the
		// inotify FD is allocated, and initial watches may still be settling.
		// Probe each path with a sentinel file using the full confirmation
		// window (barrierTimeout) before accepting the backend.
		buffered, overflow, err := w.confirmBackendWatchActive(fsw, absPaths, barrierTimeout)
		if err != nil {
			out.abort()
			if errors.Is(err, errWatcherStopped) {
				return nativeStartOutcome{kind: nativeStartStopped, err: errWatcherStopped}
			}
			return nativeStartOutcome{kind: nativeStartTimedOut, err: err}
		}
		if partial := backendPartialCount(fsw); partial > 0 {
			if promoting {
				out.abort()
				return nativeStartOutcome{
					kind: nativeStartExhausted,
					err:  fmt.Errorf("watcher: inotify watch limit reached on %d subdirectories: %w", partial, syscall.ENOSPC),
				}
			}
			out.partialCoverage = true
		}
		out.bufferedEvents = buffered
		out.bufferedOverflow = overflow
	}

	out.kind = nativeStartOK
	return out
}

// Start begins watching the given paths recursively. The backend is
// fswatcher, which uses FSEvents on macOS (one stream per root,
// constant FD cost) and inotify on Linux (one watch per directory in
// the tree). On the inotify path the per-user `max_user_watches` cap
// applies; bump that sysctl if a multi-repo install grows beyond it.
func (w *Watcher) Start(paths []string) (retErr error) {
	loopLaunched := false
	defer func() {
		if retErr == nil {
			if idx := w.currentMutationIndexer(); idx != nil && idx.unreadAfterStop.Load() {
				w.triggerFullTreeReconcile("unread-after-stop", true)
			}
			return
		}
		if loopLaunched {
			return
		}
		if w.startFailureBeforeSignal != nil {
			w.startFailureBeforeSignal()
		}
		w.signalStopped()
	}()
	if len(paths) == 0 {
		return errors.New("watcher: no paths to watch")
	}
	if idx := w.currentMutationIndexer(); idx != nil {
		if _, _, _, carried := idx.carriedCatchup(w.newerGenerationQueued); carried {
			w.armCatchupDrain() // an earlier watcher of this repository stopped first
		}
	}

	// WSL2 / slow-mount degradation: on a 9p/drvfs mount (a Windows drive
	// under WSL2, an SMB share) or an NFS mount, native fsnotify delivers
	// events late or not at all, and confirmBackendWatchActive would hang per
	// path before timing out. Skip the fsnotify backend entirely and rely
	// on the adaptive poller + git hooks, which are mount-agnostic. The
	// downstream code already tolerates a nil fsw. GORTEX_FORCE_FSNOTIFY=1
	// overrides.
	probe := paths[0]
	if abs, err := filepath.Abs(probe); err == nil {
		probe = abs
	}
	if w.isSlowWatchMount(probe) {
		if w.logger != nil {
			w.logger.Warn("watcher: slow mount detected — disabling native fsnotify, using adaptive poller",
				zap.String("path", probe))
		}
		w.enterPollerFallback(nil, false, "slow mount detected — live edits reach the graph through the adaptive poller")
		return nil
	}

	absPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		absPath, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		absPaths = append(absPaths, absPath)
	}

	readyTimeout := w.startupBackendReadyTimeout()
	barrierTimeout := w.startupMarkerBarrierTimeout()
	out := w.startNativeAttempt(absPaths, readyTimeout, barrierTimeout, false)
	switch out.kind {
	case nativeStartOK:
	case nativeStartStopped, nativeStartHardErr:
		return out.err
	case nativeStartExhausted:
		// Watch / FD exhaustion is not a hard failure: keep Start succeeding,
		// log a one-time operator warning, fall back to the adaptive poller,
		// and periodically retry live watching in the background.
		w.noteWatchDegraded(out.err)
		w.enterPollerFallback(absPaths, true, "")
		return nil
	case nativeStartTimedOut:
		// Startup timed out under load or on an unresponsive mount. Degrade to
		// the adaptive poller within the flat startup bound instead of failing
		// Start, and retry promoting to the live watcher in the background with
		// the scaled promotion budget once load subsides.
		w.markDegraded(
			"the native file watcher did not become ready within "+readyTimeout.String()+" — live edits reach the graph only through the adaptive poller (retrying live watcher in background)",
			"watcher: backend did not become ready in time — falling back to the adaptive poller",
		)
		w.enterPollerFallback(absPaths, true, "")
		return nil
	}

	if out.partialCoverage {
		w.noteWatchDegraded(syscall.ENOSPC)
	} else if out.barrierIncomplete {
		w.markDegraded(
			"file watcher started without its startup ordering barrier — edits made during daemon startup may be missing until the next reindex (the adaptive poller covers ongoing changes)",
			"watcher: startup marker barrier incomplete — continuing with the adaptive poller rather than leaving the repository unwatched",
			out.barrierErr,
		)
	}

	// Construct and start the adaptive poller OUTSIDE backendMu so git
	// rev-parse never blocks status readers or backend lock transitions.
	var poller *Poller
	if w.config.Enabled || out.barrierIncomplete || out.partialCoverage {
		poller = newPoller(w, w.indexer, w.logger)
		poller.Start()
	}

	w.backendMu.Lock()
	if w.isStopping() {
		w.backendMu.Unlock()
		out.abort()
		if poller != nil {
			poller.Stop()
		}
		return errWatcherStopped
	}
	w.fsw = out.fsw
	w.fsCancel = out.cancel
	w.degradedNoFsnotify = false
	w.fallbackPollerOnly = false
	w.fallbackPermanent = false
	w.fallbackReason = ""
	w.fallbackSince = time.Time{}
	w.fallbackNextRetry = time.Time{}
	w.fallbackRetrying = false
	w.loopStarted = true
	if poller != nil {
		w.poller = poller
	}
	w.backendMu.Unlock()
	w.publishWatchStatus()

	// Replay buffered confirmation events BEFORE starting loop() so older
	// buffered events are always handled strictly before newer live events.
	for _, ev := range out.bufferedEvents {
		w.handleEvent(ev)
	}
	if out.bufferedOverflow {
		w.triggerOverflowReconcile("startup-confirm-overflow")
	}

	loopLaunched = true
	out.startupAccepted <- true
	go w.loop()
	return nil
}

// enterPollerFallback drops any half-started native backend, starts the
// adaptive poller as the repo's update mechanism, and — when retryable is true
// — launches a background retry loop that promotes the repo back to live
// native watching once the backend can come up cleanly.
func (w *Watcher) enterPollerFallback(absPaths []string, retryable bool, fallbackReason string) {
	w.backendMu.Lock()
	needPoller := w.poller == nil
	w.backendMu.Unlock()

	// Construct and start the poller OUTSIDE backendMu so git rev-parse
	// never holds backendMu.
	var candidatePoller *Poller
	if needPoller {
		candidatePoller = newPoller(w, w.indexer, w.logger)
		candidatePoller.Start()
	}

	w.backendMu.Lock()
	stopping := w.isStopping()
	w.degradedNoFsnotify = true
	w.fallbackPollerOnly = true
	w.fallbackPermanent = !retryable
	if fallbackReason != "" {
		w.fallbackReason = fallbackReason
	}
	if w.fallbackSince.IsZero() {
		w.fallbackSince = time.Now()
	}
	oldFsw := w.fsw
	w.fsw = nil
	var discardPoller *Poller
	if candidatePoller != nil {
		if !stopping && w.poller == nil {
			w.poller = candidatePoller
		} else {
			discardPoller = candidatePoller
		}
	}
	w.backendMu.Unlock()

	if oldFsw != nil {
		oldFsw.Close()
	}
	if discardPoller != nil {
		discardPoller.Stop()
	}

	if retryable && len(absPaths) > 0 && w.startNativeRetryLoop(append([]string(nil), absPaths...)) {
		return
	}
	w.publishWatchStatus()
}

func (w *Watcher) startNativeRetryLoop(absPaths []string) bool {
	initialDelay := w.nativeRetryInitialDelay
	if initialDelay <= 0 {
		initialDelay = defaultNativeRetryInitialDelay
	}
	maxDelay := w.nativeRetryMaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultNativeRetryMaxDelay
	}
	if maxDelay < initialDelay {
		maxDelay = initialDelay
	}
	firstWait := w.applyNativeRetryJitter(initialDelay)
	if firstWait <= 0 {
		firstWait = initialDelay
	}
	firstNextAt := time.Now().Add(firstWait)

	w.backendMu.Lock()
	if w.retryLoopActive {
		w.backendMu.Unlock()
		return false
	}
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		w.backendMu.Unlock()
		return false
	}
	w.fallbackRetryWG.Add(1)
	w.mu.Unlock()
	w.retryLoopActive = true
	w.fallbackRetrying = true
	w.fallbackNextRetry = firstNextAt
	w.backendMu.Unlock()

	w.publishWatchStatus()
	go w.runNativeRetryLoop(absPaths, initialDelay, maxDelay, firstWait)
	return true
}

func (w *Watcher) runNativeRetryLoop(absPaths []string, initialDelay, maxDelay, firstWait time.Duration) {
	defer func() {
		w.backendMu.Lock()
		w.retryLoopActive = false
		w.fallbackRetrying = false
		w.fallbackNextRetry = time.Time{}
		w.backendMu.Unlock()
		w.publishWatchStatus()
		w.fallbackRetryWG.Done()
	}()

	delay := initialDelay
	attempt := 0
	for {
		var wait time.Duration
		if attempt == 0 {
			wait = firstWait
		} else {
			wait = w.applyNativeRetryJitter(delay)
			if wait <= 0 {
				wait = delay
			}
			nextAt := time.Now().Add(wait)
			w.backendMu.Lock()
			w.fallbackRetrying = true
			w.fallbackNextRetry = nextAt
			w.backendMu.Unlock()
			w.publishWatchStatus()
		}

		timer := time.NewTimer(wait)
		select {
		case <-w.done:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}

		attempt++
		w.backendMu.Lock()
		w.fallbackRetryCount = attempt
		w.fallbackNextRetry = time.Time{}
		w.backendMu.Unlock()
		w.publishWatchStatus()

		err := w.tryPromoteNative(absPaths)
		if errors.Is(err, errWatcherStopped) {
			return
		}
		if w.nativeRetryHook != nil {
			w.nativeRetryHook(attempt, err)
		}
		if err == nil {
			return
		}
		nextDelay := nextRetryDelay(delay, maxDelay)
		if w.logger != nil {
			w.logger.Debug("watcher: background live-watcher retry failed; remaining on adaptive poller",
				zap.Int("attempt", attempt),
				zap.Duration("next_retry_in", nextDelay),
				zap.Error(err))
		}
		delay = nextDelay
	}
}

func (w *Watcher) tryPromoteNative(absPaths []string) error {
	select {
	case <-w.done:
		return errWatcherStopped
	default:
	}

	if w.nativePromoteSem != nil {
		select {
		case w.nativePromoteSem <- struct{}{}:
			defer func() { <-w.nativePromoteSem }()
		case <-w.done:
			return errWatcherStopped
		}
	}

	readyTimeout := w.promotionBackendReadyTimeout()
	barrierTimeout := w.promotionMarkerBarrierTimeout()
	out := w.startNativeAttempt(absPaths, readyTimeout, barrierTimeout, true)
	if out.kind != nativeStartOK {
		if out.kind == nativeStartStopped {
			return errWatcherStopped
		}
		if out.kind == nativeStartExhausted {
			w.noteWatchDegraded(out.err)
		}
		if out.err != nil {
			return out.err
		}
		return errors.New("watcher: native promotion attempt did not become ready")
	}

	if w.beforePromoteCommit != nil {
		w.beforePromoteCommit()
	}

	w.backendMu.Lock()
	if w.isStopping() {
		w.backendMu.Unlock()
		out.abort()
		return errWatcherStopped
	}

	var stopPoller *Poller
	if !w.config.Enabled && w.poller != nil {
		stopPoller = w.poller
		w.poller = nil
	}
	w.fsw = out.fsw
	w.fsCancel = out.cancel
	w.degradedNoFsnotify = false
	w.fallbackPollerOnly = false
	w.fallbackPermanent = false
	w.fallbackReason = ""
	w.fallbackSince = time.Time{}
	w.fallbackNextRetry = time.Time{}
	w.fallbackRetrying = false
	w.loopStarted = true
	w.backendMu.Unlock()

	if w.afterPromoteCommit != nil {
		w.afterPromoteCommit()
	}

	// Replay buffered confirmation events BEFORE starting loop() so older
	// buffered events are always handled strictly before newer live events.
	if !w.isStopping() {
		for _, ev := range out.bufferedEvents {
			if w.isStopping() {
				break
			}
			w.handleEvent(ev)
		}
		if out.bufferedOverflow && !w.isStopping() {
			w.triggerOverflowReconcile("watcher-promoted-overflow")
		}
	}

	if stopPoller != nil {
		stopPoller.Stop()
	}
	// Clear the poller-fallback degraded state BEFORE accepting runtime
	// watch-error reporting so an immediate failure of the promoted backend
	// records its own degraded notice instead of being suppressed or cleared.
	w.clearDegraded()
	out.startupAccepted <- true
	go w.loop()
	if w.logger != nil {
		w.logger.Info("watcher: live native file watcher recovered from adaptive poller fallback")
	}
	// Catch up any edits that landed while waiting on the adaptive poller tick
	// now that the live native stream is covering every future change.
	if !w.isStopping() && w.indexer != nil && w.indexer.rootPath != "" {
		w.triggerFullTreeReconcile("watcher-promoted", true)
	}
	return nil
}

// confirmBackendWatchActive probes each watched root with sentinel files until
// the backend delivers the corresponding event or timeout expires. It reads
// directly from fsw.Events() before w.loop() starts so failed confirmation
// attempts tear down cleanly without closing w.done.
func (w *Watcher) confirmBackendWatchActive(
	fsw fswatcher.Watcher,
	roots []string,
	timeout time.Duration,
) ([]fswatcher.WatchEvent, bool, error) {
	if fsw == nil {
		return nil, false, nil
	}
	eventsCh := fsw.Events()
	droppedCh := fsw.Dropped()
	const (
		probeStep         = 100 * time.Millisecond
		maxBufferedEvents = 4096
	)
	var buffered []fswatcher.WatchEvent
	overflow := false

	for i, root := range roots {
		deadline := time.Now().Add(timeout)
		probes := make(map[string]struct{})
		confirmed := false

		for !confirmed && time.Now().Before(deadline) {
			probeBase := nextProbeBase(i)
			probe := filepath.Join(root, probeBase)
			f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err == nil {
				if err = f.Close(); err != nil {
					_ = os.Remove(probe)
				}
			}
			if err != nil {
				if w.logger != nil {
					w.logger.Warn("watcher: could not write probe; continuing without confirmation",
						zap.String("root", root), zap.Error(err))
				}
				confirmed = true
				break
			}
			probes[probeBase] = struct{}{}
			if w.confirmProbeWritten != nil {
				w.confirmProbeWritten(probe)
			}

			wait := probeStep
			if rem := time.Until(deadline); rem < wait {
				wait = rem
			}
			if wait <= 0 {
				_ = os.Remove(probe)
				break
			}
			stepTimer := time.NewTimer(wait)
		waitLoop:
			for {
				select {
				case <-w.done:
					if !stepTimer.Stop() {
						select {
						case <-stepTimer.C:
						default:
						}
					}
					_ = os.Remove(probe)
					return buffered, overflow, errWatcherStopped
				case event, ok := <-eventsCh:
					if !ok {
						if !stepTimer.Stop() {
							select {
							case <-stepTimer.C:
							default:
							}
						}
						_ = os.Remove(probe)
						return buffered, overflow, fmt.Errorf("watcher: event stream closed while confirming %s", root)
					}
					if w.isProbeMarkerPath(event.Path) {
						if _, matched := probes[filepath.Base(event.Path)]; !matched {
							continue
						}
						if !stepTimer.Stop() {
							select {
							case <-stepTimer.C:
							default:
							}
						}
						_ = os.Remove(probe)
						confirmed = true
						break waitLoop
					}
					if len(buffered) < maxBufferedEvents {
						buffered = append(buffered, event)
					} else {
						overflow = true
					}
				case _, ok := <-droppedCh:
					if !ok {
						droppedCh = nil
						continue
					}
					overflow = true
				case <-stepTimer.C:
					_ = os.Remove(probe)
					break waitLoop
				}
			}
		}
		if !confirmed {
			return buffered, overflow, fmt.Errorf("watcher: inotify watch on %s did not activate within %s", root, timeout)
		}
	}
	return buffered, overflow, nil
}

// drainInitialReplay reads from the watcher's current backend until `window`
// of quiet has elapsed with no further events.
func (w *Watcher) drainInitialReplay(window time.Duration) (map[string]fswatcher.WatchEvent, error) {
	return w.drainInitialReplayFrom(w.fsw, window)
}

// drainInitialReplayFrom reads from fsw's events channel until `window` of
// quiet has elapsed with no further events. macOS FSEvents streams emit a burst
// of synthetic "exists" events at startup; this burst is bounded by the
// per-stream latency (~50 ms). The first call blocks at least one window so
// early events have a chance to arrive.
func (w *Watcher) drainInitialReplayFrom(
	fsw fswatcher.Watcher,
	window time.Duration,
) (map[string]fswatcher.WatchEvent, error) {
	if fsw == nil {
		return nil, nil
	}
	deferred := make(map[string]fswatcher.WatchEvent)
	eventsCh := fsw.Events()
	droppedCh := fsw.Dropped()
	if w.initialReplayDrainStarted != nil {
		w.initialReplayDrainStarted()
	}
	t := time.NewTimer(window)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return nil, errWatcherStopped
		case event, ok := <-eventsCh:
			if !ok {
				return nil, errors.New("watcher: event stream closed during startup replay drain")
			}
			w.mergeInitialReplayEvent(deferred, event)
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
			t.Reset(window)
		case _, ok := <-droppedCh:
			if !ok {
				droppedCh = nil
				continue
			}
			return nil, errors.New("watcher: event dropped during startup replay drain")
		case <-t.C:
			return deferred, nil
		}
	}
}

func (w *Watcher) mergeInitialReplayEvent(events map[string]fswatcher.WatchEvent, event fswatcher.WatchEvent) {
	path := filepath.Clean(w.eventPath(event.Path))
	if w.isProbeMarkerPath(path) || (path == "." && !hasEventType(event.Types, fswatcher.EventOverflow)) {
		return
	}
	event.Path = path
	if prior, exists := events[path]; exists {
		seen := make(map[fswatcher.EventType]struct{}, len(prior.Types)+len(event.Types))
		merged := make([]fswatcher.EventType, 0, len(prior.Types)+len(event.Types))
		for _, eventType := range append(prior.Types, event.Types...) {
			if _, duplicate := seen[eventType]; duplicate {
				continue
			}
			seen[eventType] = struct{}{}
			merged = append(merged, eventType)
		}
		event.Types = merged
	}
	events[path] = event
}

// reconcileInitialReplayThroughMarkers closes the Darwin FSEvents startup
// ordering gap without scanning the repository. Each watched root gets one
// ignored marker after the quiet drain. FSEvents preserves order within a root
// stream, so observing that marker means every earlier replay event for the
// root has reached this channel. Only paths actually observed in that tail are
// deduplicated and reconciled before Start returns.
//
// That ordering holds at the OS boundary, not all the way to this channel: the
// backend aggregates by path in a map and flushes by ranging it, so events
// sharing a flush cycle with the marker are emitted in map order and the
// marker can in principle be emitted first. Do not build on this barrier as a
// strict happens-before. It is safe because the failure is benign — an
// overtaken event is still delivered, and loop() reindexes it a moment later
// through the ordinary path, losing only the batched receipt lookup for that
// one path. Measured on macOS 26: the stream is created SinceNow, so there is
// no synthetic replay burst to overtake (one event reaches this channel during
// a normal start — our own marker), and 500 writes issued immediately before
// the marker settled before Start returned in every one of 12 runs.
func (w *Watcher) reconcileInitialReplayThroughMarkers(
	roots []string,
	timeout time.Duration,
	initialSets ...map[string]fswatcher.WatchEvent,
) error {
	return w.reconcileInitialReplayThroughMarkersFrom(w.fsw, roots, timeout, false, initialSets...)
}

func (w *Watcher) reconcileInitialReplayThroughMarkersFrom(
	fsw fswatcher.Watcher,
	roots []string,
	timeout time.Duration,
	promoting bool,
	initialSets ...map[string]fswatcher.WatchEvent,
) error {
	if fsw == nil || len(roots) == 0 {
		return nil
	}
	// Key outstanding markers by their process-unique basename rather than full
	// path string so symlinked roots (e.g. /var/folders/... vs /private/var/...
	// or user symlinks) always match the canonical path FSEvents emits.
	outstandingRoots := make(map[string]string, len(roots)) // root -> markerDir
	markerBaseToRoot := make(map[string]string, len(roots)) // unique probe basename -> root
	markerPaths := make([]string, 0, len(roots))
	initialSize := 0
	if len(initialSets) > 0 {
		initialSize = len(initialSets[0])
	}
	deferred := make(map[string]fswatcher.WatchEvent, initialSize)
	if len(initialSets) > 0 {
		for path, event := range initialSets[0] {
			deferred[path] = event
		}
	}
	defer func() {
		for _, marker := range markerPaths {
			_ = os.Remove(marker)
		}
	}()

	for i, root := range roots {
		markerDirs := make([]string, 0, 2)
		// Use Lstat so a symlinked .git directory pointing outside the watched
		// tree is not chosen for the barrier probe.
		if info, err := os.Lstat(filepath.Join(root, ".git")); err == nil && info.IsDir() {
			// Keep the transient barrier out of git status in normal worktrees.
			// A linked worktree has a .git file, so it falls back to the root
			// but is unlinked immediately after publication below.
			markerDirs = append(markerDirs, filepath.Join(root, ".git"))
		}
		markerDirs = append(markerDirs, root)
		markerBase := nextProbeBase(i)
		var marker string
		var chosenDir string
		var f *os.File
		var markerErr error
		for _, markerDir := range markerDirs {
			marker = filepath.Join(markerDir, markerBase)
			if w.initialReplayMarkerCreating != nil {
				w.initialReplayMarkerCreating(marker)
			}
			f, markerErr = os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if markerErr == nil {
				chosenDir = markerDir
				break
			}
			if !errors.Is(markerErr, os.ErrPermission) && !errors.Is(markerErr, syscall.EROFS) {
				return fmt.Errorf("watcher: create startup stream marker in %s: %w", root, markerErr)
			}
		}
		if f == nil {
			if errors.Is(markerErr, syscall.EROFS) {
				readOnly, statErr := filesystemReadOnly(root)
				if statErr != nil {
					return fmt.Errorf("watcher: verify read-only startup root %s: %w", root, statErr)
				}
				if readOnly {
					if w.logger != nil {
						w.logger.Info("watcher: startup marker skipped on read-only filesystem",
							zap.String("root", root))
					}
					continue
				}
			}
			return fmt.Errorf("watcher: create startup stream marker in %s: %w", root, markerErr)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(marker)
			return fmt.Errorf("watcher: close startup stream marker in %s: %w", root, err)
		}
		marker = filepath.Clean(marker)
		markerPaths = append(markerPaths, marker)
		outstandingRoots[root] = filepath.Clean(chosenDir)
		markerBaseToRoot[markerBase] = root
		if w.initialReplayProbeWritten != nil {
			w.initialReplayProbeWritten(marker)
		}
		// FSEvents retains the create/remove record after unlink. Remove now,
		// rather than after the barrier wait, so the marker cannot survive a
		// slow stream or appear in post-Start repository state. The defer is
		// still the panic/error safety net.
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("watcher: remove startup stream marker in %s: %w", root, err)
		}
	}

	// From here the markers are published, so every remaining failure is a
	// liveness problem rather than a setup fault: report it as incomplete so
	// Start degrades instead of leaving the repository unwatched. Whatever
	// replay was observed is still reconciled on the way out — dropping it
	// would strand exactly the edits the barrier exists to catch.
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	// Under heavy load or under /var/folders, FSEvents stream registration can
	// race the first probe marker. Periodically publish a fresh probe for any
	// still-outstanding root when the timeout budget permits, while keeping all
	// earlier probe basenames eligible so a delayed first marker still wins.
	var reprobeTimer *time.Timer
	var reprobeCh <-chan time.Time
	reprobeStep := darwinMarkerReprobeInitial
	if timeout >= darwinMarkerReprobeInitial {
		reprobeTimer = time.NewTimer(reprobeStep)
		reprobeCh = reprobeTimer.C
		defer reprobeTimer.Stop()
	}

	eventsCh := fsw.Events()
	droppedCh := fsw.Dropped()
	observed := 0
	incomplete := func(cause string) error {
		reconcileErr := w.reconcileInitialReplayEvents(deferred)
		err := fmt.Errorf("%w: %s (%s; %d event(s) observed while waiting)",
			errStartupBarrierIncomplete, cause, describeOutstandingRoots(outstandingRoots), observed)
		if reconcileErr != nil {
			return fmt.Errorf("%w; reconciling the observed replay also failed: %w", err, reconcileErr)
		}
		return err
	}
	for len(outstandingRoots) > 0 {
		select {
		case <-w.done:
			return errWatcherStopped
		case event, ok := <-eventsCh:
			if !ok {
				return incomplete("event stream closed")
			}
			observed++
			if root, matched := markerBaseToRoot[filepath.Base(event.Path)]; matched && w.isProbeMarkerPath(event.Path) {
				delete(outstandingRoots, root)
				continue
			}
			w.mergeInitialReplayEvent(deferred, event)
		case _, ok := <-droppedCh:
			if !ok {
				droppedCh = nil
				continue
			}
			return incomplete("event dropped")
		case <-reprobeCh:
			pendingRoots := make([]string, 0, len(outstandingRoots))
			for root := range outstandingRoots {
				pendingRoots = append(pendingRoots, root)
			}
			sort.Strings(pendingRoots)
			for idx, root := range pendingRoots {
				markerDir := outstandingRoots[root]
				markerBase := nextProbeBase(idx)
				marker := filepath.Join(markerDir, markerBase)
				f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					continue
				}
				_ = f.Close()
				markerPaths = append(markerPaths, marker)
				markerBaseToRoot[markerBase] = root
				if w.initialReplayProbeWritten != nil {
					w.initialReplayProbeWritten(marker)
				}
				_ = os.Remove(marker)
			}
			reprobeStep = nextRetryDelay(reprobeStep, darwinMarkerReprobeMax)
			reprobeTimer.Reset(reprobeStep)
		case <-timer.C:
			return incomplete(fmt.Sprintf("did not complete within %s", timeout))
		}
	}

	if err := w.reconcileInitialReplayEvents(deferred); err != nil {
		return fmt.Errorf("%w: %w", errStartupBarrierIncomplete, err)
	}
	w.mu.Lock()
	var idle bool
	if promoting {
		// While promoting from poller fallback, active edits and poller-era
		// mutations legitimately populate w.pending / w.pendingGeneration via
		// non-native admission paths. Exclude them so active editing cannot
		// starve Darwin promotion while still rejecting any native leftovers.
		idle = !w.hasQueuedNativeMutationsLocked()
	} else {
		idle = len(w.pending) == 0 && len(w.pendingGeneration) == 0
	}
	w.mu.Unlock()
	if !idle {
		return fmt.Errorf("%w: left queued mutations", errStartupBarrierIncomplete)
	}
	return nil
}

func (w *Watcher) hasQueuedNativeMutationsLocked() bool {
	for path := range w.pending {
		gen := w.pendingGeneration[path]
		if gen != 0 && w.mutationWaiters[path][gen].native {
			return true
		}
	}
	for path, gen := range w.pendingGeneration {
		if gen != 0 && w.mutationWaiters[path][gen].native {
			return true
		}
	}
	return false
}

// describeOutstandingRoots renders the marker directories whose handshake never
// came back, so the operator can tell a stream that delivered nothing at all
// from one that delivered everything except our own probe.
func describeOutstandingRoots(outstanding map[string]string) string {
	if len(outstanding) == 0 {
		return "no markers outstanding"
	}
	dirs := make([]string, 0, len(outstanding))
	for _, dir := range outstanding {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return fmt.Sprintf("%d marker(s) unobserved under %s", len(outstanding), strings.Join(dirs, ", "))
}

func (w *Watcher) reconcileInitialReplayEvents(events map[string]fswatcher.WatchEvent) error {
	if len(events) == 0 {
		return nil
	}
	paths := make([]string, 0, len(events))
	for path, event := range events {
		if hasEventType(event.Types, fswatcher.EventOverflow) {
			w.handleEvent(event)
			continue
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	unchanged, indexed, err := w.matchingInitialReplayReceipts(events, paths)
	if err != nil {
		return err
	}
	dirs := make(map[string]struct{})
	for _, path := range paths {
		event := events[path]
		if isGortexAtomicTemp(path) {
			continue
		}
		info, statErr := os.Lstat(path)
		if w.isExcludedWithInfo(path, info, statErr) {
			continue
		}
		if dir, discover := w.directoryEvent(path, event.Types, info); dir {
			if discover {
				dirs[path] = struct{}{}
			}
			continue
		}
		kind := pickKind(event.Types)
		if kind == "" {
			continue
		}
		// FSEvents can label a write to a pre-existing file as Create+Mod. The
		// persisted receipt proves it was already indexed, so use the replace
		// path that evicts stale definitions instead of treating it as additive.
		if kind == ChangeCreated {
			if _, existed := indexed[path]; existed {
				kind = ChangeModified
			}
		}
		if kind != ChangeDeleted && kind != ChangeRenamed && !w.supportsFile(path) {
			continue
		}
		if _, replay := unchanged[path]; replay {
			continue
		}
		err := w.patchGraphAfterReceiptCheck(path, kind)
		if errors.Is(err, errFileVersionChanged) {
			// One bounded retry catches a second write that landed during the
			// first parse/commit. Continuous writers fail Start explicitly.
			err = w.patchGraphAfterReceiptCheck(path, kind)
		}
		if err != nil {
			return fmt.Errorf("watcher: reconcile startup event for %s: %w", path, err)
		}
	}
	if len(dirs) > 0 {
		w.runDirScan(dirs, nil)
	}
	return nil
}

type initialReplayReceiptCandidate struct {
	path              string
	relPath           string
	graphPath         string
	mtimeKey          string
	before            os.FileInfo
	receiptComparable bool
}

// matchingInitialReplayReceipts removes Darwin's synthetic startup replay
// without a per-file SQL loop. Existing source paths are fetched in one set
// query; equal-mtime paths then have their source read/transformed/hashed
// sequentially to keep memory bounded. Any missing receipt, changed mtime, or
// unstable read is a real reconciliation candidate.
func (w *Watcher) matchingInitialReplayReceipts(
	events map[string]fswatcher.WatchEvent,
	paths []string,
) (map[string]struct{}, map[string]struct{}, error) {
	reader, ok := w.indexer.graph.(graph.FileMetaPathReader)
	if !ok {
		return nil, nil, nil
	}
	candidates := make([]initialReplayReceiptCandidate, 0, len(paths))
	for _, path := range paths {
		if isGortexAtomicTemp(path) || w.isExcluded(path) {
			continue
		}
		kind := pickKind(events[path].Types)
		if kind != ChangeCreated && kind != ChangeModified {
			continue
		}
		before, err := os.Stat(path)
		if err != nil || before.IsDir() {
			continue
		}
		if !w.supportsFile(path) {
			continue
		}
		relPath := w.indexer.relKey(path)
		candidates = append(candidates, initialReplayReceiptCandidate{
			path:      path,
			relPath:   relPath,
			graphPath: w.indexer.prefixPath(relPath),
			mtimeKey:  w.indexer.relKey(path),
			before:    before,
		})
	}

	// The in-memory mtime map is only the fast hash gate. Every existing replay
	// path participates in the one set query so Create+Mod can still be routed
	// through replacement semantics when its mtime really changed.
	w.indexer.mtimeMu.RLock()
	for i := range candidates {
		candidate := &candidates[i]
		mtime, tracked := w.indexer.fileMtimes[candidate.mtimeKey]
		if tracked && mtime == candidate.before.ModTime().UnixNano() {
			candidate.receiptComparable = true
		}
	}
	w.indexer.mtimeMu.RUnlock()
	if len(candidates) == 0 {
		return nil, nil, nil
	}

	graphPaths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		graphPaths = append(graphPaths, candidate.graphPath)
	}
	rows, err := reader.FileMetasByPaths(w.indexer.repoPrefix, graphPaths)
	if err != nil {
		return nil, nil, fmt.Errorf("watcher: read startup replay receipts: %w", err)
	}
	unchanged := make(map[string]struct{}, len(candidates))
	indexed := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		row, exists := rows[candidate.graphPath]
		if !exists {
			continue
		}
		indexed[candidate.path] = struct{}{}
		if !candidate.receiptComparable || row.ContentHash == "" {
			continue
		}
		src, err := os.ReadFile(candidate.path)
		if err != nil {
			continue
		}
		after, err := os.Stat(candidate.path)
		if err != nil || !sameFileVersion(candidate.before, after) {
			continue
		}
		src = w.indexer.transforms.run(candidate.relPath, src)
		if len(src) == row.Size && contentHashForSource(src) == row.ContentHash {
			unchanged[candidate.path] = struct{}{}
		}
	}
	return unchanged, indexed, nil
}

// Stop halts the watcher and cleans up resources.
func (w *Watcher) Stop() error {
	// Close global admission first. Every point timer, exclude-policy check
	// and auxiliary reconcile drainer takes an asyncWork token while holding
	// this same gate, so no Add can race the Wait below. A timer whose Stop
	// succeeds hands its token back here; a callback that is already runnable
	// retains ownership until return.
	w.mu.Lock()
	w.stopping = true
	for _, timer := range w.pending {
		if timer.Stop() {
			w.asyncWork.Done()
		}
	}
	if w.excludePolicyCheck != nil && w.excludePolicyCheck.Stop() {
		w.asyncWork.Done()
	}
	w.pending = make(map[string]*time.Timer)
	w.pendingGeneration = make(map[string]uint64)
	w.heldNative = nil
	w.mu.Unlock()
	if w.stopAdmissionClosed != nil {
		w.stopAdmissionClosed()
	}

	// Close storm admission and detach queued work before teardown. Every
	// published quiet timer owns one stormWork token: a successful Stop hands
	// that token back here; otherwise the callback is already runnable and its
	// defer owns it. No Add can occur after stormStopped while this lock orders
	// recordInStorm against Wait below.
	w.stormMu.Lock()
	w.stormStopped = true
	for _, q := range w.stormQueues() {
		w.stopStormTimerLocked(q)
		q.takeLocked()
	}
	w.eventTimes = nil
	w.stormMu.Unlock()

	if w.cancelStop != nil {
		w.cancelStop()
	}
	close(w.done)

	// Wait for any background live-watcher promotion goroutine to exit before
	// inspecting or tearing down the poller and native backend. w.done is
	// already closed and w.stopping is set, so no new retry loop can start and
	// any in-flight promotion aborts promptly.
	w.fallbackRetryWG.Wait()

	w.backendMu.Lock()
	poller := w.poller
	w.backendMu.Unlock()
	// Stop the adaptive poller so a poll cycle in flight can't dispatch a
	// point patch into a half-torn-down watcher.
	if poller != nil {
		poller.Stop()
	}
	// Queued directory and forced-resolve work has not entered the graph yet.
	// Drop it after admission closes; an already-running drainer is counted and
	// will observe the empty set before returning.
	w.reconcileMu.Lock()
	w.pendingScanDirs = nil
	w.pendingReresolve = nil
	w.reconcileMu.Unlock()
	w.failMutationWaiters(errWatcherStopped)

	// Never hold stormMu, reconcileMu, mu, patchMu, or the reach topology gate
	// while joining. Already-claimed point patches, directory scans, forced
	// resolves, overflow reconciles, and storm drains may finish, but all must
	// be completely out of graph/SQLite work before backend teardown.
	w.asyncWork.Wait()
	w.stormWork.Wait()

	w.backendMu.Lock()
	fsCancel := w.fsCancel
	fsw := w.fsw
	noFsnotify := w.degradedNoFsnotify && !w.loopStarted
	w.backendMu.Unlock()

	if fsCancel != nil {
		fsCancel()
	}
	if fsw != nil {
		fsw.Close()
	}
	// In poller-only fallback mode (or test fixtures that set
	// degradedNoFsnotify without calling Start) the fsnotify loop never ran,
	// so its stopped channel is never closed — don't block on it.
	if !noFsnotify {
		<-w.stopped
	}
	return nil
}

// Events returns a read-only channel of graph change events.
func (w *Watcher) Events() <-chan GraphChangeEvent {
	return w.events
}

// History returns recent change events (up to maxHistory).
func (w *Watcher) History() []GraphChangeEvent {
	w.historyMu.Lock()
	defer w.historyMu.Unlock()
	out := make([]GraphChangeEvent, len(w.history))
	copy(out, w.history)
	return out
}

// HistorySince returns change events after the given timestamp.
func (w *Watcher) HistorySince(since time.Time) []GraphChangeEvent {
	w.historyMu.Lock()
	defer w.historyMu.Unlock()
	var out []GraphChangeEvent
	for _, ev := range w.history {
		if ev.Timestamp.After(since) {
			out = append(out, ev)
		}
	}
	return out
}

// OnSymbolChange registers a callback that is invoked when symbols change
// during file re-indexing. The callback receives old symbols (before eviction)
// and new symbols (after re-index).
func (w *Watcher) OnSymbolChange(cb SymbolChangeCallback) {
	w.symbolChangeCbMu.Lock()
	defer w.symbolChangeCbMu.Unlock()
	w.symbolChangeCb = cb
}

// OnSourceEvent replaces the callback invoked synchronously for a source path
// before storm handling or debounce. The callback must return promptly.
func (w *Watcher) OnSourceEvent(cb func(string)) {
	w.sourceEventCbMu.Lock()
	w.sourceEventCb = cb
	w.sourceEventCbMu.Unlock()
}

func (w *Watcher) notifySourceEvent(path string) {
	w.sourceEventCbMu.RLock()
	cb := w.sourceEventCb
	w.sourceEventCbMu.RUnlock()
	if cb != nil {
		cb(path)
	}
}

// OnDegraded registers a callback invoked once when the file watcher first
// enters a degraded state (inotify / FD exhaustion, a stopped backend, an
// incomplete startup barrier). The daemon wires it to its health
// push-notification channel so a subscribed agent learns the index may be
// frozen without polling.
//
// Registration replays a degradation that already happened. The daemon can
// only register after MultiWatcher.Start returns, and the degradations most
// worth hearing about — the ones raised while starting — all fire before
// that. Without the replay every one of them is announced to nobody, which is
// how a frozen index ends up looking healthy.
func (w *Watcher) OnDegraded(cb func(reason string)) {
	w.degradedMu.Lock()
	w.degradedCb = cb
	reason := w.degradedReason
	w.degradedMu.Unlock()
	if cb != nil && reason != "" {
		cb(reason)
	}
}

// DegradedReason returns a human-readable explanation when the native file
// watcher is running degraded — inotify watch exhaustion or FD exhaustion — so
// live edits may not reach the graph until a reindex. Empty when watching is
// healthy. Read tools surface this as a whole-index "frozen" banner, distinct
// from a per-file stale flag.
func (w *Watcher) DegradedReason() string {
	w.degradedMu.RLock()
	defer w.degradedMu.RUnlock()
	return w.degradedReason
}

// isInotifyExhausted reports whether err is the inotify watch-limit error
// (ENOSPC) — the kernel ran out of `fs.inotify.max_user_watches`.
func isInotifyExhausted(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// isFDExhausted reports whether err is a file-descriptor-exhaustion error
// (EMFILE per-process, ENFILE system-wide).
func isFDExhausted(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

// noteWatchDegraded records a watcher-degradation cause and logs a one-time
// operator warning (subsequent calls are silent — "warns once"). ENOSPC names
// the inotify watch-limit sysctl; FD exhaustion advises raising the open-file
// limit. The first occurrence also fires the optional degraded callback so the
// daemon can push the notice. Returns true on the first (logged) call.
func (w *Watcher) noteWatchDegraded(err error) bool {
	var reason, logMsg string
	switch {
	case isInotifyExhausted(err):
		reason = "inotify watch limit reached — the graph may miss live edits until you raise fs.inotify.max_user_watches and reindex (the adaptive poller covers some changes)"
		logMsg = "watcher: inotify watch limit (ENOSPC) — watches partially installed; raise fs.inotify.max_user_watches. Falling back to the adaptive poller for missed changes"
	case isFDExhausted(err):
		reason = "open-file limit reached — the watcher is degraded until you raise the process file-descriptor limit (ulimit -n) and reindex (the adaptive poller covers some changes)"
		logMsg = "watcher: file-descriptor limit (EMFILE/ENFILE) — watcher degraded; raise ulimit -n. Falling back to the adaptive poller"
	default:
		return false
	}
	return w.markDegraded(reason, logMsg)
}

// markDegraded records reason as the watcher's degraded state and logs logMsg
// once. cause, when non-nil, rides the log line so the operator gets the
// underlying error without it leaking into the user-facing reason. Returns
// true on the first (logged) call; later calls update the reason silently.
//
// Every degradation funnels through here so a newly-degraded mode cannot be
// added without also becoming visible to DegradedReason and the daemon's
// health push — the difference between a stale index the operator can see and
// one that quietly answers from an aging graph.
func (w *Watcher) markDegraded(reason, logMsg string, cause ...error) bool {
	w.degradedMu.Lock()
	first := !w.degradedLogged
	w.degradedReason = reason
	w.degradedLogged = true
	cb := w.degradedCb
	w.degradedMu.Unlock()
	w.publishWatchStatus()
	if first {
		if w.logger != nil {
			fields := make([]zap.Field, 0, 1)
			for _, err := range cause {
				if err != nil {
					fields = append(fields, zap.Error(err))
				}
			}
			w.logger.Warn(logMsg, fields...)
		}
		if cb != nil {
			cb(reason)
		}
	}
	return first
}

// clearDegraded clears any recorded watcher-degradation state after a
// background retry promotes the watcher back to live native watching,
// republishes the lock-free watch status snapshot, and notifies the registered
// degraded callback with "" so subscribers transition out of degraded state
// immediately without waiting for a poll.
func (w *Watcher) clearDegraded() {
	w.degradedMu.Lock()
	wasDegraded := w.degradedReason != ""
	w.degradedReason = ""
	w.degradedLogged = false
	cb := w.degradedCb
	w.degradedMu.Unlock()
	w.publishWatchStatus()
	if wasDegraded && cb != nil && !w.isStopping() {
		cb("")
	}
}

func (w *Watcher) setStatusChangeCallback(cb func()) {
	if cb == nil {
		w.statusChangeCb.Store(nil)
		return
	}
	w.statusChangeCb.Store(&cb)
}

func buildWatchStatus(
	pollerOnly, permanent bool,
	fallbackReason, degraded string,
	since time.Time,
	retryCount int,
	nextRetry time.Time,
	retrying bool,
) RepoWatchStatus {
	if pollerOnly {
		if permanent {
			return RepoWatchStatus{
				Mode:           WatchModePollerPermanent,
				PollerFallback: false,
				Reason:         fallbackReason,
				FallbackSince:  since,
				Retrying:       false,
			}
		}
		reason := degraded
		if reason == "" {
			reason = fallbackReason
		}
		return RepoWatchStatus{
			Mode:           WatchModePoller,
			PollerFallback: true,
			Reason:         reason,
			FallbackSince:  since,
			RetryCount:     retryCount,
			NextRetryAt:    nextRetry,
			Retrying:       retrying,
		}
	}
	return RepoWatchStatus{
		Mode:   WatchModeLive,
		Reason: degraded,
	}
}

// publishWatchStatus rebuilds and atomically publishes the watcher's current
// RepoWatchStatus snapshot, then notifies any parent MultiWatcher so its
// lock-free aggregate snapshot reflects the transition immediately.
// Must never be called while holding backendMu or degradedMu.
func (w *Watcher) publishWatchStatus() {
	w.statusMu.Lock()
	w.backendMu.Lock()
	pollerOnly := w.fallbackPollerOnly
	permanent := w.fallbackPermanent
	fallbackReason := w.fallbackReason
	since := w.fallbackSince
	retryCount := w.fallbackRetryCount
	nextRetry := w.fallbackNextRetry
	retrying := w.fallbackRetrying
	w.backendMu.Unlock()

	w.degradedMu.RLock()
	degraded := w.degradedReason
	w.degradedMu.RUnlock()

	snap := buildWatchStatus(pollerOnly, permanent, fallbackReason, degraded, since, retryCount, nextRetry, retrying)
	if prev := w.statusSnap.Load(); prev != nil {
		snap.StrictRelationFallbackReason = prev.StrictRelationFallbackReason
	}
	w.statusSnap.Store(&snap)
	w.statusMu.Unlock()
	w.notifyWatchStatusChange()
}

func (w *Watcher) relationDirectoryChanged(reason string) {
	if !w.relations.directoryChanged() {
		return
	}
	// Publish once per watcher. Existing snapshots may still be held by readers.
	w.statusMu.Lock()
	snap := w.WatchStatus()
	snap.StrictRelationFallbackReason = reason
	w.statusSnap.Store(&snap)
	w.statusMu.Unlock()
	w.notifyWatchStatusChange()
}

func (w *Watcher) notifyWatchStatusChange() {
	if cb := w.statusChangeCb.Load(); cb != nil && *cb != nil {
		(*cb)()
	}
}

// WatchStatus returns a lock-free snapshot of whether this watcher is running
// live on its native backend, in adaptive-poller fallback mode, or on a
// permanent slow-mount poller.
func (w *Watcher) WatchStatus() RepoWatchStatus {
	if w == nil {
		return RepoWatchStatus{}
	}
	if snap := w.statusSnap.Load(); snap != nil {
		return *snap
	}
	return RepoWatchStatus{Mode: WatchModeLive}
}

func (w *Watcher) loop() {
	defer w.signalStopped()
	select {
	case <-w.done:
		return
	default:
	}
	w.backendMu.Lock()
	fsw := w.fsw
	w.backendMu.Unlock()
	if fsw == nil {
		// Test path: handleEvent is being driven directly without
		// having called Start. Block until Stop closes w.done.
		<-w.done
		return
	}
	eventsCh := fsw.Events()
	droppedCh := fsw.Dropped()
	for {
		select {
		case <-w.done:
			return
		default:
		}
		select {
		case <-w.done:
			return
		case event, ok := <-eventsCh:
			if !ok {
				return
			}
			w.handleEvent(event)
		case _, ok := <-droppedCh:
			if !ok {
				// Backend tore down its dropped channel; keep
				// draining Events only.
				droppedCh = nil
				continue
			}
			// The backend dropped an event under backpressure (the
			// main Events channel was full). We don't know which path
			// was lost, so reconcile the whole tree.
			w.triggerOverflowReconcile("dropped-event")
		}
	}
}

func (w *Watcher) signalStopped() {
	w.stoppedOnce.Do(func() { close(w.stopped) })
}

// guardWatcherPanic recovers a typed store panic in a watcher background goroutine —
// a debounced patch, a storm drain, an overflow reconcile, or a
// new-directory scan. Those goroutines call into the graph store, and
// legacy store methods turn operational SQLite failures into a typed panic.
// The MCP tool path has its own firewall (wrapToolHandler); these
// fsnotify-driven goroutines don't route through it, so without this a
// storage error can take the whole daemon down. Arbitrary error-valued,
// runtime, parser, and programmer panics must continue propagating unchanged.
func (w *Watcher) guardWatcherPanic(op string) {
	recovered := recover()
	if recovered == nil {
		return
	}
	panicErr, ok := watcherStoragePanicError(op, recovered)
	if !ok {
		panic(recovered)
	}
	w.logWatcherStorageFailure(op, panicErr)
}

func watcherStoragePanicError(op string, recovered any) (error, bool) {
	storageErr, ok := store_sqlite.StorageErrorFromPanic(recovered)
	if !ok {
		return nil, false
	}
	return fmt.Errorf("watcher: %s storage failure: %w", op, storageErr), true
}

func (w *Watcher) logWatcherStorageFailure(op string, err error) {
	if w.logger != nil {
		w.logger.Error("watcher: storage failure in background re-index",
			zap.String("op", op), zap.Error(err), zap.Stack("stack"))
	}
}

// beginReconcileWork atomically admits one auxiliary background unit and
// returns with reconcileMu held. Holding the admission gate until the queue or
// active bit can be published ensures Stop's later queue clear observes every
// pre-shutdown admission; once stopping is set no WaitGroup Add can race Wait.
// The caller must unlock reconcileMu and either call Done or transfer the token
// to the goroutine it publishes.
func (w *Watcher) beginReconcileWork() bool {
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		return false
	}
	w.asyncWork.Add(1)
	w.reconcileMu.Lock()
	w.mu.Unlock()
	return true
}

// triggerOverflowReconcile schedules a single coalesced full-tree
// reconcile in response to a lost-event signal (a kernel inotify queue
// overflow or a backpressure-dropped event). A burst of signals
// collapses into at most one reconcile in flight: the first caller sets
// One worker drains reconcileGeneration off the event loop. Concurrent
// callers only advance the dirty generation and return; the active worker
// observes it after the current walk and runs one follow-up. Walks after the
// first keep a pause (see reconcilePace). Best-effort and logged — the event
// loop is never blocked.
func (w *Watcher) triggerOverflowReconcile(reason string) {
	// A missed event can also have been the creation of a directory.
	w.relationDirectoryChanged("inotify coverage unverified after queue overflow or dropped events")
	w.triggerFullTreeReconcile(reason, false)
}

// triggerFullTreeReconcile schedules the walk. An expected one answers a known
// change of state rather than lost events, so it does not wait for the pause. The
// channel is closed once the worker covering this request has finished, or at
// once when the watcher is stopping.
func (w *Watcher) triggerFullTreeReconcile(reason string, expected bool) <-chan struct{} {
	if !w.beginReconcileWork() {
		stopped := make(chan struct{})
		close(stopped)
		return stopped
	}
	w.reconcileGeneration++
	if expected {
		w.reconcilePace.hurry()
	}
	if w.reconcilePending {
		done := w.reconcileDone
		w.reconcileMu.Unlock()
		w.asyncWork.Done()
		return done
	}
	w.reconcilePending = true
	now := time.Now()
	w.reconcilePace.signalled(now)
	delay := w.reconcilePace.delay(now)
	done := make(chan struct{})
	w.reconcileDone = done
	w.reconcileMu.Unlock()

	if w.logger != nil {
		if expected {
			w.logger.Info("watcher: scheduling catch-up reconcile",
				zap.String("reason", reason),
				zap.String("root", w.indexer.rootPath))
		} else {
			w.logger.Warn("watcher: event signal lost — scheduling full-tree reconcile",
				zap.String("reason", reason),
				zap.Duration("delay", delay),
				zap.String("root", w.indexer.rootPath))
		}
	}

	go func() {
		defer w.asyncWork.Done()
		defer close(done)
		normalExit := false
		defer func() {
			if normalExit {
				return
			}
			w.reconcileMu.Lock()
			w.reconcilePace.finished(time.Now(), false)
			w.reconcilePending = false
			w.reconcileMu.Unlock()
		}()
		defer w.guardWatcherPanic("overflow-reconcile")

		for {
			generation, fn := w.awaitReconcileTurn()

			var result *IndexResult
			var err error
			switch {
			case fn != nil:
				fn()
			case w.treeReindex != nil:
				result, err = w.treeReindex(w.stopCtx)
			case w.batchReindex != nil:
				result, err = w.batchReindex(nil)
			default:
				result, err = w.indexer.reconcileTreeUntil(w.stopCtx)
			}
			if errors.Is(err, errReindexStopped) {
				return
			}
			if err != nil && w.logger != nil {
				w.logger.Warn("watcher: overflow reconcile failed",
					zap.String("reason", reason),
					zap.Error(err))
			}

			// A walk that finds a change did useful work, so the pause does not
			// grow after it. A generator that keeps writing sources still gets
			// about one walk per second.
			foundChange := err == nil && result != nil &&
				(result.StaleFileCount > 0 || result.DeletedFileCount > 0 || result.FullRetrack)
			w.reconcileMu.Lock()
			w.reconcilePace.finished(time.Now(), foundChange)
			if w.reconcileGeneration == generation {
				w.reconcilePending = false
				normalExit = true
				w.reconcileMu.Unlock()
				return
			}
			w.reconcileMu.Unlock()
		}
	}()
	return done
}

// dirScanEscalateCap bounds the scoped new-directory scan: a burst that
// creates more than this many directories (a large checkout or unpack)
// escalates to a single full-tree reconcile instead of fanning out into
// that many scoped subtree walks.
const dirScanEscalateCap = 64

// enqueueDirScan schedules a scoped re-index of a newly-created
// directory's subtree, closing the new-subdir race: on Linux inotify a
// file written into a directory before its watch attaches fires no
// event. A burst of directory creates coalesces into a single in-flight
// drainer (mirrors triggerOverflowReconcile) — the first caller starts
// the goroutine, concurrent callers add their directory to
// pendingScanDirs and return. The drainer loops until the set is empty,
// so a directory enqueued while a scan is in flight is still picked up;
// nothing is lost and there is no debounce-timing race.
func (w *Watcher) enqueueDirScan(dir string) {
	// fswatcher cannot attest to a dynamically added inotify watch. A
	// directory scan proves its contents once, not coverage of future saves.
	w.relationDirectoryChanged("inotify coverage unverified after directory registration")
	if !w.beginReconcileWork() {
		return
	}
	if w.pendingScanDirs == nil {
		w.pendingScanDirs = make(map[string]struct{})
	}
	w.pendingScanDirs[dir] = struct{}{}
	if w.dirScanActive {
		w.reconcileMu.Unlock()
		w.asyncWork.Done()
		return
	}
	w.dirScanActive = true
	w.reconcileMu.Unlock()

	go func() {
		defer w.asyncWork.Done()
		for {
			w.reconcileMu.Lock()
			dirs := w.pendingScanDirs
			w.pendingScanDirs = nil
			if len(dirs) == 0 {
				w.dirScanActive = false
				w.reconcileMu.Unlock()
				return
			}
			fn := w.scanFn
			w.reconcileMu.Unlock()
			func() {
				defer w.guardWatcherPanic("dir-scan")
				w.runDirScan(dirs, fn)
			}()
		}
	}()
}

// runDirScan discovers files in the accumulated new directories. A large burst
// escalates to one full-tree additive discovery (dirScanEscalateCap); otherwise
// the scoped subtrees are walked in a single IncrementalReindexPaths
// call, which IsStale-gates each file so already-current files cost only
// a stat. fn is the test seam.
func (w *Watcher) runDirScan(dirs map[string]struct{}, fn func(map[string]struct{})) {
	if fn != nil {
		fn(dirs)
		return
	}

	paths := make([]string, 0, len(dirs))
	full := len(dirs) > dirScanEscalateCap
	if full {
		if w.logger != nil {
			w.logger.Info("watcher: large new-directory burst — full-tree discovery",
				zap.Int("dirs", len(dirs)), zap.String("root", w.indexer.rootPath))
		}
	} else {
		for dir := range dirs {
			paths = append(paths, dir)
		}
		sort.Strings(paths)
	}

	discoveryPaths := paths
	if full {
		discoveryPaths = nil
	}
	var err error
	if w.discoverReindex != nil {
		_, err = w.discoverReindex(discoveryPaths)
	} else {
		err = w.indexer.coordinateRepositoryMutation(context.Background(), OutputEntryWatcherDirScan, func() error {
			_, rawErr := w.indexer.incrementalDiscoverWatcherPaths(w.indexer.rootPath, discoveryPaths)
			return rawErr
		})
	}
	if err != nil && w.logger != nil {
		w.logger.Warn("watcher: new-directory discovery failed",
			zap.Strings("dirs", paths), zap.Bool("full", full), zap.Error(err))
	}
}

// hasEventType reports whether the aggregated event-type set contains want.
func hasEventType(types []fswatcher.EventType, want fswatcher.EventType) bool {
	for _, t := range types {
		if t == want {
			return true
		}
	}
	return false
}

func isGortexAtomicTemp(path string) bool {
	// filepath.Base only recognizes the host separator. Watcher tests and
	// forwarded events can contain either slash, so split both explicitly.
	if idx := strings.LastIndexAny(path, `/\\`); idx >= 0 {
		path = path[idx+1:]
	}
	const marker = ".gortex.tmp-"
	idx := strings.LastIndex(path, marker)
	if idx < 0 {
		return false
	}
	suffix := path[idx+len(marker):]
	if suffix == "" {
		return false
	}
	for _, ch := range suffix {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// overflowIsExcluded reports whether all changes an overflow event stands for
// lie in an excluded folder. FSEvents names the folder in which it lost
// changes, often one below .git. Linux names none and Windows the root.
func (w *Watcher) overflowIsExcluded(path string) bool {
	if path == "" || w.indexer.rootPath == "" {
		return false
	}
	rel, err := filepath.Rel(w.indexer.rootPath, w.eventPath(path))
	return err == nil && rel != "." && filepath.IsLocal(rel) && (&watcherExcludeFilter{w: w}).ShouldSkipDir(path)
}

func (w *Watcher) handleEvent(event fswatcher.WatchEvent) {
	// The backend lost changes and cannot say which. A coalesced full-tree
	// reconcile finds them; the path-based steps below cannot.
	if hasEventType(event.Types, fswatcher.EventOverflow) {
		if !w.overflowIsExcluded(event.Path) {
			w.triggerOverflowReconcile("queue-overflow")
		}
		return
	}

	path := w.eventPath(event.Path)
	// Guarded edits use atomic temp files in the watched directory. They are
	// implementation artifacts, not source changes; indexing them duplicates
	// the subsequent target-file patch and can monopolize the serialized queue.
	if isGortexAtomicTemp(path) {
		return
	}

	// Probe artifacts: sentinel files Start writes to confirm the
	// OS-level watch is actually active. Their create event signals
	// the registered waiter; their remove event (after Start removes
	// the file) is silently absorbed so it never reaches user-visible
	// event consumers.
	if w.isProbeMarkerPath(path) {
		if v, loaded := w.probeWaiters.LoadAndDelete(filepath.Base(path)); loaded {
			if ch, ok := v.(chan struct{}); ok {
				close(ch)
			}
		} else if v, loaded := w.probeWaiters.LoadAndDelete(path); loaded {
			if ch, ok := v.(chan struct{}); ok {
				close(ch)
			}
		}
		return
	}
	w.notifySourceEvent(path)

	// Before the exclusion check: an ignore file can sit in a folder whose
	// own events are excluded, and its rules apply all the same.
	if w.indexer.rootPath != "" {
		w.forgetDirIgnores(path, event.Types)
	}

	// Skip events from excluded paths. A single matcher call covers
	// what the old code split across inExcludedDir + isExcluded. The rules
	// run first: they are cheap, and an excluded path was never indexed, so
	// it has no rows the confinement check below could need to purge.
	info, err := os.Lstat(path)
	if w.isExcludedByRules(path, info, err) {
		return
	}

	// A path now reached through a link out of the repository — the file,
	// or a directory above it, replaced after indexing — is never read
	// through. When it was indexed it is scheduled as a deletion so its rows
	// are purged; a link that was never indexed is simply ignored.
	if pathEscapesRoot(path, w.indexer.rootPath) {
		if w.indexer.IsTracked(w.indexer.relKey(path)) {
			w.scheduleNativeEvent(path, ChangeDeleted)
		}
		return
	}

	if dir, discover := w.directoryEvent(path, event.Types, info); dir {
		if discover {
			w.enqueueDirScan(path)
		}
		return
	}
	kind := pickKind(event.Types)
	if kind == "" {
		return
	}

	// Removals must still evict previously indexed files.
	if kind != ChangeDeleted && kind != ChangeRenamed && !w.supportsFile(path) {
		return
	}

	w.scheduleNativeEvent(path, kind)
}

// directoryEvent recognizes the destination of a move by what exists now.
// A backend can report Rename alone or together with Create. A missing
// source path must still reach normal file eviction.
func (w *Watcher) directoryEvent(path string, types []fswatcher.EventType, info os.FileInfo) (directory, discover bool) {
	if info == nil || info.Mode().IsRegular() {
		return false, false
	}
	if info.Mode().Type() != os.ModeDir {
		// Junctions and other reparse points need not carry ModeSymlink.
		target, err := os.Stat(path)
		if err != nil || !target.IsDir() {
			return false, false
		}
	}
	if hasEventType(types, fswatcher.EventCreate) || hasEventType(types, fswatcher.EventRename) {
		return true, true
	}
	if runtime.GOOS == "linux" && hasEventType(types, fswatcher.EventChmod) {
		// IN_ATTRIB includes timestamps and ownership changes. Retry only a
		// failed walk. This recovers the current contents; it cannot attach a
		// missing inotify watch for future writes.
		idx := w.currentMutationIndexer()
		return true, idx != nil && idx.hasFileIndexFailure(path)
	}
	return true, false
}

// supportsFile matches the scoped walk after exclusion and confinement checks.
// Root go.mod and go.work affect the graph even without a language extractor.
func (w *Watcher) supportsFile(path string) bool {
	adm := w.indexer.admitUnexcludedWalkFile(path, -1)
	return adm.admit || adm.manifest
}

// scheduleNativeEvent holds echoes before storm accounting and rechecks tool
// ownership at the eventual point/storm admission boundary.
func (w *Watcher) scheduleNativeEvent(path string, kind ChangeKind) {
	w.mu.Lock()
	held := w.holdNativeForToolLocked(path, kind)
	w.mu.Unlock()
	if held {
		return
	}
	// Storm mode — if more than StormThreshold events arrived within
	// StormWindowMs, skip the per-file debounced path and accumulate
	// into a batch. The batch drains once StormQuietPeriodMs has
	// passed with no further events.
	if w.shouldEnterStorm() {
		w.recordInStormEvent(path, kind, true)
		return
	}

	w.scheduleMutationEnteredEvent(path, kind, nil, time.Time{}, false, true)
}

// EnqueueFileMutation hands a committed filesystem mutation directly to the
// watcher's debounced generation queue. It does not depend on fsnotify delivery,
// so drift repair remains reliable even when native watch delivery is
// degraded. Tool writes use EnqueueToolMutation instead. The request context
// governs admission only; the returned ticket
// resolves when this generation or a newer coalesced generation reaches a
// terminal graph state.
func (w *Watcher) EnqueueFileMutation(ctx context.Context, filePath string) (*MutationTicket, error) {
	return w.enqueueFileMutation(ctx, filePath, false)
}

// EnqueueToolMutation admits an already committed tool write without waiting
// for native-event quiet time. It shares validation and generation ownership
// with EnqueueFileMutation; the request context governs admission only.
func (w *Watcher) EnqueueToolMutation(ctx context.Context, filePath string) (*MutationTicket, error) {
	return w.enqueueFileMutation(ctx, filePath, true)
}

// mutationAdmissionPath is the common validation prologue for point and set
// admission. A set validates every member before publishing any generation.
func (w *Watcher) mutationAdmissionPath(ctx context.Context, filePath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return "", err
	}
	root := w.indexer.RootPath()
	if root == "" {
		return "", nil
	}
	rel, err := filepath.Rel(root, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", nil
	}
	if w.isExcluded(absPath) {
		return "", nil
	}
	if !w.supportsFile(absPath) {
		return "", nil
	}
	select {
	case <-w.done:
		return "", errWatcherStopped
	default:
	}
	w.indexer.noteToolWrite(rel)
	return absPath, nil
}

func (w *Watcher) enqueueFileMutation(ctx context.Context, filePath string, tool bool) (*MutationTicket, error) {
	ctx, schedulingEntered := canonicalSchedulingEntry(ctx)
	absPath, err := w.mutationAdmissionPath(ctx, filePath)
	if err != nil || absPath == "" {
		return nil, err
	}
	if w.mutationBeforeAdmission != nil {
		w.mutationBeforeAdmission()
	}
	ticket := w.scheduleMutationEntered(absPath, ChangeModified, filePublicationRecordFrom(ctx, absPath), schedulingEntered, tool)
	if ticket == nil {
		return nil, errWatcherStopped
	}
	return ticket, nil
}

// EnqueueFileMutations admits one committed frontier before any drain can run.
// A nil map means the owner cannot schedule this set; no member was admitted.
func (w *Watcher) EnqueueFileMutations(ctx context.Context, files []string) (map[string]*MutationTicket, error) {
	originalEntry := time.Now()
	ctx, schedulingEntered := canonicalSchedulingEntry(ctx)
	if len(files) == 1 {
		ticket, err := w.EnqueueToolMutation(ctx, files[0])
		if ticket == nil {
			return nil, err
		}
		return map[string]*MutationTicket{ticket.Path: ticket}, err
	}
	call := sharedSetInvocationFor(ctx, w, originalEntry, len(files))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	paths := make(map[string]struct{}, len(files))
	for _, file := range files {
		path, err := w.mutationAdmissionPath(ctx, file)
		if err != nil || path == "" {
			return nil, err
		}
		paths[path] = struct{}{}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) == 1 {
		for path := range paths {
			ticket, err := w.EnqueueToolMutation(ctx, path)
			if ticket == nil {
				return nil, err
			}
			return map[string]*MutationTicket{path: ticket}, err
		}
	}
	if w.mutationBeforeAdmission != nil {
		w.mutationBeforeAdmission()
	}
	w.stormMu.Lock()
	w.mu.Lock()
	var invalidatedBackground []*canonicalBackgroundOwner
	defer func() {
		w.mu.Unlock()
		w.stormMu.Unlock()
		for _, background := range invalidatedBackground {
			background.publishUnavailable()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.stormStopped || w.stopping {
		return nil, errWatcherStopped
	}
	if w.pendingGeneration == nil {
		w.pendingGeneration = make(map[string]uint64)
	}
	if w.mutationWaiters == nil {
		w.mutationWaiters = make(map[string]map[uint64]mutationWaiter)
	}
	freshSet := !w.stormActive && !w.stormEdits.stormActive && !w.stormRedos.stormActive
	if !freshSet || len(paths) != call.count {
		call.invalid.Store(true)
	}
	if w.stormEdits.stormSharedInvocation != nil {
		w.stormEdits.stormSharedInvocation.invalid.Store(true)
	}
	call.root = w.indexer.RootPath()
	call.prefix = w.indexer.RepoPrefix()
	w.stormEdits.stormSharedInvocation = call
	tickets := make(map[string]*MutationTicket, len(paths))
	for path := range paths {
		backgroundEligible := freshSet && w.pendingGeneration[path] == 0 && w.observedMutationGeneration[path] == 0
		if !backgroundEligible {
			call.invalid.Store(true)
		}
		if timer, ok := w.pending[path]; ok {
			if observation := w.mutationWaiters[path][w.pendingGeneration[path]].timerObservation; observation != nil && observation.background != nil {
				observation.background.invalidate("superseded_by_mutation_set")
				invalidatedBackground = append(invalidatedBackground, observation.background)
			}
			if timer.Stop() {
				w.asyncWork.Done()
			}
			delete(w.pending, path)
		}
		w.nextGeneration++
		generation := w.nextGeneration
		if w.mutationWaiters[path] == nil {
			w.mutationWaiters[path] = make(map[uint64]mutationWaiter)
		}
		done := make(chan MutationResult, 1)
		ticket := newMutationTierTicket(path, generation, done)
		record := filePublicationRecordFrom(ctx, path)
		if record != nil && record.bindCanonicalTicket(generation, time.Now()) {
			ticket.PublicationRecord = record
			w.stormEdits.stormPublicationObserved = true
			if w.observedMutationGeneration == nil {
				w.observedMutationGeneration = make(map[string]uint64)
			}
			w.observedMutationGeneration[path] = generation
		}
		// Set admission is not a point timer. Carry the actual entry and owner;
		// background coverage stays unavailable until the storm executor proves it.
		w.mutationWaiters[path][generation] = mutationWaiter{done: done, tool: true, ticket: ticket,
			publication: ticket.PublicationRecord, schedulingEntered: schedulingEntered, backgroundEligible: backgroundEligible, sharedInvocation: call}
		w.pendingGeneration[path] = generation
		w.dropStormPathLocked(&w.stormQueue, path)
		w.dropStormPathLocked(&w.stormRedos, path)
		w.stormEdits.putLocked(path, ChangeModified, generation)
		tickets[path] = ticket
	}
	w.stopStormTimerLocked(&w.stormEdits)
	w.armStormTimerLocked(&w.stormEdits, 0)
	return tickets, nil
}

// scheduleFileMutation is the single admission point for native events and
// direct daemon mutations. A later admission supersedes every queued callback
// for the same path; every earlier ticket stays attached until the newest patch
// produces a terminal graph event.
func (w *Watcher) scheduleFileMutation(path string, kind ChangeKind) *MutationTicket {
	return w.scheduleFileMutationWithRecord(path, kind, nil)
}

func (w *Watcher) scheduleFileMutationWithRecord(path string, kind ChangeKind, record *PublicationPhaseRecord) *MutationTicket {
	var entered time.Time
	if record != nil {
		entered = time.Now()
	}
	return w.scheduleFileMutationEntered(path, kind, record, entered)
}

func (w *Watcher) scheduleFileMutationEntered(path string, kind ChangeKind, record *PublicationPhaseRecord, entered time.Time) *MutationTicket {
	return w.scheduleMutationEntered(path, kind, record, entered, false)
}

func (w *Watcher) scheduleMutationEntered(path string, kind ChangeKind, record *PublicationPhaseRecord, entered time.Time, tool bool) *MutationTicket {
	return w.scheduleMutationEnteredEvent(path, kind, record, entered, tool, false)
}

func (w *Watcher) scheduleMutationEnteredEvent(path string, kind ChangeKind, record *PublicationPhaseRecord, entered time.Time, tool, native bool) *MutationTicket {
	// Of any kind: a save that renames a new file into place may arrive as a
	// creation, a rename or a modification.
	enqueued := statFileVersion(path)
	w.mu.Lock()
	if native && w.holdNativeForToolLocked(path, kind) {
		w.mu.Unlock()
		return nil
	}
	if w.stopping {
		w.mu.Unlock()
		return nil
	}
	_, hadPending := w.pending[path]
	backgroundEligible := record != nil && !hadPending && w.observedMutationGeneration[path] == 0
	var admissionPredecessor uint64
	admissionStopFailed := false
	var successorBackground *canonicalBackgroundOwner
	var previousBackground *canonicalBackgroundOwner
	if timer, exists := w.pending[path]; exists {
		previous := w.mutationWaiters[path][w.pendingGeneration[path]].timerObservation
		var stopStarted time.Time
		if previous != nil && previous.background != nil {
			previousBackground = previous.background
			stopStarted = time.Now()
		}
		stopped := timer.Stop()
		if record != nil && w.observedMutationGeneration[path] == 0 {
			predecessor := w.pendingGeneration[path]
			prior := w.mutationWaiters[path][predecessor]
			if predecessor != 0 && prior.done != nil && prior.publication == nil && prior.timerObservation == nil {
				if stopped {
					backgroundEligible = true
					admissionPredecessor = predecessor
				} else {
					admissionStopFailed = true
				}
			}
		}
		if !stopStarted.IsZero() {
			successorBackground = previous.background.stopped(w, path, w.pendingGeneration[path], previous.successor, stopStarted, time.Now(), stopped, record == nil)
		}
		if stopped {
			w.asyncWork.Done()
		}
	}
	w.nextGeneration++
	generation := w.nextGeneration
	if w.pendingGeneration == nil {
		w.pendingGeneration = make(map[string]uint64)
	}
	if w.mutationWaiters == nil {
		w.mutationWaiters = make(map[string]map[uint64]mutationWaiter)
	}
	if w.mutationWaiters[path] == nil {
		w.mutationWaiters[path] = make(map[uint64]mutationWaiter)
	}
	done := make(chan MutationResult, 1)
	w.pendingGeneration[path] = generation
	ticket := newMutationTierTicket(path, generation, done)
	if record != nil && record.bindCanonicalTicket(generation, time.Now()) {
		ticket.PublicationRecord = record
		if w.observedMutationGeneration == nil {
			w.observedMutationGeneration = make(map[string]uint64)
		}
		w.observedMutationGeneration[path] = generation
	}
	w.mutationWaiters[path][generation] = mutationWaiter{done: done, ticket: ticket, publication: ticket.PublicationRecord, schedulingEntered: entered, backgroundEligible: backgroundEligible, tool: tool, native: native, enqueued: enqueued, issued: time.Now()}
	delay := time.Duration(w.config.DebounceMs) * time.Millisecond
	if tool {
		delay = 0
	}
	armedBackground := w.armPointMutationTimerLocked(path, kind, generation, 0, delay, successorBackground, admissionPredecessor, admissionStopFailed)
	w.mu.Unlock()
	if previousBackground != nil {
		previousBackground.publishUnavailable()
	}
	if armedBackground != nil && armedBackground != previousBackground {
		armedBackground.publishUnavailable()
	}
	return ticket
}

func (w *Watcher) armPointMutationTimerLocked(path string, kind ChangeKind, generation uint64, retryAttempt int, delay time.Duration, background *canonicalBackgroundOwner, admissionPredecessor uint64, admissionStopFailed bool) *canonicalBackgroundOwner {
	var timer *time.Timer
	var observation *canonicalPointTimer
	if w.mutationWaiters[path][generation].publication != nil {
		observation = &canonicalPointTimer{}
		if retryAttempt == 0 {
			observation.debounce.started = time.Now()
		}
	} else if requested := w.observedMutationGeneration[path]; requested != 0 && requested < generation {
		// Observe this callback, not the predecessor's quiet wait. Native storm
		// waiters do not require a scan to establish that no observer exists.
		observation = &canonicalPointTimer{}
	}
	if observation != nil {
		waiter := w.mutationWaiters[path][generation]
		if retryAttempt == 0 && waiter.publication != nil {
			background = newCanonicalBackground(waiter.publication, w, path, generation, waiter.schedulingEntered)
			if background != nil {
				background.admissionPredecessor = admissionPredecessor
				if !waiter.backgroundEligible {
					reason := "preexisting_path_work"
					if admissionStopFailed {
						reason = "preexisting_timer_stop_not_successful"
					}
					background.invalidate(reason)
				}
			}
		}
		observation.background, observation.successor = background, waiter.publication == nil
		if background != nil {
			armStarted := observation.debounce.started
			if armStarted.IsZero() {
				armStarted = time.Now()
			}
			background.armStarted(w, path, generation, observation.successor, armStarted)
			if observation.successor && retryAttempt == 0 {
				observation.debounce.started = armStarted // same actual native arm reading, never predecessor quiet
			}
		}
		waiter.timerObservation = observation
		w.mutationWaiters[path][generation] = waiter
	}
	w.asyncWork.Add(1)
	if w.mutationTimerArmed != nil {
		w.mutationTimerArmed(delay)
	}
	callback := func() {
		if observation != nil {
			observation.entered = time.Now() // callback entry precedes claim/admission
			if observation.background != nil {
				observation.background.callback(w, path, generation, observation.successor, observation.entered)
			}
			if !observation.debounce.started.IsZero() {
				observation.debounce.entered = observation.entered
			}
		}
		defer w.asyncWork.Done()
		// Timer.Stop can lose a race with a callback that is already queued.
		// Only the newest timer may consume the pending entry.
		if !w.claimPendingTimer(path, &timer) {
			if observation != nil && observation.background != nil {
				observation.background.invalidate("timer_claim_superseded")
				observation.background.publishUnavailable()
			}
			return
		}
		publication := w.runPointMutationObserved(path, kind, generation, retryAttempt, observation)
		if publication != nil && observation != nil {
			// The mutation returned after its existing completion and cohort-release
			// defers. Timing publication does not move Done or resource ownership.
			finished := time.Now()
			publication.finishPhysicalAttempt(observation.entered, finished, retryAttempt, w.logger)
			if observation.background != nil {
				observation.background.finish(publication, observation.entered, finished, retryAttempt)
			}
		} else if observation != nil && observation.background != nil {
			observation.background.invalidate("serving_attempt_unavailable")
			observation.background.publishUnavailable()
		}
	}
	if observation != nil {
		armObservedMutationTimer(delay, callback, func(armed *time.Timer) {
			timer = armed
			w.pending[path] = armed
			if observation.background != nil {
				observation.background.armFinished(w, path, generation, observation.successor, time.Now())
			}
		})
		return observation.background
	}
	timer = time.AfterFunc(delay, callback)
	w.pending[path] = timer
	return nil
}

func (w *Watcher) runPointMutation(path string, kind ChangeKind, generation uint64, retryAttempt int) {
	w.runPointMutationObserved(path, kind, generation, retryAttempt, nil)
}

func (w *Watcher) runPointMutationObserved(path string, kind ChangeKind, generation uint64, retryAttempt int, observation *canonicalPointTimer) (publication *pointPublicationAttempt) {
	publication = w.beginPointPublicationObserved(path, generation, retryAttempt, observation)
	var writer *store_sqlite.WriterAttribution
	if publication != nil && observation != nil {
		publication.stamps.debounce = observation.debounce // immutable callback-owned pair, exact generation only
		publication.stamps.startAttemptControl(observation.entered)
		writer = publication.stamps.openWriterAttribution()
	}
	// The observed attempt runs inside its writer attribution: the SQLite
	// writes its own goroutine makes are this attempt's (writer_write).
	store_sqlite.AttributeWriterWrites(writer, func() {
		w.runPointMutationAttempt(path, kind, generation, retryAttempt, publication)
	})
	return publication
}

func (w *Watcher) runPointMutationAttempt(path string, kind ChangeKind, generation uint64, retryAttempt int, publication *pointPublicationAttempt) {
	if w.pointMutationClaimed != nil {
		w.pointMutationClaimed(path)
	}
	patchErr := errMutationPatchAborted
	// Admit through the cohort semaphore before doing any work. A fired cohort
	// otherwise puts every path into the patch path at once, contending for the
	// repository mutation lane. Admission pressure retains this generation and
	// its waiters instead of turning a bounded wait into a terminal receipt.
	var cohortAdmission canonicalAdmissionSpan
	if publication != nil {
		cohortAdmission = publication.stamps.beginCanonicalAdmission(canonicalCohortAdmission)
	}
	release, admissionErr := w.admitMutationWork(path)
	cohortAdmission.end()
	if admissionErr != nil {
		if errors.Is(admissionErr, errWatcherStopped) {
			w.completeMutationWaitersIfCurrent(path, generation, errWatcherStopped)
			return
		}
		if errors.Is(admissionErr, errMutationAdmissionDeferred) {
			if w.mutationGenerationSuperseded(path, generation) {
				w.noteMutationSuperseded()
				return
			}
			if w.schedulePointMutationRetry(path, kind, generation, retryAttempt+1) {
				return
			}
			if w.mutationAdmissionStopped() {
				w.completeMutationWaitersIfCurrent(path, generation, errWatcherStopped)
				return
			}
			if w.mutationGenerationSuperseded(path, generation) {
				w.noteMutationSuperseded()
				return
			}
		}
		w.completeMutationWaitersIfCurrent(path, generation, admissionErr)
		return
	}
	defer release()
	complete := true
	supersededRecorded := false
	// The completeness fact for the bounded derived passes this patch runs.
	// Read by the deferred completion below, so it must outlive the patch call
	// and stay the zero value ("not observed") on every arm that never reaches
	// the graph.
	var fanout DerivedFanoutCompleteness
	defer func() {
		if recovered := recover(); recovered != nil {
			panicErr, ok := watcherStoragePanicError("patch "+path, recovered)
			if !ok {
				panic(recovered)
			}
			patchErr = panicErr
			w.logWatcherStorageFailure("patch "+path, panicErr)
		}
		if complete {
			if w.mutationBeforeComplete != nil {
				w.mutationBeforeComplete(path, generation)
			}
			current, completion := w.completeMutationWaitersObserved(path, generation, patchErr, fanout, true, publication)
			if publication != nil {
				publication.completion = completion
			}
			if !current && patchErr == nil {
				if !supersededRecorded {
					w.noteMutationSuperseded()
				}
				// The graph body landed, but a successor won admission before
				// this completion. Cover only older receipts without accepting
				// this attempt as the current timing/publication winner.
				_, covered := w.completeMutationWaitersObserved(path, generation, nil, fanout, false, nil)
				if publication != nil {
					covered.fallback = true
					covered.pendingGeneration = completion.pendingGeneration
					publication.completion = covered
				}
			}
		}
	}()
	if w.pointMutationPatch != nil {
		patchErr = w.pointMutationPatch(path, kind, generation)
	} else {
		// Retry attempts must bypass the pointDuplicateSourceContent fast path:
		// a prior attempt that failed after persisting file_meta/fileMtimes
		// (e.g. ErrReindexWriteRefused during resolution) still needs re-resolution.
		// The receipt itself is unchecked, so point preparation stays available.
		patchErr = w.patchGraphPointAttempt(path, kind, generation, false, retryAttempt > 0, &fanout, publication)
	}
	var storageErr *store_sqlite.StorageError
	if errors.As(patchErr, &storageErr) {
		w.logWatcherStorageFailure("patch "+path, patchErr)
	}
	if w.mutationAdmissionStopped() {
		patchErr = errWatcherStopped
		return
	}
	if errors.Is(patchErr, errMutationSuperseded) {
		w.noteMutationSuperseded()
		supersededRecorded = true
	}
	if errors.Is(patchErr, errCatchupDetached) {
		complete = false // the parked catch-up completes this ticket
		return
	}
	if errors.Is(patchErr, errPatchLandedSuperseded) {
		patchErr = nil
	}
	if w.mutationGenerationSuperseded(path, generation) {
		if !supersededRecorded {
			w.noteMutationSuperseded()
			supersededRecorded = true
		}
		// A successful body covers its own receipt even when a newer write
		// now needs another patch. Pre-write aborts and errors cover none.
		complete = patchErr == nil
		return
	}
	if !retryableMutationError(patchErr) {
		return
	}
	if errors.Is(patchErr, resolver.ErrReindexWriteRefused) && retryAttempt >= maxPointRebindRetries {
		if w.pointMutationPatch == nil {
			w.markRefusedRelationTiers(path, generation, false)
			patchErr = nil
		}
		w.finishGeneration(path, generation)
		return
	}
	if w.schedulePointMutationRetry(path, kind, generation, retryAttempt+1) {
		complete = false
		return
	}
	if w.mutationAdmissionStopped() {
		patchErr = errWatcherStopped
		return
	}
	if w.mutationGenerationSuperseded(path, generation) {
		if !supersededRecorded {
			w.noteMutationSuperseded()
		}
		patchErr = errMutationSuperseded
		complete = false
	}
}

func (w *Watcher) schedulePointMutationRetry(path string, kind ChangeKind, generation uint64, attempt int) bool {
	w.mu.Lock()
	var invalidated *canonicalBackgroundOwner
	defer func() {
		w.mu.Unlock()
		if invalidated != nil {
			invalidated.publishUnavailable()
		}
	}()
	if w.stopping || w.pendingGeneration[path] != generation {
		return false
	}
	// A concurrent retry scheduler may already have retained this generation.
	// Never publish more than one timer for a path.
	if _, exists := w.pending[path]; exists {
		return true
	}
	if observation := w.mutationWaiters[path][generation].timerObservation; observation != nil && observation.background != nil {
		invalidated = observation.background
		invalidated.invalidate("retry_or_backoff")
	}
	w.armPointMutationTimerLocked(path, kind, generation, attempt, w.mutationRetryDelay(attempt), nil, 0, false)
	return true
}

func (w *Watcher) mutationAdmissionStopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopping
}

func (w *Watcher) completeMutationWaitersIfCurrent(path string, appliedGeneration uint64, err error) bool {
	return w.completeMutationWaitersGuarded(path, appliedGeneration, err, DerivedFanoutCompleteness{}, true)
}

func (w *Watcher) completeMutationWaitersGuarded(
	path string,
	appliedGeneration uint64,
	err error,
	fanout DerivedFanoutCompleteness,
	requireCurrent bool,
) bool {
	completed, _ := w.completeMutationWaitersObserved(path, appliedGeneration, err, fanout, requireCurrent, nil)
	return completed
}

func (w *Watcher) completeMutationWaitersObserved(
	path string,
	appliedGeneration uint64,
	err error,
	fanout DerivedFanoutCompleteness,
	requireCurrent bool,
	publication *pointPublicationAttempt,
) (bool, pointCompletionDiagnostic) {
	type completion struct {
		requested   uint64
		done        chan MutationResult
		publication *PublicationPhaseRecord
	}
	// One choke point for every completion arm, present and future: a mutation
	// that reports an error never publishes a derived-fan-out verdict. Reindexed
	// below is exactly err == nil, and the fan-out fact must not outlive it —
	// "the bounded derived work over this edit finished" cannot be true of an
	// edit the graph did not accept.
	if err != nil {
		fanout = DerivedFanoutCompleteness{}
	}
	w.mu.Lock()
	diagnostic := pointCompletionDiagnostic{
		observed: true, appliedGeneration: appliedGeneration,
		pendingGeneration: w.pendingGeneration[path],
	}
	if requireCurrent && w.pendingGeneration[path] > appliedGeneration {
		w.mu.Unlock()
		diagnostic.kind = "superseded_before_completion"
		return false, diagnostic
	}
	_, hasAppliedWaiter := w.mutationWaiters[path][appliedGeneration]
	// The successful executor's finishGeneration may already have removed the
	// pending ordinal. Its exact waiter must still exist, with no newer owner.
	currentIndependent := hasAppliedWaiter && w.pendingGeneration[path] <= appliedGeneration
	if requireCurrent && w.pendingGeneration[path] == appliedGeneration {
		delete(w.pendingGeneration, path)
	}
	var completions []completion
	var accepted *PublicationPhaseRecord
	var cleanGen uint64
	for generation, waiter := range w.mutationWaiters[path] {
		if generation <= appliedGeneration {
			if err != nil && waiter.landed && generation < appliedGeneration {
				continue // a later edit's failure is not this landed one's
			}
			if w.finishMutationTierLocked(path, waiter.ticket, err, fanout) && generation > cleanGen {
				cleanGen = generation
			}
			if err == nil && generation < appliedGeneration {
				w.mutationWaitersLater++
			}
			if publication != nil && err == nil && !w.stopping && generation == appliedGeneration && waiter.publication == publication.record {
				accepted = waiter.publication
			}
			if publication != nil && publication.independent && err == nil && !w.stopping &&
				generation < appliedGeneration && waiter.publication != nil && currentIndependent {
				accepted = publication.record
			}
			completions = append(completions, completion{requested: generation, done: waiter.done, publication: waiter.publication})
			delete(w.mutationWaiters[path], generation)
		}
	}
	if cleanGen > 0 {
		if prior := w.failedPaths[path]; !prior.rebindRefused && prior.Generation <= cleanGen {
			delete(w.failedPaths, path)
		}
	}
	if len(w.mutationWaiters[path]) == 0 {
		delete(w.mutationWaiters, path)
	}
	if w.observedMutationGeneration[path] <= appliedGeneration {
		delete(w.observedMutationGeneration, path)
	}
	diagnostic.completed = len(completions)
	switch {
	case err != nil:
		diagnostic.kind = "failed_completion"
	case accepted != nil:
		diagnostic.kind = "selected_for_absorb"
	case len(completions) > 0:
		diagnostic.kind = "covered_without_acceptance"
	default:
		diagnostic.kind = "no_completions"
	}
	// A clean ticket may also cover an identity no-op. Require a completed
	// point change by the exact selected attempt.
	ownedPublication := accepted != nil && !publication.independent && publication.publishedChange && cleanGen == appliedGeneration
	w.wakeRelationReadersLocked()
	w.mu.Unlock()
	if accepted != nil {
		accepted.Absorb(publication.stamps)
		if publication.independent {
			accepted.Mark(PublicationTicketCompleted)
			for _, completion := range completions {
				completion.publication.linkCoalescedWinner(accepted, completion.requested, appliedGeneration)
			}
		}
	}

	for _, completion := range completions {
		completion.done <- MutationResult{
			RequestedGeneration:         completion.requested,
			AppliedGeneration:           appliedGeneration,
			Reindexed:                   err == nil,
			Err:                         err,
			DerivedFanout:               fanout,
			CoalescedByOwnedPublication: ownedPublication && completion.requested < appliedGeneration,
		}
		close(completion.done)
	}
	w.drainHeldNative(path)
	return true, diagnostic
}

func (w *Watcher) failMutationWaiters(err error) {
	w.mu.Lock()
	waiters := w.mutationWaiters
	for path, byGeneration := range waiters {
		for _, waiter := range byGeneration {
			w.finishMutationTierLocked(path, waiter.ticket, err, DerivedFanoutCompleteness{})
		}
	}
	w.mutationWaiters = nil
	w.heldNative = nil
	w.observedMutationGeneration = nil
	w.wakeRelationReadersLocked()
	w.mu.Unlock()
	for _, byGeneration := range waiters {
		for generation, waiter := range byGeneration {
			waiter.done <- MutationResult{RequestedGeneration: generation, Err: err}
			close(waiter.done)
		}
	}
}

func (w *Watcher) mutationGenerationSuperseded(path string, generation uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	current, pending := w.pendingGeneration[path]
	return pending && current != generation
}

// claimPendingTimer atomically consumes timer only when it is still the
// newest debounce timer for path. time.Timer.Stop may return false after a
// callback has been queued; without this identity check that stale callback
// can delete a newer timer's pending entry and let later saves fan out into
// redundant concurrent callbacks.
func (w *Watcher) claimPendingTimer(path string, timerRef **time.Timer) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending[path] != *timerRef {
		return false
	}
	delete(w.pending, path)
	return true
}

// shouldEnterStorm records the current event in the rate window and
// reports whether the watcher is over threshold. Returns false when
// storm mode is disabled (threshold <= 0). The returned-true path
// guarantees the caller will enqueue to the batch, so any single
// event that crosses the threshold is captured correctly.
func (w *Watcher) shouldEnterStorm() bool {
	if w.config.StormThreshold <= 0 {
		return false
	}
	now := time.Now()
	window := time.Duration(w.config.StormWindowMs) * time.Millisecond
	cutoff := now.Add(-window)

	w.stormMu.Lock()
	defer w.stormMu.Unlock()
	if w.stormStopped {
		return false
	}
	// Already batching — stay in storm until the drain completes.
	if w.stormActive {
		return true
	}
	// Drop timestamps older than the window. The slice is append-only
	// so a linear scan from the front is the minimal thing that
	// works; the window is O(threshold) bounded in steady state.
	trimFrom := 0
	for i, t := range w.eventTimes {
		if t.After(cutoff) {
			trimFrom = i
			break
		}
		trimFrom = i + 1
	}
	if trimFrom > 0 {
		w.eventTimes = w.eventTimes[trimFrom:]
	}
	w.eventTimes = append(w.eventTimes, now)
	return len(w.eventTimes) > w.config.StormThreshold
}

// recordInStorm adds the event to the pending batch and resets the
// drain timer. Repeated create/modify collapse to a single patch; a
// later delete of the same path overwrites an earlier create so the
// drain does the right final thing (treats the path as deleted).
func (w *Watcher) recordInStorm(path string, kind ChangeKind) {
	w.recordInStormEvent(path, kind, false)
}

func (w *Watcher) recordInStormEvent(path string, kind ChangeKind, native bool) {
	w.stormMu.Lock()
	defer w.stormMu.Unlock()
	if w.stormStopped {
		return
	}
	// Cancel any pending per-file timers for this path — storm mode
	// takes over.
	w.mu.Lock()
	if native && w.holdNativeForToolLocked(path, kind) {
		w.mu.Unlock()
		return
	}
	q := &w.stormQueue
	for _, owner := range []*stormQueue{&w.stormEdits, &w.stormRedos} {
		if _, queued := owner.stormBatch[path]; queued {
			q = owner
		}
	}
	generation := q.stormGenerations[path]
	if timer, exists := w.pending[path]; exists {
		if timer.Stop() {
			w.asyncWork.Done()
		}
		delete(w.pending, path)
		// The stopped callback can no longer complete its tickets: its
		// claimPendingTimer identity check will fail after the delete above.
		// Transfer the newest generation to the batch; completing through it
		// also completes every earlier coalesced waiter for this path.
		if pending := w.pendingGeneration[path]; pending != 0 {
			generation = pending
		}
	}
	// A native-only storm path has no stopped point timer to adopt. Give it
	// the same path generation and live ticket evidence as point admission.
	if generation == 0 {
		w.nextGeneration++
		generation = w.nextGeneration
		if w.pendingGeneration == nil {
			w.pendingGeneration = make(map[string]uint64)
		}
		if w.mutationWaiters == nil {
			w.mutationWaiters = make(map[string]map[uint64]mutationWaiter)
		}
		if w.mutationWaiters[path] == nil {
			w.mutationWaiters[path] = make(map[uint64]mutationWaiter)
		}
		done := make(chan MutationResult, 1)
		ticket := newMutationTierTicket(path, generation, done)
		w.mutationWaiters[path][generation] = mutationWaiter{done: done, ticket: ticket, native: native}
		w.pendingGeneration[path] = generation
	}
	w.mu.Unlock()
	q.putLocked(path, kind, generation)
	if q != &w.stormQueue {
		return // An event does not postpone an edit set or end its backoff.
	}
	w.stormRetryAttempt = 0

	quiet := time.Duration(w.config.StormQuietPeriodMs) * time.Millisecond
	w.stopStormTimerLocked(q)
	w.armStormTimerLocked(q, quiet)
}

func (w *Watcher) armStormTimerLocked(q *stormQueue, delay time.Duration) {
	q.stormDrainDeferred = false
	q.stormTimerArmed = true
	w.stormWork.Add(1)
	if w.mutationTimerArmed != nil {
		w.mutationTimerArmed(delay)
	}
	var observation *mutationSetTimerObservation
	if q.stormPublicationObserved {
		observation = &mutationSetTimerObservation{invocation: q.stormSharedInvocation, watcher: weak.Make(w), armStarted: time.Now()}
		if observation.invocation != nil && observation.invocation.arms.Add(1) != 1 {
			observation.invocation.invalid.Store(true)
		}
		for _, generation := range q.stormGenerations {
			if generation > observation.frontier {
				observation.frontier = generation
			}
		}
	}
	q.stormTimerObservation = observation
	callback := func() {
		defer w.stormWork.Done()
		attempt := w.drainStormObserved(q, observation)
		returned := time.Now()
		if w.sharedOwnerBeforeProjection != nil {
			w.sharedOwnerBeforeProjection(returned)
		}
		w.finishSharedOwnerProof(attempt, observation, returned)
	}
	if observation != nil {
		armObservedMutationTimer(delay, callback, func(armed *time.Timer) {
			q.stormTimer = armed
			observation.armFinished = time.Now()
		})
		return
	}
	q.stormTimer = time.AfterFunc(delay, callback)
}

// stopStormTimerLocked cancels the currently published quiet timer. A timer
// owns one stormWork token from publication until either its callback returns
// or Stop succeeds here; Timer.Stop false means the callback alone must Done.
// stormMu must be held, which also prevents Add racing a shutdown Wait.
func (w *Watcher) stopStormTimerLocked(q *stormQueue) {
	q.stormTimerArmed = false
	if q.stormTimer == nil {
		return
	}
	if q.stormTimer.Stop() {
		w.stormWork.Done()
	} else if q.stormTimerObservation != nil {
		q.stormTimerObservation.invalid.Store(true)
	}
	q.stormTimerObservation = nil
	q.stormTimer = nil
}

// drainStorm processes every accumulated path through one bounded multi-file
// parse/evict pipeline. The batch runner performs one receipt-scoped resolver
// pass and one derived catch-up; no per-file transaction or graph-wide tail is
// paid for a checkout-sized event burst.
func (w *Watcher) drainStorm() { w.drainStormObserved(&w.stormQueue, nil) }

// stormQueue is one class of pending storm paths with its own timer, attempt count and single drain. Guarded by stormMu.
type stormQueue struct {
	stormBatch               map[string]ChangeKind
	stormGenerations         map[string]uint64 // newest debounced generation adopted per path
	stormActive              bool              // stormBatch has paths
	stormTimer               *time.Timer
	stormTimerObservation    *mutationSetTimerObservation
	stormTimerArmed          bool // stormTimer has not started a drain yet
	stormDraining            bool // one drain at a time is detached; later paths stay in stormBatch
	stormDrainDeferred       bool // the timer fired during a drain, which rearms it on return
	stormRetryAttempt        int
	stormPublicationObserved bool
	stormSharedInvocation    *sharedSetInvocation
}

func (w *Watcher) stormQueues() [3]*stormQueue {
	return [3]*stormQueue{&w.stormQueue, &w.stormEdits, &w.stormRedos}
}

func (q *stormQueue) putLocked(path string, kind ChangeKind, generation uint64) {
	if q.stormBatch == nil {
		q.stormBatch = make(map[string]ChangeKind)
	}
	if q.stormGenerations == nil {
		q.stormGenerations = make(map[string]uint64)
	}
	q.stormBatch[path] = kind
	if generation > q.stormGenerations[path] {
		q.stormGenerations[path] = generation
	}
	q.stormActive = true
}

func (q *stormQueue) takeLocked() (map[string]ChangeKind, map[string]uint64, int) {
	batch, generations, attempt := q.stormBatch, q.stormGenerations, q.stormRetryAttempt
	q.stormBatch, q.stormGenerations = make(map[string]ChangeKind), make(map[string]uint64)
	q.stormActive, q.stormRetryAttempt, q.stormDrainDeferred = false, 0, false
	q.stormPublicationObserved, q.stormSharedInvocation = false, nil
	return batch, generations, attempt
}

// dropStormPathLocked removes a path that another queue takes over; completing its newer generation completes the older ones.
func (w *Watcher) dropStormPathLocked(q *stormQueue, path string) {
	delete(q.stormBatch, path)
	delete(q.stormGenerations, path)
	if q.stormActive && len(q.stormBatch) == 0 {
		q.stormActive, q.stormRetryAttempt, q.stormDrainDeferred = false, 0, false
		w.stopStormTimerLocked(q)
	}
}

func (w *Watcher) releaseStormDrain(q *stormQueue) {
	w.stormMu.Lock()
	defer w.stormMu.Unlock()
	q.stormDraining = false
	if q.stormDrainDeferred {
		w.armStormTimerLocked(q, 0)
	}
}

func (w *Watcher) drainStormObserved(q *stormQueue, timer *mutationSetTimerObservation) (finished *mutationSetPublicationAttempt) {
	w.stormMu.Lock()
	q.stormTimerArmed = false
	if q.stormDraining {
		q.stormDrainDeferred = q.stormActive
		if q.stormActive && timer != nil && timer.invocation != nil {
			timer.invocation.arms.Add(^uint64(0)) // releaseStormDrain arms this set again; only that arm counts
		}
		w.stormMu.Unlock()
		return nil
	}
	if q.stormTimer != nil && q.stormTimer.Stop() {
		w.stormWork.Done() // a later timer; this drain takes its paths
	}
	q.stormTimer, q.stormTimerObservation = nil, nil
	q.stormDraining = true
	stopped, explicit := w.stormStopped, q != &w.stormQueue
	batch, generations, retryAttempt := q.takeLocked()
	w.eventTimes = nil
	drained := w.stormDrained
	w.stormMu.Unlock()
	defer w.releaseStormDrain(q)
	entered := time.Now()
	var publication *mutationSetPublicationAttempt
	completed := false
	defer func() {
		if publication != nil && completed {
			w.finishMutationSetBackground(publication, timer, time.Now())
		}
	}()
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		panicErr, ok := watcherStoragePanicError("storm drain", recovered)
		if !ok {
			panic(recovered)
		}
		w.logWatcherStorageFailure("storm drain", panicErr)
		w.completeStormMutationWaiters(generations, nil, panicErr)
	}()
	if stopped {
		w.completeStormMutationWaiters(generations, nil, errWatcherStopped)
		return
	}
	if len(batch) == 0 {
		w.completeStormMutationWaiters(generations, nil, errMutationPatchAborted)
		return
	}
	// Point patches and the batch runner now meet at the repository lane. Keep
	// the test hook at that admission boundary, but never take patchMu before a
	// coordinated batch: point work acquires the repository lane first and
	// nested lock ordering here would deadlock.
	if w.stormBeforeLock != nil {
		w.stormBeforeLock()
	}
	paths := make([]string, 0, len(batch))
	for path := range batch {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	start := time.Now()
	w.logger.Info("watcher: storm drain starting", zap.Int("paths", len(paths)))

	// reindexStormPaths enters the repository coordinator; its raw executor
	// acquires the topology gate only after the repository lane is held.
	var result *IndexResult
	var err error
	var fanout DerivedFanoutCompleteness
	if explicit {
		publication = w.beginMutationSetPublication(generations, entered, retryAttempt)
		var stamps *PublicationStamps
		if publication != nil {
			stamps = publication.stamps
		}
		result, fanout, err = w.reindexMutationPathsObserved(paths, true, generations, stamps)
	} else {
		result, fanout, err = w.reindexStormPathsObserved(paths, generations)
	}

	if publication != nil {
		w.finishMutationSetPublication(publication, result, err, time.Now())
	}
	reindexed, deleted, failed := 0, 0, 0
	if result != nil {
		reindexed = result.StaleFileCount
		deleted = result.DeletedFileCount
		failed = len(result.FailedFiles)
	}
	if err != nil {
		w.logger.Warn("watcher: storm drain failed",
			zap.Int("paths", len(paths)), zap.Error(err))
	}
	w.logger.Info("watcher: storm drain complete",
		zap.Int("paths", len(paths)),
		zap.Int("reindexed", reindexed),
		zap.Int("deleted", deleted),
		zap.Int("failed", failed),
		zap.Duration("elapsed", time.Since(start)))
	if drained != nil {
		drained(len(batch))
	}
	if retryableMutationError(err) {
		if errors.Is(err, resolver.ErrReindexWriteRefused) && retryAttempt >= maxPointRebindRetries {
			if result != nil {
				var failedSet map[string]struct{}
				if len(result.FailedFiles) > 0 {
					failedSet = make(map[string]struct{}, len(result.FailedFiles))
					for _, f := range result.FailedFiles {
						failedSet[filepath.Clean(f)] = struct{}{}
					}
				}
				for p, gen := range generations {
					if _, failed := failedSet[filepath.Clean(p)]; failed {
						continue
					}
					w.markRefusedRelationTiers(p, gen, false)
				}
				err = nil
			}
		} else {
			if w.scheduleStormMutationRetry(batch, generations, retryAttempt+1, explicit) {
				return
			}
			err = errWatcherStopped
		}
	}
	w.completeStormMutationWaiters(generations, result, err, fanout)
	completed = err == nil && result != nil
	if completed {
		finished = publication
	}
	return
}

// scheduleStormMutationRetry queues a failed batch again. A path that is queued already keeps its newer kind.
func (w *Watcher) scheduleStormMutationRetry(batch map[string]ChangeKind, generations map[string]uint64, attempt int, explicit bool) bool {
	w.stormMu.Lock()
	defer w.stormMu.Unlock()
	if w.stormStopped {
		return false
	}
	q := &w.stormQueue
	if explicit {
		q = &w.stormRedos
	}
	for path, kind := range batch {
		if _, queued := w.stormEdits.stormBatch[path]; queued {
			w.stormEdits.putLocked(path, w.stormEdits.stormBatch[path], generations[path])
			continue
		}
		owner := q
		if newer, queued := w.stormRedos.stormBatch[path]; queued {
			owner, kind = &w.stormRedos, newer
		} else if newer, queued := w.stormBatch[path]; queued {
			kind = newer
			if explicit {
				owner.putLocked(path, kind, w.stormGenerations[path])
				w.dropStormPathLocked(&w.stormQueue, path)
			}
		}
		owner.putLocked(path, kind, generations[path])
	}
	if !q.stormActive {
		return true
	}
	q.stormRetryAttempt = max(q.stormRetryAttempt, attempt)
	if explicit && (q.stormTimerArmed || q.stormDrainDeferred) {
		return true // Another failed set does not extend the backoff.
	}
	w.stopStormTimerLocked(q)
	w.armStormTimerLocked(q, w.mutationRetryDelay(q.stormRetryAttempt))
	return true
}

// completeStormMutationWaiters publishes a storm batch's terminal outcome to
// every direct-mutation ticket whose debounce timer the batch adopted. Waiters
// are detached in one critical section and notified after the lock is released,
// so a thousand-path storm does not pay one lock handoff per ticket and Stop can
// never race this path into a double close.
func (w *Watcher) completeStormMutationWaiters(
	generations map[string]uint64,
	result *IndexResult,
	batchErr error,
	observed ...DerivedFanoutCompleteness,
) {
	if len(generations) == 0 {
		return
	}
	var fanout DerivedFanoutCompleteness
	if batchErr == nil && len(observed) > 0 {
		fanout = observed[0]
	}
	failed := make(map[string]struct{})
	if result != nil {
		failed = make(map[string]struct{}, len(result.FailedFiles))
		for _, path := range result.FailedFiles {
			failed[filepath.Clean(path)] = struct{}{}
		}
	}
	type completion struct {
		done   chan MutationResult
		result MutationResult
	}
	completions := make([]completion, 0, len(generations))

	w.mu.Lock()
	for path, appliedGeneration := range generations {
		pathErr := batchErr
		if pathErr == nil && result == nil {
			pathErr = errors.New("storm mutation batch completed without a result")
		}
		if pathErr == nil {
			if _, pathFailed := failed[filepath.Clean(path)]; pathFailed {
				pathErr = fmt.Errorf("storm mutation batch failed to index %s", path)
			}
		}
		if !w.stopping && w.pendingGeneration[path] > appliedGeneration {
			w.mutationSuperseded++
		}
		// Failed/unlanded work cannot cover receipts owned by a newer
		// repair. A successful path covers only its applied ordinal.
		if pathErr != nil && w.pendingGeneration[path] > appliedGeneration {
			continue
		}
		if w.pendingGeneration[path] == appliedGeneration {
			delete(w.pendingGeneration, path)
		}
		pathFanout := fanout
		if pathErr != nil {
			pathFanout = DerivedFanoutCompleteness{}
		}
		var cleanGen uint64
		for requestedGeneration, waiter := range w.mutationWaiters[path] {
			if requestedGeneration > appliedGeneration {
				continue
			}
			if w.finishMutationTierLocked(path, waiter.ticket, pathErr, pathFanout) && requestedGeneration > cleanGen {
				cleanGen = requestedGeneration
			}
			if pathErr == nil && requestedGeneration < appliedGeneration {
				w.mutationWaitersLater++
			}
			completions = append(completions, completion{
				done: waiter.done,
				result: MutationResult{
					RequestedGeneration: requestedGeneration,
					AppliedGeneration:   appliedGeneration,
					Reindexed:           pathErr == nil,
					DerivedFanout:       pathFanout,
					Err:                 pathErr,
				},
			})
			delete(w.mutationWaiters[path], requestedGeneration)
		}
		if cleanGen > 0 {
			if prior := w.failedPaths[path]; !prior.rebindRefused && prior.Generation <= cleanGen {
				delete(w.failedPaths, path)
			}
		}
		if len(w.mutationWaiters[path]) == 0 {
			delete(w.mutationWaiters, path)
		}
		if w.observedMutationGeneration[path] <= appliedGeneration {
			delete(w.observedMutationGeneration, path)
		}
	}
	w.wakeRelationReadersLocked()
	w.mu.Unlock()

	for _, completion := range completions {
		completion.done <- completion.result
		close(completion.done)
	}
	for path := range generations {
		w.drainHeldNative(path)
	}
}

// patchGraphNoResolve is retained as a compatibility seam for focused watcher
// tests and older in-package callers. It no longer performs point mutations:
// even a single path goes through the same batch runner used by drainStorm.
func (w *Watcher) patchGraphNoResolve(path string, kind ChangeKind) {
	kind = w.reconcileKindWithDisk(path, kind)
	_ = kind // disk truth is consumed by IncrementalReindexPaths.
	if _, err := w.reindexStormPaths([]string{path}); err != nil {
		w.logger.Warn("storm: batched index failed",
			zap.String("path", path), zap.Error(err))
	}
}

// reconcileKindWithDisk corrects an event kind against the file's actual
// on-disk state at patch time. FSEvents accumulates flags per path, so an
// atomic replace — git checkout writing a temp file and renaming it over the
// target, or an unlink + recreate — surfaces with ItemRemoved / ItemRenamed
// set even though a file is right back at the same path with a new inode.
// pickKind ranks Remove and Rename above Modify, so it classifies that replace
// as a deletion; the delete branch then EvictFiles the definition and stubs
// its cross-file callers with nothing to rebind them, and find_usages goes
// silently to zero. By the time the debounced patch runs the filesystem has
// settled, so the path's existence is authoritative: a delete/rename whose
// path is still a regular file is really a modify (re-parse + rebind incoming
// refs), and a create/modify whose path has vanished is really a delete. An
// in-place write (same inode) is already a bare Modify, so it is unaffected.
func (w *Watcher) reconcileKindWithDisk(path string, kind ChangeKind) ChangeKind {
	info, err := os.Stat(path)
	// A path now reached through a link out of the repository is not the
	// repository's file any more: it reconciles as a deletion.
	exists := err == nil && info.Mode().IsRegular() && !pathEscapesRoot(path, w.indexer.rootPath)
	switch kind {
	case ChangeDeleted, ChangeRenamed:
		if exists {
			return ChangeModified
		}
	case ChangeCreated, ChangeModified:
		if !exists {
			return ChangeDeleted
		}
	}
	return kind
}

func (w *Watcher) generationCurrent(path string, generation uint64) bool {
	if generation == 0 {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pendingGeneration[path] == generation
}

// generationToolTicket reports whether generation is still path's current
// one and, if so, whether an MCP edit ticket waits on it. Generation zero is
// an unticketed patch: current, with no edit waiting.
func (w *Watcher) generationToolTicket(path string, generation uint64) (current, tool bool) {
	if generation == 0 {
		return true, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingGeneration[path] != generation {
		return false, false
	}
	return true, w.toolWaiterAtOrBelowLocked(path, generation)
}

// toolWaiterAtOrBelowLocked reports whether an MCP edit ticket still waits
// on path at or below generation. A newer generation (a watcher event for the
// same file, say) supersedes the edit's own patch, and the patch of that
// generation then completes the edit's waiter, so it carries the edit's
// class. w.mu is held.
func (w *Watcher) toolWaiterAtOrBelowLocked(path string, generation uint64) bool {
	for pending, waiter := range w.mutationWaiters[path] {
		if pending <= generation && waiter.tool {
			return true
		}
	}
	return false
}

func (w *Watcher) finishGeneration(path string, generation uint64) {
	if generation == 0 {
		return
	}
	w.mu.Lock()
	if w.pendingGeneration[path] == generation {
		delete(w.pendingGeneration, path)
	}
	w.mu.Unlock()
}

func (w *Watcher) patchGraph(path string, kind ChangeKind, generations ...uint64) error {
	var generation uint64
	if len(generations) > 0 {
		generation = generations[0]
	}
	return w.patchGraphObservingFanout(path, kind, generation, nil)
}

// patchGraphObservingFanout is patchGraph plus the bounded-derived-pass
// completeness fact. fanout may be nil for a caller that does not report one,
// and is stamped only when the patch actually applied: a mutation that failed
// has no derived-fan-out verdict, and stamping one would certify bounded work
// over bytes the graph never accepted.
func (w *Watcher) patchGraphObservingFanout(
	path string,
	kind ChangeKind,
	generation uint64,
	fanout *DerivedFanoutCompleteness,
) error {
	return w.patchGraphWithReceiptState(path, kind, generation, false, fanout)
}

// patchGraphAfterReceiptCheck is used only by the Darwin startup barrier,
// whose set-oriented receipt pass has already decided that this path is not an
// unchanged replay. It prevents ChangeModified from repeating that SQL lookup
// one path at a time inside the ordinary point-mutation path.
func (w *Watcher) patchGraphAfterReceiptCheck(path string, kind ChangeKind) error {
	return w.patchGraphWithReceiptState(path, kind, 0, true, nil)
}

func (w *Watcher) patchGraphWithReceiptState(
	path string,
	kind ChangeKind,
	generation uint64,
	receiptChecked bool,
	fanout *DerivedFanoutCompleteness,
) error {
	return w.patchGraphWithReceiptStateObserved(path, kind, generation, receiptChecked, fanout, nil)
}

func (w *Watcher) patchGraphWithReceiptStateObserved(
	path string,
	kind ChangeKind,
	generation uint64,
	receiptChecked bool,
	fanout *DerivedFanoutCompleteness,
	publication *pointPublicationAttempt,
) error {
	return w.patchGraphPointAttempt(path, kind, generation, receiptChecked, false, fanout, publication)
}

// patchGraphPointAttempt runs one point mutation. retry marks a watcher retry
// of a failed attempt: it skips the duplicate-content gate, because the failed
// attempt may have persisted the file's metadata before its resolution was
// refused, but unlike receiptChecked it keeps point preparation.
func (w *Watcher) patchGraphPointAttempt(
	path string,
	kind ChangeKind,
	generation uint64,
	receiptChecked bool,
	retry bool,
	fanout *DerivedFanoutCompleteness,
	publication *pointPublicationAttempt,
) error {
	current, tool := w.generationToolTicket(path, generation)
	if !current {
		return errMutationSuperseded
	}
	cold := false
	if !receiptChecked {
		// The startup replay patches its files one after another, so a read
		// for one of them would delay all the others.
		cold = w.readPointInputs(path)
	}
	landing := &catchupLanding{watcher: w, path: path, generation: generation, publication: publication}
	if cold && !retry {
		landing.callers = make(chan struct{})
	}
	callersRead := landing.callers == nil
	defer func() {
		if !callersRead {
			close(landing.callers)
		}
	}()
	var err error
	for {
		err = w.patchGraphPointHold(landing, kind, receiptChecked, retry, tool, fanout)
		if !errors.Is(err, errCatchupYielded) {
			break
		}
		// The hold gave the lane back between two stages. While this edit is
		// current its attempt queues again and finishes the rest; once a newer
		// one waits, the parked catch-up keeps the ticket.
		if !landing.parked {
			continue
		}
		w.armCatchupDrain()
		if !callersRead {
			callersRead = true
			w.readCallerImports(landing)
		}
		landing.idx.catchup.awaitCallerReads(w.done)
		if !w.generationCurrent(path, generation) {
			var finished bool
			if err, finished = w.leaveLanding(landing, fanout); !finished {
				return errCatchupDetached
			}
			break
		}
	}
	if landing.parked && err != nil {
		if _, _, finished := landing.outcome(); !finished {
			// The lane refused the next hold. The drain finishes the rest.
			if left, finished := w.leaveLanding(landing, fanout); finished {
				err = left
			}
		}
	}
	// A transient writer-gate deadline keeps the generation live: its existing
	// receipt and waiters are retried by the watcher without inventing a new
	// mutation. Every terminal outcome releases the generation normally.
	if !retryableMutationError(err) {
		w.finishGeneration(path, generation)
	}
	return err
}

// patchGraphPointHold is one repository-lane hold of a point mutation.
func (w *Watcher) patchGraphPointHold(landing *catchupLanding, kind ChangeKind, receiptChecked, retry, tool bool, fanout *DerivedFanoutCompleteness) error {
	path, generation, publication := landing.path, landing.generation, landing.publication
	var pending symbolChangeNotification
	// w.indexer carries the stable lane installed when this watcher was
	// created. Select the registered Indexer only after admission, because an
	// IndexRepo replacement uses the same lane and cannot change underneath
	// the raw patch.
	laneCtx, cancelLane := w.mutationLaneContext()
	laneCtx = publication.withContext(laneCtx)
	if tool {
		// An MCP edit waits on this generation: the patch queues for the
		// repository lane ahead of background work.
		laneCtx = withInteractiveRepositoryLane(laneCtx)
	}
	var preparation *watcherPointPreparation
	if !landing.parked {
		preparation = &watcherPointPreparation{watcher: w, path: path, kind: kind, generation: generation, receiptChecked: receiptChecked, retry: retry}
	}
	err := w.indexer.coordinateRepositoryMutationPreparedSource(laneCtx, OutputEntryWatcherPatchGraph, preparation, func(observe func(*OutputSourceContent)) error {
		idx := w.currentMutationIndexer()
		if idx == nil {
			return errWatcherIndexerMissing
		}
		hold := w.newCatchupHold(landing)
		if landing.parked {
			return w.resumeLanding(idx, landing, hold, fanout)
		}
		if retry {
			hold = nil // a retry repairs a failed catch-up and runs it whole
		}
		return w.patchGraphWithReceiptStateRawSource(laneCtx, idx, path, kind, generation, receiptChecked, &pending, fanout, observe, preparation, publication, hold)
	})
	cancelLane()
	// User callbacks are deliberately outside the repository lane. Their
	// payload was copied while the graph mutation still owned the lane.
	pending.dispatch()
	return err
}

func pointMutationClassification(
	kind ChangeKind,
	plan DerivedInvalidationPlan,
	prior, fresh fileDeltaFingerprints,
) string {
	if kind == ChangeDeleted || kind == ChangeRenamed {
		return "structural"
	}
	switch {
	case plan.InertFiles > 0:
		return "inert"
	case plan.MetadataOnlyFiles > 0:
		return "metadata_only"
	case prior.core != "" && fresh.core != "" && prior.core == fresh.core:
		return "artifact_only"
	default:
		return "structural"
	}
}

// reindexPointPathRaw runs after the caller has acquired the repository lane.
// MultiWatcher supplies the cross-repository resolver and derived tail; a
// standalone Watcher falls back to the equivalent single-repository tail.
func (w *Watcher) reindexPointPathRaw(idx *Indexer, path string, generation uint64, stamps *PublicationStamps, preparation *watcherPointPreparation, observePublication bool, hold *catchupHold) (*IndexResult, error) {
	if w.pointReindexRaw != nil {
		return w.pointReindexRaw(path, stamps)
	}
	if idx == nil || idx.rootPath == "" {
		return nil, errWatcherIndexerMissing
	}
	topologyWait, cancelTopologyWait := w.mutationLaneContext()
	defer cancelTopologyWait()
	mode := w.pointRelationsMode(path, generation, stamps)
	mode.topologyWait = topologyWait
	mode.traceDerivedWAL = os.Getenv("GORTEX_TRACE_PATCH_WAL") == "1"
	mode.pointPreparation = preparation
	mode.hold = hold
	if observePublication {
		mode.pointPublicationTarget = idx.prefixPath(idx.relKey(path))
	}
	if owner := idx.repositoryMutationOwner; owner != nil && idx.repoPrefix != "" {
		return owner.incrementalReindexRepoRawMode(idx.repoPrefix, []string{path}, mode)
	}
	return idx.incrementalWatcherPaths(idx.rootPath, []string{path}, mode)
}

// patchGraphWithReceiptStateRawModern replaces the historical hand-built point
// patch with the same receipt, resolver, and exact derived-invalidation pipeline
// used by bounded reconciliation. The caller already owns the repository lane.
func (w *Watcher) patchGraphWithReceiptStateRawModern(
	ctx context.Context,
	idx *Indexer,
	path string,
	kind ChangeKind,
	generation uint64,
	receiptChecked bool,
	pending *symbolChangeNotification,
	fanout *DerivedFanoutCompleteness,
) error {
	return w.patchGraphWithReceiptStateRawSource(ctx, idx, path, kind, generation, receiptChecked, pending, fanout, nil, nil, nil, nil)
}

func (w *Watcher) patchGraphWithReceiptStateRawSource(
	ctx context.Context,
	idx *Indexer,
	path string,
	kind ChangeKind,
	generation uint64,
	receiptChecked bool,
	pending *symbolChangeNotification,
	fanout *DerivedFanoutCompleteness,
	observe func(*OutputSourceContent),
	preparation *watcherPointPreparation,
	publication *pointPublicationAttempt,
	hold *catchupHold,
) error {
	stamps := PublicationStampsFrom(ctx)
	if stamps.switchAttemptControl(patchInspection) {
		// Registered before the existing patchMu unlock: early-return inspection
		// includes its real unlock, then outer mutation finalization continues.
		defer stamps.switchAttemptControl(patchAttemptFinalize)
	}
	if !w.generationCurrent(path, generation) && !w.mutationOverdue(path, generation, hold) {
		return errMutationSuperseded
	}
	w.patchMu.Lock()
	defer w.patchMu.Unlock()
	if !w.generationCurrent(path, generation) && !w.mutationOverdue(path, generation, hold) {
		return errMutationSuperseded
	}
	stamps.bindWriterGraph(idx.graph)

	start := time.Now()
	writes := idx.writeCounterMark()
	kind = w.reconcileKindWithDisk(path, kind)
	// A startup replay that already checked a receipt still forces its original
	// exact path, and a watcher retry re-runs a failed attempt in full.
	// Otherwise the persisted hash/size/version gate identifies a duplicate;
	// only its checked source proof may restore the prior witness. A created
	// event qualifies too: a folder copied or checked out just before the index
	// read it still delivers one per file. A file that is new, or was deleted
	// since, has no receipt and is indexed below.
	if (kind == ChangeModified || kind == ChangeCreated) && !receiptChecked && !preparation.isRetry() && !idx.hasPendingResolutionRetry() {
		duplicate, content := idx.pointDuplicateSourceContent(ctx, path)
		if duplicate {
			if observe != nil && content != nil {
				observe(content)
			}
			if hold != nil && idx.joinCarriedCatchup(hold.landing, w.pointRelationsMode(path, generation, nil).onRelations) {
				// The body is applied, but its relations are still parked.
				return w.resumeLanding(idx, hold.landing, hold, fanout)
			}
			w.markRefusedRelationTiers(path, generation, true)
			stamps.recordNativeMtimeDuplicate()
			return nil
		}
	}

	before := capturePointFileBefore(idx, path, kind)

	// Opened immediately around the executor so the window spans every bounded
	// derived pass this mutation runs — the affected-by re-resolution inside
	// the parse/evict batch and the deferred resolver catch-up that follows it
	// — and nothing else's.
	//
	// The window is keyed on the Indexer, not on the store: the executor is a
	// seam the watcher installs but does not own (a standalone Watcher runs
	// Indexer.incrementalPointWatcherPath, the daemon's MultiWatcher
	// substitutes MultiIndexer.incrementalPointRepoRaw), and both arms run the
	// bounded pass on THIS Indexer. A store-wide mutation receipt would observe
	// the same fact, but it would also charge every concurrent writer on the
	// store for the whole mutation and let a sibling repository's cut land on
	// this mutation's verdict — see affected_by.go.
	//
	// This window is deliberately WIDER than the receipt's own fan-out axis,
	// which is bounded to the parse/evict batch because that is the window a
	// receipt describes (incremental_watcher_batch.go opens its own, nested,
	// batch-scoped observation for it). The two carriers answer different
	// questions and must not be collapsed: the receipt says what the BATCH's
	// bounded passes left stale, this says whether the derived work over the
	// caller's EDIT finished — and the deferred resolver catch-up, which runs
	// outside the receipt boundary on purpose, is part of that edit's derived
	// work. Narrowing this one to the batch would hand a caller a positive
	// "complete" over a catch-up that was cut.
	observation := beginDerivedFanoutObservation(idx)
	defer observation.close()
	stamps.switchAttemptControlAt(patchExecutorControl, markPointPublication(ctx, PublicationPatchExecutionStarted))
	result, err := w.reindexPointPathRaw(idx, path, generation, PublicationStampsFrom(ctx), preparation, publication != nil && !publication.independent, hold)
	stamps.switchAttemptControlAt(patchAttemptFinalize, markPointPublication(ctx, PublicationPatchExecutionFinished))
	observed := observation.close()
	if errors.Is(err, errCatchupYielded) {
		return err // an earlier catch-up used this hold; nothing was applied
	}
	overtaken := result != nil && result.bodyOvertaken
	if result != nil && !overtaken && len(result.FailedFiles) > 0 && (err == nil || errors.Is(err, resolver.ErrReindexWriteRefused)) {
		return fmt.Errorf("watcher: exact-path reindex failed for %s", strings.Join(result.FailedFiles, ", "))
	}
	if err != nil {
		// A failed patch publishes no fan-out verdict. Whatever the bounded
		// pass did before the failure, the mutation the caller asked for did
		// not apply, and a positive "complete" here would certify derived work
		// over bytes the graph never accepted. The completion path enforces the
		// same rule for every later failure arm (completeMutationWaitersGuarded).
		return err
	}
	if fanout != nil {
		*fanout = mergeDerivedFanout(result.fanoutOfCatchup(), observed)
	}
	// A newer generation can be scheduled while the reindex runs — FSEvents
	// reports a single save as several notifications, and the wider the patch
	// window (a loaded machine, a repository lane held by a sibling repo) the
	// likelier one lands right here. The graph mutation above has already
	// landed, so this pass still owes the announcement for it: returning now
	// drops the change from Events(), from History(), and from the
	// symbol-change callback, and the newer generation cannot make up for it
	// because it finds the persisted receipt already matching and correctly
	// patches nothing. Finish the announcement and report the supersession to
	// the caller, which owns waiter attachment.
	superseded := !w.generationCurrent(path, generation)
	if result == nil {
		return errors.New("watcher: exact-path reindex returned no result")
	}
	if len(result.FailedFiles) > 0 && !overtaken {
		return fmt.Errorf("watcher: exact-path reindex failed for %s", strings.Join(result.FailedFiles, ", "))
	}
	// A second absent-file notification reaches a graph with neither source
	// rows nor sidecar ownership. It is an identity duplicate, not a deletion.
	if result.StaleFileCount == 0 && result.DeletedFileCount == 0 {
		if result.catchupParked {
			return errCatchupYielded
		}
		return nil
	}

	var parked *catchupLanding
	if result.catchupParked {
		parked = hold.landing
	}
	ev := w.capturePointFileChange(idx, path, kind, before, result.DerivedInvalidation, start, pending, parked)
	w.publishGraphChange(ev)
	if w.logger != nil {
		if laps, observed := PublicationStampsFrom(ctx).snapshotPatchLog(); observed {
			w.logger.Info("graph patch complete",
				zap.String("file", path),
				zap.String("kind", string(kind)),
				zap.String("delta_class", ev.Classification),
				zap.Int64("ms", ev.DurationMs),
				zap.Int("incident_edges", before.edges.incident),
				zap.Inline(patchWriteLog{split: idx.writeCounterMark().Since(writes), derived: result.derivedWAL}),
				zap.Inline(laps))
		} else {
			// Keep the ordinary native log path free of new timing snapshots,
			// field slices or lazy encoders. Only a bound attempt opts in.
			w.logger.Info("graph patch complete",
				zap.String("file", path),
				zap.String("kind", string(kind)),
				zap.String("delta_class", ev.Classification),
				zap.Int64("ms", ev.DurationMs),
				zap.Int("incident_edges", before.edges.incident),
				zap.Inline(patchWriteLog{split: idx.writeCounterMark().Since(writes), derived: result.derivedWAL}))
		}
	}
	if superseded || result.catchupParked || overtaken {
		// Every core write of the patch landed before the newer generation
		// overtook it: its files' core-write windows close, as a completed
		// body's do, though nothing accepts this receipt.
		if journal := idx.contractCoreInputs; journal != nil {
			journal.settle()
			journal.written()
		}
		if overtaken {
			// The newer edit's own read covers this ticket.
			w.armCatchupDrain()
			return errMutationSuperseded
		}
		if result.catchupParked {
			if publication != nil {
				publication.publishedChange = result.pointPublicationCommitted
			}
			return errCatchupYielded
		}
		return errPatchLandedSuperseded
	}
	if publication != nil {
		publication.publishedChange = result.pointPublicationCommitted
	}
	if observe != nil && w.relations.active.Load() && !result.FullRetrack && !result.ResolutionWriteRefused &&
		result.resolutionErr == nil && len(result.Errors) == 0 && result.QuarantinedFiles == 0 {
		content := outputSourceContentFor(idx.rootPath, []string{before.callbackPath}, result, nil)
		content.relationJournal = &w.relations
		observe(content)
	}
	return nil
}

type pointFileBefore struct {
	graphKey, callbackPath string
	fingerprint            fileDeltaFingerprints
	symbols                []*graph.Node
	nodes                  int
	edges                  pointFileEdges
}

func capturePointFileBefore(idx *Indexer, path string, kind ChangeKind) pointFileBefore {
	graphKey := idx.prefixPath(idx.relKey(path))
	nodes := idx.graph.GetFileNodes(graphKey)
	// Metadata commits can mutate graph-owned nodes in place.
	return pointFileBefore{
		graphKey:     graphKey,
		callbackPath: idx.RelKey(path),
		fingerprint:  storedExtractionGraphFingerprints(nodes),
		symbols:      cloneSymbolChangeNodes(callbackSymbols(nodes)),
		nodes:        len(nodes),
		edges:        countPointFileEdges(idx.graph, nodes, kind == ChangeModified),
	}
}

func (w *Watcher) capturePointFileChange(idx *Indexer, path string, kind ChangeKind, before pointFileBefore, plan DerivedInvalidationPlan, start time.Time, pending *symbolChangeNotification, parked *catchupLanding) GraphChangeEvent {
	freshNodes := idx.graph.GetFileNodes(before.graphKey)
	freshFingerprint := storedExtractionGraphFingerprints(freshNodes)
	classification := pointMutationClassification(kind, plan, before.fingerprint, freshFingerprint)
	structuralModify := kind == ChangeModified && (classification == "structural" || classification == "artifact_only")
	var freshEdges pointFileEdges
	if kind == ChangeCreated || structuralModify {
		freshEdges = countPointFileEdges(idx.graph, freshNodes, structuralModify)
	}

	ev := GraphChangeEvent{
		FilePath: path,
		// The per-repo Indexer's prefix IS the key this watcher is
		// registered under in MultiWatcher, so stamping it here is what
		// makes a merged history row attributable to its repository.
		RepoPrefix:     idx.RepoPrefix(),
		Kind:           kind,
		Classification: classification,
		Timestamp:      time.Now(),
		DurationMs:     time.Since(start).Milliseconds(),
	}
	switch kind {
	case ChangeCreated:
		ev.NodesAdded = len(freshNodes)
		ev.EdgesAdded = freshEdges.incident
		w.captureSymbolChange(pending, before.callbackPath, nil, callbackSymbols(freshNodes))
	case ChangeModified:
		if structuralModify {
			ev.NodesRemoved = before.nodes
			ev.NodesAdded = len(freshNodes)
			if freshEdges.incident >= before.edges.incident {
				ev.EdgesAdded = freshEdges.incident - before.edges.incident
			} else {
				ev.EdgesRemoved = before.edges.incident - freshEdges.incident
			}
			guard := func(nodes []*graph.Node, edges pointFileEdges) {
				incomingBefore, incomingAfter := incomingRegressionForSurvivors(before.edges.incoming, edges.incoming, nodes)
				w.guardResolvedEdgeRegression(
					path,
					before.nodes,
					len(nodes),
					before.edges.resolvedOutgoing,
					edges.resolvedOutgoing,
					incomingBefore,
					incomingAfter,
				)
			}
			if parked == nil {
				guard(freshNodes, freshEdges)
			} else {
				// Nothing resolved the fresh edges yet.
				parked.guard = func() {
					nodes := idx.graph.GetFileNodes(before.graphKey)
					guard(nodes, countPointFileEdges(idx.graph, nodes, true))
				}
			}
		}
		if classification == "inert" {
			w.captureSymbolChange(pending, before.callbackPath, before.symbols, before.symbols)
		} else {
			w.captureSymbolChange(pending, before.callbackPath, before.symbols, callbackSymbols(freshNodes))
		}
	case ChangeDeleted, ChangeRenamed:
		ev.NodesRemoved = before.nodes
		ev.EdgesRemoved = before.edges.incident
		w.captureSymbolChange(pending, before.callbackPath, before.symbols, nil)
	}
	return ev
}

func (w *Watcher) publishGraphChange(ev GraphChangeEvent) {
	w.historyMu.Lock()
	w.history = append(w.history, ev)
	if len(w.history) > maxHistory {
		w.history = w.history[len(w.history)-maxHistory:]
	}
	w.historyMu.Unlock()
	select {
	case w.events <- ev:
	default:
	}
}

type pointFileEdges struct {
	incident         int
	resolvedOutgoing int
	incoming         map[string]int
}

// Event counts and the regression guard share the same two batched reads.
// Count intra-file edges once in the incident total, but include them in the
// incoming reference count for surviving definitions.
func countPointFileEdges(reader graph.Reader, nodes []*graph.Node, resolutions bool) pointFileEdges {
	var counts pointFileEdges
	if len(nodes) == 0 {
		return counts
	}
	ids := make([]string, 0, len(nodes))
	inFile := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
		inFile[n.ID] = resolutions && graph.IsReferenceableSymbol(n.Kind)
	}
	for _, edges := range reader.GetOutEdgesByNodeIDs(ids) {
		counts.incident += len(edges)
		if resolutions {
			for _, edge := range edges {
				if edge != nil && !graph.IsUnresolvedTarget(edge.To) {
					counts.resolvedOutgoing++
				}
			}
		}
	}
	for id, edges := range reader.GetInEdgesByNodeIDs(ids) {
		countReferences := inFile[id]
		incoming := 0
		for _, edge := range edges {
			if _, present := inFile[edge.From]; !present {
				counts.incident++
			}
			if countReferences && graph.IsResolvableRefEdge(edge.Kind) {
				incoming++
			}
		}
		if incoming > 0 {
			if counts.incoming == nil {
				counts.incoming = make(map[string]int)
			}
			counts.incoming[id] = incoming
		}
	}
	return counts
}

// resolvedEdgeRegressionFloor is the minimum pre-patch resolved-edge count
// below which the shape-degradation guard stays quiet — a 1→0 or 3→1 file is
// noise, not a resolution collapse worth self-healing.
const resolvedEdgeRegressionFloor = 4

// guardResolvedEdgeRegression fires when a modify patch lost most of its
// resolved edges on either side of the graph: the file's own out-edges dropped
// while it kept its symbols, OR a surviving definition lost most of the callers
// bound into it. Both are transient resolution failures (a dependency mid-write,
// an LSP provider not yet warm, an external revert re-parsing a definition
// file), not real deletions. It logs loudly, bumps the process-global
// regression counter, and enqueues the file for a forced scoped re-resolve so
// the graph self-heals instead of persisting the degraded shape.
func (w *Watcher) guardResolvedEdgeRegression(path string, nodesBefore, nodesAfter, resolvedBefore, resolvedAfter, incomingBefore, incomingAfter int) {
	// Out-edge regression: this file's own references lost their resolutions
	// while it kept (or grew) its symbols. Gated on nodesAfter >= nodesBefore —
	// a symbol removal legitimately drops out-edges.
	outRegressed := resolvedBefore >= resolvedEdgeRegressionFloor &&
		nodesAfter >= nodesBefore &&
		resolvedAfter*2 < resolvedBefore
	// Incoming-edge regression: a definition that SURVIVED the re-parse lost
	// most of the callers bound INTO it. The caller restricts the counts to
	// surviving definitions, so a genuinely deleted symbol's lost callers do
	// not read as a loss — which is why this arm is deliberately NOT gated on
	// nodesAfter >= nodesBefore. An external revert removes the appended probe
	// symbol (node count drops) yet the definition it leaves behind must keep
	// its incoming resolved edges; their loss is a resolution failure, not a
	// deletion, and without this arm the revert never self-heals the way the
	// symmetric add does.
	inRegressed := incomingBefore >= resolvedEdgeRegressionFloor &&
		incomingAfter*2 < incomingBefore
	if !outRegressed && !inRegressed {
		return
	}
	RecordResolutionRegression()
	if w.logger != nil {
		w.logger.Warn("watcher: resolved-edge regression — file kept its symbols but lost most resolved edges; enqueuing forced scoped re-resolve",
			zap.String("file", path),
			zap.Int("nodes_before", nodesBefore),
			zap.Int("nodes_after", nodesAfter),
			zap.Int("resolved_edges_before", resolvedBefore),
			zap.Int("resolved_edges_after", resolvedAfter),
			zap.Int("incoming_resolved_before", incomingBefore),
			zap.Int("incoming_resolved_after", incomingAfter))
	}
	w.enqueueReresolve(path)
}

// incomingRegressionForSurvivors sums the incoming resolved-edge counts, before
// and after the re-parse, over only the definitions that SURVIVED it (present
// in both snapshots by node ID). Restricting to survivors keeps a genuinely
// deleted symbol's lost callers from reading as a regression, so the guard's
// incoming arm fires only when a symbol that is still defined lost the callers
// bound into it.
func incomingRegressionForSurvivors(before, after map[string]int, survivors []*graph.Node) (sumBefore, sumAfter int) {
	if len(before) == 0 {
		return 0, 0
	}
	for _, n := range survivors {
		if n == nil {
			continue
		}
		b, ok := before[n.ID]
		if !ok {
			continue
		}
		sumBefore += b
		sumAfter += after[n.ID]
	}
	return sumBefore, sumAfter
}

// enqueueReresolve batches shape-degraded files for a forced scoped re-resolve.
// Copies enqueueDirScan's coalescing drainer so a save-storm of degraded files
// runs at most one drainer goroutine and only ever O(file) scoped re-resolves
// (never a whole-graph pass). reresolveFn is a test seam.
func (w *Watcher) enqueueReresolve(path string) {
	if !w.beginReconcileWork() {
		return
	}
	if w.pendingReresolve == nil {
		w.pendingReresolve = make(map[string]struct{})
	}
	w.pendingReresolve[path] = struct{}{}
	if w.reresolveActive {
		w.reconcileMu.Unlock()
		w.asyncWork.Done()
		return
	}
	w.reresolveActive = true
	w.reconcileMu.Unlock()

	go func() {
		defer w.asyncWork.Done()
		for {
			w.reconcileMu.Lock()
			files := w.pendingReresolve
			w.pendingReresolve = nil
			if len(files) == 0 {
				w.reresolveActive = false
				w.reconcileMu.Unlock()
				return
			}
			fn := w.reresolveFn
			w.reconcileMu.Unlock()
			func() {
				defer w.guardWatcherPanic("reresolve")
				if fn != nil {
					fn(files)
					return
				}
				paths := make([]string, 0, len(files))
				for path := range files {
					paths = append(paths, path)
				}
				sort.Strings(paths)
				// Admit on the watcher's stable lane, then resolve the current
				// registered Indexer. IndexRepo replacement cannot interleave
				// between that lookup and the scoped re-resolve loop.
				err := w.indexer.coordinateRepositoryMutation(context.Background(), OutputEntryWatcherEnqueueReresolve, func() error {
					idx := w.currentMutationIndexer()
					if idx == nil {
						return errWatcherIndexerMissing
					}
					for _, path := range paths {
						if err := idx.reresolveFileScopedRaw(path); err != nil && w.logger != nil {
							w.logger.Warn("watcher: forced scoped re-resolve failed",
								zap.String("file", path), zap.Error(err))
						}
					}
					return nil
				})
				if err != nil && w.logger != nil {
					w.logger.Warn("watcher: forced scoped re-resolve admission failed", zap.Error(err))
				}
			}()
		}
	}()
}

func callbackSymbols(nodes []*graph.Node) []*graph.Node {
	symbols := make([]*graph.Node, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.Kind == graph.KindFile || node.Kind == graph.KindImport {
			continue
		}
		symbols = append(symbols, node)
	}
	return symbols
}

// snapshotSymbols returns a deep copy of the symbols for a file, preserving
// their signatures in Meta so they can be compared after re-indexing.
func (w *Watcher) snapshotSymbols(graphKey string) []*graph.Node {
	idx := w.currentMutationIndexer()
	if idx == nil {
		return nil
	}
	nodes := idx.graph.GetFileNodes(graphKey)
	snapshot := make([]*graph.Node, 0, len(nodes))
	for _, n := range nodes {
		// Skip file and import nodes — we only track code symbols.
		if n.Kind == graph.KindFile || n.Kind == graph.KindImport {
			continue
		}
		cp := &graph.Node{
			ID:       n.ID,
			Kind:     n.Kind,
			Name:     n.Name,
			QualName: n.QualName,
			FilePath: n.FilePath,
		}
		if sig, ok := n.Meta["signature"]; ok {
			cp.Meta = map[string]any{"signature": sig}
		}
		snapshot = append(snapshot, cp)
	}
	return snapshot
}

// eventPath returns the path of a backend event with its root spelled as
// Gortex registered it, and the part below in Unicode NFC, the form of every
// graph key.
func (w *Watcher) eventPath(path string) string {
	if roots := w.watchRoots.Load(); roots != nil {
		for _, root := range *roots {
			if rest, ok := root.below(path); ok {
				return root.join(pathkey.Normalize(rest))
			}
		}
	}
	return normalizeEventPath(path, w.indexer.rootPath)
}

// normalizeEventPath aligns an event path emitted by the OS-level
// backend with the form the indexer stored when it walked the tree.
//
// Two macOS-specific corrections are applied:
//
//   - /private/ symlink resolution: FSEvents reports paths under
//     /private/var/... and /private/tmp/... even when the watcher was
//     registered with /var/... or /tmp/... — those are real
//     /private/-rooted symlinks. The indexer keyed its symbols by the
//     user-facing form, so without this we'd fail to find any symbols
//     to evict on modify or delete.
//
//   - Unicode NFC folding: APFS / HFS+ hand back filenames in
//     decomposed NFD form, so a watcher event for a non-ASCII-named
//     file carries different bytes than the same file does in `git
//     diff` output or on a Linux checkout. Folding the path to NFC
//     here means every consumer downstream — the exclude matcher, the
//     storm batch, the per-file debounce map — sees one stable form.
//     IndexFile / EvictFile fold again at their own boundary, so this
//     is belt-and-braces, but it also keeps the debounce/batch maps
//     (keyed on this path directly) free of accidental NFD/NFC
//     duplicates for the same file.
func normalizeEventPath(path, rootPath string) string {
	path = pathkey.Normalize(path)
	if runtime.GOOS != "darwin" {
		return path
	}
	if !strings.HasPrefix(path, "/private/") {
		return path
	}
	// Without a rootPath we have no way to know which form (the
	// /private/-prefixed canonical or the symlink form) the rest of
	// the daemon expects, so leave it alone.
	if rootPath == "" || strings.HasPrefix(rootPath, "/private/") {
		return path
	}
	stripped := path[len("/private"):]
	if !strings.HasPrefix(stripped, rootPath) {
		// Different prefix entirely — leave the canonical form alone.
		return path
	}
	return stripped
}

// pickKind reduces the aggregated event-type set from fswatcher to a
// single ChangeKind. Priority: Remove > Rename > Modify > Create.
// Modify outranks Create because FSEvents flags are cumulative — a
// write to an existing file fires with both Create and Modify set,
// and treating that as "created" loses the old-symbols snapshot the
// modify path produces. An event with only types we don't act on
// (e.g. chmod alone) returns "".
func pickKind(types []fswatcher.EventType) ChangeKind {
	var hasCreate, hasModify, hasRemove, hasRename bool
	for _, t := range types {
		switch t {
		case fswatcher.EventCreate:
			hasCreate = true
		case fswatcher.EventMod:
			hasModify = true
		case fswatcher.EventRemove:
			hasRemove = true
		case fswatcher.EventRename:
			hasRename = true
		}
	}
	switch {
	case hasRemove:
		return ChangeDeleted
	case hasRename:
		return ChangeRenamed
	case hasModify:
		return ChangeModified
	case hasCreate:
		return ChangeCreated
	}
	return ""
}

// isExcluded reports whether path is excluded by the effective pattern list.
//
// It is also where the watcher enforces symlink confinement. The live path
// does not route through Indexer.shouldExclude, so without this a link that
// escapes the repo would be kept out of a cold index yet walk straight back
// in the moment it were created or touched while the daemon was watching —
// the fix would hold on startup and silently regress on the next edit.
// Every admission site (startup replay, native events, direct daemon
// mutations) funnels through here, so one check covers them all.
func (w *Watcher) isExcluded(path string) bool {
	// One Lstat serves both the folder check and the link check. The cheap
	// rules run first; only a path they admit pays for confinement, which
	// resolves the whole path, not only a linked final component: a
	// directory above it may have been replaced by a link out of the
	// repository after the walk that admitted it.
	info, err := os.Lstat(path)
	return w.isExcludedWithInfo(path, info, err)
}

func (w *Watcher) isExcludedWithInfo(path string, info os.FileInfo, err error) bool {
	root := w.indexer.rootPath
	if w.isExcludedByRules(path, info, err) {
		return true
	}
	return err == nil && root != "" && pathguard.RealPathEscapes(path, root)
}

// isExcludedByRules is isExcluded without the confinement check, for a
// caller that has already established the path does not escape. info and
// err are path's Lstat result.
func (w *Watcher) isExcludedByRules(path string, info os.FileInfo, err error) bool {
	root := w.indexer.rootPath
	m := w.currentExcludeMatcher()
	if root == "" {
		return m.MatchRel(filepath.Base(path))
	}
	// The watcher shares the registered indexer's per-folder matcher: one
	// read and one cache per ignore file, and the same content-source
	// condition.
	perFolder := w.perFolderIgnores()
	if err == nil && info.IsDir() {
		// A worktree of this repository nested under the root is another
		// checkout's tree: the walks skip it, so the watcher does not
		// subscribe to it either.
		return shouldPruneDir(path, root, m, perFolder) || w.indexer.inFamilyCheckout(path, root, true)
	}
	return shouldExcludeRules(path, root, false, m, perFolder)
}

// perFolderIgnores returns the per-folder ignore matcher of the registered
// Indexer. Every Indexer caches its own ignore rules and a MultiWatcher
// outlives IndexRepo replacement, so the watcher checks and forgets the cache
// the current Indexer's walks read, its folder rescans among them: forgetting
// the retired construction-time Indexer's cache would leave them on stale
// rules. A repository no longer registered falls back to the
// construction-time Indexer. Nil means per-folder rules do not apply.
func (w *Watcher) perFolderIgnores() *excludes.Hierarchical {
	idx := w.currentMutationIndexer()
	if idx == nil {
		idx = w.indexer
	}
	root := idx.rootPath
	if root == "" {
		root = w.indexer.rootPath
	}
	return idx.perFolderIgnores(root)
}

// excludePolicyReuse is how long the backend filter reuses one check of the
// exclude policy. A check stats every ignore file of the chain, which costs
// more than matching the path.
const excludePolicyReuse = 50 * time.Millisecond

// recentExcludeMatcher is currentExcludeMatcher for the backend filter, which
// runs on every raw event, those below ignored trees too. The first event
// checks the policy, and the events of the next excludePolicyReuse reuse the
// result.
//
// A policy change in that window cannot hide a file for good: every reuse is
// followed by the scheduled check, without waiting for another event. It
// finds the change and starts the full reconcile, which reads the tree after
// the change.
func (w *Watcher) recentExcludeMatcher() *excludes.Matcher {
	if w.currentExcludePatterns == nil {
		return w.excludes
	}
	w.excludePolicyMu.Lock()
	if w.excludePolicyReused {
		m := w.excludePolicyMatcher
		w.excludePolicyMu.Unlock()
		return m
	}
	w.excludePolicyMu.Unlock()

	m := w.currentExcludeMatcher()
	w.excludePolicyMu.Lock()
	schedule := !w.excludePolicyReused
	w.excludePolicyReused = true
	w.excludePolicyMu.Unlock()
	if schedule {
		w.mu.Lock()
		if !w.stopping {
			w.asyncWork.Add(1)
			w.excludePolicyCheck = time.AfterFunc(excludePolicyReuse, w.recheckExcludePolicy)
		}
		w.mu.Unlock()
	}
	return m
}

// recheckExcludePolicy ends a reuse window. It ends the window before the
// check, so an event that reused the old result is always checked after.
func (w *Watcher) recheckExcludePolicy() {
	defer w.asyncWork.Done()
	w.excludePolicyMu.Lock()
	w.excludePolicyReused = false
	w.excludePolicyMu.Unlock()
	w.currentExcludeMatcher()
}

// currentExcludeMatcher refreshes only when ConfigManager's immutable merged
// snapshot changes. The cached chain lookup also observes ancestor ignore files
// outside the watched root, which cannot be invalidated by local events alone.
func (w *Watcher) currentExcludeMatcher() *excludes.Matcher {
	if w.currentExcludePatterns == nil {
		return w.excludes
	}
	w.excludePolicyMu.Lock()
	patterns := w.currentExcludePatterns()
	includes := w.currentIncludePatterns()
	changed := !sameImmutableExcludeSnapshot(w.excludePolicyPatterns, patterns) || !sameImmutableExcludeSnapshot(w.excludePolicyIncludes, includes)
	if changed {
		w.excludePolicyPatterns = patterns
		w.excludePolicyIncludes = includes
		w.excludePolicyMatcher = excludes.NewWithIncludes(effectiveExcludePatterns(patterns), includes)
	}
	m := w.excludePolicyMatcher
	w.excludePolicyMu.Unlock()
	if changed {
		// A policy change affects existing payload too. Reuse the bounded,
		// coalesced full reconcile to withdraw newly ignored files and discover
		// newly unignored source even when those files receive no own event.
		w.triggerFullTreeReconcile("exclude-policy-changed", true)
	}
	return m
}

// forgetDirIgnores keeps the per-folder ignore cache current as the
// watcher sees ignore files and folders change. An edited, created or
// deleted ignore file drops its folder's cached rules and rescans the
// folder, so files the change re-includes are indexed. A removed or
// renamed folder drops its entry and those beneath it, so a tree moved
// into its place gets its own rules and short-lived build folders do not
// pile up.
func (w *Watcher) forgetDirIgnores(path string, types []fswatcher.EventType) {
	perFolder := w.perFolderIgnores()
	if perFolder == nil {
		return
	}
	if slices.Contains(dirIgnoreFiles, filepath.Base(path)) {
		dir := filepath.Dir(path)
		perFolder.Forget(dir)
		// A folder the rules prune is not rescanned: its files stay out.
		if !w.isExcluded(dir) {
			w.enqueueDirScan(dir)
		}
		return
	}
	if hasEventType(types, fswatcher.EventRemove) || hasEventType(types, fswatcher.EventRename) {
		perFolder.Forget(path)
	}
}
