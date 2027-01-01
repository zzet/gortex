package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Tracking-intent sources, re-exported so an entry point does not have to
// import the catalog package just to say who asked.
const (
	// TrackSourceCLI is an explicit `gortex track` / daemon control call.
	TrackSourceCLI = store_sqlite.IntentSourceCLITrack
	// TrackSourceMCP is an explicit track_repository tool call.
	TrackSourceMCP = store_sqlite.IntentSourceMCPTrack
	// TrackSourceConfig is a repository named in the global configuration.
	TrackSourceConfig = store_sqlite.IntentSourceManualConfig
	// TrackSourceImplicit records a checkout observed without anyone asking
	// for it — the auto-index path. It is deliberately not an intent kind:
	// the constant exists so a caller can name the case, and the lifecycle
	// writes no tracking intent for it.
	TrackSourceImplicit store_sqlite.IntentSourceKind = ""
)

// ErrCheckoutNotTracked reports a lifecycle operation aimed at a path or
// prefix that names nothing this daemon tracks.
var ErrCheckoutNotTracked = errors.New("indexer: no tracked repository matches")

// ErrTrackConfigPersistence reports that a live registration could not be saved.
var ErrTrackConfigPersistence = errors.New("track could not save global config")

// errNoCatalog reports a flow that only means anything against a catalog: the
// mode changes are moves between catalog rows, so a store without one has no
// automatic lane to move between.
var errNoCatalog = errors.New("indexer: this store keeps no checkout catalog")

// LifecycleNotifier is what has to be told that the tracked-repository set
// changed. The MCP server implements it; a daemon without one still keeps
// its catalog, config and watcher coherent.
type LifecycleNotifier interface {
	// InvalidateSessionScopes drops cached per-session workspace bindings.
	InvalidateSessionScopes()
	// RunAnalysis recomputes the graph-wide rollups.
	RunAnalysis()
}

// RepoWatcher is the part of the live file watcher the lifecycle drives.
// *MultiWatcher implements it.
type RepoWatcher interface {
	AddRepo(repoPrefix string, cfg config.WatchConfig) error
	RemoveRepo(repoPrefix string) error
}

// contextRepoWatcher lets topology reconciliation propagate its exact dispatch
// lease into watcher teardown. Ordinary RepoWatcher implementations retain the
// synchronous legacy contract.
type contextRepoWatcher interface {
	AddRepoContext(ctx context.Context, repoPrefix string, cfg config.WatchConfig) error
	RemoveRepoContext(ctx context.Context, repoPrefix string) error
}

// CheckoutLifecycleConfig is what the lifecycle needs to own its side effects.
type CheckoutLifecycleConfig struct {
	// MultiIndexer is the corpus the lifecycle indexes into and evicts from.
	MultiIndexer *MultiIndexer
	// ConfigManager persists the tracked-repository list.
	ConfigManager *config.ConfigManager
	// Graph is the store; the lifecycle uses its catalog when it has one.
	Graph  graph.Store
	Logger *zap.Logger
	// Reconcile carries the two grace windows. A zero value takes the
	// shipped defaults.
	Reconcile reconcile.Config
	// Clock overrides the lifecycle's and the reconciler's clock.
	Clock func() time.Time
	// ViewLeases is the lease manager materialized views pin their
	// generations with. The lifecycle hands it to every coordinator, so a
	// generation under a live view is refused retirement rather than swept.
	// nil makes the lifecycle own one; a caller that materializes views must
	// pass the manager it materializes through.
	ViewLeases *graphview.LeaseManager
	// RefViews bounds how much ref-view payload the store keeps. A zero value
	// takes the shipped defaults.
	RefViews RefViewRetention
	// SupersededChainRetention is how many replaced dedicated base chains per
	// graph survive the retirement sweep. Zero takes the shipped window, a
	// negative value keeps none, a positive one is the window.
	SupersededChainRetention int
	// LazyWorktrees keeps a linked worktree discovered at runtime dormant until
	// it is selected, the same way the startup inventory is always deferred.
	// The GORTEX_WORKTREE_LAZY_ACTIVATION env var overrides it either way.
	LazyWorktrees bool
	// WatchCheckouts gives every automatic checkout's coordinator a file
	// watcher rooted at its working tree (checkout_watch.go), so a plain save
	// in a linked worktree wakes its coordinator instead of waiting for the
	// poll. The daemon's stack turns it on; GORTEX_CHECKOUT_WATCH=off turns it
	// off again.
	WatchCheckouts bool
	// Idle configures parking and releasing idle checkouts
	// (checkout_idle_release.go, checkout_park.go). The zero value runs no
	// park loop; the daemon's stack enables it.
	Idle IdleCheckoutConfig
	// Coordinators caps live coordinators and checkout searchers
	// (checkout_coordinator_cap.go). The zero value parks nothing; the
	// daemon's stack enables it unless views.coordinator_parking is off.
	Coordinators CoordinatorLimits

	// indexBarrier is a test seam: it runs inside a promotion, between the
	// sample the new corpus has to describe and the index that builds it,
	// which is exactly the window the re-sample exists to close. nil in
	// production.
	indexBarrier func()
}

// CheckoutLifecycle is the single owner of checkout lifecycle side effects.
//
// Every entry point that tracks, forgets, reloads or sweeps a checkout goes
// through it, so identity (which family and incarnation a path is), intent
// (who asked for it), clocks (how long an outage has run) and cleanup (what
// is detached, evicted and persisted, in what order) are decided once
// instead of once per surface.
//
// Full indexing is unchanged: a tracked repository still indexes into the
// base corpus exactly as before. What the lifecycle adds around it is the
// catalog identity and the ordering of the side effects.
//
// A store with no catalog — or a repository git does not administer — still
// works: the catalog steps are skipped and the real side effects (index,
// watcher, config, invalidation) happen exactly as they did before.
type familyInventoryRetry struct {
	deadline int64
	step     int
}

type familyRetry struct {
	deadline int64
	timer    *time.Timer
}

// checkoutHeadIdentity is the accepted durable HEAD identity last handed to a
// live checkout coordinator. It deliberately excludes the tree: branch/ref
// wake-up semantics are about a ref or commit transition, even when two commits
// happen to resolve to the same tree.
type checkoutHeadIdentity struct {
	ref    string
	commit string
}
type CheckoutLifecycle struct {
	bareOwnerFences      bareOwnerFences
	bareOwnerRecoveryMu  sync.Mutex
	mutationRefusalMu    sync.Mutex
	mutationRefusals     map[string]*checkoutMutationRefusalSlot
	mutationRefusalEpoch uint64
	contractCoreRuntime  atomic.Pointer[ContractCoreRuntimeHooks]
	contractAnalysis     atomic.Pointer[ContractAnalysisCoordinator]
	// routePrewarm is the prewarmer every coordinator calls before a route
	// flip (SetRoutePrewarmer).
	routePrewarm routePrewarmerSlot
	mi           *MultiIndexer
	cfgMgr       *config.ConfigManager
	catalog      *store_sqlite.Catalog
	store        *store_sqlite.Store
	leases       *graphview.LeaseManager
	// Non-Git observations have no catalog intent to distinguish them from
	// removed config entries. Keep their live root until explicit registration
	// supersedes the observation or teardown removes it.
	implicitRoots sync.Map // prefix -> registered root (non-catalog observations)

	// mutationRouteWaits counts the source mutations waiting for each
	// checkout's route (BeginMutationRouteWait).
	mutationRouteWaits mutationRouteWaits

	// Owner registration and closure share this lock; serving acquisition is
	// registry-only and always precedes the reader's catalog snapshot.
	repositoryAdmissionMu       sync.Mutex
	bareOwnerAdmissions         map[string]*bareOwnerFence
	repositoryOwners            map[string]graphview.RepositoryOwner
	repositoryClosing           map[string]*graphview.RepositoryDrain
	repositoryAdmissionsClosed  bool
	dedicatedBaseCleanupRuntime DedicatedBaseCleanupRuntime
	repositoryCleanupMu         sync.Mutex
	repositoryCleanup           *repositoryCleanupRuntime
	repositoryCleanupClosed     bool
	rec                         *reconcile.Reconciler
	logger                      *zap.Logger
	now                         func() time.Time
	// repositoryCleanupHeld names the interrupted untracks (by graph ID)
	// whose physical cleanup a deferring Seed holds back until
	// ReleaseHeldRepositoryCleanups; repositoryCleanupReleased records that
	// the release happened, so a later Seed holds nothing. Both are guarded by
	// repositoryCleanupMu.
	repositoryCleanupHeld     map[string]string
	repositoryCleanupReleased bool
	// buildingRecoveryCutoff is this lifecycle process's start. A building
	// generation older than it cannot have been created by this process and is
	// crash residue unless a process-local payload flight has adopted it.
	buildingRecoveryCutoff int64
	// retiredLog spaces the lines of small finished retirements.
	retiredLog retiredGenerationLog
	// copyOmissions suppresses repeated warnings across status polls.
	copyOmissions storedCopyOmissions
	// idle records checkout use for the idle release (checkout_idle_release.go).
	idle idleCheckoutState
	// idleCfg is the idle work's configuration; parker is the loop that runs
	// it (checkout_park.go).
	idleCfg IdleCheckoutConfig
	parker  parkLoop
	// idleSample samples a checkout with no coordinator for the idle scan;
	// a test seam, nil in production. idleScanBudget bounds one scan pass;
	// zero takes idleScanBudget.
	idleSample     func(context.Context, store_sqlite.Checkout) (gitstate.DirtySnapshot, error)
	idleScanBudget time.Duration
	// retainedSweep tracks the throttling state for evictRetainedCoordinatorLayers
	// (checkout_retained_budget.go).
	retainedSweep retainedLayerSweepState
	// capState is the live coordinator cap and the checkout searcher limits
	// (checkout_coordinator_cap.go, checkout_text_limits.go).
	capState coordinatorCapState

	// observationMu bounds and coalesces first-request metadata work. Jobs
	// belong to this lifecycle, not whichever request first waits for them.
	observationMu     sync.Mutex
	observationJobs   map[string]*checkoutObservationJob
	observationWG     sync.WaitGroup
	observationClosed bool
	// observationInventory is a test-only latency seam; set before any jobs.
	observationInventory func(context.Context, string) (*gitstate.FamilyInventory, error)
	// observationWorkTimeout is a test-only seam for a discovery's work budget;
	// zero means checkoutObservationWorkTimeout. Set before any jobs.
	observationWorkTimeout time.Duration
	// observation holds the rest of the discovery state (checkout_observe.go).
	observation checkoutObservationRegistry

	// retryMu owns one deadline timer per family. Filesystem events start the
	// grace; these timers guarantee its expiry is reconciled even when Git is
	// otherwise quiet. retryClosing rejects new timer and callback admission
	// while Close joins callbacks that fired before the gate closed.
	retryCloseMu           sync.Mutex
	retryMu                sync.Mutex
	retryClosing           bool
	retryWG                sync.WaitGroup
	familyRetries          map[string]familyRetry
	familyInventoryRetries map[string]familyInventoryRetry
	// familyRetryBarrier runs after a fired retry is admitted and counted.
	// It is a deterministic shutdown test seam; nil in production.
	familyRetryBarrier func()
	// bareOwnerRetry re-runs owner transfer recovery after a failure an operator need not fix.
	bareOwnerRetry       *time.Timer
	bareOwnerRetryStep   int
	bareOwnerRetryArm    uint64
	bareOwnerRetryDelays []time.Duration // test seam; nil means defaultBareOwnerRetryDelays
	bareOwnerRebuilt     func()          // test seam between the rebuild and its recheck; nil in production

	// prewarmDeferral holds back first pre-warms while the startup
	// correction is pending (edit_delta_stack_prewarm.go).
	prewarmDeferral prewarmDeferral

	// coordMu guards the coordinator registry alone. It is separate from mu
	// because dropping a coordinator waits for its in-flight build, and
	// holding the collaborator lock across that wait would block every
	// watcher and notifier lookup for the length of an index pass.
	coordMu          sync.Mutex
	coordinators     map[string]*CheckoutCoordinator
	coordinatorHeads map[string]checkoutHeadIdentity
	textRestarts     map[string]*checkoutTextRestart
	// parked and parking are the park primitive's registry (checkout_park.go),
	// under coordMu with the coordinators they exclude. parkWG joins parks
	// still closing their coordinator; parkBarrier is a test seam between that
	// close and the parked record's install.
	parked      map[string]*parkedCheckout
	parking     map[string]*parkingCheckout
	parkWG      sync.WaitGroup
	parkBarrier func()
	// textResumeWait overrides checkoutTextResumeWait (checkout_text_search.go)
	// when positive; tests shorten or lengthen it.
	textResumeWait time.Duration
	// coordinatorActivating names the checkouts an on-demand activation is
	// building a coordinator for right now, so a burst of selections spawns
	// exactly one build. coordinatorClosing rejects new activations once Close
	// has begun. Both move under coordMu with the registry they gate;
	// coordinatorStartWG.Add is taken under it too, so Close's Wait cannot miss
	// an activation that has already been admitted.
	coordinatorActivating map[string]struct{}
	coordinatorClosing    bool
	cancelOnce            sync.Once
	coordinatorStartWG    sync.WaitGroup
	// useStarts is when a use last tried to start a checkout's missing
	// coordinator (startDueLocked), under coordMu.
	useStarts map[string]time.Time
	// awaitingPrimary names, per primary graph, the admitted checkouts whose
	// coordinator could not start because that primary was not registered
	// yet. PrimaryRegistered drains it. Guarded by awaitingPrimaryMu alone.
	awaitingPrimaryMu sync.Mutex
	awaitingPrimary   map[string]map[string]struct{}
	// coordinatorLeaseWG counts the waiters that hold one coordinator's
	// repository-owner admission for the length of its build loop
	// (holdRepositoryOwnerRead). Close joins them after the admissions have
	// drained, which is after every one of them has released.
	coordinatorLeaseWG sync.WaitGroup
	// started holds every coordinator this process has started and not yet
	// seen stop, keyed by checkout. The registry is what can be handed a
	// cycle; this is what is running. They come apart for the length of a
	// build: every transition drops the registered coordinator, drives a whole
	// rebuild with the replacement and registers it only afterwards, and a
	// report that read the registry there would call a daemon whose build
	// loops are running one that runs none. Entries are dropped lazily, on the
	// next read or start for the same checkout.
	started map[string][]*CheckoutCoordinator
	// coordinatorStartFailures is why a checkout has no build loop, keyed by
	// checkout and bounded by the number of checkouts the daemon knows. A
	// coordinator that cannot be built is not an error any caller receives —
	// every entry point that starts one is a background reconciliation — so
	// without this the checkout simply has no view and nothing says why.
	// Cleared when a coordinator for the same checkout is finally installed.
	coordinatorStartMu       sync.Mutex
	coordinatorStartFailures map[string]CoordinatorStartFailure
	// configSnapshot freezes a coordinator's index configuration. nil takes
	// snapshotDedicatedBaseConfig, which is what production runs; the seam
	// exists because no config.IndexConfig value json.Marshal rejects, so the
	// refusal path has no other way to be exercised.
	configSnapshot func(config.IndexConfig, string, string, string) (config.IndexConfig, string, error)
	// cohortGraphSubject reads the dedicated-graph row a teardown names its
	// cohort subject from. nil takes the catalog, which is what production
	// runs; the seam exists for the same reason configSnapshot's does — the
	// read is a single primary-key lookup that a real store does not fail, so
	// the "the catalog could not be asked" branch has no other way to be
	// exercised, and that branch is the one that decides whether a teardown's
	// invalidation happens at all.
	cohortGraphSubject func(context.Context, string) (store_sqlite.DedicatedGraph, bool, error)
	// owed holds generations no coordinator is left to retire: the backlog a
	// dropped one handed over, the commit layers its reuse cache was holding,
	// and the two slots of a checkout whose route is being withdrawn. The
	// sweep retries them until the catalog stops refusing.
	owed map[int64]struct{}

	// deferredRetirementMu guards the daemon-only Seed opt-in. All other
	// callers retain Seed's synchronous retirement contract. retirementSweepMu
	// serializes physical retirement passes across explicit and background work.
	deferredRetirementMu     sync.RWMutex
	deferSeedRetirements     bool
	retirementSweepMu        sync.Mutex
	deferredRetirementCursor int64 // guarded by coordMu
	// deferredRetirementActive is the generation the last burst left fenced
	// with progress, since deferredRetirementActiveSince, and
	// deferredRetirementPicks counts burst choices
	// (checkout_deferred_retirement_order.go). Guarded by coordMu.
	deferredRetirementActive      int64
	deferredRetirementActiveSince time.Time
	deferredRetirementPicks       int
	deferredRetirementShapes      map[int64]store_sqlite.RetirementCandidateShape
	// retirementIdleBurst replaces deferredRetirementIdleBurstDuration when
	// positive (test seam: a drain of many bursts at fixture scale), and
	// retirementBurst replaces deferredRetirementBurstDuration (test seam: the
	// race detector's slower quanta).
	retirementIdleBurst time.Duration
	retirementBurst     time.Duration
	// deferredRetirementProgress is the last time (unix nanos) a deferred
	// slice made progress; preemption by interactive writers is suspended
	// once it is older than retirementStarvationLimit
	// (checkout_deferred_retirement_preempt.go). A negative limit disables
	// preemption; zero takes the default.
	deferredRetirementProgress atomic.Int64
	// Eligible debt keeps its age while bounded commits drain it. Request
	// traffic and lease refusals are not evidence that the debt was serviced.
	deferredRetirementEligibleSince atomic.Int64
	retirementStarvationLimit       time.Duration
	// interactiveDemand and retireOwedSlice are test seams: the interactive
	// write predicate and the owed-generation slice runner.
	interactiveDemand func() bool
	retireOwedSlice   func(ctx context.Context, generationID int64) error
	// retireQuantum is a per-lifecycle test seam around the real quantum call.
	retireQuantum func(context.Context, int64, func(int64) bool) (store_sqlite.PayloadRetirementProgress, error)
	// derivationEnvHook replaces derivationEnvFor (tests): the environment
	// the startup correction re-derives a generation in.
	derivationEnvHook func(row store_sqlite.ViewGeneration) (derivationEnv, bool)
	// foregroundWork and walBytes are test seams for the sweep's pacing
	// (checkout_deferred_retirement_pacing.go): the foreground activity and
	// the WAL the log holds since its last reset.
	foregroundWork func() (string, time.Time)
	walBytes       func() int64
	// foldInFlight is a test seam for chainFoldInFlight.
	foldInFlight func() bool
	// retirementParked holds, per generation a retirement found still
	// referenced, the reference-release hint it was parked at
	// (checkout_deferred_retirement_parked.go). Guarded by coordMu.
	retirementParked map[int64]retirementPark
	// deferredRetirementLastRemoved is when (unix seconds) the deferred sweep
	// last removed a generation's catalog row, deferredRetirementSwept records
	// that at least one discovery pass completed since startup (so the
	// eligible/parked split is grounded in sweep state), and retirementWALPaused
	// whether its bursts are currently held by the WAL pause
	// (checkout_deferred_retirement_backlog.go).
	deferredRetirementLastRemoved atomic.Int64
	deferredRetirementSwept       atomic.Bool
	retirementWALPaused           atomic.Bool
	// retirementReleasedAged is, per parked generation a release brought
	// back with the debt age its park kept, that generation's own debt clock
	// (unix nanos): it, and not the debt beside it, resumes that age instead
	// of starting a fresh stand-down (checkout_deferred_retirement_parked.go).
	// Guarded by coordMu.
	retirementReleasedAged map[int64]int64
	// retirementSweepWaiting counts synchronous sweeps (sweepRetirements)
	// waiting for retirementSweepMu; a burst nobody else waits on does not
	// extend past its bounded budget while one does.
	retirementSweepWaiting atomic.Int32
	// deferredRetirementFoldBurstAt is when (unix nanos) an aged burst last
	// ran beside a chain fold (retirementFoldPaced).
	deferredRetirementFoldBurstAt atomic.Int64
	// derivedCorrectionPreempted counts the startup correction's runs given
	// up to interactive work.
	derivedCorrectionPreempted atomic.Int64
	// supersededChainRetention is how many replaced dedicated base chains this
	// daemon keeps per graph before the sweep offers them. A small window is
	// what makes a revert cheap: the reuse lookup accepts a superseded
	// tree-equal candidate, so the chain a branch just moved off is still there
	// to be re-adopted instead of rebuilt. Zero takes
	// defaultSupersededDedicatedChainRetention; negative retains none.
	supersededChainRetention int
	baseRelease              dedicatedBaseReleaseScan

	// admitMu guards initialInventoryTaken alone. It is separate from coordMu
	// because the admission predicate reads this map and then asks coordMu
	// whether a coordinator is already live, and one mutex for both would nest
	// on itself.
	admitMu sync.Mutex
	// initialInventoryTaken records, per family, whether its first
	// primary-backed enumeration has run. Every automatic checkout seen in that
	// first pass is startup inventory and stays dormant until a session or
	// query selects it; one minted in a later pass is a runtime addition,
	// admitted eagerly unless cfgLazyWorktrees. In-memory, so a restart
	// re-defers the inventory — a routed worktree is served from its route
	// after a restart, with no coordinator until it is selected.
	initialInventoryTaken map[string]bool
	// cfgLazyWorktrees keeps runtime-discovered worktrees dormant as well, for
	// worktree-heavy trees that never want an unselected view built. Off by
	// default: a runtime `git worktree add` builds eagerly on discovery.
	cfgLazyWorktrees bool
	// cfgWatchCheckouts is CheckoutLifecycleConfig.WatchCheckouts.
	cfgWatchCheckouts bool

	// refViewMu guards the per-repository ref-view manager cache alone. A
	// manager holds no per-request state, so the lock covers only the map.
	refViewMu       sync.Mutex
	refViews        map[string]*RefViewManager
	closingRefViews map[string]*repositoryRefViewDrain
	refViewsClosed  bool
	// refViewRetention bounds how much ref-view payload survives a sweep.
	refViewRetention RefViewRetention
	// refViewRetentionPageSize overrides the default 512-row discovery page
	// size when positive (test seam; 0 uses defaultRefViewRetentionPageSize).
	refViewRetentionPageSize int
	// indexBarrier is the promotion's test seam; nil in production.
	indexBarrier func()
	// afterRegisterTrack is a test-only scheduling barrier, nil in production:
	// registry ownership can disappear after a nil Track result and before
	// checkout recording. It does not replace the real track implementation.
	afterRegisterTrack func()
	// afterPromotionIndex schedules an ownership change after the real index
	// and before publication. Nil in production; it does not replace indexing.
	afterPromotionIndex func()
	// routeBarrier stands in for the route withdrawal a promotion runs after
	// the mode flip, which is the one write no fixture can make the catalog
	// refuse. A test seam; nil in production.
	routeBarrier func(context.Context, string) error

	// mu guards only the late-bound collaborators. None of them is held
	// across a saga: the hooks re-enter the lifecycle, and holding a lock
	// over the indexer's own teardown would invert the lock order.
	mu        sync.RWMutex
	watcherFn func() RepoWatcher
	notifier  LifecycleNotifier
	// gate defers build work while the daemon warms up. nil admits every
	// build, which is what every surface that has no warmup runs with.
	gate *ViewBuildGate
	// batchDepth / batchPending coalesce the fan-out across a multi-repo
	// operation. Rerunning the whole-graph analysis once per repository in a
	// reload of twenty of them would cost twenty whole-graph passes to reach
	// the same answer the last one gives.
	batchDepth   int
	batchPending bool
	// batchRequest is the analysis scope the pending fan-out carries.
	batchRequest analysisRequest
	// analysis is the low-priority lane the tracked-set analysis runs on
	// (checkout_lifecycle_analysis.go); analysisEditCycle replaces its
	// edit-cycle predicate in tests.
	analysis          *lifecycleAnalysisLane
	analysisEditCycle func() bool
	// gitWork serialises the racily clean index refreshes behind the
	// lifecycle's own git work (checkout_racy_index.go).
	gitWork checkoutGitWork

	// baseAdoptionRelease unregisters this lifecycle's committed-base adoption
	// observer, installed in the constructor and dropped by Close. It is the
	// reach from a published base to the dependents that compose over it: the
	// publisher and the coordinator registry share nothing but the store, so
	// the announcement travels through the catalog. nil when the backend has no
	// catalog to observe.
	baseAdoptionRelease func()

	// transitionCtx owns promotion, demotion and seed index-healing workers.
	// Durable transition rows outlive request contexts; this context lives as
	// long as the lifecycle, so a disconnected caller cannot abandon work and
	// daemon shutdown can still stop it deliberately.
	transitionCtx     context.Context
	cancelTransitions context.CancelFunc
	transitionMu      sync.Mutex
	transitionRuns    map[string]*modeTransitionRun
	transitionWG      sync.WaitGroup
	transitionClosed  bool
}

