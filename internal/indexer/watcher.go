package indexer

import (
	"context"
	"errors"
	"fmt"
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

	"github.com/zzet/gortex/internal/thirdparty/fswatcher"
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
	parkedToolPoint    bool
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
	// degradedNoFsnotify is set when Start detected a slow mount (a WSL2
	// 9p/drvfs Windows drive, an SMB share) and skipped the native fsnotify
	// backend, relying on the adaptive poller + git hooks instead.
	degradedNoFsnotify bool
	excludes           *excludes.Matcher
	// currentExcludePatterns is installed by MultiWatcher for its configured
	// repository. ConfigManager returns immutable, shared policy snapshots.
	currentExcludePatterns     func() []string
	currentIncludePatterns     func() []string
	excludePolicyIncludes      []string
	excludePolicyMu            sync.Mutex
	excludePolicyPatterns      []string
	excludePolicyMatcher       *excludes.Matcher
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
	pointDrainOwners       int                 // watcher callbacks that can hand off the ready points, guarded by mu
	drainingToolPoints     bool                // one callback owns the ready point drain, guarded by mu
	readyToolPoints        readyToolPointQueue // newest ready generation per path, guarded by mu
	pointPatchWorkNS       atomic.Int64        // smoothed in-lane work per path
	failedToolPointBefore  map[string]pointChangeBefore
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

	// probeWaiters maps a probe-file path (created during Start to confirm
	// the inotify watch is active) to a chan that handleEvent closes when
	// the probe's event arrives. Empty after Start returns.
	probeWaiters sync.Map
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
	// newBackend and backendReadyTimeout let tests drive Start's readiness
	// wait with a backend that never signals ready. nil / zero in
	// production, meaning fswatcher.New and backendReadyTimeoutDefault.
	newBackend          func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error)
	backendReadyTimeout time.Duration

	// Storm-mode state. Guarded by stormMu so the hot per-file
	// debounce path (mu) doesn't contend with rate-tracking.
	stormMu                     sync.Mutex
	eventTimes                  []time.Time           // sliding window of recent event timestamps
	stormBatch                  map[string]ChangeKind // dirty set during an event storm
	stormGenerations            map[string]uint64     // newest debounced generation adopted per path
	stormTimerObservation       *mutationSetTimerObservation
	stormPublicationObserved    bool
	stormTimer                  *time.Timer // fires after the quiet period
	stormActive                 bool        // true while waiting to drain
	stormExplicit               bool        // admitted complete explicit frontier requires forced reads
	stormStopped                bool        // Stop has closed storm admission
	sharedOwnerLegacyFinalizing func(time.Time)
	sharedOwnerBeforeProjection func(time.Time)
	stormSharedInvocation       *sharedSetInvocation
	stormRetryAttempt           int                 // retry ordinal for the published storm timer
	stormWork                   sync.WaitGroup      // scheduled/running timer callbacks
	stormDrained                func(int)           // test hook: batch drained; batch size arg
	stormBeforeLock             func()              // test hook: immediately before repository-lane admission
	batchReindex                watcherBatchReindex // one bounded batch; MultiWatcher installs shared catch-up
	discoverReindex             watcherBatchReindex // additive directory discovery with the same complete tail
	// pointReindexRaw runs the complete exact-path pipeline after the watcher
	// already owns the repository lane. MultiWatcher installs its raw tail here.
	pointReindexRaw func(string, *PublicationStamps) (*IndexResult, error)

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
	// may have lost a create/modify with no path to re-index. macOS
	// FSEvents self-heals (it re-scans on UserDropped/KernelDropped),
	// but Linux inotify does not — without this the lost event waits on
	// the up-to-1h janitor. reconcileFn is a test seam: nil in
	// production (the real full-tree coordinator runs).
	reconcileMu         sync.Mutex
	reconcilePending    bool
	reconcileGeneration uint64
	reconcileFn         func()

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

// defaultStartupBarrierTimeout bounds the Darwin startup marker barrier.
const defaultStartupBarrierTimeout = 5 * time.Second

// startupBarrierTimeout returns the Darwin startup-barrier budget.
// GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT overrides it with any Go duration
// ("15s", "500ms") for installs whose FSEvents delivery is slower than the
// default allows — a very large tree, a busy machine, or a network volume.
// An unparseable or non-positive value keeps the default.
func startupBarrierTimeout() time.Duration {
	raw := os.Getenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT")
	if raw == "" {
		return defaultStartupBarrierTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return defaultStartupBarrierTimeout
	}
	return d
}