// clock is the lifecycle's time: its configured clock, or time.Now for a
// lifecycle built without one (a struct literal, as tests build it), which
// must not panic on a nil func.
func (l *CheckoutLifecycle) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// NewCheckoutLifecycle builds the lifecycle. It fails only on a missing
// indexer; everything else degrades to the pre-catalog behaviour.
func NewCheckoutLifecycle(cfg CheckoutLifecycleConfig) (*CheckoutLifecycle, error) {
	if cfg.MultiIndexer == nil {
		return nil, errors.New("indexer: checkout lifecycle needs a multi-repo indexer")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	now := cfg.Clock
	if now == nil {
		now = time.Now
	}
	transitionCtx, cancelTransitions := context.WithCancel(context.Background())
	l := &CheckoutLifecycle{
		analysis:                 newLifecycleAnalysisLane(),
		mi:                       cfg.MultiIndexer,
		cfgMgr:                   cfg.ConfigManager,
		logger:                   logger,
		now:                      now,
		buildingRecoveryCutoff:   now().Unix(),
		idleCfg:                  cfg.Idle,
		leases:                   cfg.ViewLeases,
		coordinators:             map[string]*CheckoutCoordinator{},
		coordinatorHeads:         map[string]checkoutHeadIdentity{},
		coordinatorActivating:    map[string]struct{}{},
		initialInventoryTaken:    map[string]bool{},
		started:                  map[string][]*CheckoutCoordinator{},
		owed:                     map[int64]struct{}{},
		familyRetries:            map[string]familyRetry{},
		refViewRetention:         cfg.RefViews.withDefaults(),
		supersededChainRetention: cfg.SupersededChainRetention,
		indexBarrier:             cfg.indexBarrier,
		transitionCtx:            transitionCtx,
		cancelTransitions:        cancelTransitions,
		transitionRuns:           map[string]*modeTransitionRun{},
	}
	// The env override wins over the config-file setting either way, so a
	// worktree-heavy tree can opt every discovered worktree into dormancy — or
	// out of it — without editing the file the daemon reads.
	l.cfgLazyWorktrees = cfg.LazyWorktrees
	l.cfgWatchCheckouts = cfg.WatchCheckouts
	l.capState.limits = cfg.Coordinators
	if value, ok := worktreeLazyActivationEnv(); ok {
		l.cfgLazyWorktrees = value
	}
	if l.leases == nil {
		l.leases = graphview.NewLeaseManager()
	}

	provider, ok := cfg.Graph.(interface {
		Catalog() *store_sqlite.Catalog
	})
	if !ok {
		return l, nil
	}
	l.catalog = provider.Catalog()
	if l.catalog != nil {
		records, err := l.catalog.ListPendingBareOwnerTransitions(context.Background())
		if err != nil {
			cancelTransitions()
			return nil, fmt.Errorf("restore bare-root admission fences: %w", err)
		}
		for _, record := range records {
			l.setBareOwnerTransition(record)
		}
	}
	// The coordinators build, publish, route and retire payload generations,
	// all of which are store operations rather than catalog ones. A backend
	// that answers with a catalog but is not the SQLite store keeps every
	// pre-layer behaviour and grows no coordinators.
	l.store, _ = cfg.Graph.(*store_sqlite.Store)
	if l.store != nil {
		l.store.OnGenerationRetired(l.logRetiredGeneration)
	}
	l.endInterruptedRefViewBuilds()

	rcfg := cfg.Reconcile
	if rcfg.AvailabilityGrace <= 0 || rcfg.RemovalGrace <= 0 {
		rcfg = reconcile.Default()
	}
	rec, err := reconcile.New(l.catalog, cleanupHooks{l: l}, rcfg,
		reconcile.WithClock(now), reconcile.WithLogger(l.logger),
		reconcile.WithRootRefusal(func(root string) string { return WorktreeFolderRefusal(l.cfgMgr, root) }))
	if err != nil {
		return nil, fmt.Errorf("indexer: build checkout reconciler: %w", err)
	}
	l.rec = rec
	// Registered here rather than by whatever builds a publisher: the
	// coordinator registry is this object's, every publisher in the process
	// adopts against the same store, and a lifecycle that never publishes
	// anything itself still serves the dependents a sibling's publication moves.
	l.baseAdoptionRelease = l.catalog.ObserveDedicatedBaseAdoptions(l.dedicatedBaseAdopted)
	if cfg.Idle.Enabled {
		l.logIdleSettings()
	}
	if cfg.Idle.Enabled || cfg.Coordinators.Parking {
		l.startParkLoop()
	}
	return l, nil
}

// dedicatedBaseAdopted wakes the checkouts that compose over a base that has
// just advanced.
//
// A dependent's commit layer is identified by the base it was built over
// (CheckoutCoordinator.commitIdentity carries the base's committed tree as the
// layer's lower_view_fingerprint), so an advanced base means every dependent in
// the family now has a layer whose identity names the previous one. Nothing told
// them: ensureCoordinator signals on the dependent's OWN head moving, and the
// base is not that. Without this they would find out on the 15-second poll at
// best, and in the unpublished regime — where the base identity is the owner
// checkout's head_tree — not at all until a reconciliation pass rewrote that row.
//
// Waking is all it does, and what the woken cycle then does is not the same in
// the two regimes graphBase serves. Where the primary HAS published a
// generation the dependent stays on the base it was built against — its routed
// pair still composes to its own tree exactly, so the cycle settles without
// building anything (CheckoutCoordinator.pinRoutedBase, the dependent pin) and
// the wake costs a sample and a few metadata reads. What it buys there is the
// rest of the cycle: the checkout's own HEAD, its working tree and its
// configuration are all re-checked, and a base advance is as good a moment as
// any to do it. Where the primary has NOT published one the base moves without
// any pointer moving with it, the old delta really does go stale, and the wake
// is the correctness path: the cycle recomposes over the tree it finds and
// flips its route only once the replacement is built, so the route keeps
// serving the pair it already holds until there is something coherent to
// replace it with. No new base is spliced under an old delta by this signal,
// and none is by the cycle it starts.
//
// The owner is skipped: it is the checkout the base was published FOR, and its
// own route is not composed over itself. Ref views are not signalled at all,
// and that is not an omission — RefViewManager resolves the base per selection
// (EnsureRefView reads it before the identity it keys on, ref_views.go), so it
// has no cached base to invalidate; what it does cache, the dependency cohort,
// is invalidated by the observation event that precedes publication.
func (l *CheckoutLifecycle) dedicatedBaseAdopted(event store_sqlite.DedicatedBaseAdoptionEvent) {
	if l == nil || !event.Advanced() {
		return
	}
	// The family's own committed base is now published: admit its builds even
	// while the global warmup latch is closed. This fires the admission channel
	// any deferred coordinator in the family is waiting on, so a worktree whose
	// base just landed is served without waiting for unrelated families.
	//
	// Only the family's CURRENT primary base makes its base servable. A
	// secondary graph can adopt first (a configured secondary checkout queued
	// ahead of its unpublished primary); marking the whole family ready on that
	// event would let a worktree compose over the primary's generation-zero
	// fallback and serve another checkout's uncommitted content. Gate the mark
	// on the adopted graph being the primary base, matching the catalog seed.
	// The epoch is read before the catalog: if SetPrimary replaces the primary
	// after this read, its reset bumps the epoch and the stale mark is refused.
	epoch := l.buildGate().FamilyReadinessEpoch(event.FamilyID)
	if graph, found, err := l.catalog.GetDedicatedGraph(context.Background(), event.GraphID); err == nil && found && graph.IsPrimaryBase {
		l.buildGate().MarkFamilyReady(event.FamilyID, epoch)
	}
	reason := fmt.Sprintf("committed base of %s advanced to generation %d",
		event.GraphID, event.Adoption.GenerationID)
	woken := l.PropagateBaseAdvance(event.FamilyID, event.Owner.CheckoutID,
		event.Adoption.GenerationID, event.Adoption.TreeOID, reason)
	l.logger.Debug("checkout lifecycle: committed base advanced",
		zap.String("graph", event.GraphID), zap.String("family", event.FamilyID),
		zap.Int64("generation", event.Adoption.GenerationID),
		zap.Int64("previous_generation", event.Adoption.PreviousGenerationID),
		zap.String("tree", event.Adoption.TreeOID),
		zap.Bool("head_advanced", event.Adoption.HeadAdvanced),
		zap.Int("dependents_signalled", woken))
}

// PropagateBaseAdvance tells every live coordinator in one family, skipping
// the named checkout, that the family's base advanced, and reports how many it
// signalled.
//
// The registry snapshot is taken under coordMu and the signals are sent outside
// it, as every other fan-out here does: Signal is buffered to one and never
// blocks, but a coordinator's own locks are not this lock's to wait behind. An
// empty familyID matches nothing — a fan-out that cannot name its family would
// otherwise wake every checkout in the daemon. A coordinator only NOTES the
// advance — no cycle, no sample, no build — and applies it on its next use
// (checkout_propagation.go), so nothing is signalled: the count is 0.
func (l *CheckoutLifecycle) PropagateBaseAdvance(
	familyID, skipCheckoutID string, generationID int64, treeOID, reason string,
) int {
	if l == nil || familyID == "" {
		return 0
	}
	l.coordMu.Lock()
	coordinators := make([]*CheckoutCoordinator, 0, len(l.coordinators))
	for checkoutID, coordinator := range l.coordinators {
		if coordinator == nil || checkoutID == skipCheckoutID || coordinator.familyID != familyID {
			continue
		}
		coordinators = append(coordinators, coordinator)
	}
	l.coordMu.Unlock()
	for _, coordinator := range coordinators {
		coordinator.NoteBaseAdvance(generationID, treeOID, reason)
	}
	return 0
}

// NoteCheckoutUse tells a live coordinator that a request is reading its
// checkout, so a base advance left pending for the next use is applied now;
// that costs nothing when nothing is pending. A checkout with no coordinator
// gets one: a parked checkout resumes (checkout_park.go), and a routed one left
// dormant at startup is started in the background once the daemon's start is
// over, because its route cannot tell that a file was saved while nothing
// watched the checkout. The request waits for neither.
func (l *CheckoutLifecycle) NoteCheckoutUse(checkoutID, reason string) {
	if l == nil || checkoutID == "" {
		return
	}
	now := l.clock()
	l.idle.noteUse(checkoutID, now)
	l.coordMu.Lock()
	coordinator := l.coordinators[checkoutID]
	_, parked := l.parked[checkoutID]
	if parking := l.parking[checkoutID]; parking != nil {
		parking.used = true
	}
	start := coordinator == nil && !parked && l.startDueLocked(checkoutID, now)
	l.coordMu.Unlock()
	switch {
	case parked:
		l.ActivateCheckout(checkoutID, "parked checkout used")
	case start:
		l.startCheckoutInBackground(checkoutID)
	default:
		coordinator.wantRebase(reason, true)
	}
}

// coordinatorStartRetry is how long after one use tried to start a checkout's
// coordinator the next use may try again.
const coordinatorStartRetry = defaultCheckoutPollInterval

// startDueLocked reports whether a use starts checkoutID's missing coordinator
// now, and records that it does. Nothing starts before the build gate opens at
// the end of the daemon's start: until then the committed bases may still be
// copied, and the coordinator would build a layer over the old base and make
// the copy of the new one step aside. Such a use is not recorded, so the first
// one afterwards starts the coordinator. A coordinator that cannot start costs
// its checkout's readers one try per coordinatorStartRetry. Caller holds
// coordMu.
func (l *CheckoutLifecycle) startDueLocked(checkoutID string, now time.Time) bool {
	if _, on := l.searchActivationWait(); !on || l.catalog == nil || l.mi == nil || !l.buildGate().IsOpen() {
		return false
	}
	if last, tried := l.useStarts[checkoutID]; tried && now.Sub(last) < coordinatorStartRetry {
		return false
	}
	if l.useStarts == nil {
		l.useStarts = map[string]time.Time{}
	}
	l.useStarts[checkoutID] = now
	return true
}

// CheckoutPropagationStats reports one live coordinator's propagation state;
// found is false when the checkout has no live coordinator.
func (l *CheckoutLifecycle) CheckoutPropagationStats(checkoutID string) (PropagationStats, bool) {
	if l == nil || checkoutID == "" {
		return PropagationStats{}, false
	}
	l.coordMu.Lock()
	coordinator := l.coordinators[checkoutID]
	l.coordMu.Unlock()
	if coordinator == nil {
		return PropagationStats{}, false
	}
	return coordinator.PropagationStats(), true
}

// SetWatcherSource installs the accessor for the live file watcher. The
// watcher is built during warmup, long after the lifecycle, so it is read
// through a function rather than captured. The accessor must return a nil
// interface — not a typed nil — while no watcher exists.
func (l *CheckoutLifecycle) SetWatcherSource(fn func() RepoWatcher) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.watcherFn = fn
	l.mu.Unlock()
}

// SetNotifier installs the session/analysis fan-out.
func (l *CheckoutLifecycle) SetNotifier(n LifecycleNotifier) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.notifier = n
	l.mu.Unlock()
}

// SetBuildGate installs the gate that holds view build work while the daemon
// warms up.
//
// It is read when a coordinator or a ref-view manager is built, so it has to
// be installed before anything starts one — the daemon does it before warmup,
// which is before the seeding that brings the first coordinator up. Nothing
// else is gated: registering a checkout, seeding the catalog, reading a route
// and serving a published generation all run exactly as they do without it.
func (l *CheckoutLifecycle) SetBuildGate(gate *ViewBuildGate) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.gate = gate
	l.mu.Unlock()
}

// buildGate reads the installed gate, nil when nothing gates builds here.
func (l *CheckoutLifecycle) buildGate() *ViewBuildGate {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.gate
}

// Reconciler returns the lifecycle's reconciler, nil when the store has no
// catalog.
func (l *CheckoutLifecycle) Reconciler() *reconcile.Reconciler {
	if l == nil {
		return nil
	}
	return l.rec
}

// --- registration -------------------------------------------------------

// RegisterResult is what one registration did.
type RegisterResult struct {
	// Prefix is the repo prefix the checkout registered under.
	Prefix string
	// Index is the first index's result, nil when the repository was
	// already tracked.
	Index *IndexResult
	// AlreadyTracked reports that the corpus already held this repository,
	// so only the identity and the side effects were brought up to date.
	AlreadyTracked bool
	// CheckoutID / Incarnation / FamilyID / GraphID are the catalog identity,
	// empty when the store has no catalog or git does not administer the path.
	CheckoutID  string
	Incarnation string
	FamilyID    string
	GraphID     string
	// CatalogErr is a registration failure that left the index in place.
	// It is reported rather than returned: the corpus is the user-visible
	// product of a track, and a catalog that could not record the identity
	// must not undo a successful index.
	CatalogErr error
}

// Register indexes a repository and records everything that follows from it.
//
// This is the one path behind every explicit track, whichever surface asked:
// index, family identity, checkout identity, tracking intent, dedicated-graph
// binding, watcher attach, config persist, family reconciliation, session
// invalidation. The source kind is the only thing that differs between
// surfaces.
//
// The reconciliation is what gives the repository's OTHER working copies their
// views. Tracking a repository is usually the first the daemon has heard of
// the worktrees beside it, and every one of them is an automatic checkout of
// the family this registration just gave a primary to.
func (l *CheckoutLifecycle) Register(
	ctx context.Context,
	entry config.RepoEntry,
	source store_sqlite.IntentSourceKind,
) (outcome RegisterResult, err error) {
	if l == nil || l.mi == nil {
		return RegisterResult{}, errors.New("indexer: checkout lifecycle is not wired")
	}
	defer func() {
		var collision *PrefixCollisionError
		if errors.As(err, &collision) {
			l.mi.logCollision(collision)
		}
	}()
	entry, err = l.prepareRegistrationEntry(ctx, entry, time.Now().Add(prefixOwnershipTimeout))
	if err != nil {
		return RegisterResult{}, err
	}
	absPath := entry.Path
	// Coalesce notifications only after side-effect-free admission preparation.
	defer l.beginBatch()()

	// The source tells a config reload's re-registration from a user's track.
	result, err := l.mi.TrackRepoCtx(WithIndexOrigin(ctx, "checkout_register_"+string(source)), entry)
	if err != nil {
		return RegisterResult{}, err
	}
	if l.afterRegisterTrack != nil {
		l.afterRegisterTrack()
	}
	out := RegisterResult{Index: result, AlreadyTracked: result == nil}
	requested := config.ResolvePrefix(entry)
	if result != nil && result.RepoPrefix != "" {
		requested = result.RepoPrefix
	}
	owner, err := l.mi.registeredOwnerForExactRoot(ctx, requested, absPath)
	if err != nil {
		return RegisterResult{}, err
	}
	releasePublication, err := l.mi.holdRepositoryRegistration(owner)
	if err != nil {
		return RegisterResult{}, err
	}
	defer releasePublication()
	out.Prefix = owner.prefix

	l.implicitRoots.Delete(out.Prefix)
	identity, catalogErr := l.recordCheckout(ctx, out.Prefix, absPath, source, false)
	out.CheckoutID, out.Incarnation = identity.checkoutID, identity.incarnation
	out.FamilyID, out.GraphID = identity.familyID, identity.graphID
	if catalogErr != nil {
		out.CatalogErr = catalogErr
		l.logger.Warn("checkout lifecycle: could not record the tracked checkout",
			zap.String("prefix", out.Prefix), zap.String("root", absPath), zap.Error(catalogErr))
	}

	l.attachWatcher(out.Prefix)
	configErr := l.flushConfig("track")
	releasePublication()
	_ = l.reconcileFamilyNow(ctx, out.FamilyID, absPath)
	l.notifyTrackedSetChanged()
	// The live registration is complete. A retry can flush the same entry
	// without re-indexing. Reload already got its intent from configuration.
	if configErr != nil && source != TrackSourceConfig {
		return out, fmt.Errorf("%w: %w", ErrTrackConfigPersistence, configErr)
	}
	return out, nil
}

// RecordImplicit records a checkout nobody asked for.
//
// The auto-index path indexes the working directory on its own initiative,
// so the checkout is real but the intent is not: the family, checkout and
// graph-binding rows are written, and no tracking intent is. The watcher and
// the session invalidation match an explicit registration, since an
// implicitly indexed repository is served exactly like any other.
//
// The tracked-repository list is deliberately NOT persisted. The indexer adds
// the path to the in-memory configuration, and writing that out would put an
// entry in the user's config file for a path nobody asked to track — which
// the next boot's seeding would read back as explicit configuration and mint a
// manual_config intent for, turning an intent-less observation into intent one
// restart later.
func (l *CheckoutLifecycle) RecordImplicit(ctx context.Context, root string) (err error) {
	if l == nil || l.mi == nil {
		return nil
	}
	defer func() {
		var collision *PrefixCollisionError
		if errors.As(err, &collision) {
			l.mi.logCollision(collision)
		}
	}()
	if root == "" {
		return fmt.Errorf("%w: empty implicit repository root", ErrCheckoutNotTracked)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve implicit root %s: %w", root, err)
	}
	owner, err := l.mi.registeredOwnerForExactRoot(ctx, config.ResolvePrefix(config.RepoEntry{Path: abs}), abs)
	if err != nil {
		return err
	}
	releasePublication, err := l.mi.holdRepositoryRegistration(owner)
	if err != nil {
		return err
	}
	defer releasePublication()
	prefix := owner.prefix
	root = abs
	defer l.beginBatch()()

	identity, err := l.recordCheckout(ctx, prefix, root, TrackSourceImplicit, false)
	if identity.checkoutID == "" {
		if meta := l.mi.GetMetadata(prefix); meta != nil {
			l.implicitRoots.Store(prefix, meta.RootPath)
		}
	}
	l.attachWatcherContext(ctx, prefix)
	releasePublication()
	_ = l.reconcileFamilyNow(ctx, identity.familyID, root)
	l.notifyTrackedSetChanged()
	return err
}

// checkoutIdentity is the catalog identity of one registered checkout.
type checkoutIdentity struct {
	familyID    string
	checkoutID  string
	incarnation string
	graphID     string
}

// recordCheckout writes the catalog rows one tracked root implies.
//
// seeding narrows it to a migration: an identity that already exists is left
// exactly as it is, so persisted clocks are honoured rather than reset and a
// second seeding pass writes the same rows as the first.
func (l *CheckoutLifecycle) recordCheckout(
	ctx context.Context,
	prefix, root string,
	source store_sqlite.IntentSourceKind,
	seeding bool,
) (checkoutIdentity, error) {
	if l.catalog == nil || prefix == "" {
		return checkoutIdentity{}, nil
	}
	if l.RepositoryAdmissionClosed(prefix) {
		return checkoutIdentity{}, graphview.ErrRepositoryAdmissionClosed
	}
	root = pathkey.CanonicalExistingRoot(root)
	inv, err := gitstate.Inventory(ctx, root)
	if err != nil {
		// A configured checkout can be offline at restart. Leave its
		// existing identity for the lifecycle sweep to reconcile.
		if seeding && ctx.Err() == nil {
			if _, statErr := os.Stat(root); errors.Is(statErr, os.ErrNotExist) {
				return checkoutIdentity{}, nil
			}
		}
		// A plain directory has no checkout identity but is still indexed.
		if gitcmd.RepositoryMissing(ctx, root, err) {
			return checkoutIdentity{}, nil
		}
		return checkoutIdentity{}, err
	}
	record := recordForRoot(inv, root)
	if record == nil || record.AdminName == "" {
		return checkoutIdentity{}, fmt.Errorf(
			"git does not list %s as a worktree of %s", root, inv.CommonDir)
	}

	now := l.clock()
	familyID := FamilyIDFor(inv.CommonDir)
	if err := l.upsertFamily(ctx, familyID, inv.CommonDir, now.Unix()); err != nil {
		return checkoutIdentity{}, err
	}

	identity := checkoutIdentity{familyID: familyID}
	existing, err := l.checkoutByAdminName(ctx, familyID, record.AdminName)
	if err != nil {
		return identity, err
	}
	switch {
	case existing != nil:
		identity.checkoutID, identity.incarnation = existing.CheckoutID, existing.Incarnation
		if !seeding {
			if err := l.confirmPresent(ctx, *existing, record, inv, now); err != nil {
				return identity, err
			}
			if source != TrackSourceImplicit {
				if err := l.claimDedicated(ctx, *existing, now); err != nil {
					return identity, err
				}
			}
		}
	default:
		minted, err := l.allocateCheckout(ctx, familyID, root, record, inv, now)
		if err != nil {
			return identity, err
		}
		identity.checkoutID, identity.incarnation = minted.CheckoutID, minted.Incarnation
		if source != TrackSourceImplicit {
			// An allocation that lost its guard adopted another actor's row,
			// which may be an automatic one.
			if err := l.claimDedicated(ctx, minted, now); err != nil {
				return identity, err
			}
		}
	}

	// A config entry may outlive an authorized demotion until its cleanup
	// worker removes the dedicated corpus. On restart that stale entry must not
	// resurrect the intent the durable transition already revoked.
	restoreExplicitIntent := source != TrackSourceImplicit &&
		(!seeding || existing == nil || existing.ActiveIntentTransitionID == "")
	if restoreExplicitIntent {
		intent := store_sqlite.TrackingIntent{
			IntentID:      uuid.NewV7().String(),
			CheckoutID:    identity.checkoutID,
			SourceKind:    source,
			SourceLocator: root,
			Active:        true,
			CreatedAt:     now.Unix(),
		}
		if err := l.catalog.UpsertTrackingIntent(ctx, intent); err != nil {
			return identity, err
		}
	}

	graphID, err := l.bindDedicatedGraph(ctx, familyID, identity.checkoutID, prefix)
	if err != nil {
		return identity, err
	}
	identity.graphID = graphID

	if err := l.recordPathEvidence(ctx, identity.checkoutID, root, now, seeding); err != nil {
		return identity, err
	}
	return identity, nil
}

// upsertFamily writes the family row, preserving the creation timestamp of
// one that already exists.
func (l *CheckoutLifecycle) upsertFamily(ctx context.Context, familyID, commonDir string, now int64) error {
	family := store_sqlite.RepositoryFamily{
		FamilyID:          familyID,
		CommonDirIdentity: commonDir,
		State:             reconcile.FamilyStateReady,
		CreatedAt:         now,
		LastSeen:          now,
	}
	existing, ok, err := l.catalog.GetRepositoryFamily(ctx, familyID)
	if err != nil {
		return err
	}
	if ok {
		// The primary epoch is a compare-and-set token; rewriting it here
		// would silently invalidate a promotion another actor is holding.
		family.CreatedAt = existing.CreatedAt
		family.PrimaryEpoch = existing.PrimaryEpoch
		family.DisplayRemote = existing.DisplayRemote
	}
	// A remembered "unknown family" must not outlive the family's row.
	defer l.invalidateCheckoutObservationVerdicts()
	return l.catalog.UpsertRepositoryFamily(ctx, family)
}

// checkoutByAdminName finds a family's checkout by the name git administers
// it under, which is the identity the lifecycle keys on.
func (l *CheckoutLifecycle) checkoutByAdminName(
	ctx context.Context, familyID, adminName string,
) (*store_sqlite.Checkout, error) {
	checkouts, err := l.catalog.ListCheckouts(ctx, familyID)
	if err != nil {
		return nil, err
	}
	for i := range checkouts {
		if checkouts[i].AdminName == adminName {
			return &checkouts[i], nil
		}
	}
	return nil, nil
}

// allocateCheckout mints a durable identity through the guarded allocator, so
// two surfaces racing to track the same working copy end with one row.
func (l *CheckoutLifecycle) allocateCheckout(
	ctx context.Context,
	familyID, root string,
	record *gitstate.WorktreeRecord,
	inv *gitstate.FamilyInventory,
	now time.Time,
) (store_sqlite.Checkout, error) {
	checkout := store_sqlite.Checkout{
		CheckoutID:     uuid.NewV7().String(),
		Incarnation:    uuid.NewV7().String(),
		FamilyID:       familyID,
		RootPath:       root,
		GitDir:         gitDirFor(inv, record),
		AdminName:      record.AdminName,
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeDedicated,
		EffectiveMode:  store_sqlite.CheckoutModeDedicated,
		Locked:         record.Locked,
		Prunable:       record.Prunable,
		HeadRef:        record.HEADRef,
		HeadCommit:     record.HEADOID,
		LastAccessible: now.Unix(),
		LastSeen:       now.Unix(),
	}
	err := l.catalog.AllocateCheckout(ctx, checkout)
	if err == nil {
		return checkout, nil
	}
	if !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
		return store_sqlite.Checkout{}, err
	}
	// Another actor allocated this administrative name first. Its row is the
	// identity; adopting it is what keeps one working copy to one identity.
	winner, lookupErr := l.checkoutByAdminName(ctx, familyID, record.AdminName)
	if lookupErr != nil {
		return store_sqlite.Checkout{}, lookupErr
	}
	if winner == nil {
		return store_sqlite.Checkout{}, err
	}
	return *winner, nil
}

// confirmPresent tells an existing identity that its root just answered.
//
// An explicit track is first-hand evidence of presence, so it clears both
// clocks the same way a reconciliation pass would: a path that was inside its
// removal grace must not be deleted moments after someone re-tracked it.
func (l *CheckoutLifecycle) confirmPresent(
	ctx context.Context,
	existing store_sqlite.Checkout,
	record *gitstate.WorktreeRecord,
	inv *gitstate.FamilyInventory,
	now time.Time,
) error {
	req := store_sqlite.UpdateCheckoutObservationRequest{
		CheckoutID:     existing.CheckoutID,
		Incarnation:    existing.Incarnation,
		State:          store_sqlite.CheckoutStateReady,
		RootPath:       record.Path,
		GitDir:         gitDirFor(inv, record),
		Locked:         record.Locked,
		Prunable:       record.Prunable,
		HeadRef:        record.HEADRef,
		HeadCommit:     record.HEADOID,
		HeadTree:       existing.HeadTree,
		LastAccessible: now.Unix(),
		LastSeen:       now.Unix(),
	}
	if err := l.catalog.UpdateCheckoutObservation(ctx, req); err != nil {
		if errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
			// Another actor re-keyed the row between the read and this
			// write. Its incarnation is the current one; the next pass
			// observes the path under it.
			return nil
		}
		return err
	}
	return nil
}

// claimDedicated makes an identity somebody has just tracked explicitly a
// dedicated checkout.
//
// A worktree the reconciler observed before anyone asked for it is minted
// automatic: it is served from the family's primary corpus through a composed
// view. An explicit track says the opposite — this working copy is to have a
// corpus of its own — and the mode is what the rest of the daemon reads to
// decide which of the two a checkout gets. Registering over an adopted
// identity without moving the mode would index the repository and then keep
// serving it from someone else's graph.
//
// A lost incarnation guard is not an error: another actor re-keyed the row, so
// the identity this registration read is not the current one and the next pass
// records the mode against the row that is.
func (l *CheckoutLifecycle) claimDedicated(
	ctx context.Context, existing store_sqlite.Checkout, now time.Time,
) error {
	if existing.DesiredMode == store_sqlite.CheckoutModeDedicated &&
		existing.EffectiveMode == store_sqlite.CheckoutModeDedicated {
		return nil
	}
	err := l.catalog.UpdateCheckoutState(ctx, store_sqlite.UpdateCheckoutStateRequest{
		CheckoutID:    existing.CheckoutID,
		Incarnation:   existing.Incarnation,
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated,
		LastSeen:      now.Unix(),
	})
	if errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
		return nil
	}
	return err
}

// releaseUnconfiguredBinding removes only abandoned, unpublished identity
// metadata. Configured and live owners are protected under the binding's prefix.
// The catalog guards publication and the exact row against intervening changes.
func (l *CheckoutLifecycle) releaseUnconfiguredBinding(ctx context.Context, binding store_sqlite.DedicatedGraph) error {
	owner, found, err := l.catalog.GetCheckout(ctx, binding.OwnerCheckoutID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: dedicated graph %s has no known owner", store_sqlite.ErrCatalogStaleGuard, binding.GraphID)
	}
	root := pathkey.CanonicalPath(owner.RootPath)
	if meta := l.mi.GetMetadata(binding.RepoPrefix); meta != nil &&
		(pathkey.SamePathIdentity(pathkey.CanonicalPath(meta.RootPath), root) || sameDirectory(meta.RootPath, root)) {
		return fmt.Errorf("%w: dedicated graph %s has a live owner", store_sqlite.ErrCatalogStaleGuard, binding.GraphID)
	}
	if l.cfgMgr == nil {
		return fmt.Errorf("%w: configured owners are unavailable", store_sqlite.ErrCatalogStaleGuard)
	}
	if configured := l.cfgMgr.RepoPathLookup()(root); configured != nil &&
		EffectiveRepoPrefix(l.cfgMgr, *configured) == binding.RepoPrefix {
		return fmt.Errorf("%w: dedicated graph %s has a configured owner", store_sqlite.ErrCatalogStaleGuard, binding.GraphID)
	}
	return l.catalog.DeleteUnpublishedDedicatedGraph(ctx, binding)
}

// bindDedicatedGraph binds a checkout to the repo prefix its nodes live
// under. Only the first graph ever admitted to an empty family becomes its
// primary automatically; batch admissions put default-branch checkouts first
// (orderDefaultBranchFirst) so that graph is the default branch's when they
// can. A later graph never takes the role over, whatever its branch: the
// families listing flags a primary off the default branch and points to
// set-primary instead. A family that still owns independent dedicated
// graphs after primary retirement deliberately stays without a primary until
// an explicit primary selection moves that role.
func (l *CheckoutLifecycle) bindDedicatedGraph(
	ctx context.Context, familyID, checkoutID, prefix string,
) (string, error) {
	if checkoutID == "" {
		return "", nil
	}
	reuseOwner := func() (string, bool, error) {
		existing, found, err := l.catalog.GetDedicatedGraphByOwner(ctx, checkoutID)
		if err != nil || !found {
			return "", found, err
		}
		if existing.FamilyID != familyID {
			return "", true, fmt.Errorf(
				"%w: checkout %s already owns dedicated graph %s in family %s",
				store_sqlite.ErrCatalogStaleGuard, checkoutID, existing.GraphID, existing.FamilyID,
			)
		}
		if existing.RepoPrefix != prefix && l.cfgMgr != nil {
			owner, found, err := l.catalog.GetCheckout(ctx, checkoutID)
			if err != nil {
				return "", true, err
			}
			// Keep stable bindings across an unopposed rename, but not when
			// config assigns the previous prefix to another checkout.
			for _, entry := range l.cfgMgr.Global().ReposSnapshot() {
				if !found || EffectiveRepoPrefix(l.cfgMgr, entry) != existing.RepoPrefix ||
					pathkey.SamePathIdentity(pathkey.CanonicalPath(entry.Path), owner.RootPath) || sameDirectory(entry.Path, owner.RootPath) {
					continue
				}
				if err := l.releaseUnconfiguredBinding(ctx, existing); err != nil {
					return "", true, err
				}
				return "", false, nil
			}
		}
		if err := l.RegisterRepositoryOwner(ctx, existing.GraphID); err != nil {
			return "", true, err
		}
		// Inside the closure, so every path that reuses an existing binding
		// carries it: the ordinary one below, and the two the UpsertDedicatedGraph
		// error and retry arms take. A registration here is not always a no-op —
		// a process that restarted over an existing catalog binding registers the
		// owner for the FIRST time on this path, which is the transition that
		// turns a member every description refused into a describable one.
		l.invalidateDependencyCohortsForPrefix(prefix, "repository owner registered")
		return existing.GraphID, true, nil
	}
	if graphID, found, err := reuseOwner(); found || err != nil {
		return graphID, err
	}

	graphID := GraphIDFor(prefix)
	existing, found, err := l.catalog.GetDedicatedGraph(ctx, graphID)
	if err != nil {
		return "", err
	}
	if found && (existing.OwnerCheckoutID != checkoutID || existing.FamilyID != familyID) {
		if err := l.releaseUnconfiguredBinding(ctx, existing); err != nil {
			return "", err
		}
	}
	graphs, err := l.catalog.ListDedicatedGraphs(ctx, familyID)
	if err != nil {
		return "", err
	}
	row := store_sqlite.DedicatedGraph{
		GraphID:         graphID,
		OwnerCheckoutID: checkoutID,
		RepoPrefix:      prefix,
		FamilyID:        familyID,
		IsPrimaryBase:   len(graphs) == 0,
		State:           reconcile.GraphStateReady,
	}
	if err := l.catalog.UpsertDedicatedGraph(ctx, row); err != nil {
		if boundGraphID, found, lookupErr := reuseOwner(); found || lookupErr != nil {
			return boundGraphID, lookupErr
		}
		if !row.IsPrimaryBase {
			return "", err
		}
		// A concurrent registration won the family's primary slot; the
		// partial unique index is what refused this one. Bind as an
		// ordinary dedicated graph instead.
		row.IsPrimaryBase = false
		if retryErr := l.catalog.UpsertDedicatedGraph(ctx, row); retryErr != nil {
			if boundGraphID, found, lookupErr := reuseOwner(); found || lookupErr != nil {
				return boundGraphID, lookupErr
			}
			return "", retryErr
		}
	}
	if err := l.RegisterRepositoryOwner(ctx, graphID); err != nil {
		return "", err
	}
	// The registration is the moment the cohort changes: a repository that was
	// tracked but had no registered owner refused every description that named
	// it, and one that did not exist at all was not an input. Both leave every
	// in-scope consumer holding an answer that is no longer the current one.
	l.invalidateDependencyCohortsForPrefix(prefix, "dedicated graph bound and its owner registered")
	return graphID, nil
}

// recordPathEvidence stores the filesystem sample a later removal has to be
// compared against. Without it a vanished root can never be told apart from
// an unmounted volume, so the checkout would sit in availability grace
// forever instead of being cleaned up.
//
// A seeding pass never overwrites an existing sample: the stored one is the
// older observation, and the removal test wants the sample from when the root
// was last known good.
func (l *CheckoutLifecycle) recordPathEvidence(
	ctx context.Context, checkoutID, root string, now time.Time, seeding bool,
) error {
	if checkoutID == "" {
		return nil
	}
	stored, present, err := l.catalog.GetCheckoutPathEvidence(ctx, checkoutID)
	if err != nil {
		return err
	}
	if present && seeding {
		return nil
	}
	fresh := reconcile.SampledPathEvidence(gitstate.SamplePathEvidence(root))
	return l.catalog.UpsertCheckoutPathEvidence(ctx,
		fresh.CatalogRow(checkoutID, now.Unix(), stored.SampleGeneration+1))
}

// --- forgetting ---------------------------------------------------------

// UntrackResult is what one explicit forget did.
type UntrackResult struct {
	Prefix     string
	CheckoutID string
	// TransitionID names a durable demotion. It is empty for immediate
	// eviction, forget, and primary-closure plans.
	TransitionID string
	// Pending reports that a lifecycle-owned demotion worker is still running
	// or left its durable transition available for a retry.
	Pending      bool
	NodesRemoved int
	EdgesRemoved int
	// Revoked names the intent sources that were withdrawn.
	Revoked []string
	// Dependents is the preview of what the untrack took with it.
	Dependents []reconcile.Dependent
	// Plan is the transaction that ran.
	Plan UntrackPlan
	// Demoted reports that the checkout kept its identity and moved to the
	// family's automatic lane instead of being removed.
	Demoted bool
}

// Untrack stops tracking one checkout, whichever surface asked.
//
// What that means depends on what the family can still serve the checkout
// from, so the plan is read from the catalog first and executed second — see
// PreviewUntrack, which is the same decision and the payload a caller renders
// before asking.
//
// The order inside every plan is the point: every revocable tracking intent is
// withdrawn first (a non-revocable one aborts before anything is torn down),
// then the transaction runs under the checkout's incarnation — or the family's
// primary epoch — and drives the cleanup hooks, so the same sequence happens no
// matter who called.
func (l *CheckoutLifecycle) Untrack(ctx context.Context, pathOrPrefix string) (UntrackResult, error) {
	preview, err := l.PreviewUntrack(ctx, pathOrPrefix)
	if err != nil {
		return UntrackResult{}, err
	}
	return l.ApplyUntrack(ctx, preview)
}

// ApplyUntrack executes one previewed plan.
//
// It is separate from PreviewUntrack because the destructive plans are shown
// before they are run: a caller renders the preview, asks, and then hands the
// same value back here — so what a user confirmed and what happens are one
// decision rather than two reads of a catalog that may have moved between
// them. The guards inside each plan are what catch a catalog that did.
//
// The first of those guards is the identity itself. A checkout that was
// re-keyed between the preview and the confirm is a different incarnation of
// the path, and the plan the caller was shown was decided against the one it
// replaced — so the confirm refuses rather than demoting or forgetting an
// identity nobody was asked about. Nothing has been revoked at that point.
func (l *CheckoutLifecycle) ApplyUntrack(ctx context.Context, preview UntrackPreview) (UntrackResult, error) {
	// Untracking changes what discovery may answer for its paths.
	defer l.invalidateCheckoutObservationVerdicts()
	return l.applyUntrack(ctx, preview, true)
}

// StartApplyUntrack durably admits a demotion and returns once its daemon-owned
// worker is scheduled. Plans without a durable mode transition remain
// synchronous. ApplyUntrack is the wait-by-default compatibility wrapper.
func (l *CheckoutLifecycle) StartApplyUntrack(ctx context.Context, preview UntrackPreview) (UntrackResult, error) {
	return l.applyUntrack(ctx, preview, false)
}