// probeMarker is the substring embedded in handshake-probe filenames
// (see confirmWatchActive) and used by handleEvent to absorb their
// create/remove events without touching the indexer.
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

	return &Watcher{
		indexer:           idx,
		config:            cfg,
		excludes:          excludes.NewWithIncludes(patterns, cfg.Include),
		events:            make(chan GraphChangeEvent, 64),
		pending:           make(map[string]*time.Timer),
		pendingGeneration: make(map[string]uint64),
		stormBatch:        make(map[string]ChangeKind),
		stormGenerations:  make(map[string]uint64),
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

// Start begins watching the given paths recursively. The backend is
// fswatcher, which uses FSEvents on macOS (one stream per root,
// constant FD cost) and inotify on Linux (one watch per directory in
// the tree). On the inotify path the per-user `max_user_watches` cap
// applies; bump that sysctl if a multi-repo install grows beyond it.
func (w *Watcher) Start(paths []string) (retErr error) {
	loopLaunched := false
	defer func() {
		if retErr == nil || loopLaunched {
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

	// WSL2 / slow-mount degradation: on a 9p/drvfs mount (a Windows drive
	// under WSL2, an SMB share) or an NFS mount, native fsnotify delivers
	// events late or not at all, and confirmWatchActive would hang ~5s per
	// path before timing out. Skip the fsnotify backend entirely and rely
	// on the adaptive poller + git hooks, which are mount-agnostic. The
	// downstream code already tolerates a nil fsw. GORTEX_FORCE_FSNOTIFY=1
	// overrides.
	probe := paths[0]
	if abs, err := filepath.Abs(probe); err == nil {
		probe = abs
	}
	if slowWatchMount(probe) {
		w.degradedNoFsnotify = true
		w.logger.Warn("watcher: slow mount detected — disabling native fsnotify, using adaptive poller fallback",
			zap.String("path", probe))
		w.poller = newPoller(w, w.indexer, w.logger)
		w.poller.Start()
		return nil
	}
	ready := make(chan struct{})
	// Own the events/dropped channels so the library never closes them on
	// teardown. fswatcher's shutdown closes its events channel while its
	// EventAggregator goroutine may still be flushing a final event into
	// it — a "send on closed channel" panic under -race on the Linux
	// inotify path (the aggregator's close() does not join its run loop).
	// When we supply the channels, ownsEventsChannel is false and the
	// library skips the close; the aggregator's send is already
	// non-blocking, so a late flush lands harmlessly in our buffer (or
	// the dropped channel) and our loop still exits on its own stop
	// signal, not on the channel closing. Buffer sizes match the
	// library's defaults so coalescing behaviour is unchanged.
	droppedSize := max(fswatcher.DefaultBufferSize/fswatcher.MaxDroppedBufferRatio, fswatcher.MinDroppedBuffer)
	fswEvents := make(chan fswatcher.WatchEvent, fswatcher.DefaultBufferSize)
	fswDropped := make(chan fswatcher.WatchEvent, droppedSize)
	opts := []fswatcher.WatcherOpt{
		// Disable fswatcher's internal debouncer. Its mergeEvents path
		// mutates the Types backing array of an already-delivered event
		// when a follow-up event for the same path arrives, racing with
		// our consumer's read. Our per-file debounce + storm-mode logic
		// is the authoritative coalescer anyway.
		fswatcher.WithCooldown(0),
		// Drop the library's own logging chatter; we surface what we
		// care about through our own logger.
		fswatcher.WithSeverity(fswatcher.SeverityError),
		// Block Start until the OS-level streams are actually live.
		// Without this the first events after Start race against
		// stream registration and silently disappear.
		fswatcher.WithReadyChannel(ready),
		// We own the channels (see above) — eliminates the teardown
		// send-on-closed-channel race.
		fswatcher.WithCustomChannels(fswEvents, fswDropped),
	}
	absPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		absPath, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		absPaths = append(absPaths, absPath)
		// Hand the backend our exclude matcher so events under ignored
		// trees — .git, node_modules, vendor, target — are dropped at the
		// source instead of crossing the event channel, the aggregator and
		// the storm counter only for handleEvent to discard them. An npm
		// install or a branch checkout is mostly this traffic.
		//
		// This does not reduce the inotify watch count on Linux: the
		// backend's recursive walk adds a watch per subdirectory without
		// consulting the filter (fswatcher watcher_linux_inotify.go), and
		// the filter is applied only on the event path. Cutting the watch
		// count needs a change upstream.
		opts = append(opts, fswatcher.WithPath(backendWatchPath(absPath),
			fswatcher.WithPathFilter(&watcherExcludeFilter{w: w})))
	}
	newBackend := fswatcher.New
	if w.newBackend != nil {
		newBackend = w.newBackend
	}
	fsw, err := newBackend(opts...)
	if err != nil {
		return err
	}
	w.fsw = fsw
	readyTimeout := backendReadyTimeoutDefault
	if w.backendReadyTimeout > 0 {
		readyTimeout = w.backendReadyTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	w.fsCancel = cancel
	watchErr := make(chan error, 1)
	// Watch may return while Start is deciding how to finish startup.
	// Only an accepted native backend can report a runtime failure.
	startupAccepted := make(chan bool, 1)
	nativeAccepted := false
	defer func() { startupAccepted <- nativeAccepted }()
	go func() {
		err := fsw.Watch(ctx)
		watchErr <- err
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		if accepted := <-startupAccepted; !accepted {
			return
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
	select {
	case <-ready:
	case err := <-watchErr:
		cancel()
		// Watch / FD exhaustion is not a hard failure: keep Start succeeding,
		// log a one-time operator warning, and fall back to the adaptive
		// poller so the graph still catches git-HEAD + mtime changes. Failing
		// here would leave a busy machine with no daemon at all.
		if isInotifyExhausted(err) || isFDExhausted(err) {
			w.noteWatchDegraded(err)
			w.startPollerWithoutFsnotify()
			return nil
		}
		return err
	case <-time.After(readyTimeout):
		// A backend that cannot become ready is one whose events we cannot
		// rely on — typically a network or virtualised mount slowWatchMount
		// does not recognise. Failing Start here would leave the repo with
		// no fsnotify and no poller; degrade to the poller like the
		// exhaustion arm instead.
		w.markDegraded(
			"the native file watcher did not become ready within "+readyTimeout.String()+" — live edits reach the graph only through the adaptive poller",
			"watcher: backend did not become ready in time — falling back to the adaptive poller",
		)
		cancel()
		w.startPollerWithoutFsnotify()
		return nil
	}
	// FSEvents reports its stream as "started" before its startup replay has
	// drained. Synthetic exists events and genuine writes are indistinguishable,
	// so collect (never discard) the quiet-window prefix, then merge it with the
	// ordered marker tail. Persisted file receipts remove unchanged replay paths
	// in one batch query; genuine writes are reconciled before Start returns.
	if runtime.GOOS == "darwin" {
		initialReplay, err := w.drainInitialReplay(150 * time.Millisecond)
		if err == nil {
			err = w.reconcileInitialReplayThroughMarkers(absPaths, startupBarrierTimeout(), initialReplay)
		}
		if err != nil {
			// A barrier that could never be established — an unwritable root —
			// is a setup fault the operator must see, so it stays fail-closed.
			// A barrier that was published but not observed is a liveness
			// fault, and tearing the watcher down for it is what turns this
			// into silent staleness: the repo ends up with no live watching,
			// no poller and no degraded reason, while the daemon keeps
			// reporting it fresh. Keep the stream and say so instead.
			if !errors.Is(err, errStartupBarrierIncomplete) {
				cancel()
				if w.fsw != nil {
					w.fsw.Close()
				}
				return err
			}
			w.markDegraded(
				"file watcher started without its startup ordering barrier — edits made during daemon startup may be missing until the next reindex (the adaptive poller covers ongoing changes)",
				"watcher: startup marker barrier incomplete — continuing with the adaptive poller rather than leaving the repository unwatched",
				err,
			)
		}
	}
	loopLaunched = true
	go w.loop()
	// On Linux, fswatcher closes its ready channel as soon as the
	// inotify FD is allocated, but it registers initial paths in
	// background goroutines that may not have called inotify_add_watch
	// yet. Events fired before those goroutines run are lost forever.
	// Probe each path with a sentinel file and wait for the resulting
	// event before declaring the watcher ready.
	if runtime.GOOS != "darwin" {
		for _, p := range absPaths {
			if err := w.confirmWatchActive(p, 5*time.Second); err != nil {
				cancel()
				if w.fsw != nil {
					w.fsw.Close()
				}
				close(w.done)
				<-w.stopped
				return err
			}
		}
	}

	// Launch the adaptive-interval poller alongside the fsnotify backend.
	// It is a fallback for the changes fsnotify misses, so it shares the
	// watcher's lifecycle. Enabled is the opt-in only here, where
	// fsnotify is LIVE — there the poller is a belt-and-braces extra for
	// what fsnotify misses, and a repo may decline it. The degraded
	// paths above start it unconditionally: fsnotify is dead there, so
	// declining it means the repo silently goes stale.
	if w.config.Enabled {
		w.poller = newPoller(w, w.indexer, w.logger)
		w.poller.Start()
	}
	nativeAccepted = true
	return nil
}

// backendReadyTimeoutDefault bounds Start's wait for the fsnotify backend to
// report ready before it falls back to the adaptive poller.
const backendReadyTimeoutDefault = 5 * time.Second

// startPollerWithoutFsnotify tears down a backend that failed to come up and
// leaves the adaptive poller as the repo's only update mechanism. Callers
// record the degraded reason first so the mode stays visible to operators.
func (w *Watcher) startPollerWithoutFsnotify() {
	w.degradedNoFsnotify = true
	if w.fsw != nil {
		w.fsw.Close()
		w.fsw = nil
	}
	w.poller = newPoller(w, w.indexer, w.logger)
	w.poller.Start()
}

// confirmWatchActive writes sentinel files under root in a polling loop
// until the corresponding fswatcher event arrives — proving the
// OS-level watch is registered — or the overall timeout fires. The
// retry loop is needed because the first probe may be written before
// fswatcher's async addWatch goroutine has called inotify_add_watch,
// in which case its create event is invisible to inotify entirely.
//
// The sentinel name avoids fswatcher's built-in isSystemFile filter
// (which drops *.tmp / *.bak / *.swp / etc. before they reach our
// handleEvent) and our own excludes matcher.
func (w *Watcher) confirmWatchActive(root string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	const probeStep = 100 * time.Millisecond
	for time.Now().Before(deadline) {
		probe := filepath.Join(root, fmt.Sprintf("%s%d-%d", probeMarker, os.Getpid(), time.Now().UnixNano()))
		ch := make(chan struct{})
		w.probeWaiters.Store(probe, ch)
		if err := os.WriteFile(probe, nil, 0o600); err != nil {
			w.probeWaiters.Delete(probe)
			if w.logger != nil {
				w.logger.Warn("watcher: could not write probe; continuing without confirmation",
					zap.String("root", root), zap.Error(err))
			}
			return nil
		}
		select {
		case <-ch:
			_ = os.Remove(probe)
			return nil
		case <-time.After(probeStep):
			w.probeWaiters.Delete(probe)
			_ = os.Remove(probe)
		}
	}
	return fmt.Errorf("watcher: inotify watch on %s did not activate within %s", root, timeout)
}

// drainInitialReplay reads from the backend's events channel until
// `window` of quiet has elapsed with no further events. macOS FSEvents
// streams emit a burst of synthetic "exists" events at startup; this
// burst is bounded by the per-stream latency (~50 ms). The first call
// blocks at least one window so early events have a chance to arrive.
func (w *Watcher) drainInitialReplay(window time.Duration) (map[string]fswatcher.WatchEvent, error) {
	if w.fsw == nil {
		return nil, nil
	}
	deferred := make(map[string]fswatcher.WatchEvent)
	eventsCh := w.fsw.Events()
	droppedCh := w.fsw.Dropped()
	if w.initialReplayDrainStarted != nil {
		w.initialReplayDrainStarted()
	}
	t := time.NewTimer(window)
	defer t.Stop()
	for {
		select {
		case event, ok := <-eventsCh:
			if !ok {
				return nil, errors.New("watcher: event stream closed during startup replay drain")
			}
			if err := w.mergeInitialReplayEvent(deferred, event); err != nil {
				return nil, err
			}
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

func (w *Watcher) mergeInitialReplayEvent(events map[string]fswatcher.WatchEvent, event fswatcher.WatchEvent) error {
	for _, eventType := range event.Types {
		if eventType == fswatcher.EventOverflow {
			return errors.New("watcher: event stream overflowed during startup replay barrier")
		}
	}
	path := filepath.Clean(normalizeEventPath(event.Path, w.indexer.rootPath))
	if path == "." || isProbeMarkerPath(path) {
		return nil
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
	return nil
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
	if w.fsw == nil || len(roots) == 0 {
		return nil
	}
	markers := make(map[string]struct{}, len(roots))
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
		if info, err := os.Stat(filepath.Join(root, ".git")); err == nil && info.IsDir() {
			// Keep the transient barrier out of git status in normal worktrees.
			// A linked worktree has a .git file, so it falls back to the root
			// but is unlinked immediately after publication below.
			markerDirs = append(markerDirs, filepath.Join(root, ".git"))
		}
		markerDirs = append(markerDirs, root)
		markerBase := fmt.Sprintf("%s%d-%d-%d", probeMarker, os.Getpid(), time.Now().UnixNano(), i)
		var marker string
		var f *os.File
		var markerErr error
		for _, markerDir := range markerDirs {
			marker = filepath.Join(markerDir, markerBase)
			if w.initialReplayMarkerCreating != nil {
				w.initialReplayMarkerCreating(marker)
			}
			f, markerErr = os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if markerErr == nil {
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
		markers[marker] = struct{}{}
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
	eventsCh := w.fsw.Events()
	droppedCh := w.fsw.Dropped()
	observed := 0
	incomplete := func(cause string) error {
		reconcileErr := w.reconcileInitialReplayEvents(deferred)
		err := fmt.Errorf("%w: %s (%s; %d event(s) observed while waiting)",
			errStartupBarrierIncomplete, cause, describeOutstandingMarkers(markers), observed)
		if reconcileErr != nil {
			return fmt.Errorf("%w; reconciling the observed replay also failed: %w", err, reconcileErr)
		}
		return err
	}
	for len(markers) > 0 {
		select {
		case event, ok := <-eventsCh:
			if !ok {
				return incomplete("event stream closed")
			}
			observed++
			path := filepath.Clean(normalizeEventPath(event.Path, w.indexer.rootPath))
			if _, marker := markers[path]; marker {
				delete(markers, path)
				continue
			}
			if isProbeMarkerPath(path) {
				continue
			}
			if err := w.mergeInitialReplayEvent(deferred, event); err != nil {
				return fmt.Errorf("%w: %w", errStartupBarrierIncomplete, err)
			}
		case _, ok := <-droppedCh:
			if !ok {
				droppedCh = nil
				continue
			}
			return incomplete("event dropped")
		case <-timer.C:
			return incomplete(fmt.Sprintf("did not complete within %s", timeout))
		}
	}

	if err := w.reconcileInitialReplayEvents(deferred); err != nil {
		return fmt.Errorf("%w: %w", errStartupBarrierIncomplete, err)
	}
	w.mu.Lock()
	idle := len(w.pending) == 0 && len(w.pendingGeneration) == 0
	w.mu.Unlock()
	if !idle {
		return fmt.Errorf("%w: left queued mutations", errStartupBarrierIncomplete)
	}
	return nil
}

// describeOutstandingMarkers renders the roots whose marker never came back,
// so the operator can tell a stream that delivered nothing at all from one
// that delivered everything except our own probe — the difference between a
// dead FSEvents stream and a filter swallowing the handshake.
func describeOutstandingMarkers(markers map[string]struct{}) string {
	if len(markers) == 0 {
		return "no markers outstanding"
	}
	roots := make([]string, 0, len(markers))
	for marker := range markers {
		roots = append(roots, filepath.Dir(marker))
	}
	sort.Strings(roots)
	return fmt.Sprintf("%d marker(s) unobserved under %s", len(markers), strings.Join(roots, ", "))
}

func (w *Watcher) reconcileInitialReplayEvents(events map[string]fswatcher.WatchEvent) error {
	if len(events) == 0 {
		return nil
	}
	paths := make([]string, 0, len(events))
	for path := range events {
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
		if isGortexAtomicTemp(path) || w.isExcluded(path) {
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
		if kind == ChangeCreated || kind == ChangeModified {
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				if hasEventType(event.Types, fswatcher.EventCreate) {
					dirs[path] = struct{}{}
				}
				continue
			}
		}
		if _, ok := w.indexer.effectiveLanguage(path, nil); !ok && kind != ChangeDeleted && kind != ChangeRenamed {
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
		if _, supported := w.indexer.effectiveLanguage(path, nil); !supported {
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
	// Close global admission first. Every point timer and auxiliary reconcile
	// drainer takes an asyncWork token while holding this same gate, so no Add
	// can race the Wait below. A timer whose Stop succeeds hands its token back
	// here; a callback that is already runnable retains ownership until return.
	w.mu.Lock()
	w.stopping = true
	for _, timer := range w.pending {
		if timer.Stop() {
			w.asyncWork.Done()
		}
	}
	w.pending = make(map[string]*time.Timer)
	w.pendingGeneration = make(map[string]uint64)
	w.readyToolPoints = readyToolPointQueue{}
	w.failedToolPointBefore = nil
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
	w.stopStormTimerLocked()
	w.stormBatch = make(map[string]ChangeKind)
	w.stormGenerations = make(map[string]uint64)
	w.eventTimes = nil
	w.stormActive = false
	w.stormRetryAttempt = 0
	w.stormMu.Unlock()

	close(w.done)
	// Stop the adaptive poller so a poll cycle in flight can't dispatch a
	// point patch into a half-torn-down watcher.
	if w.poller != nil {
		w.poller.Stop()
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
	if w.fsCancel != nil {
		w.fsCancel()
	}
	if w.fsw != nil {
		w.fsw.Close()
	}
	// In slow-mount degraded mode the fsnotify loop never ran, so its
	// stopped channel is never closed — don't block on it.
	if !w.degradedNoFsnotify {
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

func (w *Watcher) loop() {
	defer w.signalStopped()
	if w.fsw == nil {
		// Test path: handleEvent is being driven directly without
		// having called Start. Block until Stop closes w.done.
		<-w.done
		return
	}
	eventsCh := w.fsw.Events()
	droppedCh := w.fsw.Dropped()
	for {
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
// observes it after the current walk and runs one follow-up. Best-effort and
// logged — the event loop is never blocked.
func (w *Watcher) triggerOverflowReconcile(reason string) {
	if !w.beginReconcileWork() {
		return
	}
	w.reconcileGeneration++
	if w.reconcilePending {
		w.reconcileMu.Unlock()
		w.asyncWork.Done()
		return
	}
	w.reconcilePending = true
	w.reconcileMu.Unlock()

	if w.logger != nil {
		w.logger.Warn("watcher: event signal lost — scheduling full-tree reconcile",
			zap.String("reason", reason),
			zap.String("root", w.indexer.rootPath))
	}

	go func() {
		defer w.asyncWork.Done()
		normalExit := false
		defer func() {
			if normalExit {
				return
			}
			w.reconcileMu.Lock()
			w.reconcilePending = false
			w.reconcileMu.Unlock()
		}()
		defer w.guardWatcherPanic("overflow-reconcile")

		for {
			w.reconcileMu.Lock()
			generation := w.reconcileGeneration
			fn := w.reconcileFn
			w.reconcileMu.Unlock()

			var err error
			if fn != nil {
				fn()
			} else if w.batchReindex != nil {
				_, err = w.batchReindex(nil)
			} else {
				_, err = w.indexer.IncrementalReindexPaths(w.indexer.rootPath, nil)
			}
			if err != nil && w.logger != nil {
				w.logger.Warn("watcher: overflow reconcile failed",
					zap.String("reason", reason),
					zap.Error(err))
			}

			w.reconcileMu.Lock()
			if w.reconcileGeneration == generation {
				w.reconcilePending = false
				normalExit = true
				w.reconcileMu.Unlock()
				return
			}
			w.reconcileMu.Unlock()
		}
	}()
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

func (w *Watcher) handleEvent(event fswatcher.WatchEvent) {
	// Kernel queue overflow arrives as a pathless EventOverflow on the
	// Events channel: the Linux inotify and Windows backends emit it when
	// the kernel drops events and cannot tell us which paths were lost.
	// macOS FSEvents never emits it — the darwin backend absorbs
	// UserDropped/KernelDropped by re-scanning the affected subtree
	// internally — so this branch is effectively Linux/Windows-only. With
	// no path to re-index, trigger a coalesced full-tree reconcile and
	// stop; every path-based step below would misfire on the empty path.
	for _, t := range event.Types {
		if t == fswatcher.EventOverflow {
			w.triggerOverflowReconcile("queue-overflow")
			return
		}
	}

	path := normalizeEventPath(event.Path, w.indexer.rootPath)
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
	if isProbeMarkerPath(path) {
		if v, loaded := w.probeWaiters.LoadAndDelete(path); loaded {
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
	if info, err := os.Lstat(path); w.isExcludedByRules(path, info, err) {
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

	kind := pickKind(event.Types)
	if kind == "" {
		return
	}

	// Directory events. fswatcher with WatchNested attaches the watch
	// for a new directory itself, so we never re-attach. But on Linux
	// inotify that watch lands only AFTER the directory's create event is
	// read, so a file written into the directory in that gap fires no
	// event and would stay invisible until the hourly janitor. When the
	// event carries a Create, scan the new directory's subtree on disk so
	// those pre-watch files are picked up regardless of whether an event
	// ever fired ("watch first, then scan": files created after the watch
	// fire normal events, files created before are caught by the scan,
	// and the overlap is at worst a redundant idempotent re-index). A dir
	// event without a Create — a bare mtime bump on an existing dir —
	// needs no scan: entry changes inside it fire their own file events.
	// Either way the directory event itself reaches no indexer logic.
	if kind == ChangeCreated || kind == ChangeModified {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			if hasEventType(event.Types, fswatcher.EventCreate) {
				w.enqueueDirScan(path)
			}
			return
		}
	}

	// Only process files with a detectable language — an extension
	// the registry knows, or an unknown-extension script the shebang
	// fallback can place.
	if _, ok := w.indexer.effectiveLanguage(path, nil); !ok {
		// Still handle remove for previously indexed files.
		if kind != ChangeDeleted && kind != ChangeRenamed {
			return
		}
	}

	w.scheduleNativeEvent(path, kind)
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
	if _, ok := w.indexer.effectiveLanguage(absPath, nil); !ok {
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
	if w.stormBatch == nil {
		w.stormBatch = make(map[string]ChangeKind)
	}
	if w.stormGenerations == nil {
		w.stormGenerations = make(map[string]uint64)
	}
	if w.pendingGeneration == nil {
		w.pendingGeneration = make(map[string]uint64)
	}
	if w.mutationWaiters == nil {
		w.mutationWaiters = make(map[string]map[uint64]mutationWaiter)
	}
	freshSet := !w.stormActive && len(w.stormBatch) == 0
	if !freshSet || len(paths) != call.count {
		call.invalid.Store(true)
	}
	if w.stormSharedInvocation != nil {
		w.stormSharedInvocation.invalid.Store(true)
	}
	call.root = w.indexer.RootPath()
	call.prefix = w.indexer.RepoPrefix()
	w.stormSharedInvocation = call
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
			w.stormPublicationObserved = true
			if w.observedMutationGeneration == nil {
				w.observedMutationGeneration = make(map[string]uint64)
			}
			w.observedMutationGeneration[path] = generation
		}
		// Set admission is not a point timer. Carry the actual entry and owner;
		// background coverage stays unavailable until the storm executor proves it.
		w.mutationWaiters[path][generation] = mutationWaiter{done: done, tool: true, ticket: ticket,
			publication: ticket.PublicationRecord, schedulingEntered: schedulingEntered, backgroundEligible: backgroundEligible, sharedInvocation: call}
		w.setPendingGenerationLocked(path, generation)
		w.stormGenerations[path] = generation
		w.stormBatch[path] = ChangeModified
		tickets[path] = ticket
	}
	w.stormActive = true
	w.stormExplicit = true
	w.stormRetryAttempt = 0
	w.stopStormTimerLocked()
	w.armStormTimerLocked(0)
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
	w.setPendingGenerationLocked(path, generation)
	ticket := newMutationTierTicket(path, generation, done)
	if record != nil && record.bindCanonicalTicket(generation, time.Now()) {
		ticket.PublicationRecord = record
		if w.observedMutationGeneration == nil {
			w.observedMutationGeneration = make(map[string]uint64)
		}
		w.observedMutationGeneration[path] = generation
	}
	w.mutationWaiters[path][generation] = mutationWaiter{done: done, ticket: ticket, publication: ticket.PublicationRecord, schedulingEntered: entered, backgroundEligible: backgroundEligible, tool: tool}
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
		w.runPointTimer(pointTimerWork{path: path, kind: kind, generation: generation, retry: retryAttempt, observation: observation})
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
	w.runPointMutationObserved(path, kind, generation, retryAttempt, nil, time.Time{})
}

func (w *Watcher) runPointMutationObserved(path string, kind ChangeKind, generation uint64, retryAttempt int, observation *canonicalPointTimer, deadline time.Time) (publication *pointPublicationAttempt) {
	publication = w.beginPointPublicationObserved(path, generation, retryAttempt, observation)
	var writer *store_sqlite.WriterAttribution
	if publication != nil && observation != nil {
		publication.stamps.debounce = observation.debounce // immutable callback-owned pair, exact generation only
		publication.stamps.startAttemptControl(observation.entered)
		writer = publication.stamps.openWriterAttribution()
	}
	for {
		var wait watcherPointUntrackWait
		// The attempt's own goroutine reports its SQLite writes (writer_write).
		store_sqlite.AttributeWriterWrites(writer, func() {
			wait = w.runPointMutationAttempt(path, kind, generation, retryAttempt, publication, deadline)
		})
		if wait == nil {
			return publication
		}
		if deadline.IsZero() {
			// A new callback (including a retry after the original deadline)
			// retains the ticket through the existing per-path backoff.
			w.schedulePointMutationRetry(path, kind, generation, retryAttempt+1)
			return publication
		}
		// The rejected attempt released its cohort slot. Keep its exact
		// generation and original admission budget while the reservation resolves.
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-wait:
			timer.Stop()
			if !w.generationCurrent(path, generation) {
				return publication
			}
		case <-w.done:
			timer.Stop()
			return publication
		case <-timer.C:
			w.schedulePointMutationRetry(path, kind, generation, retryAttempt+1)
			return publication
		}
	}
}

func (w *Watcher) runPointMutationAttempt(path string, kind ChangeKind, generation uint64, retryAttempt int, publication *pointPublicationAttempt, deadline time.Time) (untrackWait watcherPointUntrackWait) {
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
	release, admissionErr := w.admitMutationWork(path, deadline)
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
		patchErr = w.patchGraphPointAttempt(path, kind, generation, false, retryAttempt > 0, &fanout, publication, deadline)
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
	if wait, deferred := patchErr.(watcherPointUntrackWait); deferred && w.parkedToolPointCurrent(path, generation) {
		complete = false
		return wait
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
	return nil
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
		w.clearPendingGenerationLocked(path)
	}
	if err != nil && w.pendingGeneration[path] <= appliedGeneration {
		delete(w.failedToolPointBefore, path)
	}
	var completions []completion
	var accepted *PublicationPhaseRecord
	var cleanGen uint64
	for generation, waiter := range w.mutationWaiters[path] {
		if generation <= appliedGeneration {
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
	w.stormActive = true
	if timer, exists := w.pending[path]; exists {
		if timer.Stop() {
			w.asyncWork.Done()
		}
		delete(w.pending, path)
		// The stopped callback can no longer complete its tickets: its
		// claimPendingTimer identity check will fail after the delete above.
		// Transfer the newest generation to the batch; completing through it
		// also completes every earlier coalesced waiter for this path.
		if generation := w.pendingGeneration[path]; generation != 0 {
			if w.stormGenerations == nil {
				w.stormGenerations = make(map[string]uint64)
			}
			w.stormGenerations[path] = generation
		}
	}
	// A native-only storm path has no stopped point timer to adopt. Give it
	// the same path generation and live ticket evidence as point admission.
	if w.stormGenerations[path] == 0 {
		w.nextGeneration++
		generation := w.nextGeneration
		if w.stormGenerations == nil {
			w.stormGenerations = make(map[string]uint64)
		}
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
		w.mutationWaiters[path][generation] = mutationWaiter{done: done, ticket: ticket}
		w.setPendingGenerationLocked(path, generation)
		w.stormGenerations[path] = generation
	}
	w.mu.Unlock()
	w.stormBatch[path] = kind
	w.stormRetryAttempt = 0

	quiet := time.Duration(w.config.StormQuietPeriodMs) * time.Millisecond
	w.stopStormTimerLocked()
	w.armStormTimerLocked(quiet)
}

func (w *Watcher) armStormTimerLocked(delay time.Duration) {
	w.stormWork.Add(1)
	if w.mutationTimerArmed != nil {
		w.mutationTimerArmed(delay)
	}
	var observation *mutationSetTimerObservation
	if w.stormExplicit && w.stormPublicationObserved {
		observation = &mutationSetTimerObservation{invocation: w.stormSharedInvocation, watcher: weak.Make(w), armStarted: time.Now()}
		if observation.invocation != nil && observation.invocation.arms.Add(1) != 1 {
			observation.invocation.invalid.Store(true)
		}
		for _, generation := range w.stormGenerations {
			if generation > observation.frontier {
				observation.frontier = generation
			}
		}
	}
	w.stormTimerObservation = observation
	callback := func() {
		defer w.stormWork.Done()
		w.mu.Lock()
		w.pointDrainOwners++
		w.mu.Unlock()
		defer w.finishPointDrainOwner()
		attempt := w.drainStormObserved(observation)
		returned := time.Now()
		if w.sharedOwnerBeforeProjection != nil {
			w.sharedOwnerBeforeProjection(returned)
		}
		w.finishSharedOwnerProof(attempt, observation, returned)
	}
	if observation != nil {
		armObservedMutationTimer(delay, callback, func(armed *time.Timer) {
			w.stormTimer = armed
			observation.armFinished = time.Now()
		})
		return
	}
	w.stormTimer = time.AfterFunc(delay, callback)
}

// stopStormTimerLocked cancels the currently published quiet timer. A timer
// owns one stormWork token from publication until either its callback returns
// or Stop succeeds here; Timer.Stop false means the callback alone must Done.
// stormMu must be held, which also prevents Add racing a shutdown Wait.
func (w *Watcher) stopStormTimerLocked() {
	if w.stormTimer == nil {
		return
	}
	if w.stormTimer.Stop() {
		w.stormWork.Done()
	} else if w.stormTimerObservation != nil {
		w.stormTimerObservation.invalid.Store(true)
	}
	w.stormTimerObservation = nil
	w.stormTimer = nil
}

// drainStorm processes every accumulated path through one bounded multi-file
// parse/evict pipeline. The batch runner performs one receipt-scoped resolver
// pass and one derived catch-up; no per-file transaction or graph-wide tail is
// paid for a checkout-sized event burst.
func (w *Watcher) drainStorm() { w.drainStormObserved(nil) }

func (w *Watcher) drainStormObserved(timer *mutationSetTimerObservation) (finished *mutationSetPublicationAttempt) {
	entered := time.Now()
	var publication *mutationSetPublicationAttempt
	completed := false
	defer func() {
		if publication != nil && completed {
			w.finishMutationSetBackground(publication, timer, time.Now())
		}
	}()
	var generations map[string]uint64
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
	w.stormMu.Lock()
	stopped := w.stormStopped
	batch := w.stormBatch
	generations = w.stormGenerations
	explicit := w.stormExplicit
	w.stormExplicit = false
	w.stormPublicationObserved = false
	w.stormSharedInvocation = nil
	retryAttempt := w.stormRetryAttempt
	w.stormBatch = make(map[string]ChangeKind)
	w.stormGenerations = make(map[string]uint64)
	w.eventTimes = nil
	w.stormActive = false
	w.stormRetryAttempt = 0
	drained := w.stormDrained
	w.stormMu.Unlock()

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
		result, fanout, err = w.reindexMutationPathsObserved(paths, true, generations, stamps, nil, time.Time{})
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

func (w *Watcher) scheduleStormMutationRetry(batch map[string]ChangeKind, generations map[string]uint64, attempt int, explicit bool) bool {
	w.stormMu.Lock()
	defer w.stormMu.Unlock()
	if w.stormStopped {
		return false
	}
	if w.stormBatch == nil {
		w.stormBatch = make(map[string]ChangeKind)
	}
	if w.stormGenerations == nil {
		w.stormGenerations = make(map[string]uint64)
	}
	for path, kind := range batch {
		// Anything already queued arrived after this failed batch was detached,
		// so its final kind wins. The highest generation still owns all older
		// direct-mutation waiters for that path.
		if _, newerKind := w.stormBatch[path]; !newerKind {
			w.stormBatch[path] = kind
		}
		if generation := generations[path]; generation > w.stormGenerations[path] {
			w.stormGenerations[path] = generation
		}
	}
	w.stormExplicit = w.stormExplicit || explicit
	w.stormActive = len(w.stormBatch) != 0
	if attempt > w.stormRetryAttempt {
		w.stormRetryAttempt = attempt
	}
	w.stopStormTimerLocked()
	w.armStormTimerLocked(w.mutationRetryDelay(w.stormRetryAttempt))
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
			w.clearPendingGenerationLocked(path)
		}
		if pathErr != nil && w.pendingGeneration[path] <= appliedGeneration {
			delete(w.failedToolPointBefore, path)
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

func (w *Watcher) finishGeneration(path string, generation uint64) {
	if generation == 0 {
		return
	}
	w.mu.Lock()
	if w.pendingGeneration[path] == generation {
		w.clearPendingGenerationLocked(path)
	}
	w.mu.Unlock()
}

func (w *Watcher) setPendingGenerationLocked(path string, generation uint64) {
	w.readyToolPoints.remove(path)
	w.pendingGeneration[path] = generation
}

func (w *Watcher) clearPendingGenerationLocked(path string) {
	w.readyToolPoints.remove(path)
	delete(w.pendingGeneration, path)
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
	return w.patchGraphPointAttempt(path, kind, generation, receiptChecked, false, fanout, publication, time.Time{})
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
	deadline time.Time,
) error {
	if !w.generationCurrent(path, generation) {
		return errMutationSuperseded
	}
	var pending symbolChangeNotification
	// w.indexer carries the stable lane installed when this watcher was
	// created. Select the registered Indexer only after admission, because an
	// IndexRepo replacement uses the same lane and cannot change underneath
	// the raw patch.
	laneCtx, cancelLane := w.mutationLaneContext(deadline)
	laneCtx = publication.withContext(laneCtx)
	preparation := &watcherPointPreparation{watcher: w, path: path, kind: kind, generation: generation, receiptChecked: receiptChecked, retry: retry}
	err := w.indexer.coordinateRepositoryMutationPreparedSource(laneCtx, OutputEntryWatcherPatchGraph, preparation, func(observe func(*OutputSourceContent)) error {
		idx := w.currentMutationIndexer()
		if idx == nil {
			return errWatcherIndexerMissing
		}
		return w.patchGraphWithReceiptStateRawSource(laneCtx, idx, path, kind, generation, receiptChecked, &pending, fanout, observe, preparation, publication)
	})
	cancelLane()
	// User callbacks are deliberately outside the repository lane. Their
	// payload was copied while the graph mutation still owned the lane.
	pending.dispatch()
	// A transient writer-gate deadline keeps the generation live: its existing
	// receipt and waiters are retried by the watcher without inventing a new
	// mutation. A reversible untrack refusal also retains a parked generation
	// until its reservation resolves. Terminal outcomes release the generation.
	_, waitingForUntrack := err.(watcherPointUntrackWait)
	if !retryableMutationError(err) && (!waitingForUntrack || !w.parkedToolPointCurrent(path, generation)) {
		w.finishGeneration(path, generation)
	}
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
func (w *Watcher) reindexPointPathRaw(idx *Indexer, path string, generation uint64, stamps *PublicationStamps, preparation *watcherPointPreparation, observePublication bool) (*IndexResult, error) {
	if w.pointReindexRaw != nil {
		return w.pointReindexRaw(path, stamps)
	}
	if idx == nil || idx.rootPath == "" {
		return nil, errWatcherIndexerMissing
	}
	mode := w.pointRelationsMode(path, generation, stamps)
	mode.traceDerivedWAL = os.Getenv("GORTEX_TRACE_PATCH_WAL") == "1"
	mode.pointPreparation = preparation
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
	return w.patchGraphWithReceiptStateRawSource(ctx, idx, path, kind, generation, receiptChecked, pending, fanout, nil, nil, nil)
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
) error {
	stamps := PublicationStampsFrom(ctx)
	if stamps.switchAttemptControl(patchInspection) {
		// Registered before the existing patchMu unlock: early-return inspection
		// includes its real unlock, then outer mutation finalization continues.
		defer stamps.switchAttemptControl(patchAttemptFinalize)
	}
	if !w.generationCurrent(path, generation) {
		return errMutationSuperseded
	}
	w.patchMu.Lock()
	defer w.patchMu.Unlock()
	if !w.generationCurrent(path, generation) {
		return errMutationSuperseded
	}
	stamps.bindWriterGraph(idx.graph)

	start := time.Now()
	writes := idx.writeCounterMark()
	kind = w.reconcileKindWithDisk(path, kind)
	before := w.failedToolPointChange(path)
	// A startup replay that already checked a receipt still forces its original
	// exact path, and a watcher retry re-runs a failed attempt in full.
	// Otherwise the persisted hash/size/version gate identifies a duplicate;
	// only its checked source proof may restore the prior witness.
	if kind == ChangeModified && !receiptChecked && !preparation.isRetry() && before.carried == 0 && !idx.hasPendingResolutionRetry() {
		duplicate, content := idx.pointDuplicateSourceContent(ctx, path)
		if duplicate {
			if observe != nil && content != nil {
				observe(content)
			}
			w.markRefusedRelationTiers(path, generation, true)
			stamps.recordNativeMtimeDuplicate()
			return nil
		}
	}

	if before.carried == 0 {
		before = w.capturePointChange(idx, path, kind)
	}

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
	result, err := w.reindexPointPathRaw(idx, path, generation, PublicationStampsFrom(ctx), preparation, publication != nil && !publication.independent)
	stamps.switchAttemptControlAt(patchAttemptFinalize, markPointPublication(ctx, PublicationPatchExecutionFinished))
	observed := observation.close()
	if result != nil && len(result.FailedFiles) > 0 && (err == nil || errors.Is(err, resolver.ErrReindexWriteRefused)) {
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
		*fanout = observed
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
	if len(result.FailedFiles) > 0 {
		return fmt.Errorf("watcher: exact-path reindex failed for %s", strings.Join(result.FailedFiles, ", "))
	}
	// A second absent-file notification reaches a graph with neither source
	// rows nor sidecar ownership. It is an identity duplicate, not a deletion.
	if result.StaleFileCount == 0 && result.DeletedFileCount == 0 && before.carried == 0 {
		return nil
	}

	ev := w.announcePointChange(idx, path, kind, before, result.DerivedInvalidation, start, pending)
	w.notePointPatchWork(ev.Timestamp.Sub(start), 1)
	classification := ev.Classification
	if w.logger != nil {
		if laps, observed := PublicationStampsFrom(ctx).snapshotPatchLog(); observed {
			w.logger.Info("graph patch complete",
				zap.String("file", path),
				zap.String("kind", string(kind)),
				zap.String("delta_class", classification),
				zap.Int64("ms", ev.DurationMs),
				zap.Int("incident_edges", before.priorEdges),
				zap.Inline(patchWriteLog{split: idx.writeCounterMark().Since(writes), derived: result.derivedWAL}),
				zap.Inline(laps))
		} else {
			// Keep the ordinary native log path free of new timing snapshots,
			// field slices or lazy encoders. Only a bound attempt opts in.
			w.logger.Info("graph patch complete",
				zap.String("file", path),
				zap.String("kind", string(kind)),
				zap.String("delta_class", classification),
				zap.Int64("ms", ev.DurationMs),
				zap.Int("incident_edges", before.priorEdges),
				zap.Inline(patchWriteLog{split: idx.writeCounterMark().Since(writes), derived: result.derivedWAL}))
		}
	}
	if superseded {
		// Every core write of the patch landed before the newer generation
		// overtook it: its files' core-write windows close, as a completed
		// body's do, though nothing accepts this receipt.
		if journal := idx.contractCoreInputs; journal != nil {
			journal.settle()
			journal.written()
		}
		return errPatchLandedSuperseded
	}
	if publication != nil {
		publication.publishedChange = result.pointPublicationCommitted
	}
	return nil
}

type pointChangeBefore struct {
	graphKey      string
	callbackPath  string
	fingerprint   fileDeltaFingerprints
	nodeCount     int
	priorEdges    int
	priorResolved int
	priorIncoming map[string]int
	oldSymbols    []*graph.Node
	carried       pointFileDelta
}

func (w *Watcher) capturePointChange(idx *Indexer, path string, kind ChangeKind) pointChangeBefore {
	relPath := idx.relKey(path)
	callbackPath := idx.RelKey(path)
	graphKey := idx.prefixPath(relPath)
	priorNodes := idx.graph.GetFileNodes(graphKey)
	priorFingerprint := storedExtractionGraphFingerprints(priorNodes)
	priorEdges := w.countFileEdges(priorNodes)
	priorResolved := 0
	var priorIncoming map[string]int
	if kind == ChangeModified {
		priorResolved = w.countResolvedFileEdges(priorNodes)
		priorIncoming = w.resolvedIncomingByNode(priorNodes)
	}
	// Freeze the before-image while the lane still owns the pre-mutation graph.
	// Metadata-only refreshes may reuse and mutate the graph-owned node objects.
	oldSymbols := cloneSymbolChangeNodes(callbackSymbols(priorNodes))

	return pointChangeBefore{graphKey: graphKey, callbackPath: callbackPath, fingerprint: priorFingerprint,
		nodeCount: len(priorNodes), priorEdges: priorEdges, priorResolved: priorResolved, priorIncoming: priorIncoming, oldSymbols: oldSymbols}
}

func (w *Watcher) announcePointChange(idx *Indexer, path string, kind ChangeKind, before pointChangeBefore, plan DerivedInvalidationPlan, start time.Time, pending *symbolChangeNotification) GraphChangeEvent {
	if before.carried != 0 {
		// A retry may see an inert file because the failed batch already wrote
		// its rows. Announce the change against the pre-batch image instead.
		if before.carried == pointDeltaStructural || before.carried == pointDeltaDeleted {
			plan.InertFiles, plan.MetadataOnlyFiles = 0, 0
		} else if plan.InertFiles > 0 {
			plan.InertFiles, plan.MetadataOnlyFiles = 0, 1
		}
		w.mu.Lock()
		delete(w.failedToolPointBefore, path)
		w.mu.Unlock()
	}
	freshNodes := idx.graph.GetFileNodes(before.graphKey)
	freshFingerprint := storedExtractionGraphFingerprints(freshNodes)
	classification := pointMutationClassification(kind, plan, before.fingerprint, freshFingerprint)
	freshEdges := w.countFileEdges(freshNodes)

	now := time.Now()
	ev := GraphChangeEvent{
		FilePath: path,
		// The per-repo Indexer's prefix IS the key this watcher is
		// registered under in MultiWatcher, so stamping it here is what
		// makes a merged history row attributable to its repository.
		RepoPrefix:     idx.RepoPrefix(),
		Kind:           kind,
		Classification: classification,
		Timestamp:      now,
		DurationMs:     now.Sub(start).Milliseconds(),
	}
	switch kind {
	case ChangeCreated:
		ev.NodesAdded = len(freshNodes)
		ev.EdgesAdded = freshEdges
		w.captureSymbolChange(pending, before.callbackPath, nil, callbackSymbols(freshNodes))
	case ChangeModified:
		if classification == "structural" || classification == "artifact_only" {
			ev.NodesRemoved = before.nodeCount
			ev.NodesAdded = len(freshNodes)
			if freshEdges >= before.priorEdges {
				ev.EdgesAdded = freshEdges - before.priorEdges
			} else {
				ev.EdgesRemoved = before.priorEdges - freshEdges
			}
			incomingBefore, incomingAfter := w.incomingRegressionForSurvivors(before.priorIncoming, freshNodes)
			w.guardResolvedEdgeRegression(
				path,
				before.nodeCount,
				len(freshNodes),
				before.priorResolved,
				w.countResolvedFileEdges(freshNodes),
				incomingBefore,
				incomingAfter,
			)
		}
		if classification == "inert" {
			w.captureSymbolChange(pending, before.callbackPath, before.oldSymbols, before.oldSymbols)
		} else {
			w.captureSymbolChange(pending, before.callbackPath, before.oldSymbols, callbackSymbols(freshNodes))
		}
	case ChangeDeleted, ChangeRenamed:
		ev.NodesRemoved = before.nodeCount
		ev.EdgesRemoved = before.priorEdges
		w.captureSymbolChange(pending, before.callbackPath, before.oldSymbols, nil)
	}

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
	return ev
}

func (w *Watcher) failedToolPointChange(path string) pointChangeBefore {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failedToolPointBefore[path]
}

// Keep the earliest before-image of a partially applied path until a later
// successful patch announces it, or until its final waiter fails or stops.
func (w *Watcher) retainFailedToolPointChanges(idx *Indexer, before map[string]pointChangeBefore, changes map[string]pointFileDelta) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return
	}
	for path, snapshot := range before {
		delta := changes[idx.relKey(path)]
		if delta == 0 || delta == pointDeltaInert || w.failedToolPointBefore[path].carried != 0 {
			continue
		}
		if w.failedToolPointBefore == nil {
			w.failedToolPointBefore = make(map[string]pointChangeBefore)
		}
		snapshot.carried = delta
		w.failedToolPointBefore[path] = snapshot
	}
}

// countFileEdges counts the edges incident to the given file nodes:
// every out-edge plus the in-edges that originate outside the file
// (an intra-file edge is already counted on its From side). Batched
// so a disk backend pays two bulk lookups instead of 2N point queries.
func (w *Watcher) countFileEdges(nodes []*graph.Node) int {
	idx := w.currentMutationIndexer()
	if idx == nil || len(nodes) == 0 {
		return 0
	}
	ids := make([]string, 0, len(nodes))
	inFile := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
		inFile[n.ID] = struct{}{}
	}
	total := 0
	for _, edges := range idx.graph.GetOutEdgesByNodeIDs(ids) {
		total += len(edges)
	}
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if _, ok := inFile[e.From]; !ok {
				total++
			}
		}
	}
	return total
}

// resolvedEdgeRegressionFloor is the minimum pre-patch resolved-edge count
// below which the shape-degradation guard stays quiet — a 1→0 or 3→1 file is
// noise, not a resolution collapse worth self-healing.
const resolvedEdgeRegressionFloor = 4

// countResolvedFileEdges counts this file's OUTGOING edges whose target is a
// concrete (resolved) node — an edge pointing at an `unresolved::` stub does
// not count. Restricted to out-edges: an incoming edge's resolution state is
// owned by the OTHER file, not this one. This is the signal countFileEdges
// cannot give: an edge demoted from a resolved target to a stub keeps the total
// incident-edge count identical while losing a resolution.
func (w *Watcher) countResolvedFileEdges(nodes []*graph.Node) int {
	idx := w.currentMutationIndexer()
	if idx == nil || len(nodes) == 0 {
		return 0
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	total := 0
	for _, edges := range idx.graph.GetOutEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e != nil && !graph.IsUnresolvedTarget(e.To) {
				total++
			}
		}
	}
	return total
}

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

// resolvedIncomingByNode returns, per referenceable definition node in `nodes`,
// the count of resolvable reference edges currently bound INTO it (callers,
// type/field references, …). countResolvedFileEdges is out-edge-only and so is
// structurally blind to a definition losing its incoming callers on a re-parse
// — this is the signal that catches an external revert zeroing a surviving
// symbol's usages.
func (w *Watcher) resolvedIncomingByNode(nodes []*graph.Node) map[string]int {
	idx := w.currentMutationIndexer()
	if idx == nil || len(nodes) == 0 {
		return nil
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n != nil && graph.IsReferenceableSymbol(n.Kind) {
			ids = append(ids, n.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	byNode := make(map[string]int, len(ids))
	for id, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		c := 0
		for _, e := range edges {
			if e != nil && graph.IsResolvableRefEdge(e.Kind) {
				c++
			}
		}
		if c > 0 {
			byNode[id] = c
		}
	}
	return byNode
}

// incomingRegressionForSurvivors sums the incoming resolved-edge counts, before
// and after the re-parse, over only the definitions that SURVIVED it (present
// in both snapshots by node ID). Restricting to survivors keeps a genuinely
// deleted symbol's lost callers from reading as a regression, so the guard's
// incoming arm fires only when a symbol that is still defined lost the callers
// bound into it. `before` is the resolvedIncomingByNode snapshot captured on
// the pre-re-parse nodes; `after` is the file's fresh node set.
func (w *Watcher) incomingRegressionForSurvivors(before map[string]int, after []*graph.Node) (sumBefore, sumAfter int) {
	if len(before) == 0 || len(after) == 0 {
		return 0, 0
	}
	afterByID := w.resolvedIncomingByNode(after)
	for _, n := range after {
		if n == nil {
			continue
		}
		b, ok := before[n.ID]
		if !ok {
			continue
		}
		sumBefore += b
		sumAfter += afterByID[n.ID]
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

// backendWatchPath returns the form of root to register with the fswatcher
// backend.
//
// The backend resolves a path-scoped option — our exclude filter — by string
// prefix against the registered root (fswatcher findMostSpecificWatchPath).
// On macOS, FSEvents reports the symlink-resolved path, so a root registered
// as /var/... never prefix-matches an event at /private/var/..., the backend
// finds no owning watch path, and the filter is silently skipped for every
// event. The result is not a wrong answer — handleEvent re-checks excludes —
// but the whole ignored tree (.git object churn, node_modules) crosses
// the channel, the aggregator and the storm counter unfiltered. Registering
// the resolved form makes the match succeed.
//
// Event paths are unaffected: FSEvents already emits the resolved form, and
// normalizeEventPath maps it back to whichever form the indexer root uses.
// Confined to darwin because inotify reports paths as registered — resolving
// there would emit canonical paths the rest of the daemon does not expect.
func backendWatchPath(root string) string {
	if runtime.GOOS != "darwin" {
		return root
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return root
	}
	return resolved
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
	root := w.indexer.rootPath
	// One Lstat serves both the folder check and the link check. The cheap
	// rules run first; only a path they admit pays for confinement, which
	// resolves the whole path, not only a linked final component: a
	// directory above it may have been replaced by a link out of the
	// repository after the walk that admitted it.
	info, err := os.Lstat(path)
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
		w.triggerOverflowReconcile("exclude-policy-changed")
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