func (l *CheckoutLifecycle) applyUntrack(
	ctx context.Context, preview UntrackPreview, wait bool,
) (UntrackResult, error) {
	out := UntrackResult{
		Prefix:     preview.Prefix,
		CheckoutID: preview.CheckoutID,
		Plan:       preview.Plan,
		Dependents: preview.Closure,
	}
	if preview.Plan == UntrackPlanEvict {
		// No catalog identity: a store without a catalog, or a directory git
		// does not administer. The side effects are the same ones the hooks
		// run, in the same order.
		var err error
		out.NodesRemoved, out.EdgesRemoved, err = l.evictRepo(ctx, preview.Prefix)
		if err != nil {
			return out, err
		}
		return out, nil
	}
	if preview.Plan == UntrackPlanBlocked {
		return out, blockedUntrack(preview)
	}

	checkout, err := l.checkoutStateOf(ctx, preview.CheckoutID)
	if err != nil {
		return out, err
	}
	if preview.Incarnation != "" && checkout.Incarnation != preview.Incarnation {
		return out, fmt.Errorf(
			"%w: checkout %s was re-keyed between the preview and the confirm; preview the untrack again",
			store_sqlite.ErrCatalogStaleGuard, untrackTargetLabel(preview.Prefix, &checkout))
	}

	if preview.Plan == UntrackPlanAlreadyAutomatic || preview.Plan == UntrackPlanDemote && automaticUntrackTarget(checkout) {
		if !automaticUntrackTarget(checkout) {
			return out, fmt.Errorf("%w: checkout %s is no longer automatic; preview the untrack again",
				store_sqlite.ErrCatalogStaleGuard, checkout.CheckoutID)
		}
		// Confirm it is not the primary before treating an old demote preview
		// as an idempotent retry. Do not start cleanup or revoke new intents.
		owned, found, err := l.catalog.GetDedicatedGraphByOwner(ctx, checkout.CheckoutID)
		if err != nil {
			return out, err
		}
		if found && owned.IsPrimaryBase {
			return out, fmt.Errorf("%w: checkout %s now owns the primary; preview the untrack again",
				ErrUntrackBlocked, checkout.CheckoutID)
		}
		out.Plan = UntrackPlanAlreadyAutomatic
		out.Dependents = nil
		return out, nil
	}

	// The demote plan is the one whose precondition is a pair of rows rather
	// than the checkout's own, so it is re-asked here — before anything is
	// revoked, so a refusal leaves the tracked set exactly as the preview
	// found it.
	var owned, primary *store_sqlite.DedicatedGraph
	if preview.Plan == UntrackPlanDemote {
		if owned, primary, err = l.familyGraphsFor(ctx, checkout); err != nil {
			return out, err
		}
		if err := demotableNow(checkout, preview.Prefix, owned, primary); err != nil {
			return out, err
		}
	}

	// The eviction happens inside the cleanup sagas, so capture the last index
	// before authorizing one. Authorization is the first write: its catalog
	// transaction rechecks every preview guard, preflights every active intent,
	// then revokes revocable intent and records either the cleanup journal or
	// the demotion transition atomically.
	before := l.mi.GetMetadata(preview.Prefix)
	opCtx := context.WithoutCancel(ctx)
	appendRevoked := func(revocation reconcile.IntentRevocation) {
		for _, intent := range revocation.Revoked {
			out.Revoked = append(out.Revoked, string(intent.SourceKind))
		}
	}

	switch preview.Plan {
	case UntrackPlanDemote:
		ownedGraphID := ""
		if owned != nil {
			ownedGraphID = owned.GraphID
		}
		authorization, err := l.rec.AuthorizeDemotion(
			opCtx, checkout, ownedGraphID, primary.GraphID, preview.PrimaryEpoch)
		appendRevoked(authorization.Revocation)
		if err != nil {
			return out, err
		}
		out.TransitionID = authorization.Transition.TransitionID
		run := l.scheduleModeTransition(authorization.Transition)
		if !wait {
			out.Pending = true
			return out, nil
		}
		outcome, waitErr := waitModeTransition(ctx, run)
		if waitErr != nil {
			out.Pending = true
			return out, waitErr
		}
		if outcome.err != nil {
			out.Pending = true
			return repositoryCleanupUntrackResult(out, outcome.err)
		}
		out.Demoted = outcome.demoted
	case UntrackPlanPrimaryClosure:
		revocation, err := l.rec.RetirePrimaryClosureExplicit(
			opCtx, preview.GraphID, checkout.CheckoutID, checkout.Incarnation,
			checkout.FamilyID, preview.PrimaryEpoch)
		appendRevoked(revocation)
		if err != nil {
			return repositoryCleanupUntrackResult(out, err)
		}
	case UntrackPlanForget:
		revocation, err := l.rec.ForgetCheckoutExplicit(
			opCtx, checkout.CheckoutID, checkout.Incarnation,
			checkout.FamilyID, preview.GraphID)
		appendRevoked(revocation)
		if err != nil {
			return repositoryCleanupUntrackResult(out, err)
		}
	default:
		return out, fmt.Errorf("indexer: unsupported untrack plan %q", preview.Plan)
	}

	if preview.Prefix == "" {
		return out, nil
	}
	// Do not let the no-binding fallback bypass a still-owned cleanup lane.
	// Prefix/owner reuse remains fenced through the enclosing saga journal
	// and any demotion transition, not merely through graph-row deletion.
	pending, finalizeErr := l.finalizeRepositoryCleanups(opCtx, preview.Prefix)
	if finalizeErr != nil {
		return out, finalizeErr
	}
	if pending {
		out.Pending = true
		return out, nil
	}
	if before != nil {
		out.NodesRemoved, out.EdgesRemoved = before.NodeCount, before.EdgeCount
	}
	// The sagas evict through ReleaseGraph. A checkout that never had a
	// graph binding still has to leave the corpus.
	if l.mi.GetMetadata(preview.Prefix) != nil {
		removedNodes, removedEdges, err := l.evictRepo(ctx, preview.Prefix)
		out.NodesRemoved = removedNodes
		out.EdgesRemoved = removedEdges
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// familyGraphsFor reads the graph a checkout owns and its family's primary,
// which is the pair every mode change is decided against.
func (l *CheckoutLifecycle) familyGraphsFor(
	ctx context.Context, checkout store_sqlite.Checkout,
) (owned, primary *store_sqlite.DedicatedGraph, err error) {
	graphs, err := l.catalog.ListDedicatedGraphs(ctx, checkout.FamilyID)
	if err != nil {
		return nil, nil, err
	}
	for i := range graphs {
		if graphs[i].OwnerCheckoutID == checkout.CheckoutID {
			owned = &graphs[i]
		}
		if graphs[i].IsPrimaryBase {
			primary = &graphs[i]
		}
	}
	return owned, primary, nil
}

// dedicatedBaseConsumers reports whether anything can read one dedicated
// graph's committed base yet, and names the census it answered from.
//
// A committed base is a full index of a committed tree — the single largest
// write a warm daemon makes — and the OWNER is not one of its readers. The
// owning repository's own request route stays on legacy generation 0 (the
// declared limitation stated on dedicated_base_startup.go's header and on this
// file's base-advance fan-out), so a published base exists for exactly two
// consumers, both of which key a layer on an immutable lower snapshot:
//
//   - a DEPENDENT checkout — a non-owner checkout in the family served from the
//     family's primary corpus. applyCoordinators gives a coordinator to exactly
//     those (EffectiveMode == CheckoutModeAutomatic) and withdraws the route of
//     every other one, and a coordinator's commit layer is what composes over
//     the base (CheckoutCoordinator.primaryBase -> graphBase);
//   - a REF VIEW rooted in this graph. RefViewManager.base resolves its lower
//     snapshot through the same graphBase, so a named view is a reader of the
//     base whether or not any checkout is.
//
// A steady dedicated sibling serves its own corpus. Count a switch back
// to automatic mode from the recorded intent, before its route is installed.
// A checkout being forgotten or retired with the primary is not returning.
//
// It is a CENSUS OF CATALOG ROWS, not of live coordinators. A worktree the
// startup inventory left dormant has a durable row and no coordinator
// (TestDormancyColdFanoutInstallsNoAutomaticCoordinators); it is woken by a
// selection, and making that selection pay for a whole committed base first is
// the latency this census exists to keep off the wake-up path.
func (l *CheckoutLifecycle) dedicatedBaseConsumers(
	ctx context.Context, graph store_sqlite.DedicatedGraph,
) (bool, error) {
	if l == nil || l.catalog == nil {
		return false, nil
	}
	return l.catalog.DedicatedBaseConsumers(ctx, graph)
}

// requestDedicatedBase asks the committed-base publisher for one repository's
// base because a consumer now needs one.
//
// It is the ON-DEMAND half of the consumer gate. The startup publisher and the
// live advance trigger both refuse to publish for a family with no reader
// (InitialBasePublisher.publish's "no dependent checkout" skip), so the
// publication a dependent needs has to be asked for at the moment the dependent
// first notices there is none — which is CheckoutCoordinator.primaryBase's
// unpublished arm, wired here through buildCoordinator.
//
// It NEVER publishes on the caller's goroutine: RequestBase appends to the
// publisher's single pending list, so the one committed-base build at a time
// invariant holds whichever door asked. It reports whether the request was
// accepted; a daemon with no publisher installed (a non-sqlite backend, a stack
// with no lifecycle) accepts nothing, and the dependent stays in the legacy
// regime, which is exactly where it was before.
func (l *CheckoutLifecycle) requestDedicatedBase(repoPrefix, reason string) bool {
	if l == nil || repoPrefix == "" {
		return false
	}
	publisher := dedicatedBaseAdvanceTriggerFor(l.mi).owner()
	if publisher == nil {
		return false
	}
	if !publisher.RequestBase(repoPrefix) {
		return false
	}
	if l.logger != nil {
		l.logger.Debug("checkout lifecycle: a dependent asked for the family's committed base",
			zap.String("repo", repoPrefix), zap.String("reason", reason))
	}
	return true
}

// demotableNow re-asks, at confirm time, the question the demote plan was
// chosen by: is the checkout's own graph still not the family's base, and is a
// different ready primary still there to serve it from.
//
// Both are catalog rows another actor can move between the preview and the
// confirm, and the demotion cannot survive either of them moving. Rehoming onto
// a primary that has gone leaves the checkout automatic with nothing under it;
// rehoming onto its OWN graph — the case where that graph became the primary —
// flips the checkout to automatic and then cannot retire the corpus it is being
// served from, leaving a family whose base is owned by an automatic checkout.
func demotableNow(
	checkout store_sqlite.Checkout, prefix string, owned, primary *store_sqlite.DedicatedGraph,
) error {
	var blockers []string
	if owned != nil && owned.IsPrimaryBase {
		blockers = append(blockers, "graph "+owned.GraphID+
			" has become the primary base of family "+checkout.FamilyID+" since the preview")
	}
	if primary == nil || primary.OwnerCheckoutID == checkout.CheckoutID ||
		primary.State != reconcile.GraphStateReady {
		blockers = append(blockers, "family "+checkout.FamilyID+
			" has no other ready primary corpus to serve this checkout from")
	}
	if len(blockers) == 0 {
		return nil
	}
	blockers = append(blockers, "preview the untrack again to see what it would do now")
	return fmt.Errorf("%w: %s: %s", ErrUntrackBlocked, untrackTargetLabel(prefix, &checkout), strings.Join(blockers, "; "))
}

// --- reload -------------------------------------------------------------

// ReloadError describes one repository-scoped failure from ApplyReload.
type ReloadError struct {
	Repo    string `json:"repo,omitempty"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

// ReloadResult counts what one configuration reload did.
type ReloadResult struct {
	Added int
	// Removed counts entries retired from the tracked set.
	Removed int
	// Pending counts entries whose removal was recorded as an intent
	// transition instead of being applied, and retired entries whose payload
	// purge is still waiting for its readers and producers to drain.
	Pending int
	// Refreshed is the number of tracked repositories whose per-repo config
	// was re-read.
	Refreshed int
	// Errors lists registration, owner-transfer, catalog-read and retirement
	// failures that did not abort the reload.
	Errors []string
	// ErrorDetails carries structured repository identifiers alongside newly
	// returned reload errors so callers do not have to parse names out of
	// message text.
	ErrorDetails []ReloadError
}

// ApplyReload brings the tracked set in line with the configuration file.
//
// Additions go through the registration helper, so a repository added by
// editing the config gets the same identity, watcher and invalidation an
// explicit track would have given it. Removals go through the reconciler's
// retirement rule rather than a direct eviction: an entry that cannot be
// dropped safely records a pending transition and stays, which is what stops
// a configuration edit from silently deleting a corpus.
func (l *CheckoutLifecycle) ApplyReload(ctx context.Context) (ReloadResult, error) {
	if l == nil || l.mi == nil || l.cfgMgr == nil {
		return ReloadResult{}, errors.New("indexer: checkout lifecycle is not wired for reload")
	}
	// One fan-out for the whole diff: every add and every removal below
	// changes the tracked set, and telling the sessions after each one would
	// pay for the same answer as many times as the diff is long.
	defer l.beginBatch()()

	out := ReloadResult{Refreshed: l.mi.RefreshRepoConfigs()}
	if out.Refreshed > 0 {
		// A refreshed repository configuration moves the config sections the
		// cohort digests (artifacts, semantic/LSP, workspace/project,
		// source-selection), and which repository's sections moved is not
		// reported here — so every live consumer re-describes once.
		l.invalidateAllDependencyCohorts("repository configuration reloaded")
	}

	// Match configured entries to tracked instances by ROOT PATH. A worktree
	// tracked as an independent instance registers under a derived prefix, so
	// a recomputed prefix would not recognise it as wanted.
	trackedByRoot := map[string]string{}
	for prefix, meta := range l.mi.AllMetadata() {
		if meta != nil {
			trackedByRoot[pathkey.CanonicalExistingRoot(meta.RootPath)] = prefix
		}
	}

	wanted, migrationErr := l.RecoverPublishedBareOwners(ctx)
	if wanted == nil {
		return out, migrationErr
	}
	var reloadErrs []error
	var reloadDetails []ReloadError
	addReloadErr := func(repo, path string, err error) {
		reloadErrs = append(reloadErrs, err)
		reloadDetails = append(reloadDetails, ReloadError{
			Repo:    repo,
			Path:    path,
			Message: err.Error(),
		})
	}
	if migrationErr != nil {
		addReloadErr("", "", migrationErr)
	}
	pending := make(map[string]bool, len(wanted))
	for prefix := range wanted {
		pending[prefix] = true
		out.Pending++
	}
	// A new family's first registration takes its primary, so the checkouts
	// on the default branch register first.
	configured := orderDefaultBranchFirst(l.cfgMgr.Global().ReposSnapshot())
	for i, entry := range configured {
		if pending[config.ResolvePrefix(entry)] {
			continue
		}
		// A configured bare repository root is tracked as its HEAD worktree
		// under the bare entry's prefix — the same mapping warmup and
		// registration apply. One that cannot be mapped right now keeps the
		// prefix it already has; one whose worktree is configured on its own
		// is that entry's business.
		if mapped, ok, mapErr := l.mi.mapBareRootEntry(ctx, entry); mapErr != nil {
			wanted[config.ResolvePrefix(entry)] = true
			continue
		} else if ok {
			if configuredElsewhere(configured, i, mapped.Path) {
				continue
			}
			entry = mapped
		}
		abs, err := filepath.Abs(entry.Path)
		if err != nil {
			abs = entry.Path
		}
		if prefix, ok := trackedByRoot[pathkey.CanonicalExistingRoot(abs)]; ok {
			wanted[prefix] = true
			continue
		}
		wanted[config.ResolvePrefix(entry)] = true
		res, err := l.Register(ctx, entry, TrackSourceConfig)
		if res.Prefix != "" {
			wanted[res.Prefix] = true
		}
		if err = errors.Join(err, res.CatalogErr); err != nil {
			repoID := res.Prefix
			if repoID == "" {
				repoID = config.ResolvePrefix(entry)
			}
			addReloadErr(repoID, abs, err)
			l.logger.Warn("reload: track failed",
				zap.String("path", entry.Path), zap.Error(err))
			continue
		}
		out.Added++
	}

	for prefix, meta := range l.mi.AllMetadata() {
		if wanted[prefix] {
			continue
		}
		if l.RepositoryAdmissionClosed(prefix) {
			continue // Durable cleanup already owns this repository's removal.
		}
		if l.mi.GetMetadata(prefix) == nil {
			// A cleanup purged it after the listing above. The purge drops the
			// metadata before finalize reopens admission, so in this order a
			// purge that lands between the two checks is still seen.
			continue
		}
		if root, implicit := l.implicitRoots.Load(prefix); implicit && meta != nil &&
			pathkey.SamePathIdentity(root.(string), meta.RootPath) {
			continue
		}
		// An implicit observation never came from the config file. Its absence
		// after reload is not a removal request, so do not mint a retirement.
		checkout, err := l.checkoutForPrefix(ctx, prefix)
		if err != nil {
			addReloadErr(prefix, "", fmt.Errorf("read checkout of %s: %w", prefix, err))
			l.logger.Warn("reload: read checkout failed",
				zap.String("prefix", prefix), zap.Error(err))
			continue
		}
		if checkout != nil {
			intents, err := l.catalog.ListTrackingIntents(ctx, checkout.CheckoutID)
			if err != nil {
				addReloadErr(prefix, "", fmt.Errorf("read tracking intents of %s: %w", prefix, err))
				l.logger.Warn("reload: read tracking intents failed",
					zap.String("prefix", prefix), zap.Error(err))
				continue
			}
			if len(intents) == 0 {
				continue
			}
		}
		outcome, err := l.retireOnReload(ctx, prefix)
		if onlyRepositoryCleanupPending(err) {
			// The checkout is withdrawn and its forget saga is journaled; a
			// reader, or a producer the registration started, still owns
			// payload, and the cleanup runtime finishes the purge once it
			// drains. Until then the root is still being retired: the same
			// deferral Untrack reports as Pending.
			out.Pending++
			continue
		}
		if err != nil {
			addReloadErr(prefix, "", fmt.Errorf("retire %s: %w", prefix, err))
			l.logger.Warn("reload: retire failed",
				zap.String("prefix", prefix), zap.Error(err))
			continue
		}
		switch outcome {
		case reconcile.OutcomeTransitionPending:
			out.Pending++
		default:
			out.Removed++
		}
	}
	// A failed or missing repository never entered AllMetadata, so the loop
	// above cannot see its removal. Drop its unavailable load record once its
	// root leaves configuration so sessions stop seeing repo_unavailable.
	if l.mi.PruneUnconfiguredRepoLoads(configured) {
		l.notifyTrackedSetChanged()
	}
	for _, err := range reloadErrs {
		out.Errors = append(out.Errors, err.Error())
	}
	if len(reloadDetails) > 0 {
		out.ErrorDetails = reloadDetails
	}
	return out, nil
}

// retireOnReload applies the reconciler's retirement rule to one prefix that
// left the configuration.
func (l *CheckoutLifecycle) retireOnReload(ctx context.Context, prefix string) (reconcile.RetireOutcome, error) {
	checkout, err := l.checkoutForPrefix(ctx, prefix)
	if err != nil {
		return "", err
	}
	if checkout == nil {
		// No identity to reason about — a store without a catalog, or a
		// directory git does not administer. Keeping the pre-catalog
		// behaviour is what stops such a repository from becoming
		// impossible to remove.
		if _, _, err := l.evictRepo(ctx, prefix, reconcile.CauseReloadRemoved); err != nil {
			return "", err
		}
		return reconcile.OutcomeForgotten, nil
	}
	outcome, err := l.rec.RetireCheckout(ctx, checkout.CheckoutID, checkout.Incarnation, "reload_removed_from_config")
	if err != nil {
		return "", err
	}
	if outcome == reconcile.OutcomeForgotten && l.mi.GetMetadata(prefix) != nil {
		if _, _, err := l.evictRepo(ctx, prefix, reconcile.CauseReloadRemoved); err != nil {
			return outcome, err
		}
	}
	return outcome, nil
}

// --- periodic sweep -----------------------------------------------------

// SweepReport is one janitor pass over every family the daemon knows.
type SweepReport struct {
	// Families is the number of families reconciled.
	Families int
	// Reports are the per-family verdicts, in the order they were taken.
	Reports []reconcile.FamilyReport
	// Removed counts checkouts the pass forgot or retired.
	Removed int
	// Coordinators is how many automatic checkouts hold a live coordinator
	// once the pass has applied the dispositions it read.
	Coordinators int
	// Retired counts payload generations the pass collected that an earlier
	// offer could not: the ones a coordinator's own retire was refused for,
	// and the ones a checkout that stopped being served left behind.
	Retired int
	// RefViewsRetired counts ref-view generations the retention bounds
	// collected. They are counted apart from Retired because nothing else
	// would ever offer them: a ref view belongs to no checkout.
	RefViewsRetired int
	// CoordinatorStartFailures states why the checkouts that have no build
	// loop have none. The pass itself is what tried to start them
	// (applyCoordinators below), so the reasons it carries are this pass's,
	// and a checkout that recovered a loop has dropped out of them. Empty is
	// the ordinary answer: every checkout that was asked for a coordinator
	// either got one or is still waiting on its primary.
	CoordinatorStartFailures []CoordinatorStartFailure
}

// Sweep resumes unfinished cleanups and reconciles every known family.
//
// It replaces the old "the directory is gone, evict it" check. That test
// could not tell a deleted worktree from an unmounted volume, so it had to be
// narrowed to linked worktrees to be safe at all; the reconciler decides on
// evidence and two separate clocks, which is what lets it act on any checkout
// without risking a corpus over a transient stat failure.
func (l *CheckoutLifecycle) Sweep(ctx context.Context) (SweepReport, error) {
	return l.sweep(ctx, true)
}

// SweepDeferredRetirement performs the janitor's topology and cleanup work but
// leaves payload retirement to the bounded daemon retirement worker.
func (l *CheckoutLifecycle) SweepDeferredRetirement(ctx context.Context) (SweepReport, error) {
	return l.sweep(ctx, false)
}

func (l *CheckoutLifecycle) sweep(ctx context.Context, retirePayload bool) (SweepReport, error) {
	var out SweepReport
	if l == nil || l.rec == nil {
		return out, nil
	}
	// One fan-out for the whole sweep, however many families it touches.
	defer l.beginBatch()()

	var errs []error
	// A teardown still waiting on a reader is the cleanup runtime's to finish.
	if err := l.rec.Resume(ctx); err != nil && !onlyRepositoryCleanupPending(err) {
		errs = append(errs, err)
	}
	if _, err := l.resumeModeTransitions(ctx); err != nil {
		errs = append(errs, err)
	}
	for _, fam := range l.knownFamilies(ctx) {
		report, err := l.reconcileCatalogFamily(ctx, fam.familyID, fam.probeDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("family %s: %w", fam.familyID, err))
			continue
		}
		out.Families++
		out.Reports = append(out.Reports, report)
		l.scheduleFamilyRetry(report)
		for _, checkout := range report.Checkouts {
			switch checkout.Action {
			case reconcile.ActionForgotten, reconcile.ActionPrimaryClosureRetired:
				out.Removed++
			}
		}
		l.applyCoordinators(ctx, report)
	}
	out.Coordinators = l.liveCoordinators("")
	// Read after applyCoordinators, so the reasons are the ones this pass
	// either recorded or retracted rather than the ones it inherited.
	out.CoordinatorStartFailures = l.CoordinatorStartFailures()
	if retirePayload {
		out.Retired = l.sweepRetirements(ctx)
		out.RefViewsRetired = l.sweepRefViewRetention(ctx)
		// Record a last-selector departure in this pass without crediting a
		// ref eviction to ordinary retirement or repeating the payload scan.
		if len(errs) == 0 {
			if err := l.sweepUnusedDedicatedBase(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		l.queueRefViewRetirements(ctx)
	}
	recordSweepGauges(out)
	if out.Removed > 0 {
		// The cleanup hooks drop the removed repositories from the in-memory
		// configuration; without this the removal is forgotten on restart.
		l.saveConfig("janitor")
		l.notifyTrackedSetChanged()
	}
	return out, errors.Join(errs...)
}

// recordSweepGauges sets the levels only a whole-population pass can know.
//
// The two grace clocks are the ones that matter operationally: a checkout in
// availability grace is one whose layers are about to be purged, and one in
// removal grace is one about to be forgotten. Both are counted from the states
// the pass just wrote, so the gauge is as current as the sweep that set it and
// never drifts the way an incrementally maintained level would.
func recordSweepGauges(report SweepReport) {
	availability, removal := 0, 0
	for _, family := range report.Reports {
		for _, checkout := range family.Checkouts {
			switch checkout.Action {
			case reconcile.ActionAvailabilityGraceStarted, reconcile.ActionAvailabilityHeld:
				availability++
			case reconcile.ActionRemovalGraceStarted, reconcile.ActionRemovalHeld:
				removal++
			}
		}
	}
	viewmetrics.SetGauge(viewmetrics.Families, int64(report.Families))
	viewmetrics.SetGauge(viewmetrics.AvailabilityClocks, int64(availability))
	viewmetrics.SetGauge(viewmetrics.RemovalClocks, int64(removal))
}

// scheduleFamilyRetry arms the earliest grace deadline in one family. A later
// report replaces or cancels the timer, so filesystem events and scheduled
// expiry share the same single reconciliation path.
func (l *CheckoutLifecycle) scheduleFamilyRetry(report reconcile.FamilyReport) {
	deadline := int64(0)
	for _, checkout := range report.Checkouts {
		if checkout.RetryAt > 0 && (deadline == 0 || checkout.RetryAt < deadline) {
			deadline = checkout.RetryAt
		}
	}
	unknown := l.inventoryUnknownRetryAt(report.FamilyID, report.InventoryUsable)
	if unknown > 0 && (deadline == 0 || unknown < deadline) {
		deadline = unknown
	}
	l.scheduleFamilyRetryAt(report.FamilyID, deadline)
}

// Only retry scheduling is process-local. Restart begins with the short first
// interval; checkout clocks and cleanup authorization remain durable catalog data.
func (l *CheckoutLifecycle) inventoryUnknownRetryAt(familyID string, usable bool) int64 {
	l.retryMu.Lock()
	defer l.retryMu.Unlock()
	if usable {
		delete(l.familyInventoryRetries, familyID)
		return 0
	}
	if l.familyInventoryRetries == nil {
		l.familyInventoryRetries = map[string]familyInventoryRetry{}
	}
	retry := l.familyInventoryRetries[familyID]
	now := l.clock()
	if retry.deadline > now.Unix() {
		return retry.deadline
	}
	delays := [...]time.Duration{30 * time.Second, 2 * time.Minute, 8 * time.Minute, 30 * time.Minute}
	retry.deadline = now.Add(delays[retry.step]).Unix()
	if retry.step < len(delays)-1 {
		retry.step++
	}
	l.familyInventoryRetries[familyID] = retry
	return retry.deadline
}

func (l *CheckoutLifecycle) scheduleFamilyRetryAt(familyID string, deadline int64) {
	if l == nil || familyID == "" {
		return
	}
	l.retryMu.Lock()
	defer l.retryMu.Unlock()
	if l.retryClosing {
		return
	}
	if current, ok := l.familyRetries[familyID]; ok {
		if current.deadline == deadline {
			return
		}
		current.timer.Stop()
		delete(l.familyRetries, familyID)
	}
	if deadline <= 0 {
		return
	}
	delay := time.Unix(deadline, 0).Sub(l.clock())
	if delay <= 0 {
		delay = time.Millisecond
	}
	timer := time.AfterFunc(delay, func() {
		l.runFamilyRetry(familyID, deadline)
	})
	l.familyRetries[familyID] = familyRetry{deadline: deadline, timer: timer}
}

func (l *CheckoutLifecycle) runFamilyRetry(familyID string, deadline int64) {
	l.retryMu.Lock()
	current, ok := l.familyRetries[familyID]
	if !ok || current.deadline != deadline || l.retryClosing {
		l.retryMu.Unlock()
		return
	}
	delete(l.familyRetries, familyID)
	l.retryWG.Add(1)
	barrier := l.familyRetryBarrier
	l.retryMu.Unlock()
	defer l.retryWG.Done()

	if barrier != nil {
		barrier()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	_, err := l.ReconcileFamily(ctx, familyID)
	cancel()
	if err == nil || errors.Is(err, store_sqlite.ErrCatalogNotFound) {
		return
	}
	l.logger.Warn("checkout lifecycle: scheduled family reconciliation failed",
		zap.String("family", familyID), zap.Error(err))
	l.scheduleFamilyRetryAt(familyID, l.clock().Add(5*time.Second).Unix())
}

func familyReportRemoved(report reconcile.FamilyReport) bool {
	for _, checkout := range report.Checkouts {
		switch checkout.Action {
		case reconcile.ActionForgotten, reconcile.ActionPrimaryClosureRetired:
			return true
		}
	}
	return false
}

// reconcileFamilyNow reconciles one family and applies its coordinator
// dispositions immediately. Failures stay best-effort for registration and
// startup; the next topology event or scheduled sweep asks again.
func (l *CheckoutLifecycle) reconcileFamilyNow(ctx context.Context, familyID, fallbackDir string) error {
	if l == nil || l.rec == nil || familyID == "" {
		return errors.New("checkout lifecycle: family reconciliation is not wired")
	}
	baseline := l.repoSetFingerprint()
	report, err := l.reconcileCatalogFamily(ctx, familyID, fallbackDir)
	if err != nil {
		l.logger.Debug("checkout lifecycle: could not reconcile the family",
			zap.String("family", familyID), zap.Error(err))
		return err
	}
	l.applyCoordinators(ctx, report)
	l.scheduleFamilyRetry(report)
	if familyReportRemoved(report) {
		l.saveConfig("reconcile")
		l.notifyFamilyChanged(baseline)
	}
	return nil
}

// familyProbe is one family and the directory to read its inventory from.
type familyProbe struct {
	familyID string
	probeDir string
}

// knownFamilies enumerates the families reachable from what is tracked and
// from what is configured.
//
// The family of a prefix is read from its dedicated-graph binding rather than
// from the filesystem, so a checkout whose root has vanished is still
// reconciled — that root is exactly the one that cannot answer.
//
// The corpus alone is not enough to enumerate from. Boot skips a configured
// repository whose root cannot be stat'ed, which leaves it with catalog rows
// and no corpus metadata; enumerating from the corpus only would drop exactly
// the checkout that availability handling exists for. So the configured
// entries are resolved to their families too, by the same prefix rule the
// startup seeding uses, and the two sets are unioned.
//
// The probe directory is chosen for the family, not for the checkout: any
// still-reachable checkout root will do, and the family's shared git
// directory is the fallback that keeps working when every worktree root is
// gone but the repository is not.
func (l *CheckoutLifecycle) knownFamilies(ctx context.Context) []familyProbe {
	seen := map[string]bool{}
	var out []familyProbe
	add := func(familyID, fallbackDir string) {
		if familyID == "" || seen[familyID] {
			return
		}
		seen[familyID] = true
		out = append(out, familyProbe{
			familyID: familyID,
			probeDir: fallbackDir,
		})
	}

	for prefix, meta := range l.mi.AllMetadata() {
		if meta == nil {
			continue
		}
		add(l.familyForPrefix(ctx, prefix), meta.RootPath)
	}

	if l.cfgMgr == nil {
		return out
	}
	for _, entry := range l.mi.ResolveConfiguredRepos(ctx, l.cfgMgr.Global().ReposSnapshot()) {
		abs, err := filepath.Abs(entry.Path)
		if err != nil {
			abs = entry.Path
		}
		prefix := entry.Name
		if prefix == "" {
			continue
		}
		add(l.familyForPrefix(ctx, prefix), abs)
	}
	return out
}

// familyForPrefix reads the family a repo prefix is bound to, empty when the
// prefix has no dedicated-graph binding.
func (l *CheckoutLifecycle) familyForPrefix(ctx context.Context, prefix string) string {
	if l.catalog == nil || prefix == "" {
		return ""
	}
	binding, ok, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(prefix))
	if err != nil || !ok {
		return ""
	}
	return binding.FamilyID
}

// probeDirFor prefers the primary, then shared Git data, then linked
// checkouts. Every candidate is attempted before declaring inventory unavailable.
func (l *CheckoutLifecycle) probeDirFor(ctx context.Context, familyID, fallback string) []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(path string) {
		if path != "" && !seen[path] && dirExists(path) {
			seen[path] = true
			dirs = append(dirs, path)
		}
	}
	checkouts, err := l.catalog.ListCheckouts(ctx, familyID)
	if err == nil {
		for _, checkout := range checkouts {
			if checkout.AdminName == gitstate.MainAdminName {
				add(checkout.RootPath)
			}
		}
	}
	if family, ok, err := l.catalog.GetRepositoryFamily(ctx, familyID); err == nil && ok {
		add(family.CommonDirIdentity)
	}
	if err == nil {
		for _, checkout := range checkouts {
			add(checkout.RootPath)
		}
	}
	add(fallback)
	return dirs
}

func (l *CheckoutLifecycle) reconcileCatalogFamily(ctx context.Context, familyID, fallback string) (reconcile.FamilyReport, error) {
	return l.rec.ReconcileFamilyCandidates(ctx, familyID, l.probeDirFor(ctx, familyID, fallback)...)
}

// --- per-checkout coordinators ------------------------------------------

// applyCoordinators turns one family's reconciliation verdicts into the
// coordinator registry's shape.
//
// The reconciler has already decided everything the decision needs: which
// identities are durable, what state each is in, and whether the family has a
// primary to serve from. A checkout keeps a coordinator exactly while it is a
// ready automatic checkout in a family with a primary dedicated graph, and
// loses it the moment any of those stops being true — an availability
// expiry, a forget, a primary that went away with its closure.
//
// The mode is read from the catalog rather than from the report, which carries
// states and actions but not modes. A dedicated checkout — the primary itself,
// or a worktree someone tracked explicitly — is served from its own corpus and
// has nothing for a coordinator to do, and the route it may still hold from the
// automatic lane it came from is withdrawn here. Only a coordinator ever writes
// one, so a route under a dedicated checkout routes nothing and holds two
// generations out of the retirement scan until it goes.
func (l *CheckoutLifecycle) applyCoordinators(ctx context.Context, report reconcile.FamilyReport) {
	if l == nil || l.store == nil || l.catalog == nil {
		return
	}
	for i, entry := range report.Checkouts {
		if entry.CheckoutID == "" || !entry.Durable {
			continue
		}
		if entry.State == store_sqlite.CheckoutStateReconciling && (entry.Action == reconcile.ActionAvailabilityRecovered || entry.Action == reconcile.ActionRemovalCancelled) {
			if err := l.recoverCheckout(ctx, entry.CheckoutID); err != nil {
				l.logger.Warn("checkout recovery failed", zap.String("checkout", entry.CheckoutID), zap.Error(err))
				report.Checkouts[i].State = store_sqlite.CheckoutStateUnavailable
				report.Checkouts[i].RetryAt = l.clock().Add(30 * time.Second).Unix()
				continue
			}
			entry.State = store_sqlite.CheckoutStateReady
			report.Checkouts[i].State = entry.State
		}
		if report.PrimaryGraphID == "" || entry.State != store_sqlite.CheckoutStateReady {
			l.stopCoordinator(entry.CheckoutID, "", false)
			l.withdrawStaleRoute(ctx, entry.CheckoutID)
			continue
		}
		checkout, found, err := l.catalog.GetCheckout(ctx, entry.CheckoutID)
		if err != nil {
			// A read that failed says nothing about the checkout, so a running
			// coordinator stays. The next report decides again.
			l.logger.Warn("read checkout failed; leaving its coordinator as it is",
				zap.String("checkout", entry.CheckoutID), zap.Error(err))
			continue
		}
		if !found {
			l.stopCoordinator(entry.CheckoutID, "", false)
			continue
		}
		if checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
			l.stopCoordinator(entry.CheckoutID, checkout.Incarnation, false)
			l.withdrawStaleRoute(ctx, entry.CheckoutID)
			continue
		}
		if l.coordinatorAdmitted(checkout, entry.Action) {
			l.ensureCoordinator(ctx, report.PrimaryGraphID, checkout)
		}
	}
	l.markInitialInventory(report)
	if familyReportRemoved(report) {
		l.requestDedicatedReleaseScan()
	}
}

// recoverCheckout makes an outage recovery fresh before serving it again.
// The retained metadata supplies the offline mtime snapshot and the existing
// repository mutation lane still owns all indexing and publication.
func (l *CheckoutLifecycle) recoverCheckout(ctx context.Context, checkoutID string) error {
	checkout, found, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil {
		return err
	}
	if !found {
		return store_sqlite.ErrCatalogNotFound
	}
	if err := l.rec.ResetRecoveredLayers(ctx, checkoutID, checkout.Incarnation); err != nil {
		return err
	}
	prefix := l.prefixForCheckout(ctx, checkoutID)
	if prefix != "" && checkout.EffectiveMode == store_sqlite.CheckoutModeDedicated {
		meta, idx := l.mi.GetMetadata(prefix), l.mi.GetIndexer(prefix)
		_, err = l.mi.ReconcileRepoCtx(ctx, config.RepoEntry{Path: checkout.RootPath, Name: prefix}, l.mi.FileMtimes(prefix))
		// ReconcileRepoCtx restores a missing registration; an already registered
		// identity is deliberately a no-op there. Its stable mutation owner performs
		// the actual full-tree catch-up for this retained live registration.
		if err == nil && meta != nil && idx != nil {
			coordinator, current := l.mi.repositoryMutationCoordinatorForSnapshot(prefix, meta, idx)
			if !current {
				err = store_sqlite.ErrCatalogStaleGuard
			} else {
				_, err = coordinator.reconcile(ctx, nil)
			}
		}
		if err != nil {
			stateErr := l.catalog.UpdateCheckoutRecoveryState(ctx, checkoutID, checkout.Incarnation, store_sqlite.CheckoutStateReconciling, store_sqlite.CheckoutStateUnavailable, err.Error(), l.clock().Unix())
			return errors.Join(err, stateErr)
		}
		l.attachWatcherContext(ctx, prefix)
	}
	if err := l.catalog.UpdateCheckoutRecoveryState(ctx, checkoutID, checkout.Incarnation, store_sqlite.CheckoutStateReconciling, store_sqlite.CheckoutStateReady, "", l.clock().Unix()); err != nil {
		return err
	}
	return nil
}

// coordinatorAdmitted decides whether one ready, automatic, primary-backed
// checkout gets a coordinator now, or stays dormant until it is selected. A
// live coordinator keeps running and a checkout a track or promote is
// converging keeps building. A routed checkout does not resume across a
// restart: its route is a durable overlay, so nothing needs rebuilding and a
// checkout nobody selects costs nothing until it is selected. Everything else
// is admitted only when it is a genuine runtime addition — minted after its
// family's initial inventory was taken, and not opted into lazy activation.
// The startup inventory itself, and anything under the lazy flag, stays dormant.
func (l *CheckoutLifecycle) coordinatorAdmitted(
	checkout store_sqlite.Checkout, action reconcile.CheckoutAction,
) bool {
	if l.hasCoordinator(checkout.CheckoutID) {
		return true
	}
	if checkout.ActiveIntentTransitionID != "" {
		return true
	}
	l.admitMu.Lock()
	inventoried := l.initialInventoryTaken[checkout.FamilyID]
	l.admitMu.Unlock()
	return inventoried &&
		(action == reconcile.ActionIdentityAllocated || action == reconcile.ActionAvailabilityRecovered || action == reconcile.ActionRemovalCancelled) &&
		!l.cfgLazyWorktrees
}

// markInitialInventory records that a family's first primary-backed enumeration
// has run. Until this is set every automatic checkout the pass sees is startup
// inventory and stays dormant; a worktree minted after it is a runtime addition
// and is admitted eagerly by default.
func (l *CheckoutLifecycle) markInitialInventory(report reconcile.FamilyReport) {
	if report.PrimaryGraphID == "" || report.FamilyID == "" {
		return
	}
	l.admitMu.Lock()
	if l.initialInventoryTaken == nil {
		l.initialInventoryTaken = map[string]bool{}
	}
	l.initialInventoryTaken[report.FamilyID] = true
	l.admitMu.Unlock()
}

// worktreeLazyActivationEnv reads GORTEX_WORKTREE_LAZY_ACTIVATION. The bool it
// returns is meaningful only when ok is true; an unset or unrecognised value
// leaves the config-file setting in force.
func worktreeLazyActivationEnv() (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GORTEX_WORKTREE_LAZY_ACTIVATION"))) {
	case "1", "true", "yes", "on", "y":
		return true, true
	case "0", "false", "no", "off", "n":
		return false, true
	default:
		return false, false
	}
}

// ActivateCheckout brings a dormant automatic checkout's coordinator up on
// demand — the selection path's answer to a worktree the startup inventory left
// dormant. It is fire-and-forget: the build runs under the lifecycle's own
// transition context, not the caller's, so a disconnected request cannot
// abandon it, and the caller returns its labelled base fallback while the build
// runs. It reports true when a coordinator is already live or an activation was
// started, false when the lifecycle is closing, a deliberate stop has fenced
// the checkout (fenceActivation), or the id is empty.
func (l *CheckoutLifecycle) ActivateCheckout(checkoutID, reason string) bool {
	if l == nil || checkoutID == "" {
		return false
	}
	l.idle.noteUse(checkoutID, l.clock())
	// Deliberately does NOT signal a coordinator that is already live. The
	// coordinator's build loop re-arms its quiet window on every signal and
	// runs a cycle only once that window elapses with no further signals; a
	// caller polling a not-yet-routed view faster than the window and kicking
	// activation on every poll would reset the timer forever and starve the very
	// build it is waiting for — a livelock. beginCheckoutActivation already
	// reports a running or activating coordinator as already=true, so an
	// established coordinator returns true here without a signal; only a genuine
	// cold activation spawns a build, and ensureCoordinator's cold path signals
	// that build once on install. Return semantics are unchanged: true means the
	// coordinator is live or being brought up, false means the lifecycle is
	// closing, the checkout is fenced, or the id is empty.
	started, already := l.beginCheckoutActivation(checkoutID)
	if already {
		l.prioritizeCheckout(checkoutID)
		return true
	}
	if !started {
		return false
	}
	l.logger.Debug("checkout lifecycle: activating a dormant checkout on demand",
		zap.String("checkout", checkoutID), zap.String("reason", reason))
	go l.activateCheckout(l.transitionCtx, checkoutID)
	return true
}

// prioritizeCheckout reaches both registered loops and transition-owned loops
// that have started but are not installed yet. Selection changes only their
// admission priority; no registry lock is held while touching a coordinator.
func (l *CheckoutLifecycle) prioritizeCheckout(checkoutID string) {
	l.coordMu.Lock()
	if l.coordinatorClosing {
		l.coordMu.Unlock()
		return
	}
	coordinator := l.coordinators[checkoutID]
	if coordinator == nil || !coordinator.Running() {
		coordinator = nil
		for _, candidate := range l.started[checkoutID] {
			if candidate.Running() {
				coordinator = candidate
				break
			}
		}
	}
	l.coordMu.Unlock()
	coordinator.PrioritizeSelection()
}

// beginCheckoutActivation admits one activation. It returns (true, false) when
// this caller owns the build and has counted it on the start WaitGroup,
// (false, true) when a coordinator is already up or another activation owns the
// build, and (false, false) when the lifecycle is closing or a deliberate stop
// has fenced the checkout (fenceActivation). The fence is read in this critical
// section, so a stop that sets it under the same lock is never raced by the
// start it refuses. The WaitGroup add
// happens under coordMu so Close, which sets coordinatorClosing under the same
// lock before it waits, can never miss an activation it has to join.
func (l *CheckoutLifecycle) beginCheckoutActivation(checkoutID string) (started, already bool) {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	if l.activationStopLocked(checkoutID) != "" {
		return false, false
	}
	// A park in progress activates the checkout once it has finished.
	if parking := l.parking[checkoutID]; parking != nil {
		parking.used = true
		return false, true
	}
	if _, running := l.coordinators[checkoutID]; running {
		return false, true
	}
	if l.runningLocked(checkoutID) {
		return false, true
	}
	if l.coordinatorActivating == nil {
		l.coordinatorActivating = map[string]struct{}{}
	}
	if _, activating := l.coordinatorActivating[checkoutID]; activating {
		return false, true
	}
	l.coordinatorActivating[checkoutID] = struct{}{}
	l.coordinatorStartWG.Add(1)
	// The park loop makes room while the coordinator is being built, so the
	// install rarely lands over the cap. It never blocks this lock.
	l.wakeParker()
	return true, false
}

// finishCheckoutActivation releases the slot beginCheckoutActivation took.
func (l *CheckoutLifecycle) finishCheckoutActivation(checkoutID string) {
	l.coordMu.Lock()
	delete(l.coordinatorActivating, checkoutID)
	l.coordMu.Unlock()
	l.coordinatorStartWG.Done()
}

// activateCheckout builds and installs one dormant checkout's coordinator. It
// owns the transition context, so it runs to completion or to shutdown
// independent of the request that asked for it. It calls ensureCoordinator
// directly rather than re-entering applyCoordinators: the admission gate is a
// startup-inventory decision the selection has already overridden, and a second
// pass through it would only re-derive the same dormant verdict.
func (l *CheckoutLifecycle) activateCheckout(ctx context.Context, checkoutID string) {
	defer l.finishCheckoutActivation(checkoutID)
	ctx = gitcmd.WithClass(ctx, gitcmd.Interactive)
	if l.startCheckoutCoordinator(ctx, checkoutID) {
		l.prioritizeCheckout(checkoutID)
	}
}

// startCheckoutInBackground starts checkoutID's coordinator on the lifecycle's
// own context, so Close joins it. Unlike ActivateCheckout it asks for no turn
// ahead of other background builds: no request waits for this one.
func (l *CheckoutLifecycle) startCheckoutInBackground(checkoutID string) {
	if started, _ := l.beginCheckoutActivation(checkoutID); !started {
		return
	}
	go func() {
		defer l.finishCheckoutActivation(checkoutID)
		l.startCheckoutCoordinator(l.transitionCtx, checkoutID)
	}()
}

// startCheckoutCoordinator re-reads one checkout and brings up its coordinator
// when it is still a ready automatic checkout with a primary. It reports
// whether it got as far as ensureCoordinator and was not refused by a fence.
func (l *CheckoutLifecycle) startCheckoutCoordinator(ctx context.Context, checkoutID string) bool {
	if l.catalog == nil {
		return false
	}
	checkout, found, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil || !found {
		return false
	}
	if checkout.State != store_sqlite.CheckoutStateReady ||
		checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		return false
	}
	_, primary, err := l.familyGraphsFor(ctx, checkout)
	if err != nil || primary == nil || primary.GraphID == "" {
		return false
	}
	// ensureCoordinator's cold-install path signals "checkout registered" once,
	// which arms the first build. Signalling again here would only re-reset the
	// coordinator's quiet window and delay that build — the same starvation
	// ActivateCheckout avoids on a live coordinator.
	return l.ensureCoordinator(ctx, primary.GraphID, checkout) == ""
}

// awaitPrimary records a checkout whose coordinator could not start because
// its family's primary is not registered yet.
func (l *CheckoutLifecycle) awaitPrimary(primaryGraphID, checkoutID string) {
	if primaryGraphID == "" || checkoutID == "" {
		return
	}
	l.awaitingPrimaryMu.Lock()
	defer l.awaitingPrimaryMu.Unlock()
	if l.awaitingPrimary == nil {
		l.awaitingPrimary = map[string]map[string]struct{}{}
	}
	waiting := l.awaitingPrimary[primaryGraphID]
	if waiting == nil {
		waiting = map[string]struct{}{}
		l.awaitingPrimary[primaryGraphID] = waiting
	}
	waiting[checkoutID] = struct{}{}
}

// stopAwaitingPrimary forgets a checkout whose coordinator is up.
func (l *CheckoutLifecycle) stopAwaitingPrimary(primaryGraphID, checkoutID string) {
	l.awaitingPrimaryMu.Lock()
	defer l.awaitingPrimaryMu.Unlock()
	if waiting := l.awaitingPrimary[primaryGraphID]; waiting != nil {
		delete(waiting, checkoutID)
		if len(waiting) == 0 {
			delete(l.awaitingPrimary, primaryGraphID)
		}
	}
}

// PrimaryRegistered retries the coordinators that could not start because the
// primary registered under prefix had not finished indexing.
//
// Seeding applies coordinators before warmup registers any primary, so on a
// restart every admitted coordinator meets an unregistered primary and is
// skipped; until now the only retry was the janitor, an hour away by default.
// This runs when the primary enters the registry. Whether the family's
// reconcile finished before or after that registration does not matter: a
// skip in either order is recorded here first.
func (l *CheckoutLifecycle) PrimaryRegistered(prefix string) {
	if l == nil || l.catalog == nil || prefix == "" {
		return
	}
	l.awaitingPrimaryMu.Lock()
	graphIDs := make([]string, 0, len(l.awaitingPrimary))
	for graphID := range l.awaitingPrimary {
		graphIDs = append(graphIDs, graphID)
	}
	l.awaitingPrimaryMu.Unlock()
	for _, graphID := range graphIDs {
		graph, found, err := l.catalog.GetDedicatedGraph(l.transitionCtx, graphID)
		if err != nil || !found || graph.RepoPrefix != prefix {
			continue
		}
		l.awaitingPrimaryMu.Lock()
		waiting := l.awaitingPrimary[graphID]
		delete(l.awaitingPrimary, graphID)
		l.awaitingPrimaryMu.Unlock()
		for checkoutID := range waiting {
			l.startCheckoutInBackground(checkoutID)
		}
	}
}

// coordinatorBuiltBeforeInstall, when set, runs in ensureCoordinator after the
// coordinator is built and before it is installed. It is a test seam: it holds
// a start inside the unlocked window a deliberate stop can begin in, which no
// external caller can hit deterministically.
var coordinatorBuiltBeforeInstall func(checkoutID string, coordinator *CheckoutCoordinator)

// ensureCoordinator brings up the coordinator for one automatic checkout, or
// leaves the running one alone.
//
// Everything the coordinator stamps on its payload is the PRIMARY's: the repo
// prefix, the workspace and project slugs, and the index configuration. The
// layers compose over the primary's corpus, so a generation stamped with
// anything else would land beside that corpus instead of over it.
//
// A deliberate stop that fences the checkout (fenceActivation), or shutdown,
// refuses the start: before the build, and again under coordMu at the
// install, since the build runs unlocked and a primary move can fence the
// checkout meanwhile. A refused coordinator is closed, not installed, and
// the stop's reason is returned. A search waiting on the activation reads the
// same fence, so it answers with that reason.
func (l *CheckoutLifecycle) ensureCoordinator(
	ctx context.Context, primaryGraphID string, checkout store_sqlite.Checkout,
) (refused string) {
	nextHead := checkoutHeadIdentity{ref: checkout.HeadRef, commit: checkout.HeadCommit}
	l.coordMu.Lock()
	current := l.coordinators[checkout.CheckoutID]
	if current != nil && current.Running() {
		if l.coordinatorHeads == nil {
			l.coordinatorHeads = map[string]checkoutHeadIdentity{}
		}
		previousHead, tracked := l.coordinatorHeads[checkout.CheckoutID]
		l.coordinatorHeads[checkout.CheckoutID] = nextHead
		if tracked && previousHead != nextHead &&
			checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic {
			// Signal while the registry lock still proves this is the live
			// coordinator for the accepted row. Signal is buffered to one and
			// non-blocking, so a burst of ref events remains coalescible.
			current.Signal("checkout HEAD changed")
		}
		l.coordMu.Unlock()
		return ""
	}
	if stop := l.activationStopLocked(checkout.CheckoutID); stop != "" {
		l.coordMu.Unlock()
		return stop
	}
	l.coordMu.Unlock()
	if current != nil {
		retainText := current.textOwner.incarnation == checkout.Incarnation
		if !l.stopCheckoutCoordinator(checkout.CheckoutID, "", retainText, current) {
			return ""
		}
	}
	coordinator, err := l.buildCoordinator(ctx, primaryGraphID, checkout)
	if err != nil {
		l.logger.Warn("checkout lifecycle: could not start a checkout coordinator",
			zap.String("checkout", checkout.CheckoutID),
			zap.String("root", checkout.RootPath), zap.Error(err))
		// Nobody receives this error: every entry point that reaches here is a
		// background reconciliation. Recorded so the checkout has a stated
		// reason for having no view instead of silently having none.
		l.recordCoordinatorStartFailure(checkout, err)
		if errors.Is(err, graphview.ErrRepositoryOwnerUnknown) {
			l.awaitPrimary(primaryGraphID, checkout.CheckoutID)
		}
		return ""
	}
	if coordinator == nil {
		// Not a failure: the primary is bound but has not finished indexing.
		// Its registration retries this checkout (PrimaryRegistered), so a
		// restart does not leave it waiting for the janitor's next sweep.
		l.awaitPrimary(primaryGraphID, checkout.CheckoutID)
		return ""
	}
	if hook := coordinatorBuiltBeforeInstall; hook != nil {
		hook(checkout.CheckoutID, coordinator)
	}
	installed, stop := l.installFencedCoordinatorAtHead(checkout, coordinator)
	if stop != "" {
		l.logger.Debug("checkout lifecycle: a stop refused a coordinator built before it began",
			zap.String("checkout", checkout.CheckoutID), zap.String("stop", stop))
		return stop
	}
	if !installed {
		return ""
	}
	l.stopAwaitingPrimary(primaryGraphID, checkout.CheckoutID)
	l.clearCoordinatorStartFailure(checkout.CheckoutID)
	if gitcmd.ClassFromContext(ctx) == gitcmd.Interactive {
		coordinator.selectionGitDemand.Store(true)
	}
	coordinator.Signal("checkout registered")
	return ""
}

// CoordinatorStartFailure is why one checkout has no build loop.
//
// It is a health reason, not an error return: the paths that start a
// coordinator are background reconciliations with no caller to fail, so a
// checkout whose coordinator cannot be built would otherwise just have no view
// and no explanation.
type CoordinatorStartFailure struct {
	// CheckoutID and RootPath name the working copy that has no view.
	CheckoutID string `json:"checkout_id"`
	RootPath   string `json:"root_path,omitempty"`
	// Reason is what stopped it, as the failing step stated it.
	Reason string `json:"reason"`
	// At is when the attempt failed, on the lifecycle's clock.
	At int64 `json:"at"`
}

// CoordinatorStartFailures reports the checkouts whose build loop could not be
// started, most recent first. An empty result means every checkout that was
// asked for a coordinator either got one or is still waiting on its primary.
func (l *CheckoutLifecycle) CoordinatorStartFailures() []CoordinatorStartFailure {
	if l == nil {
		return nil
	}
	l.coordinatorStartMu.Lock()
	defer l.coordinatorStartMu.Unlock()
	out := make([]CoordinatorStartFailure, 0, len(l.coordinatorStartFailures))
	for _, failure := range l.coordinatorStartFailures {
		out = append(out, failure)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].At != out[j].At {
			return out[i].At > out[j].At
		}
		return out[i].CheckoutID < out[j].CheckoutID
	})
	return out
}

// recordCoordinatorStartFailure states why one checkout has no build loop.
func (l *CheckoutLifecycle) recordCoordinatorStartFailure(checkout store_sqlite.Checkout, err error) {
	if l == nil || err == nil || checkout.CheckoutID == "" {
		return
	}
	l.coordinatorStartMu.Lock()
	defer l.coordinatorStartMu.Unlock()
	if l.coordinatorStartFailures == nil {
		l.coordinatorStartFailures = map[string]CoordinatorStartFailure{}
	}
	l.coordinatorStartFailures[checkout.CheckoutID] = CoordinatorStartFailure{
		CheckoutID: checkout.CheckoutID,
		RootPath:   checkout.RootPath,
		Reason:     err.Error(),
		At:         l.clock().Unix(),
	}
}

// clearCoordinatorStartFailure retracts a stated reason once the checkout has a
// build loop again.
func (l *CheckoutLifecycle) clearCoordinatorStartFailure(checkoutID string) {
	if l == nil || checkoutID == "" {
		return
	}
	l.coordinatorStartMu.Lock()
	defer l.coordinatorStartMu.Unlock()
	delete(l.coordinatorStartFailures, checkoutID)
}

// buildCoordinator constructs one checkout's coordinator against a graph,
// without registering it. It reports (nil, nil) when the graph cannot back a
// coordinator yet — a primary that is bound in the catalog but has not
// finished indexing, which the next sweep tries again.
//
// Construction and registration are separate because a transition builds a
// coordinator to drive one off-route rebuild with, and only registers it once
// that rebuild has installed the route. A coordinator that went into the
// registry first would have its loop signalled onto a route it is still
// building the layers for.
func (l *CheckoutLifecycle) buildCoordinator(
	ctx context.Context, primaryGraphID string, checkout store_sqlite.Checkout,
) (*CheckoutCoordinator, error) {
	if l.store == nil || l.catalog == nil {
		return nil, nil
	}
	// A stored row does not prove its folder: nothing is indexed or watched
	// before the folder itself names the worktree entry.
	if err := VerifyCheckoutFolder(l.cfgMgr, checkout); err != nil {
		return nil, err
	}
	// The construction-time admission. It is handed to the coordinator below
	// and released here only as the acquirer's own hold, so the repository the
	// loop reads and writes stays un-finalizable and un-purgeable for as long
	// as that loop runs — not merely for as long as this constructor does.
	ownerRead, err := l.AcquireRepositoryRead(primaryGraphID)
	if err != nil {
		return nil, err
	}
	defer ownerRead.Release()
	primary, found, err := l.catalog.GetDedicatedGraph(ctx, primaryGraphID)
	if err != nil {
		return nil, err
	}
	if !found || primary.RepoPrefix == "" {
		return nil, nil
	}
	idx := l.mi.GetIndexer(primary.RepoPrefix)
	if idx == nil {
		return nil, nil
	}

	repoCfg := config.Default()
	if l.cfgMgr != nil {
		repoCfg = l.cfgMgr.GetRepoConfig(primary.RepoPrefix)
	}
	index, watch := repoCfg.Index, repoCfg.Watch
	// GetRepoConfig hands back a SHALLOW result: its nested maps and slices —
	// FrameworkSynthesizers above all, which is a pointer to a slice — are the
	// ConfigManager's own values. A builder that kept them would be building
	// under a configuration the next reload can change underneath it, and the
	// generation identity it stamped would then name a configuration that is
	// no longer what the payload was produced from.
	//
	// snapshotDedicatedBaseConfig deep-clones the whole struct and re-owns the
	// synthesizer slice, so what goes into the builder and the coordinator is
	// this coordinator's for its whole lifetime. Its fingerprint is the same
	// value the coordinator derives for the identity's config hash.
	snapshot := l.configSnapshot
	if snapshot == nil {
		snapshot = snapshotDedicatedBaseConfig
	}
	frozen, _, err := snapshot(index, primary.RepoPrefix, idx.WorkspaceID(), idx.ProjectID())
	if err != nil {
		// Refused, not degraded. NewCheckoutCoordinator freezes the same value
		// and returns an error when it cannot, so continuing here would build a
		// coordinator config the constructor is about to reject anyway — and
		// the only way it could NOT reject it is if the two disagreed, which
		// would mean a builder holding the ConfigManager's own nested values.
		// That is the one outcome this call exists to prevent.
		return nil, fmt.Errorf(
			"indexer: freeze the index configuration for checkout %s: %w", checkout.CheckoutID, err)
	}
	index = frozen
	builder := &SparseGenerationBuilder{
		Store:      l.store,
		Registry:   l.mi.registry,
		Config:     index,
		Logger:     l.logger,
		Admissions: idx,
		Embedder:   l.mi.embedder,
		// The daemon's one enrichment manager, so every checkout's
		// language servers are admitted against the same global cap
		// rather than one cap per coordinator.
		Semantic: l.mi.semanticMgr,
		// The stack pre-warm gives way to the whole edit cycle.
		EditCycleActive: l.editCycleHoldsBuildLane,
		PrewarmDeferred: l.prewarmDeferral.defers,
	}
	builder = l.installContractCoreBuilder(builder)
	// A parked checkout's caches seed its next coordinator before its loop
	// starts, so an unchanged tree builds nothing.
	parked := l.claimParkedCheckout(checkout)
	coordinator, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		GitWork:          &l.gitWork,
		PrewarmRoute:     l.routePrewarm.call,
		CheckoutID:       checkout.CheckoutID,
		Incarnation:      checkout.Incarnation,
		CheckoutRoot:     checkout.RootPath,
		FamilyID:         checkout.FamilyID,
		HeadCommit:       checkout.HeadCommit,
		HeadTree:         checkout.HeadTree,
		RepoPrefix:       primary.RepoPrefix,
		WorkspaceID:      idx.WorkspaceID(),
		ProjectID:        idx.ProjectID(),
		Store:            l.store,
		Builder:          builder,
		Leases:           l.leases,
		Config:           index,
		ConfigSections:   dedicatedBaseConfigSections(repoCfg),
		Logger:           l.logger,
		Gate:             l.buildGate(),
		ContractAnalysis: l.contractAnalysis.Load(),
		now:              l.clock,
		// The on-demand half of the committed-base consumer gate. This
		// coordinator IS a consumer — it is built for a ready automatic
		// checkout, which is what dedicatedBaseConsumers counts — so the
		// moment its primaryBase finds no published base, the family has a
		// reader and the publication the startup path deferred is owed.
		RequestBase: func(prefix string) {
			l.requestDedicatedBase(prefix,
				"checkout "+checkout.CheckoutID+" composes over an unpublished primary")
		},
		// The watcher's own debounce is the quiet window: both coalesce the
		// same event storms, and a checkout whose watch configuration says how
		// long to wait means it for its views too.
		Debounce: time.Duration(watch.DebounceMs) * time.Millisecond,
		parked:   parked,
		mutationWaiting: func() bool {
			return l.MutationRouteWaiting(checkout.CheckoutID)
		},
	})
	if err != nil {
		l.oweRetirement(parked.generations()...)
		return nil, err
	}
	if parked != nil {
		viewmetrics.Count(viewmetrics.CheckoutUnparkedTotal)
	}
	if !l.idle.used(checkout.CheckoutID).IsZero() {
		// The question that started it came before it.
		coordinator.used.Store(true)
	}
	if owners := ownerRead.Owners(); len(owners) == 1 {
		if family, found, err := l.catalog.GetRepositoryFamily(ctx, checkout.FamilyID); err == nil && found {
			root, _ := checkoutRootFileInfo(checkout.RootPath)
			coordinator.textOwner = checkoutTextOwner{
				incarnation: checkout.Incarnation, primary: owners[0],
				primaryEpoch: family.PrimaryEpoch, root: root,
			}
		}
	}
	// Recorded here rather than at registration: the loop is already running
	// when the constructor returns, and the transitions register only once the
	// rebuild they drive with it has landed.
	l.trackStarted(checkout.CheckoutID, coordinator)
	l.holdRepositoryOwnerRead(coordinator, ownerRead.Handoff())
	// A close that began after this constructor was admitted took its first
	// actor snapshot (repository_cleanup.go:184) before the line above could
	// record this one, so the cleanup would wait on a drain this coordinator
	// now holds open for its whole lifetime and nothing would ever close it.
	// The constructor therefore re-reads the boundary it was admitted through
	// and closes what it just started. The two orders are exhaustive: either
	// the close was recorded before this read, and this arm closes the
	// coordinator, or it was not, and the snapshot after it saw the actor.
	if l.RepositoryAdmissionClosed(primary.RepoPrefix) {
		_ = coordinator.Close()
		l.oweRetirement(coordinator.DrainRetirements()...)
		return nil, fmt.Errorf(
			"indexer: repository %s stopped admitting while checkout %s was starting its coordinator",
			primary.RepoPrefix, checkout.CheckoutID)
	}
	l.watchCheckout(coordinator, primary.RepoPrefix, checkout.RootPath)
	warmCheckoutCompilerAtReady(l, builder, checkout.RootPath)
	return coordinator, nil
}

// watchCheckout starts the checkout's file watcher and hands it to its
// coordinator, which closes it with itself. It never delays the coordinator:
// the watcher starts on a goroutine of its own, and a checkout whose watcher
// cannot start is still refreshed by its poll.
func (l *CheckoutLifecycle) watchCheckout(coordinator *CheckoutCoordinator, repoPrefix, root string) {
	if l == nil || coordinator == nil || !l.cfgWatchCheckouts || !checkoutWatchEnabled() {
		return
	}
	logger := l.logger.With(zap.String("checkout", coordinator.checkoutID))
	var matcher *excludes.Matcher
	if l.cfgMgr != nil {
		cfg := l.cfgMgr.GetRepoConfig(repoPrefix).Index
		cfg.Exclude = l.cfgMgr.EffectiveExcludeForRoot(repoPrefix, root)
		policy := &Indexer{rootPath: root, repoPrefix: repoPrefix, config: cfg, logger: logger}
		if l.mi != nil {
			if owner := l.mi.GetIndexer(repoPrefix); owner != nil {
				policy.warningRoot = owner.rootPath
			}
		}
		matcher = policy.newExcludeMatcher(cfg.Exclude)
	}
	coordinator.startFilesystemWatch(func(ctx context.Context) (*checkoutWatch, error) {
		w, err := startCheckoutWatchContext(ctx, root, matcher, logger, coordinator.noteFilesystemChange)
		if err != nil {
			logger.Info("checkout watch: not started; the checkout is refreshed by its poll",
				zap.String("root", root), zap.Error(err))
		}
		return w, err
	})
}

// warmCheckoutCompilerAtReady starts the background warm-up of a ready
// checkout's compiler state (the whole-module listing its working-tree builds'
// go/types passes reuse), so the first edit in a package no build has listed
// yet does not pay the cold listing. Without it a checkout whose tree is clean
// when it is routed warms only after its first build, and that first edit is
// the cold one.
//
// It never delays readiness: the module probe, the manifest digest and the
// provider's own bookkeeping run on a goroutine of its own, outside the
// construction-time admission and every lifecycle lock. The provider's listing
// is itself asynchronous, yields to every compiler load, and is a no-op while
// the checkout is already warm for its module manifests; a provider closed
// first answers without starting anything. Without a semantic manager nothing
// starts.
//
// The provider is handed the lifecycle's foreground-activity view first, so a
// warm-up asked for here — typically at daemon start, for every automatic
// checkout of a family at once — lists one checkout at a time, after the
// daemon has been idle for a while (longer for a checkout nobody has touched
// since the start), and stops as soon as an edit or a fresh request arrives
// (lifecycleForegroundActivity).
func warmCheckoutCompilerAtReady(l *CheckoutLifecycle, builder *SparseGenerationBuilder, root string) {
	if builder == nil || builder.Semantic == nil || root == "" {
		return
	}
	if l != nil {
		builder.Semantic.SetForegroundActivity(l.foregroundActivity())
	}
	go builder.WarmCheckoutCompiler(root)
}

// holdRepositoryOwnerRead keeps one coordinator's repository-owner admission
// for the LIFETIME of its build loop and releases it when that loop ends.
//
// The constructor's own admission covers the construction only, and a build
// loop outlives its constructor by definition: the loop reads the repository's
// payload and writes generations into it, so an untrack that drained only the
// constructor would be free to retire those generations and purge the payload
// while the loop was still running over them. Holding the admission is also
// what makes the cleanup's own ordering safe to rely on — the owner's drain
// cannot close while a worker for that repository is still alive.
//
// The release is keyed on the loop having ended rather than on any particular
// close path, because a coordinator is stopped from several of them (the
// cleanup sweep, dropCoordinator, a lost install race, a failed rehome, this
// lifecycle's Close) and only some of them live in files that can be taught to
// release it. The waiter is joined by Close.
func (l *CheckoutLifecycle) holdRepositoryOwnerRead(
	coordinator *CheckoutCoordinator, admission *graphview.RepositoryReadHandoff,
) {
	if admission == nil {
		return
	}
	if coordinator == nil || coordinator.done == nil {
		admission.Release()
		return
	}
	l.coordinatorLeaseWG.Add(1)
	go func() {
		defer l.coordinatorLeaseWG.Done()
		<-coordinator.done
		admission.Release()
	}()
}

// closeStartedRepositoryCoordinators stops every build loop this process has
// started, including the off-route actors a transition drives before anything
// registers them. It is the shutdown counterpart of the cleanup saga's own
// actor close, and it must run BEFORE the repository-admission drain is waited
// on: a started actor holds its repository's owner admission until its loop
// ends (holdRepositoryOwnerRead), so a drain waited on first would wait on a
// coordinator this function is the only thing that closes.
func (l *CheckoutLifecycle) closeStartedRepositoryCoordinators() {
	l.coordMu.Lock()
	prefixes := make(map[string]struct{})
	for _, actors := range l.started {
		for _, actor := range actors {
			if actor != nil {
				prefixes[actor.repoPrefix] = struct{}{}
			}
		}
	}
	l.coordMu.Unlock()
	for prefix := range prefixes {
		l.closeRepositoryCoordinators(prefix)
	}
}

// dedicatedBaseConfigSections renders the configuration domains that decide
// what a payload contains and do NOT live in config.IndexConfig.
//
// The index configuration is digested whole by snapshotDedicatedBaseConfig.
// Everything here is the rest of the output-affecting configuration, named so
// the dependency cohort and the widened config digest can carry it without
// this package embedding every configuration struct in the tree:
//
//   - artifacts — which non-code files become artifact nodes at all.
//   - semantic / lsp — which enrichment runs, and how far it sweeps. Split in
//     two because an LSP-only change and a provider change are different
//     changes; the two digests overlap, which only ever over-invalidates.
//   - workspace / project — the namespace every node is stamped with, and the
//     cross-workspace dependency declarations resolution may follow.
//   - source-selection — the ignore/include layers and the user rule files
//     that decide which files are admitted and which detectors run. It is not
//     one of the five domains the producer requires; the required list is a
//     floor, and a domain beyond it is digested like any other.
//
// The five required domains are always emitted, with the digest of their empty
// value when a repository configures none: a declared emptiness is a fact
// about the cohort, and silence is the gap the producer refuses.
func dedicatedBaseConfigSections(cfg *config.Config) []DependencyRevisionConfigSection {
	if cfg == nil {
		cfg = config.Default()
	}
	semantic := cfg.Semantic
	return []DependencyRevisionConfigSection{
		{Name: DependencyRevisionConfigArtifacts, Digest: configSectionDigest(cfg.Artifacts)},
		{Name: DependencyRevisionConfigLSP, Digest: configSectionDigest(struct {
			Sweep                      string   `json:"sweep"`
			OpenDocs                   string   `json:"open_docs"`
			MaxParallel                int      `json:"max_parallel"`
			Eager                      bool     `json:"eager"`
			AdditionalWorkspaceFolders []string `json:"additional_workspace_folders"`
		}{
			Sweep:                      semantic.LSPSweep,
			OpenDocs:                   semantic.LSPOpenDocs,
			MaxParallel:                semantic.LSPMaxParallel,
			Eager:                      semantic.EagerLSP,
			AdditionalWorkspaceFolders: semantic.AdditionalWorkspaceFolders,
		})},
		{Name: DependencyRevisionConfigProject, Digest: configSectionDigest(struct {
			Project  string               `json:"project"`
			Projects []config.ProjectGlob `json:"projects"`
		}{Project: cfg.Project, Projects: cfg.Projects})},
		{Name: DependencyRevisionConfigSemantic, Digest: configSectionDigest(semantic)},
		{Name: DependencyRevisionConfigWorkspace, Digest: configSectionDigest(struct {
			Workspace          string                     `json:"workspace"`
			CrossWorkspaceDeps []config.CrossWorkspaceDep `json:"cross_workspace_deps"`
		}{Workspace: cfg.Workspace, CrossWorkspaceDeps: cfg.CrossWorkspaceDeps})},
		{Name: dedicatedBaseSourceSelectionSection, Digest: configSectionDigest(struct {
			Exclude          []string `json:"exclude"`
			Include          []string `json:"include"`
			RuleFiles        []string `json:"rule_files"`
			RespectGitignore *bool    `json:"respect_gitignore"`
		}{
			Exclude:          cfg.Exclude,
			Include:          cfg.Include,
			RuleFiles:        cfg.RuleFiles,
			RespectGitignore: cfg.RespectGitignore,
		})},
	}
}

// dedicatedBaseSourceSelectionSection names the domain beyond the producer's
// required five.
const dedicatedBaseSourceSelectionSection = "source-selection"

// configSectionDigest fingerprints one configuration domain.
//
// encoding/json sorts map keys, and every value here is a struct or a slice,
// so the digest is deterministic. A value that cannot be encoded gets a unique
// digest rather than a shared one — the same fail-safe direction the index
// configuration's own digest takes: a domain nobody can compare must not read
// as "matches everything".
func configSectionDigest(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "unhashable-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:16])
}

// --- dependency-cohort invalidation -------------------------------------
//
// A checkout coordinator and a ref-view manager both CACHE the description of
// the resolver-visible input cohort their generations are keyed on. Describing
// one costs a daemon-wide roster read lease and a catalog read per in-scope
// member, which is why neither re-describes on a poll — but a cached
// certificate that nothing ever refreshes is a freshness claim that stops being
// true, and a cached REFUSAL is a degraded identity that never recovers.
//
// The lifecycle is the event source for everything a cohort consumer cannot
// observe for itself, because the lifecycle is what performs those events:
//
//   - a repository owner registered (bindDedicatedGraph) — the cohort gains an
//     in-scope member, and a dedicated graph becomes readable at the same
//     moment, which is the transition that turns "tracked but not yet indexed"
//     (a refusal) into a describable member.
//   - a repository's registry entry torn down — the cohort loses a member, and
//     a description taken while the admission was closing was a refusal. Two
//     paths reach it: cleanupHooks.ReleaseGraph, which is how the forget saga
//     tears down a repository that HAS a dedicated graph, and evictRepoChecked,
//     which is how a checkout with no graph binding and the transition worker
//     drop one. Both mark on the disappearance, not on the attempt — except
//     when the catalog cannot say WHICH repository a released graph held, in
//     which case the consumers that moved cannot be named and ReleaseGraph
//     marks every one of them instead of nothing.
//   - the repository configuration reloaded (ApplyReload) — the config sections
//     the cohort digests moved. A ref-view manager also RE-READS those sections
//     per description (RefViewManagerConfig.ConfigSectionsFor), so the mark is
//     what makes it derive the reloaded configuration's digest rather than
//     re-deriving the one it already had.
//
// The one source that is NOT here is a workspace sibling's HEAD or committed
// tree moving with no lifecycle event at all. That observation belongs to the
// git watcher, which owns the ref-transition signal and reports it through
// DedicatedBaseAdvanceTrigger.HeadChanged, which marks the affected cohorts
// where a committed-base publisher is installed. Until a move is observed, a
// certified revision can name a sibling tree OID that has since moved. Two
// things bound that window: a membership change is self-observed
// (the coordinator's poll and the ref-view memo both re-check the cheap
// workspace topology token), and every BUILD path in a coordinator describes
// the cohort afresh, so no checkout layer is ever stamped with a token-aged
// revision.
//
// Nothing here reads anything: invalidation only marks, and the next
// opportunity that is allowed to describe does the work. A source may
// therefore call it as often as it likes.

// invalidateDependencyCohorts marks the cohort of every live consumer whose
// inputs could include one repository.
//
// The affected set is exactly what a cohort's scope admits: a consumer whose
// own repository is the one that moved, plus — when the repository declares a
// workspace — every consumer scoped to that workspace, since a workspace-scoped
// cohort names each of its members' bytes. A consumer in an unrelated workspace
// is deliberately left alone: re-describing it would pay a roster lease and a
// catalog read per member for an answer that cannot have moved, which is the
// daemon-wide amplification the scoped cohort exists to remove.
func (l *CheckoutLifecycle) invalidateDependencyCohorts(repoPrefix, workspaceID, reason string) {
	if l == nil || (repoPrefix == "" && workspaceID == "") {
		return
	}
	affected := func(prefix, workspace string) bool {
		if repoPrefix != "" && prefix == repoPrefix {
			return true
		}
		return workspaceID != "" && workspace == workspaceID
	}

	l.coordMu.Lock()
	coordinators := make([]*CheckoutCoordinator, 0, len(l.coordinators))
	for _, coordinator := range l.coordinators {
		// repoPrefix and workspaceID are set once by the constructor and never
		// move, so reading them outside the coordinator's own locks is safe.
		if coordinator != nil && affected(coordinator.repoPrefix, coordinator.workspaceID) {
			coordinators = append(coordinators, coordinator)
		}
	}
	l.coordMu.Unlock()
	for _, coordinator := range coordinators {
		coordinator.InvalidateDependencyCohort(reason)
	}

	// A ref-view manager is cached per repository but handed its target per
	// request, so which of its memo entries moved is decided inside it.
	l.refViewMu.Lock()
	managers := make([]*RefViewManager, 0, len(l.refViews))
	for prefix, manager := range l.refViews {
		if manager != nil && (workspaceID != "" || prefix == repoPrefix) {
			managers = append(managers, manager)
		}
	}
	l.refViewMu.Unlock()
	for _, manager := range managers {
		manager.InvalidateDependencyCohortFor(repoPrefix, workspaceID, reason)
	}
}

// invalidateDependencyCohortsForPrefix is invalidateDependencyCohorts for a
// repository whose workspace the caller has not already read.
//
// The workspace is resolved from the live registry, so a caller that has
// already REMOVED the repository must read it first and call the two-argument
// form: a prefix the registry no longer serves resolves to no workspace, and
// the siblings that lost a member would then never hear about it.
func (l *CheckoutLifecycle) invalidateDependencyCohortsForPrefix(repoPrefix, reason string) {
	l.invalidateDependencyCohorts(repoPrefix, l.workspaceForPrefix(repoPrefix), reason)
}

// invalidateAllDependencyCohorts marks every live consumer's cohort stale. It
// is what a change with no single repository behind it means — a configuration
// reload moves the digested config sections of every repository it refreshed.
func (l *CheckoutLifecycle) invalidateAllDependencyCohorts(reason string) {
	if l == nil {
		return
	}
	l.coordMu.Lock()
	coordinators := make([]*CheckoutCoordinator, 0, len(l.coordinators))
	for _, coordinator := range l.coordinators {
		if coordinator != nil {
			coordinators = append(coordinators, coordinator)
		}
	}
	l.coordMu.Unlock()
	for _, coordinator := range coordinators {
		coordinator.InvalidateDependencyCohort(reason)
	}

	l.refViewMu.Lock()
	managers := make([]*RefViewManager, 0, len(l.refViews))
	for _, manager := range l.refViews {
		if manager != nil {
			managers = append(managers, manager)
		}
	}
	l.refViewMu.Unlock()
	for _, manager := range managers {
		manager.InvalidateDependencyCohort(reason)
	}
}

// workspaceForPrefix reads one served repository's workspace, empty when the
// registry does not serve it or it declares none.
func (l *CheckoutLifecycle) workspaceForPrefix(repoPrefix string) string {
	if l == nil || l.mi == nil || repoPrefix == "" {
		return ""
	}
	idx := l.mi.GetIndexer(repoPrefix)
	if idx == nil {
		return ""
	}
	return idx.WorkspaceID()
}

// trackStarted records a coordinator whose loop is running, and forgets the
// ones started earlier for the same checkout that have since stopped.
func (l *CheckoutLifecycle) trackStarted(checkoutID string, coordinator *CheckoutCoordinator) {
	l.coordMu.Lock()
	l.started[checkoutID] = append(stillRunning(l.started[checkoutID]), coordinator)
	closing := l.coordinatorClosing
	l.coordMu.Unlock()
	// A constructor admitted before Cancel may publish its owner after the
	// first snapshot. It stays recorded for the final join, but cannot escape
	// cancellation. No callback or watcher operation runs under coordMu.
	if closing {
		coordinator.Cancel()
	}
}

// runningLocked reports whether a coordinator started for one checkout is
// still looping, and drops the stopped ones. The caller holds coordMu.
func (l *CheckoutLifecycle) runningLocked(checkoutID string) bool {
	running := stillRunning(l.started[checkoutID])
	if len(running) == 0 {
		delete(l.started, checkoutID)
		return false
	}
	l.started[checkoutID] = running
	return true
}

// stillRunning keeps the coordinators whose loop has not returned.
func stillRunning(coordinators []*CheckoutCoordinator) []*CheckoutCoordinator {
	out := make([]*CheckoutCoordinator, 0, len(coordinators))
	for _, coordinator := range coordinators {
		if coordinator.Running() {
			out = append(out, coordinator)
		}
	}
	return out
}

// installCoordinator puts a coordinator in the registry, and reports whether
// it got the slot. A coordinator that lost a race is closed here rather than
// handed back, so a caller cannot leak the goroutine it just lost.
func (l *CheckoutLifecycle) installCoordinator(checkoutID string, coordinator *CheckoutCoordinator) bool {
	return l.installCoordinatorWithHead(checkoutID, coordinator, checkoutHeadIdentity{}, false)
}

// installCoordinatorAtHead atomically publishes a coordinator and the durable
// HEAD identity it was built from. A reconciliation can therefore never see a
// newly installed coordinator without its baseline and mistake first discovery
// for a branch switch.
func (l *CheckoutLifecycle) installCoordinatorAtHead(
	checkout store_sqlite.Checkout, coordinator *CheckoutCoordinator,
) bool {
	return l.installCoordinatorWithHead(
		checkout.CheckoutID,
		coordinator,
		checkoutHeadIdentity{ref: checkout.HeadRef, commit: checkout.HeadCommit},
		true,
	)
}

// installFencedCoordinatorAtHead is installCoordinatorAtHead for a start that
// a deliberate stop may have overtaken: under the same lock as the install it
// refuses a checkout that is fenced or a lifecycle that is closing, closes the
// coordinator, and returns the stop's reason. A stop's own installs (a primary
// move's rehome) use installCoordinator, which does not read the fence the
// stop holds.
func (l *CheckoutLifecycle) installFencedCoordinatorAtHead(
	checkout store_sqlite.Checkout, coordinator *CheckoutCoordinator,
) (installed bool, refused string) {
	return l.installCoordinatorUnless(
		checkout.CheckoutID,
		coordinator,
		checkoutHeadIdentity{ref: checkout.HeadRef, commit: checkout.HeadCommit},
		true,
		l.activationStopLocked,
	)
}

func (l *CheckoutLifecycle) installCoordinatorWithHead(
	checkoutID string,
	coordinator *CheckoutCoordinator,
	head checkoutHeadIdentity,
	rememberHead bool,
) bool {
	installed, _ := l.installCoordinatorUnless(checkoutID, coordinator, head, rememberHead, nil)
	return installed
}

// installCoordinatorUnless installs coordinator unless the slot is taken or
// refuseLocked, read under coordMu, names a reason. Either way the coordinator
// is closed; refused carries the reason, empty for a lost race.
func (l *CheckoutLifecycle) installCoordinatorUnless(
	checkoutID string,
	coordinator *CheckoutCoordinator,
	head checkoutHeadIdentity,
	rememberHead bool,
	refuseLocked func(checkoutID string) string,
) (installed bool, refused string) {
	l.coordMu.Lock()
	if refuseLocked != nil {
		if stop := refuseLocked(checkoutID); stop != "" {
			l.coordMu.Unlock()
			_ = coordinator.Close()
			l.oweRetirement(coordinator.DrainRetirements()...)
			return false, stop
		}
	}
	if _, raced := l.coordinators[checkoutID]; raced {
		l.coordMu.Unlock()
		_ = coordinator.Close()
		return false, ""
	}
	l.installCheckoutTextRestartLocked(checkoutID, coordinator)
	l.coordinators[checkoutID] = coordinator
	if rememberHead {
		if l.coordinatorHeads == nil {
			l.coordinatorHeads = map[string]checkoutHeadIdentity{}
		}
		l.coordinatorHeads[checkoutID] = head
	} else {
		delete(l.coordinatorHeads, checkoutID)
	}
	// Published under coordMu, so the gauge write is ordered with the
	// registry mutation it reports. Emitting it after the unlock lets two
	// racing transitions apply their levels in the opposite order and leave
	// the gauge stale until the next install or drop.
	viewmetrics.SetGauge(viewmetrics.Coordinators, int64(len(l.coordinators)))
	l.coordMu.Unlock()
	// An install that did not come through an activation (an eager runtime
	// worktree, a transition) can push the count over the cap too.
	l.wakeParker()
	return true, ""
}

// dropCoordinator stops a coordinator while its checkout and route may
// survive for a replacement.
func (l *CheckoutLifecycle) dropCoordinator(checkoutID string) {
	l.stopCoordinator(checkoutID, "", true)
}

// stopCoordinator stops one checkout's coordinator and takes over what it was
// still going to collect. A known incarnation fences a teardown of old rows.
//
// It waits for an in-flight cycle, so the generation that cycle is filling
// reaches a terminal state before the checkout's rows are touched. The
// handover matters just as much: a stopped coordinator is the last thing that
// knows which generations were built for its checkout, and the sweep is what
// keeps insisting on them once it is gone.
func (l *CheckoutLifecycle) stopCoordinator(checkoutID, incarnation string, retainText bool) {
	l.stopCheckoutCoordinator(checkoutID, incarnation, retainText, nil)
}

func (l *CheckoutLifecycle) stopCheckoutCoordinator(checkoutID, incarnation string, retainText bool, expected *CheckoutCoordinator) bool {
	if l == nil {
		return false
	}
	l.coordMu.Lock()
	coordinator := l.coordinators[checkoutID]
	if expected != nil && coordinator != expected {
		l.coordMu.Unlock()
		return false
	}
	if coordinator != nil && incarnation != "" && coordinator.textOwner.incarnation != "" &&
		coordinator.textOwner.incarnation != incarnation {
		l.coordMu.Unlock()
		return false
	}
	if parked := l.textRestarts[checkoutID]; !retainText && parked != nil &&
		(incarnation == "" || parked.owner.incarnation == incarnation) {
		l.revokeCheckoutTextRestartLocked(checkoutID)
	}
	var restart *checkoutTextRestart
	if slot := l.textRestarts[checkoutID]; retainText && coordinator != nil && slot != nil && slot.actor == coordinator {
		restart = slot
	}
	// Any stop also gives back a parked record (checkout_park.go).
	parked := l.detachParkedLocked(checkoutID, incarnation)
	delete(l.coordinators, checkoutID)
	delete(l.coordinatorHeads, checkoutID)
	// Under coordMu for the same reason as the install side: the level and
	// the registry it counts move together.
	viewmetrics.SetGauge(viewmetrics.Coordinators, int64(len(l.coordinators)))
	l.coordMu.Unlock()
	// A checkout that no longer holds a build loop here is one nobody is
	// asking about any more — it was forgotten, retired, or is being rebuilt —
	// so a stated reason for it having none stops being a fact about the
	// daemon's present. Bounded here rather than only on a successful install,
	// or an untracked checkout's reason would outlive it for the life of the
	// process.
	l.clearCoordinatorStartFailure(checkoutID)
	l.forgetMutationRefusal(checkoutID)
	if coordinator != nil {
		err := coordinator.Close()
		if restart != nil {
			l.finishCheckoutTextStop(checkoutID, restart, err == nil)
		}
		l.oweRetirement(coordinator.DrainRetirements()...)
		l.stopCheckoutWorkspaces(coordinator.root)
	}
	l.drainParkedCheckout(parked)
	return true
}

// stopCheckoutWorkspaces stops the language servers a checkout's enrichment
// stage left rooted at its working copy.
//
// It runs after Close, which is what makes the pairs reclaimable: the in-flight
// cycle has finished, so the pass that held them has released them. A checkout
// loses its coordinator when it is forgotten, expires, or has its directory
// removed — which is when a server rooted there stops having anything to answer
// about, so leaving reclamation to the router's idle reaper would keep a
// subprocess alive over a directory nobody can read for the length of its TTL.
func (l *CheckoutLifecycle) stopCheckoutWorkspaces(root string) {
	if l == nil || l.mi == nil || root == "" {
		return
	}
	l.mi.semanticMgr.CheckoutWorkspaces().EvictRoot(root)
}

// oweRetirement records generations the lifecycle has to collect because no
// coordinator is left to offer them. It returns the number newly queued;
// only new debt is counted owed and wakes the idle retirement worker.
func (l *CheckoutLifecycle) oweRetirement(generations ...int64) int {
	if l == nil || l.store == nil || len(generations) == 0 {
		return 0
	}
	var added []int64
	l.coordMu.Lock()
	if l.owed == nil {
		l.owed = make(map[int64]struct{}, len(generations))
	}
	for _, generationID := range generations {
		if generationID <= 0 {
			continue
		}
		if _, known := l.owed[generationID]; known {
			continue
		}
		if added == nil {
			added = make([]int64, 0, len(generations))
		}
		added = append(added, generationID)
		l.owed[generationID] = struct{}{}
	}
	l.coordMu.Unlock()
	for _, generationID := range added {
		countRetirementOwed(l.store, generationID, viewmetrics.OwedReleased)
	}
	if len(added) > 0 {
		notifyDeferredRetirementWork()
	}
	return len(added)
}

// oweRoutedGenerations remembers what a checkout's route names, so the payload
// survives only as long as the route does.
//
// It is read before the teardown withdraws the route rather than after: once
// the row is gone, the two generation ids it held are unreachable — nothing
// else in the catalog names a checkout's layers — and the payload would sit in
// the database with no id anything could offer for collection.
func (l *CheckoutLifecycle) oweRoutedGenerations(ctx context.Context, checkoutID string) {
	if l == nil || l.catalog == nil || checkoutID == "" {
		return
	}
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	if err != nil || !found {
		return
	}
	l.oweRetirement(route.CommitGenerationID, route.DirtyGenerationID)
}

// withdrawStaleRoute removes a route row left under a checkout that has stopped
// being served through the automatic lane, and takes over the generations it
// was naming.
//
// It is the sweep's half of a promotion: the flip is the commit point and the
// withdrawal that follows it is cleanup, so a withdrawal that failed there
// leaves a row for the next pass over the family to find. Reading the route
// first is what keeps the read cheap for the checkouts — every dedicated one,
// every sweep — that have no route at all.
func (l *CheckoutLifecycle) withdrawStaleRoute(ctx context.Context, checkoutID string) {
	if l == nil || l.catalog == nil || checkoutID == "" {
		return
	}
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	if err != nil || !found {
		return
	}
	l.oweRetirement(route.CommitGenerationID, route.DirtyGenerationID)
	l.withdrawAutomaticRoute(ctx, checkoutID)
}

// SignalCheckout marks one checkout dirty, and reports whether anything was
// listening. It is the entry point for every signal source outside the
// coordinator — a watcher rooted at the checkout, an editor extension, a
// post-checkout hook — so none of them has to reach into the registry.
func (l *CheckoutLifecycle) SignalCheckout(checkoutID, reason string) bool {
	if l == nil {
		return false
	}
	l.coordMu.Lock()
	coordinator := l.coordinators[checkoutID]
	l.coordMu.Unlock()
	if coordinator == nil {
		return false
	}
	coordinator.Signal(reason)
	return true
}

// ViewLeases is the lease manager every coordinator hands to retirement. A
// caller materializing checkout views must materialize through this manager,
// or a sweep will collect the generations its readers are holding.
func (l *CheckoutLifecycle) ViewLeases() *graphview.LeaseManager {
	if l == nil {
		return nil
	}
	return l.leases
}

// Cancel permanently closes every producer admission and revokes their
// lifetimes before joining any one of them. Actual ownership remains with
// Close, including actors a previously admitted constructor records later.
func (l *CheckoutLifecycle) Cancel() {
	if l == nil {
		return
	}
	l.cancelOnce.Do(func() {
		l.stopParkLoop()
		if l.baseAdoptionRelease != nil {
			l.baseAdoptionRelease()
		}
		l.stopAnalysisLane()
		l.stopRepositoryAdmissions()
		l.stopRepositoryPublishers()
		l.cancelRepositoryCleanup()
		l.cancelCheckoutObservations()
		l.stopAllRefViews()
		l.transitionMu.Lock()
		l.transitionClosed = true
		cancel := l.cancelTransitions
		l.transitionMu.Unlock()
		if cancel != nil {
			cancel()
		}
		l.retryMu.Lock()
		l.retryClosing = true
		for familyID, retry := range l.familyRetries {
			retry.timer.Stop()
			delete(l.familyRetries, familyID)
		}
		l.stopBareOwnerRetryLocked()
		l.retryMu.Unlock()
		l.coordMu.Lock()
		l.coordinatorClosing = true
		for id := range l.textRestarts {
			l.revokeCheckoutTextRestartLocked(id)
		}
		// Parked records are memory: shutdown discards them as it discards
		// live coordinators' caches.
		l.parked = nil
		viewmetrics.SetGauge(viewmetrics.CheckoutsParked, 0)
		actors := make(map[*CheckoutCoordinator]struct{})
		for _, actor := range l.coordinators {
			actors[actor] = struct{}{}
		}
		for _, started := range l.started {
			for _, actor := range started {
				actors[actor] = struct{}{}
			}
		}
		l.coordMu.Unlock()
		for actor := range actors {
			actor.Cancel()
		}
	})
}

// Close permanently closes lifecycle admission and joins its producers and
// cleanup worker before the owning server releases indexers or the Store.
func (l *CheckoutLifecycle) Close() error {
	if l == nil {
		return nil
	}
	l.Cancel()
	l.joinParkLoop()
	l.parkWG.Wait()
	// The last minute of use reaches the store before it closes.
	if l.catalog != nil {
		flushCtx, cancelFlush := context.WithTimeout(context.Background(), idleCheckoutFinalFlush)
		if err := l.flushCheckoutUse(flushCtx); err != nil && l.logger != nil {
			l.logger.Debug("checkout lifecycle: final last-use flush failed", zap.Error(err))
		}
		cancelFlush()
	}
	l.closeAnalysisLane()
	readersDrained := l.stopRepositoryAdmissions()
	publishersDrained := l.stopRepositoryPublishers()
	l.closeRepositoryCleanup()
	l.closeCheckoutObservations()
	l.closeAllRefViews()
	l.transitionWG.Wait()

	// Stop admitting on-demand activations and join the ones already building.
	// Cancelling the transition context above already told any in-flight build
	// to wind down; this waits for each to finish installing or bail, so its
	// coordinator is in the registry the snapshot below closes and no activation
	// can register one after that snapshot.
	l.coordinatorStartWG.Wait()

	// Serialize the retry phase of concurrent Close calls. The admission gate
	// and WaitGroup share retryMu, so no callback can Add after this goroutine
	// starts waiting, and no new timer can be published until Close returns.
	l.retryCloseMu.Lock()
	defer l.retryCloseMu.Unlock()
	// Keep a final sweep on every Close, including a repeated close after a
	// delayed callback observed an old timer entry. Cancel's once permanently
	// shuts admission; it must not suppress this idempotent resource cleanup.
	l.retryMu.Lock()
	for familyID, retry := range l.familyRetries {
		retry.timer.Stop()
		delete(l.familyRetries, familyID)
	}
	l.stopBareOwnerRetryLocked()
	l.retryMu.Unlock()
	l.retryWG.Wait()

	l.coordMu.Lock()
	coordinators := make([]*CheckoutCoordinator, 0, len(l.coordinators))
	for _, coordinator := range l.coordinators {
		coordinators = append(coordinators, coordinator)
	}
	l.coordinators = map[string]*CheckoutCoordinator{}
	l.coordMu.Unlock()

	var errs []error
	for _, coordinator := range coordinators {
		if err := coordinator.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	// Before the drain, not after it: every started actor holds its
	// repository's owner admission until its loop ends, so waiting for the
	// admissions to drain first would wait on coordinators nothing has closed
	// yet. Registry actors are closed above; these are the off-route ones a
	// transition drives before anything registers them.
	l.closeStartedRepositoryCoordinators()
	<-readersDrained
	// Repeated after the drain for the reason it was originally placed there:
	// a constructor admitted just before shutdown records its actor in started
	// after the sweep above may have read it, and the drain is the fence that
	// proves every such constructor has finished.
	l.closeStartedRepositoryCoordinators()
	l.coordinatorLeaseWG.Wait()
	<-publishersDrained
	return errors.Join(errs...)
}

// LiveCoordinators counts the checkouts this process is running a build loop
// for. An empty familyID counts every family the daemon holds.
func (l *CheckoutLifecycle) LiveCoordinators(familyID string) int {
	return l.liveCoordinators(familyID)
}

// liveCoordinators counts the checkouts whose build loop is running, whether or
// not the registry holds them yet. An empty familyID counts every family.
func (l *CheckoutLifecycle) liveCoordinators(familyID string) int {
	if l == nil {
		return 0
	}
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	live := make(map[string]struct{}, len(l.coordinators))
	for checkoutID, coordinator := range l.coordinators {
		if familyID == "" || coordinator.familyID == familyID {
			live[checkoutID] = struct{}{}
		}
	}
	for checkoutID, coordinators := range l.started {
		running := stillRunning(coordinators)
		if len(running) == 0 {
			delete(l.started, checkoutID)
			continue
		}
		l.started[checkoutID] = running
		// Every coordinator started for one checkout carries that checkout's
		// family, so the first one answers for the whole entry.
		if familyID == "" || running[0].familyID == familyID {
			live[checkoutID] = struct{}{}
		}
	}
	return len(live)
}

func (l *CheckoutLifecycle) lockExplicitRetirementSweep() {
	l.retirementSweepWaiting.Add(1)
	l.retirementSweepMu.Lock()
	l.retirementSweepWaiting.Add(-1)
}

// sweepRetirements retries the generations whose retirement was refused when
// the coordinator offered them — leased by a view that has since closed, or
// still named as the base of a layer that has since been collected itself.
//
// It insists three times over: once through every live coordinator's own
// backlog, once through the lifecycle's, which holds what a coordinator that is
// no longer running left owing, and once through the catalog itself, which is
// the only one of the three a crash cannot erase. A withdrawn route's
// generations are the whole of the second list's reason to exist — they are
// refused while the route still names them and collectable the moment the
// teardown removes it.
func (l *CheckoutLifecycle) sweepRetirements(ctx context.Context) int {
	// The sweep holds retirementSweepMu, which every queued caller and the
	// deferred worker's bursts wait for. With that worker running, a
	// generation over the WAL mark stops and stays owed to its bursts.
	if l.deferredSeedRetirementsEnabled() {
		ctx = store_sqlite.WithRetirementWALYield(ctx)
	}
	l.lockExplicitRetirementSweep()
	defer l.retirementSweepMu.Unlock()

	l.coordMu.Lock()
	coordinators := make([]*CheckoutCoordinator, 0, len(l.coordinators))
	served := make(map[string]struct{}, len(l.coordinators))
	for checkoutID, coordinator := range l.coordinators {
		coordinators = append(coordinators, coordinator)
		served[checkoutID] = struct{}{}
	}
	owed := make([]int64, 0, len(l.owed))
	for generationID := range l.owed {
		owed = append(owed, generationID)
	}
	l.coordMu.Unlock()

	retired := 0
	for _, coordinator := range coordinators {
		retired += coordinator.SweepRetirements(ctx)
	}
	if l.store == nil {
		return retired
	}
	owed = append(owed, l.orphanedGenerations(ctx, served, owed)...)
	retireNewestFirst(owed)

	inUse := func(generationID int64) bool {
		return l.leases.InUse(generationID) || l.store.PayloadBuildFlightActive(generationID)
	}
	for _, generationID := range owed {
		started := time.Now()
		// A finished retirement logs itself (logRetiredGeneration).
		err := l.store.RetirePayloadGeneration(ctx, generationID, inUse)
		if err != nil && l.logger != nil {
			elapsed := time.Since(started)
			log := l.logger.Debug
			if elapsed > 5*time.Second {
				log = l.logger.Info
			}
			log("checkout lifecycle generation retirement did not finish",
				zap.Int64("generation_id", generationID),
				zap.Float64("elapsed_seconds", elapsed.Seconds()),
				zap.Error(err))
		}
		if err != nil && !errors.Is(err, store_sqlite.ErrCatalogNotFound) {
			continue
		}
		if err == nil {
			retired++
		}
		l.coordMu.Lock()
		delete(l.owed, generationID)
		l.coordMu.Unlock()
	}
	return retired
}

// EnableDeferredSeedRetirements lets a daemon move physical retirement off
// its query-readiness path after it has installed a post-ready worker. Calling
// it repeatedly is safe. Other Seed callers retain synchronous retirement.
func (l *CheckoutLifecycle) EnableDeferredSeedRetirements() {
	if l == nil {
		return
	}
	l.deferredRetirementMu.Lock()
	l.deferSeedRetirements = true
	l.deferredRetirementMu.Unlock()
}

func (l *CheckoutLifecycle) deferredSeedRetirementsEnabled() bool {
	if l == nil {
		return false
	}
	l.deferredRetirementMu.RLock()
	enabled := l.deferSeedRetirements
	l.deferredRetirementMu.RUnlock()
	return enabled
}

// orphanedGenerations re-derives, from the catalog, the generations no one is
// left to offer for retirement.
//
// The owed set and every coordinator's backlog live in memory, so a process
// that dies between superseding a generation and retiring it loses the only
// handle on it: nothing in the catalog names a discarded generation, and the
// payload would sit in the database for the life of the installation. The scan
// is the handle that survives — it reads the rows themselves rather than the
// pointers into them.
//
// What it offers is not a decision about whether a generation may go. Every
// candidate goes through RetirePayloadGeneration like any other, so routed,
// based-upon and leased generations are refused there, and the scan can afford
// to be generous: a candidate that is still in use is simply refused again on
// the next sweep.
//
// Two rules keep it off work that is not its own. A checkout with a live
// coordinator owns everything built for it — backlog, reuse cache and both
// route slots — so its generations are skipped entirely; and a ready checkout
// layer is a candidate only once its checkout's route has stopped naming it.
// Every individual listing is capped; exclusive cursors continue until each
// cohort is exhausted. Routes are still read at most once per distinct checkout.
func (l *CheckoutLifecycle) orphanedGenerations(
	ctx context.Context,
	served map[string]struct{},
	known []int64,
) []int64 {
	if l.catalog == nil {
		return nil
	}
	seen := make(map[int64]struct{}, len(known))
	for _, generationID := range known {
		seen[generationID] = struct{}{}
	}
	var out []int64
	collect := func(row store_sqlite.ViewGeneration) {
		if row.GenerationID <= 0 {
			return
		}
		if _, duplicate := seen[row.GenerationID]; duplicate {
			return
		}
		seen[row.GenerationID] = struct{}{}
		out = append(out, row.GenerationID)
	}

	// A dedicated base is decided on its chain rather than on a route or a
	// coordinator, so the two scans below hand it here instead of judging it.
	// See dedicatedChainRetirementCandidates.
	var dedicated []store_sqlite.ViewGeneration

	const retirementScanPageSize = 512

	// The states a supersede, a failed publish or an interrupted retire leaves
	// behind. Whoever built one, nothing is meant to still be reading it. Walk
	// every page: newer rows protected by a live checkout must not hide an older
	// orphan behind the catalog listing bound.
	var discardedBeforeGenerationID int64
	for {
		discarded, scanErr := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
			States: []store_sqlite.ViewGenerationState{
				store_sqlite.ViewGenerationSuperseded,
				store_sqlite.ViewGenerationRetiring,
			},
			BeforeGenerationID: discardedBeforeGenerationID,
			Limit:              retirementScanPageSize,
		})
		if scanErr != nil {
			l.logger.Debug("checkout lifecycle: could not scan discarded generations", zap.Error(scanErr))
			return out
		}
		for _, row := range discarded {
			if dedicatedBaseGenerationRow(row) {
				dedicated = append(dedicated, row)
				continue
			}
			if _, live := served[row.CheckoutID]; live {
				continue
			}
			collect(row)
		}
		if len(discarded) < retirementScanPageSize {
			break
		}
		discardedBeforeGenerationID = discarded[len(discarded)-1].GenerationID
	}

	// A graph deletion removes the last durable owner pointer before payload
	// retirement can necessarily finish (a live lease may refuse it). Recover
	// that backlog directly from the surviving generation rows. Pagination is
	// deliberate: healthy or still-referenced rows must not pin older orphaned
	// generations behind the catalog listing bound.
	const abandonedBuildingGrace = time.Minute
	abandonedBuildingBefore := l.clock().Add(-abandonedBuildingGrace).Unix()
	scanRetirementState := func(state store_sqlite.ViewGenerationState, label string) {
		var beforeGenerationID int64
		for {
			rows, scanErr := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
				States:             []store_sqlite.ViewGenerationState{state},
				BeforeGenerationID: beforeGenerationID,
				Limit:              retirementScanPageSize,
			})
			if scanErr != nil {
				l.logger.Warn("indexer: could not scan retirement generations",
					zap.String("state", label), zap.Error(scanErr))
				return
			}
			for _, row := range rows {
				if state == store_sqlite.ViewGenerationBuilding &&
					row.CreatedAt >= l.buildingRecoveryCutoff &&
					row.CreatedAt > abandonedBuildingBefore {
					continue
				}
				if state == store_sqlite.ViewGenerationBuilding &&
					l.store.PayloadBuildFlightActive(row.GenerationID) {
					continue
				}
				collect(row)
			}
			if len(rows) < retirementScanPageSize {
				return
			}
			beforeGenerationID = rows[len(rows)-1].GenerationID
		}
	}
	scanRetirementState(store_sqlite.ViewGenerationFailed, "failed")
	scanRetirementState(store_sqlite.ViewGenerationBuilding, "building")

	const orphanedGraphPageSize = 512
	var beforeGenerationID int64
	for {
		rows, scanErr := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
			States:                  []store_sqlite.ViewGenerationState{store_sqlite.ViewGenerationReady},
			MissingGraph:            true,
			ExcludeContractAttached: true,
			BeforeGenerationID:      beforeGenerationID,
			Limit:                   orphanedGraphPageSize,
		})
		if scanErr != nil {
			l.logger.Debug("checkout lifecycle: could not scan deleted-graph generations", zap.Error(scanErr))
			break
		}
		for _, row := range rows {
			collect(row)
		}
		if len(rows) < orphanedGraphPageSize {
			break
		}
		beforeGenerationID = rows[len(rows)-1].GenerationID
	}

	// Ready checkout layers are the other half: a coordinator that stopped
	// without draining leaves its commit cache published and unreferenced, and
	// only the route can say whether a layer is still the one being served.
	// Cursor through every page so newer routed or served layers cannot hide an
	// older orphan behind the catalog listing bound.
	routes := map[string]store_sqlite.CheckoutRoute{}
	var layerBeforeGenerationID int64
	for {
		layers, scanErr := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
			States:             []store_sqlite.ViewGenerationState{store_sqlite.ViewGenerationReady},
			OwnerKind:          checkoutLayerOwnerKind,
			BeforeGenerationID: layerBeforeGenerationID,
			Limit:              retirementScanPageSize,
		})
		if scanErr != nil {
			l.logger.Debug("checkout lifecycle: could not scan checkout layers", zap.Error(scanErr))
			return out
		}
		// A dedicated base carries the same owner kind as a checkout layer, so
		// this cohort holds both. Take the bases out before the route pass:
		// routes name commit and dirty generations only, so a route lookup can
		// say nothing about a base, and the coordinator whose liveness the pass
		// defers to does not own one either — the publisher does.
		for _, row := range layers {
			if dedicatedBaseGenerationRow(row) {
				dedicated = append(dedicated, row)
			}
		}
		candidates, routeErr := readyLayerRetirementCandidates(
			ctx, layers, served, routes, l.catalog.GetCheckoutRoutes,
		)
		if routeErr != nil {
			// A failed catalog read is not evidence that every route is absent.
			// Stop this cohort conservatively; a later sweep can retry it.
			l.logger.Debug("checkout lifecycle: could not batch checkout routes", zap.Error(routeErr))
			return out
		}
		for _, row := range candidates {
			collect(row)
		}
		if len(layers) < retirementScanPageSize {
			break
		}
		layerBeforeGenerationID = layers[len(layers)-1].GenerationID
	}

	for _, row := range l.dedicatedChainRetirementCandidates(ctx, dedicated) {
		collect(row)
	}
	return out
}

func readyLayerRetirementCandidates(
	ctx context.Context,
	layers []store_sqlite.ViewGeneration,
	served map[string]struct{},
	routes map[string]store_sqlite.CheckoutRoute,
	lookup func(context.Context, []string) (map[string]store_sqlite.CheckoutRoute, error),
) ([]store_sqlite.ViewGeneration, error) {
	eligible := make([]store_sqlite.ViewGeneration, 0, len(layers))
	unresolved := make([]string, 0, len(layers))
	for _, row := range layers {
		if row.CheckoutID == "" {
			// A layer that names no checkout has no route to check it
			// against, so nothing here can tell whether it is still served.
			continue
		}
		if _, live := served[row.CheckoutID]; live {
			continue
		}
		switch row.GenerationKind {
		case CommitLayerGenerationKind, DirtyLayerGenerationKind:
		default:
			continue
		}
		eligible = append(eligible, row)
		if _, cached := routes[row.CheckoutID]; cached {
			continue
		}
		// Install the missing-route value before the batch so it also acts as
		// this page's de-duplication marker.
		routes[row.CheckoutID] = store_sqlite.CheckoutRoute{}
		unresolved = append(unresolved, row.CheckoutID)
	}
	if len(unresolved) > 0 {
		resolved, err := lookup(ctx, unresolved)
		if err != nil {
			for _, checkoutID := range unresolved {
				delete(routes, checkoutID)
			}
			return nil, err
		}
		for _, checkoutID := range unresolved {
			// A checkout with no route row names nothing. Its zero route is
			// already cached, so a repeat on a later page is never re-read.
			if route, found := resolved[checkoutID]; found {
				routes[checkoutID] = route
			}
		}
	}

	candidates := eligible[:0]
	for _, row := range eligible {
		route := routes[row.CheckoutID]
		if route.CommitGenerationID == row.GenerationID || route.DirtyGenerationID == row.GenerationID {
			continue
		}
		candidates = append(candidates, row)
	}
	// This batch is a retirement hint, not delete authorization. A route that
	// starts protecting a candidate after the read is caught by the catalog's
	// transactional retirement guard; one withdrawn after the read can wait for
	// the next sweep without compromising correctness.
	return candidates, nil
}

// DedicatedBaseGenerationKind is the generation kind a dedicated graph's
// committed base carries. The builders spell it as a literal
// (builder_dedicated_claimed.go, builder_dedicated_delta.go) and so does the
// catalog; it is named here because the retirement sweep has to tell a base
// apart from the commit and dirty layers that share its owner kind —
// checkoutLayerOwnerKind IS "dedicated_graph", so owner kind alone cannot.
const DedicatedBaseGenerationKind = "dedicated"

const (
	// defaultSupersededDedicatedChainRetention is how many replaced chains per
	// graph survive the sweep when nothing configures a window.
	defaultSupersededDedicatedChainRetention = 2
	// maxDedicatedChainAncestry bounds one chain walk. It matches the catalog's
	// hard ancestry limit, which no published chain can exceed, so reaching it
	// means the walk is following something the protocol cannot have built.
	maxDedicatedChainAncestry = 64
	// maxDedicatedChainRetirementCandidates bounds what one sweep offers. A
	// database carrying a long-leaked backlog drains over several passes rather
	// than in one unbounded one; ordering is newest-first, which is the only
	// order a chain can be collected in anyway.
	maxDedicatedChainRetirementCandidates = 256
)

// dedicatedBaseGenerationRow reports a dedicated graph's committed base.
func dedicatedBaseGenerationRow(row store_sqlite.ViewGeneration) bool {
	return row.GenerationID > 0 && row.GraphID != "" &&
		row.OwnerKind == checkoutLayerOwnerKind &&
		row.GenerationKind == DedicatedBaseGenerationKind
}

func (l *CheckoutLifecycle) supersededChainRetentionWindow() int {
	switch {
	case l.supersededChainRetention > 0:
		return l.supersededChainRetention
	case l.supersededChainRetention < 0:
		return 0
	default:
		return defaultSupersededDedicatedChainRetention
	}
}

// dedicatedChainRetirementCandidates decides which of a dedicated graph's bases
// nothing is left to read.
//
// A base is not decided the way a checkout layer is. No route names one — a
// route points at commit and dirty generations — and no coordinator owns one;
// the publisher does, and the graph's active pointer is what says which base is
// current. So the two scans that feed this hand their dedicated rows over
// undecided, and the decision is made on the chain instead: everything the
// active pointer still composes is retained, a small window of the most
// recently replaced chains is retained beside it so a revert can re-adopt
// rather than rebuild, and what is left is offered. A graph whose row has been
// deleted has no active pointer and nothing left to revert into, so it retains
// nothing at all.
//
// Offered is not collected. Every candidate still goes through
// RetirePayloadGeneration, so a generation a dependent's layer still names as
// its base, one a lease is holding open, and one a publication attempt is still
// bound to are each refused there and re-offered on the next sweep. This pass
// decides only what is worth asking about, which is what keeps the ancestry of
// the live chain — always ready, always referenced — out of the sweep entirely
// instead of being refused on every pass forever.
//
// The dependent pin makes that last sentence load-bearing rather than
// incidental. A dependent in the committed regime STAYS on the base it was
// built against while the family advances past it
// (CheckoutCoordinator.pinRoutedBase), so a replaced base outside the
// retention window is now routinely still referenced — by a live checkout's
// own delta, deliberately and indefinitely. Offering it every pass would be
// exactly the "refused on every pass forever" this pass exists to avoid, and
// it would never collect the payload either. So a pinned base is retained like
// the live chain, and the pin is asked for back instead: the holders are
// signalled (RequestBaseRelease), they recompose over the current base in one
// compare-and-set, and the generation is collectable on a later pass.
// Recomposition therefore happens only when the base must go, and always
// BEFORE it goes.
func (l *CheckoutLifecycle) dedicatedChainRetirementCandidates(
	ctx context.Context,
	rows []store_sqlite.ViewGeneration,
) []store_sqlite.ViewGeneration {
	if l == nil || l.catalog == nil || len(rows) == 0 {
		return nil
	}
	pins := l.pinnedDedicatedBases()
	defer pins.requestRelease(l)
	byID := make(map[int64]store_sqlite.ViewGeneration, len(rows))
	byGraph := map[string][]store_sqlite.ViewGeneration{}
	graphs := make([]string, 0, 4)
	for _, row := range rows {
		if !dedicatedBaseGenerationRow(row) {
			continue
		}
		if _, duplicate := byID[row.GenerationID]; duplicate {
			continue
		}
		byID[row.GenerationID] = row
		if _, known := byGraph[row.GraphID]; !known {
			graphs = append(graphs, row.GraphID)
		}
		byGraph[row.GraphID] = append(byGraph[row.GraphID], row)
	}
	var out []store_sqlite.ViewGeneration
	for _, graphID := range graphs {
		out = append(out, l.dedicatedGraphRetirementCandidates(ctx, graphID, byGraph[graphID], byID, pins)...)
		if len(out) >= maxDedicatedChainRetirementCandidates {
			return out[:maxDedicatedChainRetirementCandidates]
		}
	}
	return out
}

// basePinRegistry is what the live coordinators' routes are holding: which
// replaced committed bases are still composed under a served checkout, and who
// to ask when one of them has to go.
//
// It is a snapshot, taken once per sweep. Both ways of being out of date are
// safe — see CheckoutCoordinator.basePinned — because it only ever RETAINS a
// candidate and asks for it back. Nothing here is delete authorization; the
// catalog's own reference guard remains the authority.
type basePinRegistry struct {
	holders map[int64][]*CheckoutCoordinator
	release map[int64][]*CheckoutCoordinator
	reasons map[int64]string
}

// pinnedDedicatedBases snapshots the base every live coordinator's route is
// pinned to.
//
// The registry snapshot is taken under coordMu and the coordinators are asked
// outside it, as every other fan-out here does: a coordinator's own lock is not
// this lock's to wait behind.
func (l *CheckoutLifecycle) pinnedDedicatedBases() *basePinRegistry {
	pins := &basePinRegistry{holders: map[int64][]*CheckoutCoordinator{}}
	if l == nil {
		return pins
	}
	l.coordMu.Lock()
	coordinators := make([]*CheckoutCoordinator, 0, len(l.coordinators))
	for _, coordinator := range l.coordinators {
		if coordinator != nil {
			coordinators = append(coordinators, coordinator)
		}
	}
	l.coordMu.Unlock()
	for _, coordinator := range coordinators {
		if generationID := coordinator.PinnedBaseGeneration(); generationID > 0 {
			pins.holders[generationID] = append(pins.holders[generationID], coordinator)
		}
	}
	return pins
}

// pinned reports whether a live route is composed over this generation, and
// records that the pass wanted to offer it: a base the retention window no
// longer covers is one the holders have to be asked to release.
func (p *basePinRegistry) pinned(row store_sqlite.ViewGeneration, reason string) bool {
	if p == nil {
		return false
	}
	holders := p.holders[row.GenerationID]
	if len(holders) == 0 {
		return false
	}
	if p.release == nil {
		p.release = map[int64][]*CheckoutCoordinator{}
		p.reasons = map[int64]string{}
	}
	if _, asked := p.release[row.GenerationID]; !asked {
		p.release[row.GenerationID] = holders
		p.reasons[row.GenerationID] = reason
	}
	return true
}

// requestRelease asks every holder of a base this pass would have offered to
// recompose off it. It runs after the decision, outside coordMu, and it makes
// no catalog write: the recomposition is the coordinator's own next cycle, and
// the generation is collected by a later sweep once the pin is gone.
func (p *basePinRegistry) requestRelease(l *CheckoutLifecycle) {
	if p == nil || l == nil || len(p.release) == 0 {
		return
	}
	for generationID, holders := range p.release {
		asked := 0
		for _, coordinator := range holders {
			if coordinator.RequestBaseRelease(generationID, p.reasons[generationID]) {
				asked++
			}
		}
		l.logger.Debug("checkout lifecycle: asked dependents to release a replaced committed base",
			zap.Int64("generation", generationID),
			zap.Int("holders", len(holders)), zap.Int("asked", asked))
	}
}

// dedicatedGraphRetirementCandidates decides one graph's bases.
func (l *CheckoutLifecycle) dedicatedGraphRetirementCandidates(
	ctx context.Context,
	graphID string,
	rows []store_sqlite.ViewGeneration,
	byID map[int64]store_sqlite.ViewGeneration,
	pins *basePinRegistry,
) []store_sqlite.ViewGeneration {
	head, _, err := l.catalog.GetDedicatedBaseRetention(ctx, graphID)
	if err != nil {
		// A failed read is not evidence that the graph has no live chain.
		l.logger.Debug("checkout lifecycle: could not read dedicated graph for retirement",
			zap.String("graph_id", graphID), zap.Error(err))
		return nil
	}
	// The two inventory scans are individually ordered but interleaved by
	// state. Restore publisher preference and child-before-parent order.
	sort.Slice(rows, func(i, j int) bool { return rows[i].GenerationID > rows[j].GenerationID })
	retained, complete := l.retainReplacedChains(head, rows, byID)
	out := make([]store_sqlite.ViewGeneration, 0, len(rows))
	for _, row := range rows {
		if row.State == store_sqlite.ViewGenerationRetiring {
			// Its fence is already committed, so the decision was taken on an
			// earlier pass and what is left is to finish it.
			out = append(out, row)
			continue
		}
		if !complete || retained[row.GenerationID] != "" {
			continue
		}
		// A base a live checkout's routed delta is still composed over (the
		// dependent pin) is retained rather than offered, and its holders are
		// asked to recompose off it. Retaining its chain too: the pinned
		// generation's own ancestors are what the dependent's view composes,
		// so offering one of them would be offering a piece of a stack that
		// is being read right now.
		if pins.pinned(row, fmt.Sprintf(
			"the committed base %d this checkout is composed over is past the retention window",
			row.GenerationID)) {
			walkDedicatedChain(row.GenerationID, byID, retained, StoredCopyWorktree, nil)
			continue
		}
		out = append(out, row)
	}
	return out
}

// retainReplacedChains decides the window for retirement, quiet routes and
// stored-copy status. Rows are newest first. A missing graph has no window;
// neither does a deliberately released head, even during a failed return.
// A missing hop under the live pointer is an incomplete inventory, not a
// license to retire the rest of the graph.
func (l *CheckoutLifecycle) retainReplacedChains(
	head store_sqlite.DedicatedBaseRetention,
	rows []store_sqlite.ViewGeneration,
	byID map[int64]store_sqlite.ViewGeneration,
) (map[int64]StoredCopyReason, bool) {
	kept := make(map[int64]StoredCopyReason)
	if head.GraphID == "" {
		return kept, true
	}
	if head.ActiveGenerationID > 0 && byID[head.ActiveGenerationID].GraphID != head.GraphID {
		return kept, false
	}
	if !walkDedicatedChain(head.ActiveGenerationID, byID, kept, StoredCopyActive, nil) {
		return kept, false
	}
	if head.PendingGenerationID > 0 {
		// Building rows need not be in the sweep's ready/discarded inventory.
		if kept[head.PendingGenerationID] == "" {
			kept[head.PendingGenerationID] = StoredCopyBuilding
		}
		if !walkDedicatedChain(head.PendingBaseID, byID, kept, StoredCopyBuilding, nil) {
			return kept, false
		}
	}
	window := l.supersededChainRetentionWindow()
	if window == 0 || head.ActiveGenerationID == 0 && head.ReleaseEpoch > 0 ||
		head.PendingGenerationID == 0 && len(kept) == len(rows) {
		return kept, true
	}

	active, known := byID[head.ActiveGenerationID]
	known = known && !strings.HasPrefix(active.DependencyRevision, DependencyRevisionDegradedPrefix)
	if known && head.GenerationFloor >= 0 && active.ConfigHash != "" && active.ExtractorVersions != "" &&
		active.ResolverVersion != "" && active.DependencyRevision != "" {
		depths := reusableDedicatedDepths(head, &active, rows, byID)
		if depths[head.ActiveGenerationID] > 0 {
			retainDistinctTrees(window, rows, byID, kept, depths)
			return kept, true
		}
		known = false
	}

	// Legacy pointers do not prove tree equivalence. Keep the count-based
	// window and its tip policy check. A degraded cohort or unexplained NULL
	// cannot even establish the policy wanted next.
	for i := range rows {
		row := &rows[i]
		if row.State != store_sqlite.ViewGenerationSuperseded || kept[row.GenerationID] != "" {
			continue
		}
		if known && (row.ConfigHash != active.ConfigHash || row.ExtractorVersions != active.ExtractorVersions ||
			row.ResolverVersion != active.ResolverVersion || row.DependencyRevision != active.DependencyRevision) {
			continue
		}
		walkDedicatedChain(row.GenerationID, byID, kept, StoredCopyRetention, nil)
		window--
		if window == 0 {
			break
		}
	}
	return kept, true
}

// reusableDedicatedDepths indexes the publisher's matching tips. Parents are
// allocated before children, so one oldest-first pass validates shared tails
// once. A positive depth proves the entire composition; -1 is incompatible,
// zero is missing evidence. Neither a cycle nor an over-deep tail can qualify.
func reusableDedicatedDepths(
	head store_sqlite.DedicatedBaseRetention, active *store_sqlite.ViewGeneration,
	rows []store_sqlite.ViewGeneration, byID map[int64]store_sqlite.ViewGeneration,
) map[int64]int {
	desire := store_sqlite.DedicatedBaseDesire{
		Authority: store_sqlite.DedicatedBaseAuthority{
			GraphID: head.GraphID, Owner: store_sqlite.DedicatedBaseOwner{CheckoutID: head.OwnerCheckoutID},
			GenerationFloor: head.GenerationFloor,
		},
		Identity: store_sqlite.DedicatedBaseIdentity{
			ConfigHash: active.ConfigHash, ExtractorVersions: active.ExtractorVersions,
			ResolverVersion: active.ResolverVersion, DependencyRevision: active.DependencyRevision,
		},
	}
	depths := make(map[int64]int, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		row := &rows[i]
		if !desire.ReusableBaseLayer(row) {
			continue
		}
		parent := row.BaseGenerationID
		if parent == 0 {
			depths[row.GenerationID] = 1
			continue
		}
		depth, matches := depths[parent]
		switch {
		case !matches:
			if _, listed := byID[parent]; listed || parent >= row.GenerationID {
				depth = -1
			}
		case depth >= min(maxDedicatedChainAncestry, graphview.MaxDedicatedBaseChainDepth):
			depth = -1
		case depth > 0:
			depth++
		}
		depths[row.GenerationID] = depth
	}
	return depths
}

// Within one verified policy and owner only the tree distinguishes targets.
// Count ready rows towards claim's search bound, but never give them a slot.
func retainDistinctTrees(
	window int, rows []store_sqlite.ViewGeneration, byID map[int64]store_sqlite.ViewGeneration,
	kept map[int64]StoredCopyReason, depths map[int64]int,
) {
	covered := make(map[string]bool)
	for id, reason := range kept {
		if reason == StoredCopyActive {
			covered[byID[id].TreeOID] = true
		}
	}
	rank := make(map[string]int)
	for i := range rows {
		row := &rows[i]
		depth, matches := depths[row.GenerationID]
		if !matches || covered[row.TreeOID] {
			continue
		}
		rank[row.TreeOID]++
		if depth < 0 || row.State != store_sqlite.ViewGenerationSuperseded || kept[row.GenerationID] != "" {
			continue
		}
		if depth == 0 {
			// Incomplete evidence must not displace a proven older target.
			walkDedicatedChain(row.GenerationID, byID, kept, StoredCopyRetention, nil)
			continue
		}
		walkDedicatedChain(row.GenerationID, byID, kept, StoredCopyRetention, covered)
		if rank[row.TreeOID] > store_sqlite.DedicatedBaseReuseCandidateLimit {
			// Preserve the fallback while the invalid prefix drains. It isn't
			// reachable by a claim yet; rerank it on the next inventory.
			continue
		}
		window--
		if window == 0 {
			return
		}
	}
}

// walkDedicatedChain never fills gaps with reads from a different snapshot.
func walkDedicatedChain(
	id int64, byID map[int64]store_sqlite.ViewGeneration,
	kept map[int64]StoredCopyReason, reason StoredCopyReason, covered map[string]bool,
) bool {
	for depth := 0; id > 0 && depth < maxDedicatedChainAncestry; depth++ {
		if kept[id] != "" {
			return true
		}
		kept[id] = reason
		row, listed := byID[id]
		if !listed || !dedicatedBaseGenerationRow(row) || !servableGeneration(row.State) || row.BaseGenerationID >= id {
			return false
		}
		if covered != nil {
			covered[row.TreeOID] = true
		}
		id = row.BaseGenerationID
	}
	return id == 0
}

// --- startup ------------------------------------------------------------

// repairLegacyConfiguredBinding corrects main's pre-publication Seed upserts.
// Config order is authoritative only when both roots remain configured and no
// live owner or base publication protects the row. Delete metadata only; the
// selected root binds normally below and reconcile brings the retained corpus
// into agreement with that root.
func (l *CheckoutLifecycle) repairLegacyConfiguredBinding(ctx context.Context, entry config.RepoEntry) error {
	if l.catalog == nil || l.mi.GetMetadata(entry.Name) != nil {
		return nil
	}
	binding, found, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(entry.Name))
	if err != nil || !found {
		return err
	}
	owner, found, err := l.catalog.GetCheckout(ctx, binding.OwnerCheckoutID)
	if err != nil || !found {
		return err
	}
	root := pathkey.CanonicalPath(entry.Path)
	if pathkey.SamePathIdentity(owner.RootPath, root) || sameDirectory(owner.RootPath, root) {
		return nil
	}
	_, published, err := l.catalog.DedicatedBasePublication(ctx, binding.GraphID)
	if err != nil || published {
		return err
	}
	for _, configured := range l.cfgMgr.Global().ReposSnapshot() {
		if EffectiveRepoPrefix(l.cfgMgr, configured) != entry.Name ||
			!pathkey.SamePathIdentity(pathkey.CanonicalPath(configured.Path), owner.RootPath) {
			continue
		}
		if err := l.catalog.DeleteUnpublishedDedicatedGraph(ctx, binding); err != nil {
			return err
		}
		l.logger.Warn("repaired unpublished configured repository owner",
			zap.String("prefix", entry.Name), zap.String("old_root", owner.RootPath), zap.String("new_root", root))
		return nil
	}
	return nil
}

// Seed brings the catalog in line with what the daemon already tracks.
//
// It is the migration path for an installation that predates the catalog and
// the restart path for one that does not: every configured repository gets
// its family, checkout, intent and graph rows without being re-indexed, an
// identity that already exists is left untouched so its clocks survive the
// restart, and any teardown that was in flight when the process died is
// resumed.
//
// The families it touched are then reconciled once, which is what brings the
// each routed worktree's coordinator back up. Leaving that to the janitor would
// mean every restart costs a served worktree its view for a whole reconcile
// interval — an hour, by default. A worktree that was not being served stays
// dormant until it is selected again.
func (l *CheckoutLifecycle) Seed(ctx context.Context) error {
	if l == nil {
		return nil
	}
	logger := l.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	configuredRepos := 0
	if l.cfgMgr != nil {
		configuredRepos = len(l.cfgMgr.Global().ReposSnapshot())
	}
	seedStarted := time.Now()
	logger.Info("checkout lifecycle seed started",
		zap.Int("configured_repositories", configuredRepos),
		zap.Int("gomaxprocs", runtime.GOMAXPROCS(0)),
		zap.Int("num_cpu", runtime.NumCPU()))
	var seedErr error
	seededFamilies := 0
	defer func() {
		fields := []zap.Field{
			zap.Duration("elapsed", time.Since(seedStarted)),
			zap.Int("configured_repositories", configuredRepos),
			zap.Int("seeded_families", seededFamilies),
		}
		if seedErr != nil {
			fields = append(fields, zap.String("outcome", "error"), zap.Error(seedErr))
		} else {
			fields = append(fields, zap.String("outcome", "success"))
		}
		logger.Info("checkout lifecycle seed completed", fields...)
	}()
	stageStarted := func(stage string, fields ...zap.Field) time.Time {
		started := time.Now()
		fields = append(fields, zap.String("stage", stage))
		logger.Info("checkout lifecycle seed stage started", fields...)
		return started
	}
	stageCompleted := func(stage string, started time.Time, stageErr error, fields ...zap.Field) {
		outcome := "success"
		if stageErr != nil {
			outcome = "error"
			fields = append(fields, zap.Error(stageErr))
		}
		elapsed := time.Since(started)
		fields = append(fields,
			zap.String("stage", stage),
			zap.Duration("elapsed", elapsed),
			zap.Float64("elapsed_seconds", elapsed.Seconds()),
			zap.String("outcome", outcome))
		logger.Info("checkout lifecycle seed stage completed", fields...)
	}

	if l.rec == nil {
		if l.deferredSeedRetirementsEnabled() {
			started := stageStarted("defer_retirements")
			stageCompleted("defer_retirements", started, nil,
				zap.String("resume", "post_ready_retirement_worker"))
		} else {
			started := stageStarted("sweep_retirements")
			retired := l.sweepRetirements(ctx)
			stageCompleted("sweep_retirements", started, nil, zap.Int("retired_generations", retired))
		}
		return nil
	}
	var errs []error
	pending, migrationErr := l.RecoverPublishedBareOwners(ctx)
	if migrationErr != nil {
		if pending == nil {
			seedErr = migrationErr
			return seedErr
		}
		errs = append(errs, migrationErr)
	}
	started := stageStarted("restore_repository_admissions")
	if err := l.restoreRepositoryAdmissions(ctx); err != nil {
		stageCompleted("restore_repository_admissions", started, err)
		seedErr = fmt.Errorf("restore repository cleanup admissions: %w", err)
		return seedErr
	}
	stageCompleted("restore_repository_admissions", started, nil)
	// The cleanups just restored are untracks a stop interrupted. Their
	// payload can be millions of rows; a daemon (which releases the hold
	// once it is ready) keeps that delete off the startup path.
	held := 0
	if l.deferredSeedRetirementsEnabled() {
		held = l.holdRestoredRepositoryCleanups()
	}

	// Finish cleanup that committed before a crash before reading config. A
	// demotion may have flipped modes and journalled graph retirement while its
	// stale config entry was still on disk; seeding that entry first would
	// recreate the intent and graph the cleanup is about to remove.
	// A teardown still waiting on a reader is the cleanup runtime's to finish.
	started = stageStarted("resume_reconciler")
	if err := l.rec.Resume(ctx); err != nil && !onlyRepositoryCleanupPending(err) {
		stageCompleted("resume_reconciler", started, err, zap.Int("held_repository_cleanups", held))
		errs = append(errs, err)
	} else {
		stageCompleted("resume_reconciler", started, nil, zap.Int("held_repository_cleanups", held))
	}
	// A crash can leave a populated generation in building state before any
	// cleanup journal exists. Daemons install a post-ready worker before opting
	// out of this synchronous pass; every other caller retains the original Seed
	// contract and leaves no retirement backlog behind.
	if l.deferredSeedRetirementsEnabled() {
		started = stageStarted("defer_retirements")
		stageCompleted("defer_retirements", started, nil,
			zap.String("resume", "post_ready_retirement_worker"))
	} else {
		started = stageStarted("sweep_retirements")
		retired := l.sweepRetirements(ctx)
		stageCompleted("sweep_retirements", started, nil, zap.Int("retired_generations", retired))
	}

	recordStarted := time.Now()
	recorded := 0
	var recordErrs []error
	seeded := map[string]string{}
	if l.cfgMgr != nil {
		// Prefixes are settled in configuration order first; only the order
		// the checkouts are recorded in prefers the default branch.
		for _, entry := range orderDefaultBranchFirst(l.mi.ResolveConfiguredRepos(ctx, l.cfgMgr.Global().ReposSnapshot())) {
			abs, err := filepath.Abs(entry.Path)
			if err != nil {
				abs = entry.Path
			}
			prefix := entry.Name
			if prefix == "" || pending[prefix] {
				continue
			}
			if l.RepositoryAdmissionClosed(prefix) {
				continue // Durable cleanup owns this stale configuration entry.
			}
			if err := l.repairLegacyConfiguredBinding(ctx, entry); err != nil {
				seedErr := fmt.Errorf("repair configured owner %s: %w", abs, err)
				errs = append(errs, seedErr)
				recordErrs = append(recordErrs, seedErr)
				continue
			}
			started = stageStarted("record_checkout", zap.String("prefix", prefix))
			identity, err := l.recordCheckout(ctx, prefix, abs, TrackSourceConfig, true)
			stageCompleted("record_checkout", started, err,
				zap.String("prefix", prefix),
				zap.String("family", identity.familyID),
				zap.String("checkout", identity.checkoutID))
			if err != nil {
				seedErr := fmt.Errorf("seed %s: %w", abs, err)
				errs = append(errs, seedErr)
				recordErrs = append(recordErrs, seedErr)
			} else {
				recorded++
			}
			if identity.familyID != "" {
				if _, present := seeded[identity.familyID]; !present {
					seeded[identity.familyID] = abs
				}
			}
		}
	}
	stageCompleted("record_checkout", recordStarted, errors.Join(recordErrs...), zap.Int("recorded_checkouts", recorded))
	seededFamilies = len(seeded)
	started = stageStarted("resume_mode_transitions")
	resumed, err := l.resumeModeTransitions(ctx)
	stageCompleted("resume_mode_transitions", started, err, zap.Int("resumed_transitions", resumed))
	if err != nil {
		errs = append(errs, err)
	}
	// The seeded families are reconciled once here rather than at the janitor's
	// first tick, so a restart resumes each routed worktree's coordinator within
	// the boot rather than within the hour. An automatic worktree that was not
	// being served stays dormant until it is selected again — its route is what
	// marks it worth resuming across the restart.
	// Once per daemon start, every registered checkout's index is checked for
	// the racily clean state and healed in the background (dormant checkouts
	// included; see healFamilyRacyIndexes).
	for familyID := range seeded {
		l.startFamilyRacyIndexHeal(ctx, familyID)
	}
	reconcileStageStarted := time.Now()
	reconciled := 0
	var reconcileErr error
	for familyID, probeDir := range seeded {
		familyStarted := stageStarted("reconcile_family", zap.String("family", familyID))
		reconcileStarted := stageStarted("reconcile_family_catalog", zap.String("family", familyID))
		baseline := l.repoSetFingerprint()
		report, err := l.reconcileCatalogFamily(ctx, familyID, probeDir)
		stageCompleted("reconcile_family_catalog", reconcileStarted, err, zap.String("family", familyID))
		if err != nil {
			logger.Debug("checkout lifecycle: could not reconcile the family",
				zap.String("family", familyID), zap.Error(err))
			stageCompleted("reconcile_family", familyStarted, err, zap.String("family", familyID))
			if reconcileErr == nil {
				reconcileErr = fmt.Errorf("family %s: %w", familyID, err)
			}
			continue
		}
		applyStarted := stageStarted("apply_coordinators", zap.String("family", familyID))
		l.applyCoordinators(ctx, report)
		stageCompleted("apply_coordinators", applyStarted, nil, zap.String("family", familyID))
		l.scheduleFamilyRetry(report)
		if familyReportRemoved(report) {
			l.saveConfig("reconcile")
			l.notifyFamilyChanged(baseline)
		}
		stageCompleted("reconcile_family", familyStarted, nil, zap.String("family", familyID))
		reconciled++
	}
	stageCompleted("reconcile_family", reconcileStageStarted, reconcileErr,
		zap.Int("families", len(seeded)), zap.Int("reconciled_families", reconciled),
		zap.Int("failed_families", len(seeded)-reconciled))
	// A bare-owner handoff can have just rebuilt both views. Seed must
	// return that publication intact. The post-ready worker or the next
	// explicit Sweep can release it after the handoff.
	seedErr = errors.Join(errs...)
	return seedErr
}

// --- cleanup hooks ------------------------------------------------------

// cleanupHooks binds the reconciler's two extension points to what the
// daemon actually owns today.
type cleanupHooks struct{ l *CheckoutLifecycle }

// PurgeCheckoutLayers drops what has been built for one incarnation.
//
// For an automatic checkout that is its coordinator: stopping it stops the
// builds, and the generations it routed stay in the catalog for the retirement
// path to collect rather than being deleted from under a reader here. For a
// checkout served from the corpus it is the live file watcher, so purging is
// detaching it before the enclosing retirement saga removes the checkout's
// identity and any dedicated corpus it owns.
func (h cleanupHooks) PurgeCheckoutLayers(ctx context.Context, checkoutID, incarnation string) error {
	h.l.oweRoutedGenerations(ctx, checkoutID)
	h.l.stopCoordinator(checkoutID, incarnation, false)
	prefix := h.l.prefixForCheckout(ctx, checkoutID)
	if prefix == "" {
		return nil
	}
	_ = h.l.detachWatcherContext(ctx, prefix)
	return nil
}

// CleanupDeferred tells the reconciler which ReleaseGraph errors are a purge
// left to the cleanup runtime rather than a failure.
func (h cleanupHooks) CleanupDeferred(err error) bool {
	return onlyRepositoryCleanupPending(err)
}

// ReleaseGraph gives up whatever holds a dedicated graph open.
//
// The graph row names the repo prefix its nodes live under, so releasing it
// is the repository eviction the untrack path has always run — in the order
// that path established: detach the watcher before evicting, so a late
// filesystem event cannot re-index files whose nodes are already gone.
func (h cleanupHooks) ReleaseGraph(ctx context.Context, graphID, cause string) error {
	// Read BEFORE the release: once the registry stops serving the prefix its
	// workspace is unreadable, and the cohort consumers that just lost a member
	// would then never be told. Read here rather than inside
	// releaseRepositoryGraph because the saga's hooks are where this lifecycle
	// states its side effects; the cleanup step itself stays a pure teardown.
	prefix, workspaceID, served, subjectErr := h.l.cohortSubjectForGraph(ctx, graphID)
	err := h.l.releaseRepositoryGraph(ctx, graphID)
	switch {
	case subjectErr != nil:
		// The catalog could not say WHICH repository this graph held, so the
		// consumers that just lost a member cannot be named. Only two answers
		// are available, and neither is "do nothing quietly": leave every
		// cached cohort certifying a repository that has just been released —
		// a freshness claim that has stopped being true and that nothing else
		// would ever retract — or make every live consumer describe once more.
		// The second is a bounded cost on a path a repository takes once, so
		// it is the one taken, and it is stated rather than swallowed.
		h.l.logger.Warn("checkout lifecycle: could not read which repository a released "+
			"graph held; invalidating every cached dependency cohort instead",
			zap.String("graph", graphID), zap.Error(subjectErr))
		h.l.invalidateAllDependencyCohorts("repository graph released; its subject could not be read")
	// Marked on the DISAPPEARANCE, not on every attempt: the saga retries a
	// release that reported work still pending, and a mark per attempt would
	// charge every in-scope consumer a fresh description per retry.
	case served && h.l.mi.GetMetadata(prefix) == nil:
		h.l.invalidateDependencyCohorts(prefix, workspaceID, "repository graph released")
	}
	return err
}

// cohortSubjectForGraph names the repository one dedicated graph holds and the
// workspace its cohort consumers are scoped by, as the registry serves them
// now. served is false when the registry does not serve the prefix, which is
// what makes a later "the metadata is gone" reading a transition rather than a
// restatement.
//
// A catalog failure is returned rather than folded into served: "this graph
// names no repository the registry serves" and "the catalog could not be
// asked" are different facts, and the caller acts differently on them. Folding
// them together is what let a transient read failure suppress a teardown's
// invalidation with nothing said anywhere.
func (l *CheckoutLifecycle) cohortSubjectForGraph(
	ctx context.Context, graphID string,
) (prefix, workspaceID string, served bool, err error) {
	if l == nil || l.catalog == nil || graphID == "" {
		return "", "", false, nil
	}
	read := l.catalog.GetDedicatedGraph
	if l.cohortGraphSubject != nil {
		read = l.cohortGraphSubject
	}
	graph, found, err := read(ctx, graphID)
	if err != nil {
		return "", "", false, err
	}
	if !found || graph.RepoPrefix == "" {
		return "", "", false, nil
	}
	if l.mi == nil || l.mi.GetMetadata(graph.RepoPrefix) == nil {
		return graph.RepoPrefix, "", false, nil
	}
	return graph.RepoPrefix, l.workspaceForPrefix(graph.RepoPrefix), true, nil
}

// --- side effects -------------------------------------------------------

// evictRepoChecked removes a repository from the live tracked set and persists
// that removal. Durable transitions use the returned save error to stay
// retryable instead of completing with stale explicit configuration.
func (l *CheckoutLifecycle) evictRepoChecked(
	ctx context.Context, prefix, rootPath, cause string,
) (nodesRemoved, edgesRemoved int, err error) {
	if prefix == "" {
		return 0, 0, nil
	}
	if err := l.mi.fenceLegacyRepositoryUntrack(prefix); err != nil {
		return 0, 0, err
	}
	// Read BEFORE the purge: once the registry stops serving the prefix its
	// workspace is unreadable, and the siblings that just lost a cohort member
	// would then never be told.
	workspaceID := l.workspaceForPrefix(prefix)
	_ = l.detachWatcherContext(ctx, prefix)
	finalize := l.repositoryConfigFinalizer(rootPath, cause)
	nodesRemoved, edgesRemoved, err = l.mi.purgeRepoChecked(ctx, prefix, finalize)
	l.notifyRepositoryEvicted(prefix, workspaceID)
	return nodesRemoved, edgesRemoved, err
}

// finishCommittedRepositoryUntrack continues only a payload removal committed
// by the exact admission. Its caller owns the precommit SQL and must release
// its batch, topology and vector locks before invoking this continuation.
func (l *CheckoutLifecycle) finishCommittedRepositoryUntrack(
	ctx context.Context, payload committedRepositoryUntrack,
) (int, int, error) {
	a := payload.admission
	if err := a.claimFinalization(l.mi); err != nil {
		return 0, 0, err
	}
	defer a.releaseAfterFinalization()
	if ctx == nil {
		ctx = context.Background()
	}
	// The durable cut has passed. Shutdown joins the exact reservation and
	// caller cancellation cannot abandon mandatory publication or config.
	ctx = context.WithoutCancel(ctx)
	prefix := a.expected.prefix
	workspaceID := l.workspaceForPrefix(prefix)
	stopWatcher := func() { _ = l.detachWatcherContext(ctx, prefix) }
	finalize := l.repositoryConfigFinalizer(a.expected.root, reconcile.CauseUntrack)
	nodes, edges, err := l.mi.untrackRepoWithOwner(ctx, prefix, true, finalize, false, &a.expected, stopWatcher, &payload)
	l.notifyRepositoryEvicted(prefix, workspaceID)
	if err != nil {
		return nodes, edges, err
	}
	return nodes, edges, a.detachCompleted()
}

func (l *CheckoutLifecycle) notifyRepositoryEvicted(prefix, workspaceID string) {
	if l.mi.GetMetadata(prefix) == nil {
		l.implicitRoots.Delete(prefix)
		// The registry is hidden even when a later payload/vector/config phase
		// fails. Invalidate cached scopes now; the closed mutation lane prevents
		// the retained config intent from retracking in this process.
		l.notifyTrackedSetChanged()
		// Same moment, different cache: every in-scope cohort consumer named
		// this repository's bytes, and the ones scoped to its workspace are
		// still running. Not coalesced with the batch above — marking costs
		// nothing and a consumer that describes a cohort mid-batch must see the
		// removal rather than the roster it had before it.
		l.invalidateDependencyCohorts(prefix, workspaceID, "repository registry entry torn down")
	}
}

// evictRepo runs the repository teardown every caller shares: watcher first,
// then the graph, then the persisted configuration, then the sessions.
func (l *CheckoutLifecycle) evictRepo(
	ctx context.Context, prefix string, causes ...string,
) (nodesRemoved, edgesRemoved int, err error) {
	if prefix == "" {
		return 0, 0, nil
	}
	rootPath := ""
	if meta := l.mi.GetMetadata(prefix); meta != nil {
		rootPath = meta.RootPath
	}
	cause := reconcile.CauseUntrack
	if len(causes) > 0 {
		cause = causes[0]
	}
	return l.evictRepoChecked(ctx, prefix, rootPath, cause)
}

// attachWatcher wires a tracked prefix into the live file watcher. A failure
// leaves an indexed but unwatched repository, which is queryable and only
// goes stale on edit — not a reason to fail the track.
func (l *CheckoutLifecycle) attachWatcher(prefix string) {
	l.attachWatcherContext(context.Background(), prefix)
}

func (l *CheckoutLifecycle) attachWatcherContext(ctx context.Context, prefix string) {
	watcher := l.watcher()
	if watcher == nil || prefix == "" || l.cfgMgr == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := l.cfgMgr.GetRepoConfig(prefix).Watch
	var err error
	if contextWatcher, ok := watcher.(contextRepoWatcher); ok {
		err = contextWatcher.AddRepoContext(ctx, prefix, cfg)
	} else {
		err = watcher.AddRepo(prefix, cfg)
	}
	if err != nil {
		l.logger.Warn("checkout lifecycle: attach watcher failed",
			zap.String("prefix", prefix), zap.Error(err))
	}
}

// detachWatcher stops watching a prefix. Detaching one that is not attached
// is not an error worth reporting: every teardown path calls it, and the
// second call is the idempotent one.
func (l *CheckoutLifecycle) detachWatcher(prefix string) {
	_ = l.detachWatcherContext(context.Background(), prefix)
}

func (l *CheckoutLifecycle) detachWatcherContext(ctx context.Context, prefix string) error {
	watcher := l.watcher()
	if watcher == nil || prefix == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var err error
	if contextWatcher, ok := watcher.(contextRepoWatcher); ok {
		err = contextWatcher.RemoveRepoContext(ctx, prefix)
	} else {
		err = watcher.RemoveRepo(prefix)
	}
	if err != nil {
		l.logger.Debug("checkout lifecycle: detach watcher",
			zap.String("prefix", prefix), zap.Error(err))
	}
	return err
}

// saveConfig is the best-effort flush used by background maintenance.
func (l *CheckoutLifecycle) saveConfig(reason string) {
	_ = l.flushConfig(reason)
}

// flushConfig saves the tracked-repository list the indexer updates in memory.
func (l *CheckoutLifecycle) flushConfig(reason string) error {
	if l.cfgMgr == nil {
		return nil
	}
	err := l.cfgMgr.Global().Save()
	if err != nil {
		l.logger.Warn("checkout lifecycle: save config failed",
			zap.String("reason", reason), zap.Error(err))
	}
	return err
}

// notifyTrackedSetChanged tells the query surface that the tracked set moved,
// or records that it will have to be told once the running batch ends.
func (l *CheckoutLifecycle) notifyTrackedSetChanged() {
	l.notifyAnalysisScope(analysisRequest{unconditional: true})
}

// notifyFamilyChanged is notifyTrackedSetChanged for a family reconcile that
// removed a checkout: the session scopes are invalidated at once, and the
// graph-wide analysis reruns only if the tracked repository set moved since
// baseline, the fingerprint taken before the reconcile.
func (l *CheckoutLifecycle) notifyFamilyChanged(baseline string) {
	l.notifyAnalysisScope(analysisRequest{baselines: map[string]struct{}{baseline: {}}})
}

func (l *CheckoutLifecycle) notifyAnalysisScope(req analysisRequest) {
	l.mu.Lock()
	notifier := l.notifier
	if l.batchDepth > 0 {
		l.batchPending = true
		l.batchRequest.merge(req)
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	if notifier == nil {
		return
	}
	notifier.InvalidateSessionScopes()
	l.requestAnalysis(req)
}

// beginBatch coalesces every fan-out until the returned function runs.
func (l *CheckoutLifecycle) beginBatch() func() {
	l.mu.Lock()
	l.batchDepth++
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		l.batchDepth--
		fire := l.batchDepth == 0 && l.batchPending
		var req analysisRequest
		if fire {
			l.batchPending = false
			req, l.batchRequest = l.batchRequest, analysisRequest{}
		}
		l.mu.Unlock()
		if fire {
			l.notifyAnalysisScope(req)
		}
	}
}

// watcher reads the late-bound watcher accessor.
func (l *CheckoutLifecycle) watcher() RepoWatcher {
	l.mu.RLock()
	fn := l.watcherFn
	l.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// --- lookups ------------------------------------------------------------

// ResolvePrefix resolves a repo prefix, an absolute root path, or a path
// inside a tracked repository to the prefix it is served under.
func (l *CheckoutLifecycle) ResolvePrefix(pathOrPrefix string) string {
	if l == nil || l.mi == nil || pathOrPrefix == "" {
		return ""
	}
	if meta := l.mi.GetMetadata(pathOrPrefix); meta != nil {
		return pathOrPrefix
	}
	abs, err := filepath.Abs(pathOrPrefix)
	if err != nil {
		return ""
	}
	best, bestLen := "", -1
	for prefix, meta := range l.mi.AllMetadata() {
		if meta == nil || meta.RootPath == "" {
			continue
		}
		root, err := filepath.Abs(meta.RootPath)
		if err != nil {
			continue
		}
		if pathkey.EqualPaths(root, abs) {
			return prefix
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		if len(root) > bestLen {
			best, bestLen = prefix, len(root)
		}
	}
	return best
}

// checkoutForPrefix reads the checkout a repo prefix is bound to, nil when
// the prefix has no catalog identity.
func (l *CheckoutLifecycle) checkoutForPrefix(ctx context.Context, prefix string) (*store_sqlite.Checkout, error) {
	if l.catalog == nil || prefix == "" {
		return nil, nil
	}
	graph, ok, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(prefix))
	if err != nil || !ok || graph.OwnerCheckoutID == "" {
		return nil, err
	}
	checkout, ok, err := l.catalog.GetCheckout(ctx, graph.OwnerCheckoutID)
	if err != nil || !ok {
		return nil, err
	}
	return &checkout, nil
}

// prefixForCheckout resolves a checkout back to the repo prefix serving it.
func (l *CheckoutLifecycle) prefixForCheckout(ctx context.Context, checkoutID string) string {
	if l.catalog == nil || checkoutID == "" {
		return ""
	}
	checkout, ok, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil || !ok {
		return ""
	}
	graphs, err := l.catalog.ListDedicatedGraphs(ctx, checkout.FamilyID)
	if err == nil {
		for _, g := range graphs {
			if g.OwnerCheckoutID == checkoutID && g.RepoPrefix != "" {
				return g.RepoPrefix
			}
		}
	}
	if checkout.EffectiveMode == store_sqlite.CheckoutModeDedicated {
		return l.registeredPrefixForRoot(checkout.RootPath)
	}
	return ""
}

// --- identifiers --------------------------------------------------------

// FamilyIDFor derives a checkout family's identifier from the shared git
// directory every worktree of the family reads objects from.
//
// It is derived rather than generated so two processes — and the same daemon
// across restarts — reach the same identity for the same repository without
// having to look one up by common directory first.
func FamilyIDFor(commonDir string) string {
	return "family-" + digest(filepath.Clean(commonDir))
}

// GraphIDFor derives a dedicated graph's identifier from the repo prefix its
// nodes are stored under. The prefix is unique across the corpus, so the
// binding is reproducible from either side.
func GraphIDFor(repoPrefix string) string {
	return "graph-" + digest(repoPrefix)
}

// digest renders a stable short identifier for a string.
func digest(in string) string {
	sum := sha256.Sum256([]byte(in))
	return hex.EncodeToString(sum[:16])
}

// recordForRoot finds the inventory record describing one worktree root.
//
// Git spells every path with its symlinks resolved; a tracked root is
// spelled the way the configuration wrote it, which on some platforms is a
// path through a symlink to the very same directory. So a failed string
// comparison falls back to filesystem identity rather than concluding that
// git does not know the checkout.
func recordForRoot(inv *gitstate.FamilyInventory, root string) *gitstate.WorktreeRecord {
	if inv == nil {
		return nil
	}
	for i := range inv.Records {
		if pathkey.EqualPaths(inv.Records[i].Path, root) {
			return &inv.Records[i]
		}
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil
	}
	for i := range inv.Records {
		info, err := os.Stat(inv.Records[i].Path)
		if err == nil && os.SameFile(rootInfo, info) {
			return &inv.Records[i]
		}
	}
	return nil
}

// gitDirFor spells out a record's own git directory: the shared directory for
// the main worktree, an administrative directory underneath it for a linked
// one.
func gitDirFor(inv *gitstate.FamilyInventory, record *gitstate.WorktreeRecord) string {
	if inv == nil || record == nil {
		return ""
	}
	if record.IsMain || record.AdminName == gitstate.MainAdminName {
		return inv.CommonDir
	}
	if record.AdminName == "" {
		return ""
	}
	return filepath.Join(inv.CommonDir, "worktrees", record.AdminName)
}

// dirExists reports whether a directory is reachable right now.
func dirExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
