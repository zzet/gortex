package indexer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"go.uber.org/zap"
	"golang.org/x/mod/modfile"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/entrypoints"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/semantic"
)

// RepoMetadata holds per-repo indexing state.
type RepoMetadata struct {
	RepoPrefix    string
	RootPath      string
	Identity      *RepoIdentity
	LastIndexTime time.Time
	FileCount     int
	NodeCount     int
	EdgeCount     int
	ParseErrors   []IndexError
	// FileMtimes is the immutable committed snapshot shared with the owning
	// Indexer. Treat it as read-only: later indexer mutations detach through
	// copy-on-write, so this map never observes a partially applied batch.
	FileMtimes map[string]int64
	// IsWorktree records whether RootPath was a linked git worktree
	// (as opposed to a main checkout) at the time the repo was
	// tracked. Captured here because once the worktree directory is
	// removed from disk it can no longer be classified — the janitor
	// needs this remembered flag to know a vanished root was a
	// worktree and may be garbage-collected.
	IsWorktree bool
	// fullIndex is the LastIndexTime of the last pass over the whole
	// repository. Zero if that was this one.
	fullIndex time.Time
}

func (m *RepoMetadata) fullIndexTime() time.Time {
	if m.fullIndex.IsZero() {
		return m.LastIndexTime
	}
	return m.fullIndex
}

// repositoryUntrackState is the process-local continuation for one
// authoritative teardown. The catalog cleanup saga and the still-persisted
// configuration are the restart authority; this state keeps same-process
// retries from repeating successful payload/vector phases and keeps the stable
// mutation lane closed until every external side effect commits.
type repositoryUntrackState struct {
	retainAdmission bool
	mu              sync.Mutex
	metadata        *RepoMetadata
	indexer         *Indexer
	coordinator     *repositoryMutationCoordinator
	contract        DerivedInvalidationPlan
	finalize        func(*RepoMetadata) error

	goModuleAffected bool
	parkedGoCalls    []graph.EdgeIdentity

	indexerClosed   bool
	replacedSettled bool
	payloadPurged   bool
	vectorPublished bool
	configFinalized bool
	completed       bool
	nodesRemoved    int
	edgesRemoved    int
}

// MultiIndexer orchestrates indexing across multiple repositories.
type MultiIndexer struct {
	// repositoryReindex marks a whole-repository re-index between its
	// eviction and the end of its rebuild (structural_replace_gate.go). The
	// rebuild runs on a fresh per-repository Indexer that is not installed
	// yet, so its own gates are not visible to readers.
	repositoryReindex        repositoryReindexGate
	graph                    graph.Store
	relationsPending         atomic.Bool                        // restart batch has not published its shared resolver tail
	startupLinksPending      atomic.Bool                        // restart batch has parsed files whose references no resolve has bound
	startReboundFiles        map[string]struct{}                // files whose waiting calls the startup bound; only its own task uses it
	recoveryRelationsPending atomic.Int32                       // recovered failed repos awaiting ResolveRecoveredRepo publication
	boundRecoveryRelations   map[string]*boundRecoveryRelations // guarded by mu; releases pending debt on untrack or replacement
	batchTracks              atomic.Int32                       // repositories being added in batch mode, which leaves their references unbound
	contractCoreRuntime      atomic.Pointer[ContractCoreRuntimeHooks]
	// contractSources caches the accepted bytes each journal fingerprinted,
	// by source fingerprint, for contract analysis reads.
	contractSources      *contractAcceptedSourceCache
	contractSourcesOnce  sync.Once
	contractBaselineMu   sync.Mutex
	contractBaselines    map[string]int
	contractRepair       atomic.Pointer[ContractStuckRepair]
	registry             *parser.Registry
	search               search.Backend
	embedder             embedding.Provider
	repos                map[string]*RepoMetadata // repoPrefix → metadata
	indexers             map[string]*Indexer      // repoPrefix → per-repo indexer
	remoteHostsMu        sync.RWMutex
	remoteHostsWorkspace func(string) bool // a workspace name hosted by a configured remote (operator-owned); guarded by remoteHostsMu
	slugRec              slugReconciler    // coalesces name re-evaluation after tracking changes
	slugEntries          sync.Map          // repoPrefix → config.RepoEntry the repo was tracked with (operator names when not in the global config)
	contractWorkspaces   sync.Map          // repoPrefix → contractWorkspaceState; readable without re-entering mi.mu
	configMgr            *config.ConfigManager
	logger               *zap.Logger
	loggedCollisions     sync.Map
	canonicalRoot        func(string) string
	// prefixStats bounds only the filesystem observations used to establish
	// prefix ownership. A timed-out native Stat is not a store producer.
	prefixStats prefixStatAllowance
	// newIndexer is instance-local so lifecycle tests can observe a constructor
	// failure without publishing the candidate Indexer. Production instances set
	// it to New; every per-repository construction flows through this factory.
	newIndexer func(graph.Store, *parser.Registry, config.IndexConfig, *zap.Logger) *Indexer
	mu         sync.RWMutex

	// trackDiskAvail allows a test to supply disk availability for this indexer.
	trackDiskAvail func(dir string) (uint64, error)

	goModuleMu                    sync.Mutex
	goModuleChecked               time.Time
	goModuleRevision              uint64
	goModuleGeneration            uint64
	goModuleRepoCount             int
	goModuleCache                 map[string]string
	goModuleReplacements          map[string][]resolver.GoModuleReplacement
	goModuleFiles                 map[string]goModuleFileStamp
	goModuleRoots                 map[string]string
	goModuleNested                map[string]*goNestedModules
	goModuleReplacementGeneration uint64
	goModuleStampedAt             time.Time
	goModuleRules                 map[string][]resolver.CrossWorkspaceDepRule
	goModuleRetry                 resolver.GoModuleDepRetry
	npmPackageMu                  sync.Mutex
	npmPackageCache               *npmPackageSnapshot
	// npmRequireChecked is the package snapshot the last complete
	// whole-graph require re-check ran against; see npmPackageLookups.
	npmRequireChecked atomic.Pointer[npmPackageSnapshot]

	// pendingResolveRetryMu protects per-repository refused placeholder repoints
	// and cross-package guard reverts handed back from short-lived master and
	// cross-repo resolvers so a retry pass completes them without requiring a
	// file reparse, while isolating sibling repositories.
	pendingResolveRetryMu     sync.Mutex
	pendingMasterByRepo       map[string]*repoMasterRetryState
	pendingMasterTailRetryAll bool
	pendingCrossRepoByRepo    map[string]*repoCrossRepoRetryState
	repoClearedEpoch          map[string]uint64
	retryClearEpoch           atomic.Uint64
	hasPendingMasterRepoRetry atomic.Bool
	hasPendingCrossRepoRetry  atomic.Bool
	backlogGrowthEvents       atomic.Uint64
	backlogDrainEvents        atomic.Uint64
	beforeMasterResolveLock   func()
	// incomingBacklog has the parked references that the short-lived resolvers
	// left to a later pass.
	incomingBacklog resolver.IncomingBacklog

	// pendingRepositoryUntracks is guarded by mu. Entries are installed before
	// a live repo is hidden and removed only after payload, vector, config, and
	// derived-contract cleanup have all succeeded.
	pendingRepositoryUntracks map[string]*repositoryUntrackState

	// repositoryMutations owns one stable mutation lane per repository prefix.
	// The slot survives Indexer replacement so an explicit re-index cannot race
	// an old watcher instance on a second lane.
	repositoryMutationMu sync.Mutex
	repositoryMutations  map[string]*repositoryMutationCoordinator
	// Set only by the explicit daemon-managed watcher constructor, for this
	// MultiIndexer's lifetime. Default/custom watcher callers do not opt in.
	configManagedExcludes atomic.Bool

	// outputAuthority is the process-wide output-generation authority the stack
	// installed (NewSharedServer). Every per-repository Indexer this
	// MultiIndexer owns resolves to it, so the owned lanes and the standalone
	// Indexer's orphan lane admit through one authority rather than two.
	outputAuthority atomic.Pointer[OutputGenerationAuthority]
	// lifecycleClosed is guarded by repositoryMutationMu so closing admission
	// is atomic with stable-lane creation. closeMu serializes idempotent teardown.
	lifecycleClosed   bool
	lifecycleComplete bool
	closeMu           sync.Mutex

	// batchMutationGate makes a batch-mode transition atomic with respect to
	// complete repository mutation pipelines. Stable coordinators take the read
	// side only after their repository lane is acquired; Begin/End/Reset take the
	// write side while flags are propagated. globalPassMu independently prevents
	// explicit/global derived runs from interleaving with one another.
	batchMutationGate sync.RWMutex
	derivationBudget  time.Duration
	globalPassMu      sync.Mutex
	// topologyBatch is the active RunRepositoryTopologyBatch, which repository
	// teardown joins instead of waiting for it to release batchMutationGate.
	topologyBatch atomic.Pointer[repositoryTopologyBatch]

	// repoLoads records where each configured repository stands on its way
	// into repos after a start: queued or running while warmup works on it,
	// then ready, failed or missing. It is read lock-free (see
	// repo_load_state.go) because the MCP admission gate and the probe consult
	// it on every frame and must never wait behind mu.
	repoLoads repoLoadTable

	// bareRoots remembers, per configured bare repository root, the worktree
	// that serves it or why none does (see configured_bare_roots.go). Keyed
	// by absRepoRoot of the configured path.
	bareRoots sync.Map

	// shadowAdmission is process-wide, not per MultiIndexer. Every cold repo
	// competes for the same weighted in-memory budget; repos that do not fit
	// immediately stream to SQLite instead of waiting or overcommitting RAM.
	shadowAdmission *shadowAdmissionBudget

	// parseAdmission is the daemon-wide raw bytes-in-flight gate propagated to
	// every per-repo Indexer. Unlike the shadow gate it blocks briefly instead
	// of falling back, because parsing must happen somewhere; sharing one gate
	// prevents N parallel repos from each consuming their full private budget.
	parseAdmission atomic.Pointer[parseAdmissionBudget]

	// nativeParseAdmission independently bounds actual in-process C-family
	// extraction. It must not share accounting with parseAdmission: projected
	// generated parsers retain raw bytes but never construct native trees.
	nativeParseAdmission atomic.Pointer[parseAdmissionBudget]

	// reconcileMu serialises ReconcileContractEdges end-to-end. The pass
	// evicts the prior EdgeMatches / topic / bridge generation and mints
	// a fresh one across many independent graph-store writes — it is NOT
	// atomic. Several goroutines drive it concurrently (the periodic
	// janitor's ReconcileAll, the file-watcher's incremental reconciliation,
	// MCP-triggered track / untrack / index), and mi.mu is only taken in
	// fine-grained spots inside, not across the whole pass. Without this
	// lock two overlapping reconciles can interleave evict and mint and
	// persist a stale generation (a bridge wiped by the other run's
	// EvictFile after it was minted). A dedicated outer mutex keeps the
	// pass self-consistent without widening mi.mu's scope.
	reconcileMu sync.Mutex

	// resolveRecoveredRepoHook is installed only by tests via
	// SetResolveRecoveredRepoHookForTest to pause ResolveRecoveredRepo at
	// deterministic phase boundaries ("before_publish", "mid_publish").
	resolveRecoveredRepoHook atomic.Pointer[func(phase, prefix string)]

	// stitchProber / proxyBudget wire the cross-daemon proxy-edge feature:
	// when set by the daemon entry point (flag on), every CrossRepoResolver
	// this MultiIndexer builds mints proxy edges to remote-owned symbols
	// on positive evidence. A nil prober keeps the resolvers on read-only
	// federation (the default).
	stitchProber resolver.RemoteDeclarationProber
	proxyBudget  int

	// deferGlobalPasses, when set, propagates SetDeferGlobalPasses(true)
	// to every per-repo Indexer constructed by this MultiIndexer. Batch
	// warmup callers flip it on around their loop and
	// invoke the shared global-pass pipeline once at the end so the O(global) walks
	// (InferImplements / InferOverrides / markTestSymbolsAndEmitEdges)
	// don't run R times against an R-repo graph.
	deferGlobalPasses bool

	// deferResolve, when set, propagates SetDeferResolve(true) to every
	// per-repo Indexer constructed by this MultiIndexer. Used by the
	// parallel warmup path: per-repo ResolveAll / contract extract /
	// semantic enrich mutate the shared graph, so running them in
	// parallel across repos races. With this flag the parallel loop
	// just parses; RunDeferredPassesAllResult runs the per-repo passes
	// serially after the loop. Independent of deferGlobalPasses — that
	// flag covers a separate (cheaper) set of O(global) walks.
	deferResolve bool

	// batchChangedPrefixes scopes the per-repo clone-detection and
	// clone-index Rebuild passes in the shared global-pass pipeline to the repos that
	// actually re-indexed in the current batch. nil — the default, and what
	// every one-off EndBatch caller leaves it as — means "run the clone
	// passes for every tracked repo", the prior whole-workspace behaviour.
	// The daemon warmup arms it (ArmBatchScope) before EndBatch so an
	// N-repo warm restart where only one repo changed stops paying ~N
	// full-graph clone walks for repos whose clone edges are already on
	// disk. Clone edges are per-repo (no cross-repo pair is ever formed),
	// so an unchanged repo's persisted edges stay valid; its in-memory
	// incremental clone index is reseeded lazily on its first later edit.
	// Consumed and cleared by the shared global-pass pipeline. Guarded by mi.mu.
	batchChangedPrefixes map[string]struct{}
	// batchCensusEligible is the daemon's one-shot full-coverage attestation
	// for the armed batch scope — see ArmBatchCensusEligible.
	batchCensusEligible bool

	// resolverLSPHelper is the resolve-time LSP helper propagated
	// onto every per-repo Indexer and onto the global post-pass
	// resolver in RunDeferredPassesAllResult. nil means no LSP hot-path
	// (heuristic-only resolution, the pre-N5 behaviour). The
	// daemon installs the helper via SetResolverLSPHelper after
	// constructing the LSP router; a multi-repo composite helper
	// dispatches per-file by repo prefix.
	resolverLSPHelper resolver.LSPHelper
	masterLSP         resolver.LSPContinuation

	// onRepoTracked, when non-nil, is invoked after a fresh
	// TrackRepoCtx call has resolved the repo's prefix and
	// absolute path but before indexing starts. The daemon uses
	// this hook to register a per-repo resolver-time LSP helper
	// against the LSPHelper registry so dynamically-tracked repos
	// participate in the N5 hot path without daemon restart.
	onRepoTracked func(prefix, absPath string)

	// embedChunkOpts is the AST sub-chunking configuration propagated
	// to every per-repo Indexer this MultiIndexer constructs. The zero
	// value leaves the chunker on its built-in defaults.
	embedChunkOpts embedding.ChunkOptions

	// embedMaxSymbols overrides the vector-index size cap propagated to
	// every per-repo Indexer. Zero keeps the built-in default.
	embedMaxSymbols int

	// embedAPIConcurrency bounds parallel embedding requests against an
	// API-backed embedder, propagated to every per-repo Indexer. Zero
	// keeps the built-in default.
	embedAPIConcurrency int

	// semanticMgr is the semantic enrichment manager propagated to
	// every per-repo Indexer. When nil (the default), per-repo
	// deferred passes skip semantic enrichment — this is the root
	// cause of "enrich:0" in daemon mode. Set by the daemon via
	// SetSemanticManager before TrackRepo.
	semanticMgr *semantic.Manager

	// defaultGroupCollisionWarned holds one entry per colliding repo pair
	// ("cfgd\x00cfgdRoot\x00def\x00defRoot\x00ws\x00proj") so the
	// default-group collision warning is logged once per daemon; bounded by the
	// number of colliding pairs.
	defaultGroupCollisionWarned sync.Map
}

// SetEmbedder installs the embedding provider every per-repo indexer
// should use. Must be called before TrackRepo for vectors
// to land in the graph — without this the fresh Indexer created per
// repo has embedder=nil and vector-plan preparation skips the embedding pass.
// Safe to call zero or one times; subsequent calls silently replace.
func (mi *MultiIndexer) SetEmbedder(e embedding.Provider) {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	mi.embedder = e
}

// npmAliasResolver builds a resolver.NpmAliasResolver covering every
// tracked repo's on-disk root. Installed on the global post-pass
// resolver and the cross-repo resolver so a JS/TS import declared
// through an npm alias resolves to a locally-vendored real package
// anywhere in the workspace. Returns nil when no repo has a usable
// root — callers treat that as "no alias rewriting".
func (mi *MultiIndexer) npmAliasResolver() resolver.NpmAliasResolver {
	roots := map[string]string{}
	for prefix, meta := range mi.AllMetadata() {
		if meta != nil && meta.RootPath != "" {
			roots[prefix] = meta.RootPath
		}
	}
	idx := newNpmAliasIndex(roots)
	if idx == nil {
		return nil
	}
	return idx.Resolve
}

// npmDependencyLookup builds a resolver.NpmDependencyLookup covering every
// tracked repo's on-disk root. Installed alongside npmAliasResolver so a
// bare JS/TS specifier declared as an external dependency never binds to a
// same-named in-repo directory. Returns nil when no repo has a usable root
// — callers treat that as "no dependency signal".
func (mi *MultiIndexer) npmDependencyLookup() resolver.NpmDependencyLookup {
	roots := map[string]string{}
	for prefix, meta := range mi.AllMetadata() {
		if meta != nil && meta.RootPath != "" {
			roots[prefix] = meta.RootPath
		}
	}
	idx := newNpmAliasIndex(roots)
	if idx == nil {
		return nil
	}
	return idx.DeclaresExternalDependency
}

// workspaceMembershipResolver builds a resolver.WorkspaceMembership
// covering every tracked repo's on-disk root. Installed on the global
// post-pass resolver and the cross-repo resolver so a same-named import
// collision is broken in favour of the importer's own package-manager
// workspace member. Returns nil when no repo is a workspace root —
// callers treat that as "no workspace signal".
func (mi *MultiIndexer) workspaceMembershipResolver() resolver.WorkspaceMembership {
	roots := map[string]string{}
	for prefix, meta := range mi.AllMetadata() {
		if meta != nil && meta.RootPath != "" {
			roots[prefix] = meta.RootPath
		}
	}
	idx := newWorkspaceMembershipIndex(roots)
	if idx == nil {
		return nil
	}
	return idx.Lookup
}

// newPerRepoIndexer constructs a per-repo Indexer with the standard
type multiIndexerBatchMode struct {
	deferGlobalPasses bool
	deferResolve      bool
}

func (mi *MultiIndexer) currentBatchMode() multiIndexerBatchMode {
	mi.mu.RLock()
	mode := multiIndexerBatchMode{
		deferGlobalPasses: mi.deferGlobalPasses,
		deferResolve:      mi.deferResolve,
	}
	mi.mu.RUnlock()
	return mode
}

func applyMultiIndexerBatchMode(idx *Indexer, mode multiIndexerBatchMode) {
	idx.SetDeferGlobalPasses(mode.deferGlobalPasses)
	idx.SetDeferResolve(mode.deferResolve)
}

// reapplyBatchModeForMutation closes the construction-to-admission window for
// Track/Reconcile: the caller already owns the stable lane and transition read
// gate, so this snapshot is authoritative for the complete mutation.
func (mi *MultiIndexer) reapplyBatchModeForMutation(idx *Indexer) multiIndexerBatchMode {
	mode := mi.currentBatchMode()
	applyMultiIndexerBatchMode(idx, mode)
	return mode
}

// newPerRepoIndexer takes one transition-guarded batch-mode snapshot. Callers
// that already hold batchMutationGate.RLock use newPerRepoIndexerGuarded to
// avoid recursively acquiring an RWMutex read lock while a writer is queued.
func (mi *MultiIndexer) newPerRepoIndexer(cfg config.IndexConfig) *Indexer {
	mi.batchMutationGate.RLock()
	defer mi.batchMutationGate.RUnlock()
	return mi.newPerRepoIndexerGuarded(cfg)
}

// newPerRepoIndexerGuarded wires a per-repository Indexer while the caller
// already owns the batch transition read side.
func (mi *MultiIndexer) newPerRepoIndexerGuarded(cfg config.IndexConfig) *Indexer {
	return mi.newPerRepoIndexerGuardedWithMode(cfg, mi.currentBatchMode())
}

// newPerRepoIndexerGuardedWithMode wires a per-repository Indexer while the
// caller owns the batch transition read side and has already captured the
// transition-stable batch mode. The multi-repo worker path uses this form so it
// never re-enters mi.mu while the collector is publishing completed repos.
func (mi *MultiIndexer) newPerRepoIndexerGuardedWithMode(
	cfg config.IndexConfig,
	mode multiIndexerBatchMode,
) *Indexer {
	factory := mi.newIndexer
	if factory == nil {
		// Preserve hand-built zero-value MultiIndexer fixtures while keeping
		// every production instance on the constructor installed above.
		factory = New
	}
	idx := factory(mi.graph, mi.registry, cfg, mi.logger)
	idx.contractCoreRuntime.Store(mi.contractCoreRuntime.Load())
	idx.shadowAdmission = mi.shadowAdmission
	idx.parseAdmission.Store(mi.parseAdmission.Load())
	idx.nativeParseAdmission.Store(mi.nativeParseAdmission.Load())
	idx.repositoryMutationOwner = mi
	idx.installGoResolverContext()
	if idx.resolver != nil {
		if mi.logger != nil && mi.logger.Core().Enabled(zap.DebugLevel) {
			idx.SetResolverLogger(mi.logger)
		}
		idx.resolver.SetIncomingBacklog(&mi.incomingBacklog)
		idx.resolver.SetRetryStateBridge(
			mi.takePendingMasterRetry,
			mi.savePendingMasterRetry,
			mi.hasPendingMasterForRepo,
			mi.knownRepoPrefixes,
		)
	}
	idx.search = mi.search
	if mi.embedder != nil {
		idx.SetEmbedder(mi.embedder)
	}
	applyMultiIndexerBatchMode(idx, mode)
	idx.SetEmbeddingChunkOptions(mi.embedChunkOpts)
	idx.SetEmbeddingMaxSymbols(mi.embedMaxSymbols)
	idx.SetEmbeddingAPIConcurrency(mi.embedAPIConcurrency)
	if mi.resolverLSPHelper != nil {
		idx.SetResolverLSPHelper(mi.resolverLSPHelper)
	}
	if mi.semanticMgr != nil {
		idx.SetSemanticManager(mi.semanticMgr)
	}
	return idx
}

// SetEmbeddingChunkOptions installs the AST sub-chunking configuration
// every per-repo Indexer this MultiIndexer constructs should use, and
// re-applies it to every per-repo Indexer already built. Call before
// TrackRepo so the warmup indexers pick it up.
func (mi *MultiIndexer) SetEmbeddingChunkOptions(opts embedding.ChunkOptions) {
	mi.mu.Lock()
	mi.embedChunkOpts = opts
	live := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		live = append(live, idx)
	}
	mi.mu.Unlock()
	for _, idx := range live {
		idx.SetEmbeddingChunkOptions(opts)
	}
}

// SetEmbeddingMaxSymbols installs the vector-index size cap every
// per-repo Indexer this MultiIndexer constructs should use, and
// re-applies it to every per-repo Indexer already built. Zero keeps
// the built-in default.
func (mi *MultiIndexer) SetEmbeddingMaxSymbols(n int) {
	mi.mu.Lock()
	mi.embedMaxSymbols = n
	live := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		live = append(live, idx)
	}
	mi.mu.Unlock()
	for _, idx := range live {
		idx.SetEmbeddingMaxSymbols(n)
	}
}

// SetEmbeddingAPIConcurrency installs the parallel-embedding-request
// cap every per-repo Indexer this MultiIndexer constructs should use,
// and re-applies it to every per-repo Indexer already built. Zero
// keeps the built-in default; the cap only affects API-backed
// embedders.
func (mi *MultiIndexer) SetEmbeddingAPIConcurrency(n int) {
	mi.mu.Lock()
	mi.embedAPIConcurrency = n
	live := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		live = append(live, idx)
	}
	mi.mu.Unlock()
	for _, idx := range live {
		idx.SetEmbeddingAPIConcurrency(n)
	}
}

// SetSemanticManager installs the semantic enrichment manager every
// per-repo Indexer this MultiIndexer constructs should use, and
// re-applies it to every per-repo Indexer already built. Without
// this call, daemon-mode enrichment produces zero results because
// the per-repo Indexers never receive the semantic manager.
func (mi *MultiIndexer) SetSemanticManager(m *semantic.Manager) {
	mi.mu.Lock()
	mi.semanticMgr = m
	live := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		live = append(live, idx)
	}
	mi.mu.Unlock()
	for _, idx := range live {
		idx.SetSemanticManager(m)
	}
}

// SetResolverLSPHelper installs the resolve-time LSP helper used by
// every per-repo Indexer this MultiIndexer constructs from now on,
// and by the global post-pass resolver in RunDeferredPassesAllResult. Pass
// nil to detach. Safe to call zero or one times; subsequent calls
// silently replace and propagate to every existing per-repo indexer.
func (mi *MultiIndexer) SetResolverLSPHelper(h resolver.LSPHelper) {
	mi.mu.Lock()
	mi.resolverLSPHelper = h
	live := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		live = append(live, idx)
	}
	mi.mu.Unlock()
	for _, idx := range live {
		idx.SetResolverLSPHelper(h)
	}
}

// SetOnRepoTracked installs a callback fired once per TrackRepoCtx
// after the repo's prefix + absolute path have been resolved but
// before indexing starts. The daemon registers per-repo resolver-
// time LSP helpers from this hook so runtime-added repos
// participate in the N5 hot path. Pass nil to detach.
func (mi *MultiIndexer) SetOnRepoTracked(fn func(prefix, absPath string)) {
	mi.mu.Lock()
	mi.onRepoTracked = fn
	mi.mu.Unlock()
}

// BeginBatch enables deferred-global-passes mode for every per-repo
// Indexer that this MultiIndexer constructs after the call and for
// every Indexer already in mi.indexers. Pair with EndBatch; callers own the
// matching global pass after their batch completes.
func (mi *MultiIndexer) BeginBatch() {
	mi.batchMutationGate.Lock()
	defer mi.batchMutationGate.Unlock()

	mi.mu.Lock()
	defer mi.mu.Unlock()
	mi.deferGlobalPasses = true
	mode := multiIndexerBatchMode{
		deferGlobalPasses: mi.deferGlobalPasses,
		deferResolve:      mi.deferResolve,
	}
	for _, idx := range mi.indexers {
		applyMultiIndexerBatchMode(idx, mode)
	}
}

// BeginParallelBatch is BeginBatch plus parallel-safety: it also
// propagates SetDeferResolve(true) to every per-repo Indexer
// constructed during the batch. Use this when running the per-repo
// indexing loop across goroutines (warmup) — the parallel parsers
// must not race each other inside ResolveAll / contract extract /
// semantic enrich, which all mutate the shared graph. Pair with
// EndBatch; call RunDeferredPassesAllResult between the parallel parse and
// EndBatch to run the deferred per-repo passes serially.
func (mi *MultiIndexer) BeginParallelBatch() {
	mi.relationsPending.Store(true)
	mi.startupLinksPending.Store(true)
	mi.batchMutationGate.Lock()
	defer mi.batchMutationGate.Unlock()

	mi.mu.Lock()
	defer mi.mu.Unlock()
	mi.deferGlobalPasses = true
	mi.deferResolve = true
	mode := multiIndexerBatchMode{deferGlobalPasses: true, deferResolve: true}
	for _, idx := range mi.indexers {
		applyMultiIndexerBatchMode(idx, mode)
	}
}

// SeedPendingEnrichAll re-arms the deferred-enrichment gate for every tracked
// repo whose persisted enrichment is known-incomplete at its current clean HEAD
// (see Indexer.MaybeSeedPendingEnrich). The daemon warmup calls it after the
// parallel parse and before RunDeferredPassesAllResult so a repo left partial or
// abandoned by a prior process resumes even when no file changed this run.
// Returns the number of repos that will enrich (already pending plus newly
// seeded) — the caller uses a non-zero count to run the deferred passes on a
// warm restart that changed nothing on disk.
func (mi *MultiIndexer) SeedPendingEnrichAll() int {
	mi.mu.RLock()
	live := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		live = append(live, idx)
	}
	mi.mu.RUnlock()
	pending := 0
	for _, idx := range live {
		if idx.MaybeSeedPendingEnrich() {
			pending++
		}
	}
	return pending
}

// DeferredPassesResult reports both how the deferred tail resolved its
// mutation frontier and whether that cross-repository catch-up completed.
// ExactCrossRepoComplete distinguishes exact receipt-guided work from a full
// fallback. CrossRepoComplete is true for either form only after it succeeds.
// The mutation revision is captured at that completion boundary so lifecycle
// callers can fail closed if any graph writer interleaves before they decide
// whether a later safety sweep is redundant.
//
// EnrichErr joins every required enrichment pass that failed or stopped
// partial; those repos keep their pending markers for a later retry.
type DeferredPassesResult struct {
	EnrichScheduled                int
	EnrichErr                      error
	DerivedErr                     error
	ExactCrossRepoComplete         bool
	CrossRepoComplete              bool
	CrossRepoMutationRevision      uint64
	CrossRepoMutationRevisionKnown bool
}

// GraphMutationRevision returns the store's monotonic node+edge mutation
// revision when supported. A caller must treat an unsupported revision as an
// absent completion proof, never as revision zero.
func (mi *MultiIndexer) GraphMutationRevision() (uint64, bool) {
	if mi == nil || mi.graph == nil {
		return 0, false
	}
	revisioner, ok := mi.graph.(interface{ MutationRevision() uint64 })
	if !ok {
		return 0, false
	}
	return revisioner.MutationRevision(), true
}

// RunDeferredPassesAllResult is the result-bearing orchestration form used by
// lifecycle callers that must decide whether a later global safety sweep is
// still required.
func (mi *MultiIndexer) RunDeferredPassesAllResult(ctx context.Context) DeferredPassesResult {
	return mi.BeginDeferredPasses(ctx, nil).FinishTailResult()
}

// current requires this Indexer's repository mutation lane to be held.
func (a *deferredPassAttempt) current() bool {
	return a.indexer.deferredAttempt == a && a.indexer.pendingContractReg == a.registry
}

// lanesHeld is valid only for the explicit completed cold cohort whose
// repository lanes the caller already holds, never the global registered set.
func (mi *MultiIndexer) withDeferredRepositoryMutation(idx *Indexer, lanesHeld bool, fn func()) error {
	if lanesHeld {
		fn()
		return nil
	}
	// BeginDeferredPasses previously ignored its context. Do not introduce
	// cancellation of an admitted pipeline as an incidental ownership change.
	return idx.coordinateRepositoryMutation(context.Background(), OutputEntryDeferredPasses, func() error {
		fn()
		return nil
	})
}

// DeferredPassesRun is one in-flight execution of the deferred pass pipeline,
// split so the warmup can OVERLAP the enrichment pool with the pre-enrich
// resolve phase: the pool's expensive compute (go/packages loads, tree-sitter
// parses) touches no graph state, and its graph applies serialize with the
// resolver through the shared ResolveMutex plus the resolver's own
// mutation-revision interleave handling. The tail (contracts + catch-up
// resolve) stays strictly after both the pool and the caller's resolve phase.
type DeferredPassesRun struct {
	mi              *MultiIndexer
	workIndexers    []*Indexer
	attempts        []*deferredPassAttempt
	lanesHeld       bool
	attemptAborted  bool
	enrichScheduled int
	enrichErr       error
	catchupNeeded   bool
	catchupKnown    bool
	catchupScope    map[string]struct{}
	indexerCount    int
	receiptStore    graph.MutationReceiptStore
	receiptToken    graph.MutationReceiptToken
	receiptOpen     bool
	poolDone        chan struct{}
	restoreGCTune   func()
	// unresolvedCounter/-Base bound the deferred window's unresolved-target
	// writes for diagnostics. The base is re-snapshotted at apply-gate open
	// (before any parked apply can run), so resolver writes are excluded. A
	// flat counter is not exact evidence by itself: new definitions and
	// already-resolved cross-repo edges still require receipt-guided catch-up.
	unresolvedCounter graph.UnresolvedInsertionCounter
	unresolvedBase    uint64
}

// SnapshotUnresolvedBase re-bases the deferred window's unresolved-write
// counter. The daemon calls it inside the apply-gate opener, strictly before
// the gate channel closes, so every parked enrichment apply happens-after
// this read.
func (r *DeferredPassesRun) SnapshotUnresolvedBase() {
	if r != nil && r.unresolvedCounter != nil {
		r.unresolvedBase = r.unresolvedCounter.UnresolvedEdgeInsertions()
	}
}

// BeginApplyMutationReceipt opens the exact observation window for semantic
// applies and contract commits. Warmup calls it after pre-enrichment resolution
// has completed and before closing the apply gate, so resolver writes cannot
// void the receipt and no parked apply can escape it. It is idempotent.
func (r *DeferredPassesRun) BeginApplyMutationReceipt() {
	if r == nil {
		return
	}
	r.SnapshotUnresolvedBase()
	if r.receiptStore == nil || r.receiptOpen {
		return
	}
	r.receiptToken = r.receiptStore.BeginMutationReceipt()
	r.receiptOpen = true
}

// BeginDeferredPasses selects the repos with deferred work, prepares the
// mutation-receipt window, materialises go.mod dependencies, and launches the
// enrichment pool on its own goroutine. The caller must call FinishTailResult (which
// joins the pool) exactly once. applyGate, when non-nil, parks every
// provider's graph-apply phase until the caller closes it — the caller MUST
// first call BeginApplyMutationReceipt after its resolve phase, then close the
// gate, or FinishTailResult deadlocks.
//
// Without an apply gate the receipt opens here. With overlap, delaying it until
// the apply boundary excludes resolver writes while still observing every
// semantic apply and contract commit, preserving an exact file frontier.
func (mi *MultiIndexer) BeginDeferredPasses(ctx context.Context, applyGate <-chan struct{}) *DeferredPassesRun {
	mi.mu.RLock()
	indexers := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		indexers = append(indexers, idx)
	}
	mi.mu.RUnlock()
	return mi.beginDeferredPasses(ctx, applyGate, indexers, false)
}

// The lanes-held route receives only completed cold indexers already covered
// by the caller's mutation lanes; the public route coordinates each indexer.
func (mi *MultiIndexer) beginDeferredPasses(ctx context.Context, applyGate <-chan struct{}, indexers []*Indexer, lanesHeld bool) *DeferredPassesRun {
	indexers = append([]*Indexer(nil), indexers...)
	sort.Slice(indexers, func(i, j int) bool {
		return indexers[i].repoPrefix < indexers[j].repoPrefix
	})
	forced := os.Getenv("GORTEX_WARMUP_FORCE_ENRICH") == "1"
	// Catch-up scope is compared with the complete registered universe,
	// independently of the explicit cold cohort admitted as work below.
	mi.mu.RLock()
	repoCount := len(mi.indexers)
	mi.mu.RUnlock()
	run := &DeferredPassesRun{
		mi:            mi,
		lanesHeld:     lanesHeld,
		catchupKnown:  true,
		catchupScope:  make(map[string]struct{}),
		indexerCount:  repoCount,
		poolDone:      make(chan struct{}),
		restoreGCTune: applyIndexGCTuning(mi.logger),
	}
	for _, idx := range indexers {
		requiresEnrich := func() bool {
			return idx.semanticMgr != nil && idx.semanticMgr.Enabled() && idx.semanticMgr.HasProviders() &&
				(idx.pendingEnrich.Load() || forced)
		}
		err := mi.withDeferredRepositoryMutation(idx, lanesHeld, func() {
			enrich := requiresEnrich()
			if !enrich && idx.pendingContractReg == nil {
				return
			}
			attempt := &deferredPassAttempt{indexer: idx, registry: idx.pendingContractReg, enrich: enrich}
			idx.deferredAttempt = attempt
			idx.SetSkipResolveInDeferred(true)
			idx.deferredApplyGate = applyGate
			run.attempts = append(run.attempts, attempt)
			run.catchupNeeded = true
			if idx.repoPrefix == "" {
				run.catchupKnown = false
			} else {
				run.catchupScope[idx.repoPrefix] = struct{}{}
			}
		})
		if err != nil {
			run.attemptAborted = true
			// A repo that needed enrichment and was never admitted did not
			// enrich: say so, or warmup reports enrichment complete for it.
			if requiresEnrich() {
				run.enrichErr = errors.Join(run.enrichErr,
					fmt.Errorf("%s: enrichment attempt not admitted: %w", idx.repoPrefix, err))
			}
			mi.logger.Warn("deferred attempt admission failed", zap.String("repo", idx.repoPrefix), zap.Error(err))
		}
	}

	// Preserve the existing observational receipt order before GoMod mutations.
	run.receiptStore, _ = mi.graph.(graph.MutationReceiptStore)
	run.unresolvedCounter, _ = mi.graph.(graph.UnresolvedInsertionCounter)
	if applyGate == nil {
		run.BeginApplyMutationReceipt()
	} else {
		run.SnapshotUnresolvedBase()
	}

	started := make([]*deferredPassAttempt, 0, len(run.attempts))
	for _, attempt := range run.attempts {
		owned := false
		err := mi.withDeferredRepositoryMutation(attempt.indexer, lanesHeld, func() {
			if !attempt.current() {
				return
			}
			attempt.indexer.runDeferredGoMod()
			// A contract-core repository's contract pass reads no enrichment
			// output: run it now and clear its bit, instead of holding the bit
			// through the whole enrichment pool. With an apply gate the
			// caller's resolve has not run yet and the receipt is not open, so
			// that form keeps the pass in the tail.
			if applyGate == nil {
				attempt.contractsDone = attempt.indexer.finishContractCoreCensus()
			}
			owned = true
		})
		if err != nil {
			mi.logger.Warn("deferred dependency admission failed", zap.String("repo", attempt.indexer.repoPrefix), zap.Error(err))
		}
		if !owned {
			run.attemptAborted = true
			// A re-index that superseded the attempt may have enriched the
			// repo itself; only enrichment still pending is outstanding.
			if attempt.enrich && attempt.indexer.pendingEnrich.Load() {
				run.enrichErr = errors.Join(run.enrichErr,
					deferredEnrichAbortErr(attempt.indexer.repoPrefix, "attempt lost repository ownership before enrichment", err))
			}
			continue
		}
		started = append(started, attempt)
		run.workIndexers = append(run.workIndexers, attempt.indexer)
		if attempt.enrich {
			run.enrichScheduled++
		}
	}
	run.attempts = started
	go func() {
		defer close(run.poolDone)
		// Written before poolDone closes; FinishTailResult reads it after Wait.
		// The admission errors joined above were all written before this
		// goroutine started. ctx (the daemon warmup's) bounds only the
		// enrichment work, so a shutdown during a cold startup compile
		// cancels it promptly.
		run.enrichErr = errors.Join(run.enrichErr, mi.runDeferredEnrichPoolErr(ctx, run.workIndexers))
	}()
	return run
}

// Wait blocks until every enrichment lane has drained.
func (r *DeferredPassesRun) Wait() { <-r.poolDone }

// FinishTailResult joins the enrichment pool, runs the contract passes, closes
// the receipt window, and performs the deferred-mutation catch-up resolve.
func (r *DeferredPassesRun) FinishTailResult() DeferredPassesResult {
	r.Wait()
	// This run's enrichment lanes have drained. Complete only its still-owned
	// attempts; an older run must not consume or certify a newer registry.
	r.finishOwnedContractTails()
	var mutationReceipt *graph.MutationReceipt
	if r.receiptStore != nil && r.receiptOpen {
		receipt := r.receiptStore.EndMutationReceipt(r.receiptToken)
		mutationReceipt = &receipt
		r.receiptOpen = false
	}
	scope := normalizeDeferredCatchupScope(r.catchupScope, r.catchupKnown, r.indexerCount)
	noNewUnresolved := r.unresolvedCounter != nil &&
		r.unresolvedCounter.UnresolvedEdgeInsertions() == r.unresolvedBase
	mode, crossRepoComplete := r.mi.resolveDeferredMutations(mutationReceipt, r.catchupNeeded, scope, noNewUnresolved)
	crossRepoComplete = crossRepoComplete && !r.attemptAborted
	if crossRepoComplete {
		r.mi.retireParkedStdlibStubs(r.lanesHeld)
	}
	var mutationRevision uint64
	var mutationRevisionKnown bool
	if crossRepoComplete {
		mutationRevision, mutationRevisionKnown = r.mi.GraphMutationRevision()
	}
	if r.restoreGCTune != nil {
		r.restoreGCTune()
	}
	return DeferredPassesResult{
		EnrichScheduled:                r.enrichScheduled,
		EnrichErr:                      r.enrichErr,
		ExactCrossRepoComplete:         crossRepoComplete && mode != deferredResolveFallback,
		CrossRepoComplete:              crossRepoComplete,
		CrossRepoMutationRevision:      mutationRevision,
		CrossRepoMutationRevisionKnown: mutationRevisionKnown,
	}
}

func (r *DeferredPassesRun) finishOwnedContractTails() {
	for _, attempt := range r.attempts {
		owned := false
		err := r.mi.withDeferredRepositoryMutation(attempt.indexer, r.lanesHeld, func() {
			if !attempt.current() {
				return
			}
			idx := attempt.indexer
			if attempt.contractsDone {
				idx.releaseFinishedContractAttempt()
			} else {
				idx.runDeferredContractsAndReleaseSemanticState()
			}
			r.mi.refreshColdCensusMetadata(idx)
			idx.SetSkipResolveInDeferred(false)
			idx.deferredApplyGate = nil
			idx.deferredAttempt = nil
			owned = true
		})
		if err != nil {
			r.mi.logger.Warn("deferred contract admission failed", zap.String("repo", attempt.indexer.repoPrefix), zap.Error(err))
		}
		if !owned {
			r.attemptAborted = true
			// The pool pass, or the re-index that superseded the attempt, may
			// already have completed the enrichment; report only what is
			// still pending.
			if attempt.enrich && attempt.indexer.pendingEnrich.Load() {
				r.enrichErr = errors.Join(r.enrichErr,
					deferredEnrichAbortErr(attempt.indexer.repoPrefix, "attempt lost repository ownership before completion", err))
			}
		}
	}
}

// deferredEnrichAbortErr reports a required enrichment attempt that lost its
// repository ownership, wrapping the admission error when there was one.
func deferredEnrichAbortErr(repo, what string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: enrichment %s: %w", repo, what, err)
	}
	return fmt.Errorf("%s: enrichment %s", repo, what)
}

// normalizeDeferredCatchupScope preserves the resolver's full-pass semantics
// when deferred work covered every registered repo. A non-empty scope disables
// terminal-unresolved stamping inside ResolveAll; treating an all-repo map as
// scoped would therefore leave permanently external edges hot on every future
// warmup even though the pass had complete workspace evidence. Unknown/single-
// repo prefixes are likewise conservative full passes. Only a strict subset is
// safe to retain as a scoped catch-up.
func normalizeDeferredCatchupScope(scope map[string]struct{}, known bool, repoCount int) map[string]struct{} {
	if !known || (repoCount > 0 && len(scope) >= repoCount) {
		return nil
	}
	return scope
}

type deferredResolveMode string

const (
	deferredResolveSkipped  deferredResolveMode = "skipped"
	deferredResolveExact    deferredResolveMode = "exact_files"
	deferredResolveFallback deferredResolveMode = "fallback_all"
	deferredResolveFailed   deferredResolveMode = "failed"
)

// resolveDeferredMutations chooses the narrowest safe catch-up resolution.
// The boolean reports completion independently from whether the work used an
// exact receipt frontier or a full fallback. A complete receipt is
// authoritative even when the old scheduled-work heuristic predicted
// mutations; an incomplete receipt always fails closed to a whole-graph pass.
// nil means the store does not support receipts yet.
func (mi *MultiIndexer) resolveDeferredMutations(receipt *graph.MutationReceipt, fallbackNeeded bool, fallbackScope map[string]struct{}, noNewUnresolved bool) (deferredResolveMode, bool) {
	fullFallback := func(masterScope map[string]struct{}, reason string) (deferredResolveMode, bool) {
		// A flat unresolved-insertion counter cannot prove that cross-repository
		// catch-up is empty: enrichment may add a definition that binds an old
		// incoming stub, or add an already-resolved base edge whose parallel
		// cross_repo_* edge still needs materialising. Only a complete receipt
		// with an exact file frontier may avoid this fail-closed pass.
		if noNewUnresolved {
			mi.logger.Info("DEFERRED-TIMING unresolved-target counter unchanged; retaining fallback for definitions and resolved cross-repo edges",
				zap.String("reason", reason))
		}
		if err := mi.runMasterResolveHookedContext(context.Background(), masterScope, false, nil); err != nil {
			mi.logger.Error("DEFERRED-TIMING fallback master resolve failed", zap.Error(err))
			return deferredResolveFailed, false
		}
		if err := mi.runCrossRepoResolveContext(context.Background(), false); err != nil {
			mi.logger.Error("DEFERRED-TIMING fallback cross-repo resolve failed", zap.Error(err))
			return deferredResolveFailed, false
		}
		resolver.DetectCrossRepoEdges(mi.graph)
		return deferredResolveFallback, true
	}

	if receipt != nil {
		if !receipt.Complete {
			mi.logger.Info("DEFERRED-TIMING mutation receipt incomplete; resolving all",
				zap.String("incomplete_reason", receipt.IncompleteReason))
			return fullFallback(nil, receipt.IncompleteReason)
		}

		resolutionFiles := receipt.ResolutionFiles()
		crossRepoFiles := receipt.CrossRepoFiles()
		if receipt.ResolutionRelevant && len(resolutionFiles) == 0 {
			// Completeness implementations should already reject this shape, but
			// keep the consumer fail-closed if a future backend gets it wrong.
			mi.logger.Warn("DEFERRED-TIMING resolution delta lacks exact files; resolving all")
			return fullFallback(nil, "resolution_delta_without_files")
		}
		if len(resolutionFiles) == 0 && len(crossRepoFiles) == 0 {
			mi.logger.Info("DEFERRED-TIMING mutation receipt has no file-scoped resolution or cross-repo delta",
				zap.Int("changed_files", len(receipt.ChangedFiles)),
				zap.Int("target_ids", len(receipt.TargetIDs)))
			return deferredResolveSkipped, true
		}

		if receipt.ResolutionRelevant {
			if stats := mi.runMasterResolveFiles(resolutionFiles, false); stats != nil && (len(stats.DroppedFiles) != 0 || stats.WriteRefused) {
				mi.logger.Error("DEFERRED-TIMING exact master file resolve refused writes")
				return deferredResolveFailed, false
			}
			// Evicted definitions' pending references live outside the file
			// frontier (their name is no longer declared in any frontier
			// file); rebind them by the names the receipt recorded that no
			// definition file re-declares.
			if stats := mi.runMasterResolveNames(vanishedReceiptNames(mi.graph, receipt)); stats != nil && (len(stats.DroppedFiles) != 0 || stats.WriteRefused) {
				mi.logger.Error("DEFERRED-TIMING exact master name resolve refused writes")
				return deferredResolveFailed, false
			}
		}
		// Resolve only files that can create or bind unresolved edges. Resolved
		// edge sources still materialise their cross_repo_* generation without
		// repeating the substantially larger name-resolution frontier.
		if stats := mi.runCrossRepoResolveMutationFrontiers(resolutionFiles, receipt.ChangedFiles, receipt.DefinitionFiles); stats != nil && stats.WriteRefused {
			mi.logger.Error("DEFERRED-TIMING exact cross-repo resolve refused writes")
			return deferredResolveFailed, false
		}
		return deferredResolveExact, true
	}
	if !fallbackNeeded {
		return deferredResolveSkipped, true
	}
	return fullFallback(fallbackScope, "mutation_receipt_unavailable")
}

type repoMasterRetryState struct {
	repoints       []graph.PlaceholderRepoint
	repointsDedup  bool // false once deduped; true only on yield-skipped saves
	headDropped    int  // tracks head-popped prefix for half-dropped compaction
	guardReverts   []resolver.PendingGuardRevert
	guardPruned    bool // fail-safe: true only after pruneSitesMulti with no subsequent appends
	tailRetryScope bool
	attribFiles    map[string]struct{}
}

func (b *repoMasterRetryState) guardItemCount() int {
	if b == nil {
		return 0
	}
	n := 0
	for i := range b.guardReverts {
		n += b.guardReverts[i].ItemCount()
	}
	return n
}

func (b *repoMasterRetryState) itemCount() int {
	if b == nil {
		return 0
	}
	n := len(b.repoints) + b.guardItemCount() + len(b.attribFiles)
	if b.tailRetryScope {
		n++
	}
	return n
}

func (b *repoMasterRetryState) empty() bool {
	return b == nil || (len(b.repoints) == 0 && len(b.guardReverts) == 0 && !b.tailRetryScope && len(b.attribFiles) == 0)
}

type repoCrossRepoRetryState struct {
	repoints    []graph.PlaceholderRepoint
	needsDedup  bool
	headDropped int
}

// RepoRetryBacklogStats reports the retained refused-write retry backlog for
// one repository bucket in MultiIndexer.
type RepoRetryBacklogStats struct {
	PlaceholderRepoints int
	GuardReverts        int
	AttributionFiles    int
	TailRetryScope      bool
	CrossRepoRepoints   int
}

// MultiRetryBacklogStats snapshots the aggregate and per-repository
// refused-write retry backlog held by MultiIndexer, along with monotonic
// observability counters.
type MultiRetryBacklogStats struct {
	PlaceholderRepoints int
	GuardReverts        int
	AttributionFiles    int
	TailRetryScopes     int
	TailRetryAll        bool
	CrossRepoRepoints   int
	ByRepo              map[string]RepoRetryBacklogStats
	BacklogGrowthEvents uint64
	BacklogDrainEvents  uint64
}

type retryBacklogLogEvent struct {
	layer  string
	repo   string
	before int
	taken  int
	after  int
	warn   bool
}

func (mi *MultiIndexer) knownRepoPrefixes() []string {
	if mi == nil {
		return nil
	}
	mi.mu.RLock()
	seen := make(map[string]struct{}, len(mi.repos)+len(mi.indexers))
	for p := range mi.repos {
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	for p := range mi.indexers {
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	mi.mu.RUnlock()
	if len(seen) == 0 {
		if mi.graph == nil {
			return nil
		}
		return mi.graph.RepoPrefixes()
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (mi *MultiIndexer) refreshHasPendingMasterLocked() {
	mi.hasPendingMasterRepoRetry.Store(len(mi.pendingMasterByRepo) > 0)
}

func (mi *MultiIndexer) refreshHasPendingCrossRepoLocked() {
	mi.hasPendingCrossRepoRetry.Store(len(mi.pendingCrossRepoByRepo) > 0)
}

func (mi *MultiIndexer) hasPendingMasterForRepo(repo string) bool {
	if mi == nil || !mi.hasPendingMasterRepoRetry.Load() {
		return false
	}
	mi.pendingResolveRetryMu.Lock()
	defer mi.pendingResolveRetryMu.Unlock()
	return mi.pendingMasterByRepo[repo] != nil
}

func (mi *MultiIndexer) hasPendingCrossRepoForRepo(repo string) bool {
	if mi == nil || !mi.hasPendingCrossRepoRetry.Load() {
		return false
	}
	mi.pendingResolveRetryMu.Lock()
	defer mi.pendingResolveRetryMu.Unlock()
	return mi.pendingCrossRepoByRepo[repo] != nil
}

func (mi *MultiIndexer) clearPendingRetryForRepo(repoPrefix string) {
	if mi == nil || repoPrefix == "" {
		return
	}
	mi.pendingResolveRetryMu.Lock()
	newEpoch := mi.retryClearEpoch.Load() + 1
	if mi.repoClearedEpoch == nil {
		mi.repoClearedEpoch = make(map[string]uint64)
	}
	mi.repoClearedEpoch[repoPrefix] = newEpoch
	delete(mi.pendingMasterByRepo, repoPrefix)
	delete(mi.pendingCrossRepoByRepo, repoPrefix)
	mi.refreshHasPendingMasterLocked()
	mi.refreshHasPendingCrossRepoLocked()
	mi.retryClearEpoch.Store(newEpoch)
	mi.pendingResolveRetryMu.Unlock()
	mi.incomingBacklog.Drop(repoPrefix)
}

// PendingRetryBacklogStats snapshots the retained refused-write retry backlog
// and observability counters for diagnostics and tests.
func (mi *MultiIndexer) PendingRetryBacklogStats() MultiRetryBacklogStats {
	if mi == nil {
		return MultiRetryBacklogStats{}
	}
	stats := MultiRetryBacklogStats{
		BacklogGrowthEvents: mi.backlogGrowthEvents.Load(),
		BacklogDrainEvents:  mi.backlogDrainEvents.Load(),
	}
	mi.pendingResolveRetryMu.Lock()
	defer mi.pendingResolveRetryMu.Unlock()
	stats.TailRetryAll = mi.pendingMasterTailRetryAll
	if len(mi.pendingMasterByRepo) > 0 || len(mi.pendingCrossRepoByRepo) > 0 {
		stats.ByRepo = make(map[string]RepoRetryBacklogStats, len(mi.pendingMasterByRepo)+len(mi.pendingCrossRepoByRepo))
	}
	for repo, b := range mi.pendingMasterByRepo {
		if b.empty() {
			continue
		}
		gCount := b.guardItemCount()
		rs := stats.ByRepo[repo]
		rs.PlaceholderRepoints = len(b.repoints)
		rs.GuardReverts = gCount
		rs.AttributionFiles = len(b.attribFiles)
		rs.TailRetryScope = b.tailRetryScope
		stats.ByRepo[repo] = rs
		stats.PlaceholderRepoints += len(b.repoints)
		stats.GuardReverts += gCount
		stats.AttributionFiles += len(b.attribFiles)
		if b.tailRetryScope {
			stats.TailRetryScopes++
		}
	}
	for repo, b := range mi.pendingCrossRepoByRepo {
		if b == nil || len(b.repoints) == 0 {
			continue
		}
		rs := stats.ByRepo[repo]
		rs.CrossRepoRepoints = len(b.repoints)
		stats.ByRepo[repo] = rs
		stats.CrossRepoRepoints += len(b.repoints)
	}
	return stats
}

func (mi *MultiIndexer) emitRetryBacklogEvents(events []retryBacklogLogEvent, warnTailAll, infoTailAll bool) {
	emittedWarn := false
	emittedDrain := false
	for _, ev := range events {
		if ev.warn {
			emittedWarn = true
			mi.backlogGrowthEvents.Add(1)
			if mi.logger != nil {
				mi.logger.Warn("indexer: resolver retry backlog grew or refused",
					zap.String("layer", ev.layer),
					zap.String("repo", ev.repo),
					zap.Int("before", ev.before),
					zap.Int("taken", ev.taken),
					zap.Int("after", ev.after),
					zap.Bool("tail_retry_all", warnTailAll))
			}
		} else {
			emittedDrain = true
			mi.backlogDrainEvents.Add(1)
			if mi.logger != nil {
				mi.logger.Info("indexer: resolver retry backlog drained",
					zap.String("layer", ev.layer),
					zap.String("repo", ev.repo),
					zap.Int("drained", ev.taken),
					zap.Bool("tail_retry_all", infoTailAll))
			}
		}
	}
	if warnTailAll && !emittedWarn {
		mi.backlogGrowthEvents.Add(1)
		if mi.logger != nil {
			mi.logger.Warn("indexer: resolver retry backlog grew or refused",
				zap.String("layer", "master"),
				zap.Bool("tail_retry_all", true))
		}
	} else if infoTailAll && !emittedDrain {
		mi.backlogDrainEvents.Add(1)
		if mi.logger != nil {
			mi.logger.Info("indexer: resolver retry backlog drained",
				zap.String("layer", "master"),
				zap.Bool("tail_retry_all", true))
		}
	}
}

func (mi *MultiIndexer) takePendingMasterRetry(opts resolver.RetryTakeOpts) (resolver.MasterRetryState, uint64) {
	if mi == nil {
		return resolver.MasterRetryState{}, 0
	}
	if !opts.AllRepos && !opts.TakeTailAll && !opts.PeekTailAll && len(opts.Repos) == 0 {
		return resolver.MasterRetryState{}, mi.retryClearEpoch.Load()
	}
	mi.pendingResolveRetryMu.Lock()
	defer mi.pendingResolveRetryMu.Unlock()
	epoch := mi.retryClearEpoch.Load()
	var state resolver.MasterRetryState
	if opts.TakeTailAll {
		state.TailRetryAll = mi.pendingMasterTailRetryAll
		mi.pendingMasterTailRetryAll = false
	} else if opts.PeekTailAll {
		state.TailRetryAll = mi.pendingMasterTailRetryAll
	}
	if len(mi.pendingMasterByRepo) == 0 {
		state.GuardPruned = true
		return state, epoch
	}

	var selected []string
	if opts.AllRepos {
		selected = make([]string, 0, len(mi.pendingMasterByRepo))
		for repo, b := range mi.pendingMasterByRepo {
			if b.empty() {
				continue
			}
			if opts.HasMaxEpoch && mi.repoClearedEpoch[repo] > opts.MaxEpoch {
				continue
			}
			selected = append(selected, repo)
		}
	} else if len(opts.Repos) > 0 {
		selected = make([]string, 0, len(opts.Repos))
		for repo := range opts.Repos {
			b := mi.pendingMasterByRepo[repo]
			if b.empty() {
				continue
			}
			if opts.HasMaxEpoch && mi.repoClearedEpoch[repo] > opts.MaxEpoch {
				continue
			}
			selected = append(selected, repo)
		}
	}

	switch len(selected) {
	case 0:
		state.GuardPruned = true
		return state, epoch
	case 1:
		repo := selected[0]
		b := mi.pendingMasterByRepo[repo]
		delete(mi.pendingMasterByRepo, repo)
		state.PlaceholderRepoints = b.repoints
		state.GuardReverts = b.guardReverts
		state.NeedsDedup = b.repointsDedup
		state.GuardPruned = b.guardPruned
		state.HasUniformRepo = true
		state.UniformRepo = repo
		state.DefaultRepoPrefix = repo
		state.HeadDropped = b.headDropped
		if b.tailRetryScope {
			state.TailRetryScopes = []string{repo}
		}
		if len(b.attribFiles) > 0 {
			state.AttributionFiles = make([]string, 0, len(b.attribFiles))
			for fp := range b.attribFiles {
				state.AttributionFiles = append(state.AttributionFiles, fp)
			}
		}
		state.TakenRepos = map[string]int{repo: b.itemCount()}
		mi.refreshHasPendingMasterLocked()
		return state, epoch
	default:
		sort.Strings(selected)
		allGuardPruned := true
		state.TakenRepos = make(map[string]int, len(selected))
		for _, repo := range selected {
			b := mi.pendingMasterByRepo[repo]
			delete(mi.pendingMasterByRepo, repo)
			state.TakenRepos[repo] = b.itemCount()
			if len(b.repoints) > 0 {
				state.PlaceholderRepoints = append(state.PlaceholderRepoints, b.repoints...)
				if b.repointsDedup {
					state.NeedsDedup = true
				}
			}
			if len(b.guardReverts) > 0 {
				state.GuardReverts = append(state.GuardReverts, b.guardReverts...)
			}
			if !b.guardPruned {
				allGuardPruned = false
			}
			if b.tailRetryScope {
				state.TailRetryScopes = append(state.TailRetryScopes, repo)
			}
			for fp := range b.attribFiles {
				state.AttributionFiles = append(state.AttributionFiles, fp)
			}
		}
		state.GuardPruned = allGuardPruned
		mi.refreshHasPendingMasterLocked()
		return state, epoch
	}
}

func (mi *MultiIndexer) savePendingMasterRetry(state resolver.MasterRetryState, meta resolver.RetryBridgeSaveMeta) {
	if mi == nil {
		return
	}
	emptyState := len(state.PlaceholderRepoints) == 0 &&
		len(state.GuardReverts) == 0 &&
		!state.TailRetryAll &&
		len(state.TailRetryScopes) == 0 &&
		len(state.AttributionFiles) == 0
	if emptyState {
		if meta.IsYield || (len(meta.TakenRepos) == 0 && !meta.TakenTailAll) {
			return
		}
		var events []retryBacklogLogEvent
		infoTailAll := false
		mi.pendingResolveRetryMu.Lock()
		for repo, taken := range meta.TakenRepos {
			if taken <= 0 || mi.repoClearedEpoch[repo] > meta.TakeEpoch {
				continue
			}
			if mi.pendingMasterByRepo[repo].empty() {
				events = append(events, retryBacklogLogEvent{layer: "master", repo: repo, taken: taken})
			}
		}
		if meta.TakenTailAll && !mi.pendingMasterTailRetryAll {
			infoTailAll = true
		}
		mi.refreshHasPendingMasterLocked()
		mi.pendingResolveRetryMu.Unlock()
		mi.emitRetryBacklogEvents(events, false, infoTailAll)
		return
	}

	// Strict O(1) single-repo drain fast path (0 allocs, 0 knownRepoPrefixes calls).
	// Intentionally allows meta.Refused == true: HasUniformRepo && !NeedsDedup proves
	// no new repoints were appended during this pass (contended Step 3 drain stays O(1)).
	if !meta.IsYield && !state.NeedsDedup && !state.TailRetryAll && len(state.AttributionFiles) == 0 {
		singleOK := false
		singleRepo := ""
		if len(state.PlaceholderRepoints) > 0 {
			if state.HasUniformRepo {
				singleOK = true
				singleRepo = state.UniformRepo
			}
		} else if len(state.GuardReverts) > 0 {
			if r0 := state.GuardReverts[0].RepoPrefix; r0 != "" {
				singleOK = true
				singleRepo = r0
			}
		} else if len(state.TailRetryScopes) == 1 && state.TailRetryScopes[0] != "" {
			singleOK = true
			singleRepo = state.TailRetryScopes[0]
		}
		if singleOK && len(state.GuardReverts) > 0 {
			if singleRepo == "" && !state.GuardPruned {
				singleOK = false
			}
			for i := range state.GuardReverts {
				if state.GuardReverts[i].RepoPrefix != singleRepo {
					singleOK = false
					break
				}
			}
		}
		if singleOK && len(state.TailRetryScopes) > 0 {
			if len(state.TailRetryScopes) != 1 || state.TailRetryScopes[0] != singleRepo {
				singleOK = false
			}
		}
		if singleOK {
			var events []retryBacklogLogEvent
			infoTailAll := false
			mi.pendingResolveRetryMu.Lock()
			beforeSingle := mi.pendingMasterByRepo[singleRepo].itemCount()
			var otherTaken map[string]int
			for repo, taken := range meta.TakenRepos {
				if repo == singleRepo || taken <= 0 {
					continue
				}
				if otherTaken == nil {
					otherTaken = make(map[string]int, len(meta.TakenRepos))
				}
				otherTaken[repo] = taken
			}
			if mi.repoClearedEpoch[singleRepo] <= meta.TakeEpoch {
				bucket := mi.pendingMasterByRepo[singleRepo]
				if bucket == nil {
					bucket = &repoMasterRetryState{}
					if mi.pendingMasterByRepo == nil {
						mi.pendingMasterByRepo = make(map[string]*repoMasterRetryState)
					}
					mi.pendingMasterByRepo[singleRepo] = bucket
				}
				existingTail := bucket.tailRetryScope
				if len(bucket.repoints) == 0 && len(bucket.guardReverts) == 0 {
					bucket.repoints = state.PlaceholderRepoints
					bucket.headDropped = state.HeadDropped
					bucket.repointsDedup = false
					bucket.guardReverts = state.GuardReverts
					bucket.guardPruned = state.GuardPruned
					bucket.tailRetryScope = existingTail || len(state.TailRetryScopes) > 0
				} else {
					if len(state.PlaceholderRepoints) > 0 {
						bucket.repoints = resolver.DedupPlaceholderRepoints(append(bucket.repoints, state.PlaceholderRepoints...))
						bucket.repointsDedup = false
						bucket.headDropped = 0
					}
					for i := range state.GuardReverts {
						bucket.guardReverts = resolver.AppendCoalescedGuardRevert(bucket.guardReverts, state.GuardReverts[i])
					}
					bucket.guardPruned = false
					bucket.tailRetryScope = existingTail || len(state.TailRetryScopes) > 0
				}
				if bucket.empty() {
					delete(mi.pendingMasterByRepo, singleRepo)
				}
				afterSingle := mi.pendingMasterByRepo[singleRepo].itemCount()
				takenSingle := meta.TakenRepos[singleRepo]
				if afterSingle > 0 && (afterSingle > beforeSingle+takenSingle || meta.Refused) {
					events = append(events, retryBacklogLogEvent{
						layer: "master", repo: singleRepo, before: beforeSingle, taken: takenSingle, after: afterSingle, warn: true,
					})
				} else if takenSingle > 0 && afterSingle == 0 {
					events = append(events, retryBacklogLogEvent{
						layer: "master", repo: singleRepo, taken: takenSingle,
					})
				}
			}
			for repo, taken := range otherTaken {
				if mi.repoClearedEpoch[repo] > meta.TakeEpoch {
					continue
				}
				if mi.pendingMasterByRepo[repo].empty() {
					events = append(events, retryBacklogLogEvent{layer: "master", repo: repo, taken: taken})
				}
			}
			if meta.TakenTailAll && !mi.pendingMasterTailRetryAll {
				infoTailAll = true
			}
			mi.refreshHasPendingMasterLocked()
			mi.pendingResolveRetryMu.Unlock()
			mi.emitRetryBacklogEvents(events, false, infoTailAll)
			return
		}
	}

	// General merge / multi-repo / untagged / yield path.
	// Resolve knownRepoPrefixes BEFORE acquiring pendingResolveRetryMu to keep
	// lock ordering strictly acyclic (r.mu -> mi.mu.RLock -> pendingResolveRetryMu).
	needKnown := len(state.AttributionFiles) > 0
	if !needKnown {
		for i := range state.PlaceholderRepoints {
			if state.PlaceholderRepoints[i].RepoPrefix == "" {
				needKnown = true
				break
			}
		}
	}
	if !needKnown {
		for i := range state.GuardReverts {
			if state.GuardReverts[i].RepoPrefix == "" {
				needKnown = true
				break
			}
		}
	}
	var knownSet map[string]struct{}
	if needKnown {
		if prefixes := mi.knownRepoPrefixes(); len(prefixes) > 0 {
			knownSet = make(map[string]struct{}, len(prefixes))
			for _, p := range prefixes {
				knownSet[p] = struct{}{}
			}
		}
	}
	resolveRepo := func(fp string) string {
		return resolver.RepoForFilePath(fp, knownSet, state.DefaultRepoPrefix)
	}

	var repointsByRepo map[string][]graph.PlaceholderRepoint
	if len(state.PlaceholderRepoints) > 0 {
		repointsByRepo = make(map[string][]graph.PlaceholderRepoint)
		for _, rp := range state.PlaceholderRepoints {
			repo := rp.RepoPrefix
			if repo == "" {
				repo = resolveRepo(rp.FilePath)
				rp.RepoPrefix = repo
			}
			repointsByRepo[repo] = append(repointsByRepo[repo], rp)
		}
	}
	var guardsByRepo map[string][]resolver.PendingGuardRevert
	if len(state.GuardReverts) > 0 {
		guardsByRepo = make(map[string][]resolver.PendingGuardRevert)
		for _, gr := range state.GuardReverts {
			if gr.ItemCount() == 0 {
				continue
			}
			if gr.RepoPrefix != "" {
				guardsByRepo[gr.RepoPrefix] = append(guardsByRepo[gr.RepoPrefix], gr)
				continue
			}
			if len(knownSet) > 0 {
				for _, part := range resolver.SplitPendingGuardRevertByRepo(gr, resolveRepo) {
					guardsByRepo[part.RepoPrefix] = append(guardsByRepo[part.RepoPrefix], part)
				}
				continue
			}
			gr.RepoPrefix = state.DefaultRepoPrefix
			for i := range gr.SourceReverts {
				if gr.SourceReverts[i].RepoPrefix == "" {
					gr.SourceReverts[i].RepoPrefix = gr.RepoPrefix
				}
			}
			guardsByRepo[gr.RepoPrefix] = append(guardsByRepo[gr.RepoPrefix], gr)
		}
	}
	var tailScopeSet map[string]struct{}
	if len(state.TailRetryScopes) > 0 {
		tailScopeSet = make(map[string]struct{}, len(state.TailRetryScopes))
		for _, s := range state.TailRetryScopes {
			if s != "" {
				tailScopeSet[s] = struct{}{}
			}
		}
	}
	var attribByRepo map[string][]string
	if len(state.AttributionFiles) > 0 {
		attribByRepo = make(map[string][]string)
		for _, fp := range state.AttributionFiles {
			if fp == "" {
				continue
			}
			repo := resolveRepo(fp)
			attribByRepo[repo] = append(attribByRepo[repo], fp)
		}
	}

	incomingRepos := make(map[string]struct{}, len(repointsByRepo)+len(guardsByRepo)+len(tailScopeSet)+len(attribByRepo))
	for r := range repointsByRepo {
		incomingRepos[r] = struct{}{}
	}
	for r := range guardsByRepo {
		incomingRepos[r] = struct{}{}
	}
	for r := range tailScopeSet {
		incomingRepos[r] = struct{}{}
	}
	for r := range attribByRepo {
		incomingRepos[r] = struct{}{}
	}

	var events []retryBacklogLogEvent
	warnTailAll := false
	infoTailAll := false
	mi.pendingResolveRetryMu.Lock()
	beforeTailAll := mi.pendingMasterTailRetryAll
	beforeCounts := make(map[string]int, len(incomingRepos)+len(meta.TakenRepos))
	for repo := range incomingRepos {
		beforeCounts[repo] = mi.pendingMasterByRepo[repo].itemCount()
	}
	for repo := range meta.TakenRepos {
		if _, ok := beforeCounts[repo]; !ok {
			beforeCounts[repo] = mi.pendingMasterByRepo[repo].itemCount()
		}
	}
	if state.TailRetryAll {
		mi.pendingMasterTailRetryAll = true
	}
	for repo := range incomingRepos {
		if mi.repoClearedEpoch[repo] > meta.TakeEpoch {
			continue
		}
		bucket := mi.pendingMasterByRepo[repo]
		if bucket == nil {
			bucket = &repoMasterRetryState{}
			if mi.pendingMasterByRepo == nil {
				mi.pendingMasterByRepo = make(map[string]*repoMasterRetryState)
			}
			mi.pendingMasterByRepo[repo] = bucket
		}
		hadExisting := len(bucket.repoints) > 0 || len(bucket.guardReverts) > 0
		if rps := repointsByRepo[repo]; len(rps) > 0 {
			wasEmpty := len(bucket.repoints) == 0
			if wasEmpty {
				bucket.repoints = rps
			} else {
				bucket.repoints = append(bucket.repoints, rps...)
			}
			bucket.headDropped = 0
			if meta.IsYield {
				bucket.repointsDedup = true
			} else if !wasEmpty || meta.Refused || state.NeedsDedup || bucket.repointsDedup {
				bucket.repoints = resolver.DedupPlaceholderRepoints(bucket.repoints)
				bucket.repointsDedup = false
			}
		}
		if grs := guardsByRepo[repo]; len(grs) > 0 {
			for i := range grs {
				bucket.guardReverts = resolver.AppendCoalescedGuardRevert(bucket.guardReverts, grs[i])
			}
		}
		if !hadExisting {
			bucket.guardPruned = state.GuardPruned
		} else {
			bucket.guardPruned = false
		}
		if _, ok := tailScopeSet[repo]; ok {
			bucket.tailRetryScope = true
		}
		if afs := attribByRepo[repo]; len(afs) > 0 {
			if bucket.attribFiles == nil {
				bucket.attribFiles = make(map[string]struct{}, len(afs))
			}
			for _, fp := range afs {
				bucket.attribFiles[fp] = struct{}{}
			}
		}
		if bucket.empty() {
			delete(mi.pendingMasterByRepo, repo)
		}
	}
	mi.refreshHasPendingMasterLocked()
	if !meta.IsYield {
		for repo, before := range beforeCounts {
			if mi.repoClearedEpoch[repo] > meta.TakeEpoch {
				continue
			}
			after := mi.pendingMasterByRepo[repo].itemCount()
			taken := meta.TakenRepos[repo]
			if after > 0 && (after > before+taken || meta.Refused) {
				events = append(events, retryBacklogLogEvent{
					layer: "master", repo: repo, before: before, taken: taken, after: after, warn: true,
				})
			} else if taken > 0 && after == 0 {
				events = append(events, retryBacklogLogEvent{
					layer: "master", repo: repo, taken: taken,
				})
			}
		}
		if state.TailRetryAll && ((!beforeTailAll && !meta.TakenTailAll) || meta.Refused) {
			warnTailAll = true
		} else if meta.TakenTailAll && !mi.pendingMasterTailRetryAll {
			infoTailAll = true
		}
	}
	mi.pendingResolveRetryMu.Unlock()
	mi.emitRetryBacklogEvents(events, warnTailAll, infoTailAll)
}

func (mi *MultiIndexer) takePendingCrossRepoRepoints(opts resolver.RetryTakeOpts) (resolver.CrossRepoRetryState, uint64) {
	if mi == nil {
		return resolver.CrossRepoRetryState{}, 0
	}
	if !opts.AllRepos && len(opts.Repos) == 0 {
		return resolver.CrossRepoRetryState{}, mi.retryClearEpoch.Load()
	}
	mi.pendingResolveRetryMu.Lock()
	defer mi.pendingResolveRetryMu.Unlock()
	epoch := mi.retryClearEpoch.Load()
	if len(mi.pendingCrossRepoByRepo) == 0 {
		return resolver.CrossRepoRetryState{}, epoch
	}
	var selected []string
	if opts.AllRepos {
		selected = make([]string, 0, len(mi.pendingCrossRepoByRepo))
		for repo, b := range mi.pendingCrossRepoByRepo {
			if b == nil || len(b.repoints) == 0 {
				continue
			}
			if opts.HasMaxEpoch && mi.repoClearedEpoch[repo] > opts.MaxEpoch {
				continue
			}
			selected = append(selected, repo)
		}
	} else {
		selected = make([]string, 0, len(opts.Repos))
		for repo := range opts.Repos {
			b := mi.pendingCrossRepoByRepo[repo]
			if b == nil || len(b.repoints) == 0 {
				continue
			}
			if opts.HasMaxEpoch && mi.repoClearedEpoch[repo] > opts.MaxEpoch {
				continue
			}
			selected = append(selected, repo)
		}
	}
	var state resolver.CrossRepoRetryState
	switch len(selected) {
	case 0:
		return state, epoch
	case 1:
		repo := selected[0]
		b := mi.pendingCrossRepoByRepo[repo]
		delete(mi.pendingCrossRepoByRepo, repo)
		state.Repoints = b.repoints
		state.NeedsDedup = b.needsDedup
		state.HasUniformRepo = true
		state.UniformRepo = repo
		state.DefaultRepoPrefix = repo
		state.HeadDropped = b.headDropped
		state.TakenRepos = map[string]int{repo: len(b.repoints)}
		mi.refreshHasPendingCrossRepoLocked()
		return state, epoch
	default:
		sort.Strings(selected)
		state.TakenRepos = make(map[string]int, len(selected))
		for _, repo := range selected {
			b := mi.pendingCrossRepoByRepo[repo]
			delete(mi.pendingCrossRepoByRepo, repo)
			state.TakenRepos[repo] = len(b.repoints)
			state.Repoints = append(state.Repoints, b.repoints...)
			if b.needsDedup {
				state.NeedsDedup = true
			}
		}
		mi.refreshHasPendingCrossRepoLocked()
		return state, epoch
	}
}

func (mi *MultiIndexer) savePendingCrossRepoRepoints(state resolver.CrossRepoRetryState, meta resolver.RetryBridgeSaveMeta) {
	if mi == nil {
		return
	}
	if len(state.Repoints) == 0 {
		if meta.IsYield || len(meta.TakenRepos) == 0 {
			return
		}
		var events []retryBacklogLogEvent
		mi.pendingResolveRetryMu.Lock()
		for repo, taken := range meta.TakenRepos {
			if taken <= 0 || mi.repoClearedEpoch[repo] > meta.TakeEpoch {
				continue
			}
			if b := mi.pendingCrossRepoByRepo[repo]; b == nil || len(b.repoints) == 0 {
				events = append(events, retryBacklogLogEvent{layer: "cross_repo", repo: repo, taken: taken})
			}
		}
		mi.refreshHasPendingCrossRepoLocked()
		mi.pendingResolveRetryMu.Unlock()
		mi.emitRetryBacklogEvents(events, false, false)
		return
	}

	// Strict O(1) single-repo drain fast path.
	if !meta.IsYield && !state.NeedsDedup && state.HasUniformRepo {
		singleRepo := state.UniformRepo
		var events []retryBacklogLogEvent
		mi.pendingResolveRetryMu.Lock()
		beforeSingle := 0
		if b := mi.pendingCrossRepoByRepo[singleRepo]; b != nil {
			beforeSingle = len(b.repoints)
		}
		if mi.repoClearedEpoch[singleRepo] <= meta.TakeEpoch {
			bucket := mi.pendingCrossRepoByRepo[singleRepo]
			if bucket == nil {
				bucket = &repoCrossRepoRetryState{}
				if mi.pendingCrossRepoByRepo == nil {
					mi.pendingCrossRepoByRepo = make(map[string]*repoCrossRepoRetryState)
				}
				mi.pendingCrossRepoByRepo[singleRepo] = bucket
			}
			if len(bucket.repoints) == 0 {
				bucket.repoints = state.Repoints
				bucket.headDropped = state.HeadDropped
				bucket.needsDedup = false
			} else {
				bucket.repoints = resolver.DedupPlaceholderRepoints(append(bucket.repoints, state.Repoints...))
				bucket.needsDedup = false
				bucket.headDropped = 0
			}
			afterSingle := len(bucket.repoints)
			takenSingle := meta.TakenRepos[singleRepo]
			if afterSingle > 0 && (afterSingle > beforeSingle+takenSingle || meta.Refused) {
				events = append(events, retryBacklogLogEvent{
					layer: "cross_repo", repo: singleRepo, before: beforeSingle, taken: takenSingle, after: afterSingle, warn: true,
				})
			} else if takenSingle > 0 && afterSingle == 0 {
				events = append(events, retryBacklogLogEvent{layer: "cross_repo", repo: singleRepo, taken: takenSingle})
			}
		}
		for repo, taken := range meta.TakenRepos {
			if repo == singleRepo || taken <= 0 || mi.repoClearedEpoch[repo] > meta.TakeEpoch {
				continue
			}
			if b := mi.pendingCrossRepoByRepo[repo]; b == nil || len(b.repoints) == 0 {
				events = append(events, retryBacklogLogEvent{layer: "cross_repo", repo: repo, taken: taken})
			}
		}
		mi.refreshHasPendingCrossRepoLocked()
		mi.pendingResolveRetryMu.Unlock()
		mi.emitRetryBacklogEvents(events, false, false)
		return
	}

	needKnown := false
	for i := range state.Repoints {
		if state.Repoints[i].RepoPrefix == "" {
			needKnown = true
			break
		}
	}
	var knownSet map[string]struct{}
	if needKnown {
		if prefixes := mi.knownRepoPrefixes(); len(prefixes) > 0 {
			knownSet = make(map[string]struct{}, len(prefixes))
			for _, p := range prefixes {
				knownSet[p] = struct{}{}
			}
		}
	}
	repointsByRepo := make(map[string][]graph.PlaceholderRepoint)
	for _, rp := range state.Repoints {
		repo := rp.RepoPrefix
		if repo == "" {
			repo = resolver.RepoForFilePath(rp.FilePath, knownSet, state.DefaultRepoPrefix)
			rp.RepoPrefix = repo
		}
		repointsByRepo[repo] = append(repointsByRepo[repo], rp)
	}

	var events []retryBacklogLogEvent
	mi.pendingResolveRetryMu.Lock()
	beforeCounts := make(map[string]int, len(repointsByRepo)+len(meta.TakenRepos))
	for repo := range repointsByRepo {
		if b := mi.pendingCrossRepoByRepo[repo]; b != nil {
			beforeCounts[repo] = len(b.repoints)
		} else {
			beforeCounts[repo] = 0
		}
	}
	for repo := range meta.TakenRepos {
		if _, ok := beforeCounts[repo]; !ok {
			if b := mi.pendingCrossRepoByRepo[repo]; b != nil {
				beforeCounts[repo] = len(b.repoints)
			} else {
				beforeCounts[repo] = 0
			}
		}
	}
	for repo, rps := range repointsByRepo {
		if mi.repoClearedEpoch[repo] > meta.TakeEpoch {
			continue
		}
		bucket := mi.pendingCrossRepoByRepo[repo]
		if bucket == nil {
			bucket = &repoCrossRepoRetryState{}
			if mi.pendingCrossRepoByRepo == nil {
				mi.pendingCrossRepoByRepo = make(map[string]*repoCrossRepoRetryState)
			}
			mi.pendingCrossRepoByRepo[repo] = bucket
		}
		wasEmpty := len(bucket.repoints) == 0
		if wasEmpty {
			bucket.repoints = rps
		} else {
			bucket.repoints = append(bucket.repoints, rps...)
		}
		bucket.headDropped = 0
		if meta.IsYield {
			bucket.needsDedup = true
		} else if !wasEmpty || meta.Refused || state.NeedsDedup || bucket.needsDedup {
			bucket.repoints = resolver.DedupPlaceholderRepoints(bucket.repoints)
			bucket.needsDedup = false
		}
	}
	mi.refreshHasPendingCrossRepoLocked()
	if !meta.IsYield {
		for repo, before := range beforeCounts {
			if mi.repoClearedEpoch[repo] > meta.TakeEpoch {
				continue
			}
			after := 0
			if b := mi.pendingCrossRepoByRepo[repo]; b != nil {
				after = len(b.repoints)
			}
			taken := meta.TakenRepos[repo]
			if after > 0 && (after > before+taken || meta.Refused) {
				events = append(events, retryBacklogLogEvent{
					layer: "cross_repo", repo: repo, before: before, taken: taken, after: after, warn: true,
				})
			} else if taken > 0 && after == 0 {
				events = append(events, retryBacklogLogEvent{layer: "cross_repo", repo: repo, taken: taken})
			}
		}
	}
	mi.pendingResolveRetryMu.Unlock()
	mi.emitRetryBacklogEvents(events, false, false)
}

// runMasterResolve runs one same-repo resolver over the whole shared graph,
// lifting every placeholder edge to its canonical target. Split out so the
// pre-enrichment resolve stage (RunPreEnrichResolve) and the post-enrichment
// catch-up (RunDeferredPassesAll) share one implementation.
// scope, when non-empty, restricts the pass to the edges that could resolve
// into one of the named changed repos (see resolver.SetScope). It is honoured
// only when scoped global passes are enabled; a nil / empty scope or a
// disabled switch runs the whole-graph resolve, exactly the prior behaviour.
func (mi *MultiIndexer) newMasterResolver(useLSP bool) *resolver.Resolver {
	if mi.graph == nil {
		return nil
	}
	master := resolver.New(mi.graph)
	master.SetIncomingBacklog(&mi.incomingBacklog)
	master.SetSinglePass(true)
	master.SetLogger(mi.logger)
	// The master resolve is the only pass with whole-graph evidence, so it is
	// the one allowed to durably flag terminally-unresolved edges (permanently
	// external / stdlib / definition-less) that a later scoped warm resolve can
	// skip. A scoped/file pass leaves the flag alone; only a full ResolveAll
	// stamps and self-heals terminal state.
	master.SetStampTerminal(true)
	// The pre-enrichment queryability pass uses resolver-time LSP precision.
	// The post-enrichment catch-up disables it because semantic providers just
	// ran and replaying synchronous definition lookups dominates cold startup.
	if useLSP && mi.resolverLSPHelper != nil {
		master.SetLSPHelper(mi.resolverLSPHelper)
		master.SetLSPContinuation(&mi.masterLSP)
	}
	master.SetNpmAliasResolver(mi.npmAliasResolver())
	master.SetNpmDependencyLookup(mi.npmDependencyLookup())
	master.SetPathAliasResolver(mi.pathAliasResolver())
	if mi.anyRepoMayHaveNuxtAutoImports() {
		// Left unset on a workspace known to have none: no per-call lookup.
		master.SetNuxtAutoImportResolver(mi.nuxtAutoImportResolver())
	}
	master.SetWorkspaceMembership(mi.workspaceMembershipResolver())
	master.SetGoPackageOwnershipInventoryFactory(mi.prepareGoPackageOwnership)
	master.SetGoModules(mi.trackedGoModules())
	master.SetGoModuleReplacementLookup(mi.trackedGoModuleReplacements)
	master.SetCrossWorkspaceDepLookup(mi.crossWorkspacePassLookup())
	master.SetRetryStateBridge(
		mi.takePendingMasterRetry,
		mi.savePendingMasterRetry,
		mi.hasPendingMasterForRepo,
		mi.knownRepoPrefixes,
	)
	if mi.beforeMasterResolveLock != nil {
		master.SetBeforeResolveLockForTest(mi.beforeMasterResolveLock)
	}
	return master
}

func (mi *MultiIndexer) runMasterResolve(scope map[string]struct{}, useLSP bool) error {
	err := mi.runMasterResolveHookedContext(context.Background(), scope, useLSP, nil)
	if err != nil {
		mi.logger.Error("DEFERRED-TIMING master.ResolveAll", zap.Error(err))
	}
	return err
}

// runMasterResolveHookedContext is runMasterResolve with cancellation and an
// optional compute-done hook threaded into the resolver (see
// Resolver.OnComputeDone).
func (mi *MultiIndexer) runMasterResolveHookedContext(ctx context.Context, scope map[string]struct{}, useLSP bool, onComputeDone func()) error {
	if ctx == nil {
		ctx = context.Background()
	}
	setupStart := time.Now()
	master := mi.newMasterResolver(useLSP)
	mi.logger.Info("DEFERRED-TIMING master setup",
		zap.Duration("elapsed", time.Since(setupStart)),
		zap.Bool("initialized", master != nil),
		zap.Bool("lsp_enabled", useLSP && mi.resolverLSPHelper != nil),
		zap.Int("scope_repos", len(scope)))
	if master == nil {
		if onComputeDone != nil && ctx.Err() == nil {
			onComputeDone()
		}
		return ctx.Err()
	}
	master.OnComputeDone = onComputeDone
	scoped := len(scope) > 0 && mi.scopedGlobalPassesEnabled()
	if scoped {
		master.SetScope(scope)
	}
	mt := time.Now()
	stats, err := master.ResolveAllContext(ctx)
	if err == nil && stats != nil && stats.AttributionSkipped && ctx.Err() == nil {
		err = master.MergeCSharpPartialTypes()
	}
	if (err == nil || errors.Is(err, resolver.ErrReindexWriteRefused)) && ctx.Err() == nil {
		// The dataflow placeholders are lifted after every whole resolve,
		// as a single-repository whole index and the per-save path do.
		if complete := materializeDataflowParamsInGraph(mi.graph); !complete && err == nil {
			err = fmt.Errorf("lift dataflow placeholders: %w", resolver.ErrReindexWriteRefused)
		}
	}
	mi.logger.Info("DEFERRED-TIMING master.ResolveAll",
		zap.Duration("elapsed", time.Since(mt)),
		zap.Bool("scoped", scoped),
		zap.Bool("lsp_enabled", useLSP && mi.resolverLSPHelper != nil),
		zap.Int("scope_repos", len(scope)),
		// Scanned vs admitted, NOT residual-after-resolution: PendingAfter
		// counts the rows that survived scope/terminal filtering into the
		// pass (see ResolveStats). A 666k-conversion pass with these two
		// nearly equal is a pass that admitted nearly everything it scanned.
		zap.Int("pending_scanned", stats.PendingBefore),
		zap.Int("pending_admitted", stats.PendingAfter),
		zap.Error(err))
	return mi.finishMasterResolve(ctx, master, err)
}

// ResumeStartupLSP refines only the unanswered lookups from a previous startup.
// A whole master pass already does this under its own attempt budget.
func (mi *MultiIndexer) ResumeStartupLSP(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if mi.resolverLSPHelper == nil {
		return nil
	}
	// Avoid preparing repository and module snapshots on a clean, empty store.
	if store, ok := mi.graph.(interface {
		HasDeferredLSP(context.Context) (bool, error)
	}); ok {
		pending, err := store.HasDeferredLSP(ctx)
		if err == nil && !pending {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The probe is only an optimization. Let the normal loader
			// diagnose an unreadable checkpoint and clear it if necessary.
			mi.logger.Warn("startup resolve: deferred LSP checkpoint probe failed", zap.Error(err))
		}
	}
	master := mi.newMasterResolver(true)
	if master == nil {
		return nil
	}
	err := master.ResumeStartupLSP(ctx)
	return mi.finishMasterResolve(ctx, master, err)
}

func (mi *MultiIndexer) finishMasterResolve(ctx context.Context, master *resolver.Resolver, err error) error {
	retargetedFiles := master.TakeRetargetedTestCallFiles()
	if cancelErr := ctx.Err(); cancelErr != nil {
		// A canceled resolve must not start another graph projection while
		// shutdown joins this owner. The successful warmup/repair paths still
		// reconcile their retargeted callers below.
		return mi.preserveCanceledTestProjection(ctx, retargetedFiles, nil)
	}
	if projectionErr := mi.reconcileRetargetedTestCallsContext(ctx, retargetedFiles); projectionErr != nil {
		return mi.preserveCanceledTestProjection(ctx, retargetedFiles, projectionErr)
	}
	return err
}

func (mi *MultiIndexer) runMasterResolveFiles(files []string, useLSP bool) *resolver.ResolveStats {
	return mi.runMasterResolveFilesWithEvidence(files, useLSP, nil)
}

// runMasterResolveFilesWithEvidence is runMasterResolveFiles for a repository
// mutation's catch-up: evidence, when non-nil, is the repository's resolver
// holding the mutation's pre-eviction evidence (resolveWithDeferredEvidence),
// which the master resolver inherits for this one resolve.
func (mi *MultiIndexer) runMasterResolveFilesWithEvidence(files []string, useLSP bool, evidence *resolver.Resolver) *resolver.ResolveStats {
	return mi.runMasterResolveFilesObserved(files, useLSP, evidence, nil)
}

// A master handling one repo mutation inherits its pre-eviction evidence.
func (mi *MultiIndexer) runMasterResolveFilesObserved(files []string, useLSP bool, evidence *resolver.Resolver, observe func(time.Time, time.Time)) *resolver.ResolveStats {
	return mi.runMasterResolveFilesForRepoObserved("", files, useLSP, evidence, observe)
}

func (mi *MultiIndexer) runMasterResolveFilesForRepoObserved(repoPrefix string, files []string, useLSP bool, evidence *resolver.Resolver, observe func(time.Time, time.Time)) *resolver.ResolveStats {
	return mi.runMasterResolveFilesForRepoObservedWithTimeout(repoPrefix, files, useLSP, evidence, observe, 0)
}

func (mi *MultiIndexer) runMasterResolveFilesForRepoObservedWithTimeout(repoPrefix string, files []string, useLSP bool, evidence *resolver.Resolver, observe func(time.Time, time.Time), maxWait time.Duration) *resolver.ResolveStats {
	if len(files) == 0 {
		return nil
	}
	master := mi.newMasterResolver(useLSP)
	if master == nil {
		return nil
	}
	if repoPrefix != "" {
		master.SetRetryBridgeRepoPrefix(repoPrefix)
	}
	master.InheritIncrementalEvidence(evidence)
	return mi.runMasterFilePass(master, files, useLSP, maxWait, func() *resolver.ResolveStats {
		return master.ResolveFilesAndIncomingObservedWithTimeout(files, observe, maxWait)
	})
}

// runMasterResolveFilesBounded reports a refused incoming leg instead of
// resolving it in pages, for the start, which then runs the whole-graph pass.
func (mi *MultiIndexer) runMasterResolveFilesBounded(files []string, useLSP bool) *resolver.ResolveStats {
	master := mi.newMasterResolver(useLSP)
	if len(files) == 0 || master == nil {
		return nil
	}
	return mi.runMasterFilePass(master, files, useLSP, 0, func() *resolver.ResolveStats {
		return master.ResolveFilesAndIncomingBounded(files)
	})
}

func (mi *MultiIndexer) runMasterFilePass(master *resolver.Resolver, files []string, useLSP bool, maxWait time.Duration, resolve func() *resolver.ResolveStats) *resolver.ResolveStats {
	mt := time.Now()
	stats := resolve()
	mi.logger.Info("DEFERRED-TIMING master.ResolveFilesAndIncoming",
		zap.Duration("elapsed", time.Since(mt)),
		zap.Bool("lsp_enabled", useLSP && mi.resolverLSPHelper != nil),
		zap.Int("files", len(files)),
		zap.Int("pending_scanned", stats.PendingBefore),
		zap.Int("pending_admitted", stats.PendingAfter))
	if maxWait > 0 && stats != nil && stats.WriteRefused {
		return stats
	}
	mi.reconcileRetargetedTestCalls(master.TakeRetargetedTestCallFiles())
	return stats
}

// reconcileRetargetedTestCalls re-runs the scoped test projection over the
// caller files of test-classified calls a resolution pass just bound. The
// receipt-exact catch-up lanes run with no global test-edges pass behind
// them, so a call that binds later than its caller's projection would
// otherwise never gain its EdgeTests. No-op on an empty frontier.
func (mi *MultiIndexer) reconcileRetargetedTestCalls(files []string) {
	_ = mi.reconcileRetargetedTestCallsContext(context.Background(), files)
}

func (mi *MultiIndexer) reconcileRetargetedTestCallsContext(ctx context.Context, files []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	_, emitted, err := markTestSymbolsAndEmitEdgesForFilesContext(ctx, mi.graph, files)
	mi.logger.Info("DEFERRED-TIMING test-edges reconcile for retargeted callers",
		zap.Int("files", len(files)),
		zap.Int("edges", emitted),
		zap.Error(err))
	return err
}

func (mi *MultiIndexer) runMasterResolveNamesForRepo(repoPrefix string, names []string) *resolver.ResolveStats {
	if len(names) == 0 {
		return nil
	}
	if repoPrefix == "" {
		return mi.runMasterResolveNames(names)
	}
	master := mi.newMasterResolver(false)
	if master == nil {
		return nil
	}
	master.SetRetryBridgeRepoPrefix(repoPrefix)
	mt := time.Now()
	stats := master.ResolveIncomingForNames(names, []string{repoPrefix})
	mi.reconcileRetargetedTestCalls(master.TakeRetargetedTestCallFiles())
	mi.logger.Info("DEFERRED-TIMING master.ResolveIncomingForNames",
		zap.Duration("elapsed", time.Since(mt)),
		zap.String("repo", repoPrefix),
		zap.Int("names", len(names)),
		zap.Int("resolved", stats.Resolved))
	return stats
}

// runMasterResolveNames rebinds pending references parked under the given
// symbol names' unresolved stubs, across every tracked repo prefix plus the
// bare single-repo form. Companion to runMasterResolveFiles for the
// receipt-exact path: an evicted definition's pending references are reachable
// by name only, never by file frontier.
func (mi *MultiIndexer) runMasterResolveNames(names []string) *resolver.ResolveStats {
	if len(names) == 0 {
		return nil
	}
	master := mi.newMasterResolver(false)
	if master == nil {
		return nil
	}
	// Snapshot the prefixes under the registry lock and release it before
	// resolver work: the deferred receipt tail runs concurrently with
	// UntrackRepo, and an unlocked iteration of mi.indexers races its
	// registry write (concurrent map iteration and mutation can crash the
	// daemon, not just trip the detector).
	mi.mu.RLock()
	prefixes := make([]string, 0, len(mi.indexers))
	for prefix := range mi.indexers {
		if prefix != "" {
			prefixes = append(prefixes, prefix)
		}
	}
	mi.mu.RUnlock()
	sort.Strings(prefixes)
	mt := time.Now()
	stats := master.ResolveIncomingForNames(names, prefixes)
	mi.reconcileRetargetedTestCalls(master.TakeRetargetedTestCallFiles())
	mi.logger.Info("DEFERRED-TIMING master.ResolveIncomingForNames",
		zap.Duration("elapsed", time.Since(mt)),
		zap.Int("names", len(names)),
		zap.Int("resolved", stats.Resolved))
	return stats
}

// RunPreEnrichResolve runs the resolution stage that makes references queryable
// ahead of the slow semantic-enrichment pass. It materialises go.mod dep
// contract nodes (so the resolver's import bridge can re-target Go imports of
// declared modules), runs the same-repo master resolver to lift every
// parse-time placeholder edge to its canonical target, then runs the cross-repo
// resolver so references that span repo boundaries resolve too. Contract-bridge
// reconciliation is intentionally left to RunGlobalResolve, which runs after the
// contract pass has committed its nodes.
//
// The daemon warmup calls this between the parallel parse and the enrichment
// phase. scope, when non-empty, restricts the same-repo master resolve to the
// changed repos (see runMasterResolve / resolver.SetScope). The daemon warmup
// passes the set of repos that re-indexed so a warm restart of one repo out of
// many skips a whole-graph same-repo resolve; a nil / empty scope keeps the
// whole-graph behaviour. The cross-repo resolve below stays whole-graph
// regardless — it is the only pass that binds an unchanged repo's inbound
// reference into a symbol a changed repo just added.
//
// onComputeDone (may be nil) carves a readiness boundary out of the stage: it
// fires inside the master resolver, right after the parallel compute loop
// commits and before the serial refinement tail — the earliest point at which
// same-repo references are queryable; the daemon marks itself ready there
// instead of waiting out tail + cross-repo (minutes on a large workspace,
// with only confidence refinement and cross-repo binding left). Enrichment
// applies get no earlier admission point: they stay parked for the WHOLE
// stage, cross-repo included, because an apply holds the shared ResolveMutex
// in multi-minute stretches and admitting applies between the master and
// cross-repo passes starved cross-repo to a standstill (measured: 1,049s for
// a pass that runs in ~38s uncontended on the same workspace).
func (mi *MultiIndexer) RunPreEnrichResolve(ctx context.Context, scope map[string]struct{}, onComputeDone func()) error {
	return mi.runPreEnrichResolve(ctx, scope, onComputeDone, goModCoordinated)
}

// goModAdmission says what the caller of the deferred go.mod drain already
// holds, and so what each repository's drain step must still acquire.
type goModAdmission int

const (
	// goModCoordinated: nothing. Each step takes batch admission and its
	// repository lane through the mutation coordinator.
	goModCoordinated goModAdmission = iota
	// goModLanesHeld: the lanes of every registered repository (the
	// multi-repository cold index), as in withDeferredRepositoryMutation.
	goModLanesHeld
	// goModGateHeld: the batch gate's write side, outside a topology batch
	// (the startup resolve retry). Each step takes its repository lane only;
	// taking batch admission would wait on the caller's own write side.
	goModGateHeld
)

func (mi *MultiIndexer) runPreEnrichResolve(ctx context.Context, scope map[string]struct{}, onComputeDone func(), admission goModAdmission) (err error) {
	pending := mi.warmResolutionPasses(scope)
	defer func() {
		if err != nil {
			abandonWarmResolutions(pending)
		}
	}()
	// Snapshot who owes the resolve before it starts: a repository that
	// publishes an owed resolve while this one runs was not covered by it.
	owing := mi.deferredPassOwners(scope, graph.DeferredPassResolve)
	mi.runDeferredGoModAll(admission)
	if err := mi.runMasterResolveHookedContext(ctx, scope, true, onComputeDone); err != nil {
		return err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	// Stamp legacy nodes after master resolution so synthetic nodes created by
	// attribution participate in the cross-workspace boundary check below.
	mi.BackfillWorkspaceSlugs()
	// Cross-repo references resolve here so a multi-repo workspace is fully
	// resolved, not just within each repo. Whole-graph so inbound references
	// from unchanged repos into the changed repos bind too.
	if err := mi.runCrossRepoResolveContext(ctx, false); err != nil {
		return err
	}
	if err := finishWarmResolutions(pending); err != nil {
		return err
	}
	// The resolve a batch index deferred has now run for every repository
	// in scope (all of them for a whole-graph scope). The exact-frontier
	// form below resolves only changed files and clears nothing.
	mi.clearDeferredPassFor(owing, graph.DeferredPassResolve)
	mi.CompleteStartupLinks()
	return nil
}

// RunPreEnrichResolveFiles preserves an exact warm-reconcile frontier through
// same-repository and cross-repository resolution. A restart that reparsed one
// file must not promote that delta to every unresolved edge in its repository.
//
// The one exception is a frontier whose incoming references are too many to
// admit: the exact pass would drop them, leaving every caller into the changed
// files unresolved. That frontier runs the whole-graph pass instead, chosen by
// a preflight before the exact pass reads anything, or after it when the pass
// itself reports the refusal.
func (mi *MultiIndexer) RunPreEnrichResolveFiles(ctx context.Context, files []string, onComputeDone func()) (err error) {
	pending := mi.warmResolutionPasses(nil)
	defer func() {
		if err != nil {
			abandonWarmResolutions(pending)
		}
	}()
	for _, work := range pending {
		if work.frontier == nil {
			return mi.RunPreEnrichResolve(ctx, nil, onComputeDone)
		}
		files = appendUniqueSorted(files, work.frontier...)
	}
	mi.runDeferredGoModAll(goModCoordinated)
	if err := context.Cause(ctx); err != nil {
		return err
	}
	incomingRefused := false
	if len(files) > 0 {
		admission, err := resolver.PreflightIncomingFiles(ctx, mi.graph, files, mi.logger)
		if err != nil && !admission.Refused {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		incomingRefused = admission.Refused
		if !incomingRefused {
			record := func(stats *resolver.ResolveStats) error {
				if stats == nil {
					return nil
				}
				incomingRefused = stats.IncomingAdmissionRefused
				// Kept if a later step fails: the pass that repeats this one
				// finds these calls bound already.
				if mi.startReboundFiles == nil {
					mi.startReboundFiles = make(map[string]struct{}, len(stats.ReboundFiles))
				}
				maps.Copy(mi.startReboundFiles, stats.ReboundFiles)
				if len(stats.DroppedFiles) != 0 || stats.WriteRefused {
					return fmt.Errorf("%w: warm binding write did not apply; %d caller edges need retry", resolver.ErrReindexWriteRefused, len(stats.DroppedFiles))
				}
				return nil
			}
			if err := record(mi.runMasterResolveFilesBounded(files, true)); err != nil {
				return err
			}
			for idx, work := range pending {
				if incomingRefused {
					break
				}
				if err := record(mi.runMasterResolveNamesForRepo(idx.repoPrefix, work.vanished)); err != nil {
					return err
				}
			}
		}
		if incomingRefused {
			mi.logger.Info("startup resolve: incoming references of the changed files exceed the exact-pass bound; running the whole-graph pass",
				zap.Int("files", len(files)))
			// The whole-graph pass fires compute-ready at its own boundary;
			// the call below must not fire it a second time.
			if onComputeDone != nil {
				onComputeDone = sync.OnceFunc(onComputeDone)
			}
			if err := mi.runMasterResolveHookedContext(ctx, nil, true, onComputeDone); err != nil {
				return err
			}
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if onComputeDone != nil {
		onComputeDone()
	}
	// A legacy workspace stamp may change the eligibility of unresolved edges
	// anywhere in the graph, not only in this exact file frontier. Project-only
	// fills and WorkspaceID=RepoPrefix fills preserve the resolver's existing
	// fallback semantics, so only an effective workspace-boundary change needs
	// to escalate this exact frontier to a graph-wide pass.
	_, _, resolutionAffected := mi.backfillWorkspaceSlugsWithImpact()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	fullCross := incomingRefused || resolutionAffected > 0
	if !fullCross {
		stats, admission := mi.runCrossRepoResolveFilesBounded(files)
		if stats != nil && stats.WriteRefused {
			return resolver.ErrReindexWriteRefused
		}
		fullCross = admission.Refused
	}
	if fullCross {
		if err := mi.runCrossRepoResolveContext(ctx, false); err != nil {
			return err
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	// Answers about calls and references do not wait for the rest.
	mi.CompleteStartupLinks()
	if !incomingRefused {
		// The whole-graph pass does this itself (runMasterResolveHookedContext).
		if err := mi.materializeStartDataflow(ctx, files); err != nil {
			return err
		}
		// Only the exact master skipped the saved queue. A failed precision
		// upgrade must not cause a retry of the completed startup resolve.
		if err := mi.ResumeStartupLSP(ctx); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			mi.logger.Warn("startup resolve: resuming deferred LSP lookups failed", zap.Error(err))
		}
	}
	mi.startReboundFiles = nil
	return finishWarmResolutions(pending)
}

// materializeStartDataflow links arguments to parameters and results to the
// called functions after a start resolved only files. Parsing a file again
// leaves both at the function, in the file itself and in the callers of a
// function whose parameters changed. So do the files whose waiting calls the
// resolve bound. After a refused write the step runs once more by itself, as the
// whole-graph pass does.
func (mi *MultiIndexer) materializeStartDataflow(ctx context.Context, files []string) error {
	started := time.Now()
	recorded := appendUniqueSorted(files, slices.Collect(maps.Keys(mi.startReboundFiles))...)
	if len(recorded) == 0 {
		return nil
	}
	link := func() (complete bool, err error) {
		refusedBefore := refusedRebinds(mi.graph)
		if err := materializeDataflowParamsForFilesInGraph(ctx, mi.graph, recorded); err != nil {
			return false, err
		}
		if err := materializeArgumentsIntoFilesInGraph(ctx, mi.graph, files); err != nil {
			return false, err
		}
		return refusedRebinds(mi.graph) == refusedBefore, nil
	}
	complete, err := link()
	if err == nil && !complete {
		mi.logger.Warn("startup resolve: the store refused a write; linking the arguments again")
		complete, err = link()
	}
	if err != nil {
		return err
	}
	if !complete {
		return fmt.Errorf("link arguments to parameters: %w", resolver.ErrReindexWriteRefused)
	}
	mi.logger.Info("startup resolve: arguments linked to parameters",
		zap.Int("files", len(recorded)), zap.Duration("elapsed", time.Since(started)))
	return nil
}

// afterDeferredGoModSnapshot and beforeDeferredGoModWrite are test
// observation points: between the drain's registry snapshot and its first
// repository, and inside one repository's admitted step before it writes.
// Production leaves both nil.
var (
	afterDeferredGoModSnapshot func()
	beforeDeferredGoModWrite   func(prefix string)
)

func (mi *MultiIndexer) runDeferredGoModAll(admission goModAdmission) {
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)
	started := time.Now()

	mi.mu.RLock()
	indexers := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		indexers = append(indexers, idx)
	}
	mi.mu.RUnlock()
	sort.Slice(indexers, func(i, j int) bool {
		return indexers[i].repoPrefix < indexers[j].repoPrefix
	})
	if hook := afterDeferredGoModSnapshot; hook != nil {
		hook()
	}

	pending := 0
	for _, idx := range indexers {
		repoStart := time.Now()
		wasPending := false
		// The snapshot can name a repository untracked since: its lane is then
		// closed or reserved, and its dependency nodes must not come back.
		if err := mi.runDeferredGoModAdmitted(idx, admission, &wasPending); err != nil {
			if mi.logger != nil {
				mi.logger.Info("deferred go.mod drain skipped repository",
					zap.String("repo_prefix", idx.repoPrefix), zap.Error(err))
			}
			continue
		}
		elapsed := time.Since(repoStart)
		if wasPending {
			pending++
		}
		if wasPending && elapsed > 250*time.Millisecond && mi.logger != nil {
			mi.logger.Info("DEFERRED-TIMING deferred go.mod repo",
				zap.String("repo_prefix", idx.repoPrefix),
				zap.Duration("elapsed", elapsed))
		}
	}

	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)
	if mi.logger != nil {
		mi.logger.Info("DEFERRED-TIMING deferred go.mod drain",
			zap.Duration("elapsed", time.Since(started)),
			zap.Int("repos", len(indexers)),
			zap.Int("pending_repos", pending),
			zap.Uint64("heap_alloc_before", memBefore.HeapAlloc),
			zap.Uint64("heap_alloc_after", memAfter.HeapAlloc),
			zap.Uint64("heap_inuse_before", memBefore.HeapInuse),
			zap.Uint64("heap_inuse_after", memAfter.HeapInuse),
			zap.Uint64("heap_released_before", memBefore.HeapReleased),
			zap.Uint64("heap_released_after", memAfter.HeapReleased),
			zap.Uint32("gc_before", memBefore.NumGC),
			zap.Uint32("gc_after", memAfter.NumGC))
	}
}

// runDeferredGoModAdmitted drains one repository's go.mod contracts on its
// stable lane, so an untrack either drains it first or refuses it. Inside a
// topology batch (warmup, whose drain holds no lane) it runs as a batch member:
// lane only, since the batch already holds the gate, plus the batch writers'
// shared side, so a teardown joined to the batch never interleaves with it. A
// caller holding the gate outside a batch gets the lane only as well.
func (mi *MultiIndexer) runDeferredGoModAdmitted(idx *Indexer, admission goModAdmission, wasPending *bool) error {
	drain := func() {
		if hook := beforeDeferredGoModWrite; hook != nil {
			hook(idx.repoPrefix)
		}
		*wasPending = idx.pendingContractReg != nil && !idx.deferredGoModDone
		idx.runDeferredGoMod()
	}
	lanesHeld := admission == goModLanesHeld
	if batch := mi.topologyBatch.Load(); !lanesHeld && batch != nil && batch.active.Load() {
		ctx := context.Background()
		return idx.repositoryMutations().runExclusiveLaneOnlyFor(ctx, OutputEntryDeferredPasses, func() error {
			batch.writers.RLock()
			defer batch.writers.RUnlock()
			return idx.withOutputGeneration(ctx, OutputEntryDeferredPasses, func() error {
				drain()
				return nil
			})
		})
	}
	if admission == goModGateHeld {
		ctx := context.Background()
		return idx.repositoryMutations().runExclusiveLaneOnlyFor(ctx, OutputEntryDeferredPasses, func() error {
			return idx.withOutputGeneration(ctx, OutputEntryDeferredPasses, func() error {
				drain()
				return nil
			})
		})
	}
	return mi.withDeferredRepositoryMutation(idx, lanesHeld, drain)
}

// RunDeferredGoModAll materializes deferred dependency contract nodes for all
// repositories. Each per-repository drain is idempotent, so warmup can run it
// while a coordinated bulk load is still open and the normal pre-enrichment
// path remains a safe fallback for every other caller.
func (mi *MultiIndexer) RunDeferredGoModAll() {
	mi.runDeferredGoModAll(goModCoordinated)
}

// runDeferredEnrichPool drains per-repo semantic enrichment through a
// bounded worker pool with no inter-repo barriers. The old fixed batches
// made every batch wait for its slowest member and gave each heavy-Go repo
// an exclusive batch, which serialized that repo's ENTIRE provider chain —
// a whale's LSP sweep rode the critical path behind its own type-check.
// Exclusivity for the genuinely heavyweight resource is enforced where the
// resource lives: the go/types provider admits at most one large full-repo
// compiler program while allowing a small repo or file-bounded load to use a
// spare total-capacity lane (GORTEX_GOTYPES_CONCURRENCY controls that cap).
// The provider runs under the manager's outer window, so a queued heavy repo
// waits on admission without burning a per-repo deadline.
// Everything else — LSP sweeps, tree-sitter type providers, the other
// languages of the same repo — flows through the pool lanes.
func (mi *MultiIndexer) runDeferredEnrichPool(indexers []*Indexer) {
	_ = mi.runDeferredEnrichPoolErr(context.Background(), indexers)
}

// runDeferredEnrichPoolErr is runDeferredEnrichPool returning every repo's
// failed or partial required pass, joined.
func (mi *MultiIndexer) runDeferredEnrichPoolErr(ctx context.Context, indexers []*Indexer) error {
	if len(indexers) == 0 {
		return nil
	}
	// Per-repo language sets computed once from a single graph-stats scan,
	// shared by the spec-grouped ordering and the pool-raise sizing so the
	// Manager's per-repo enrichment scan is not duplicated here.
	langSets, goNodeCounts := mi.batchLanguageSets(indexers)
	// Deterministic, spec-grouped order: repos needing the same language
	// servers run contiguously so the router's capped provider pool cycles
	// through far fewer distinct (spec, workspace) keys — a warmed server
	// stays alive across the runs that need it instead of being evicted and
	// respawned per repo.
	indexers = orderIndexersBySpecGroup(indexers, langSets)

	conc := enrichConcurrency(len(indexers))

	// Temporarily raise the router's live-provider cap for the pool so the
	// concurrent passes don't evict each other's warmed servers, restoring
	// it (and logging the churn observed) when the pool drains.
	restore := mi.scopeRouterPoolForBatch(langSets, conc)
	defer restore()

	queue := deferredEnrichQueue(indexers, langSets, goNodeCounts)

	// Heartbeat: the pool runs for many minutes and individual passes log
	// only at their own start/complete, so a watcher cannot tell which repos
	// the lanes are on or how deep the queue still is during a quiet stretch.
	// A 30s pulse makes every silent window attributable at a glance.
	type laneWork struct {
		repo  string
		since time.Time
	}
	var laneMu sync.Mutex
	lanes := make(map[int]laneWork, conc)
	var completed atomic.Int32
	heartbeatDone := make(chan struct{})
	defer close(heartbeatDone)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-ticker.C:
				laneMu.Lock()
				active := make([]string, 0, len(lanes))
				for _, work := range lanes {
					active = append(active, fmt.Sprintf("%s(%s)", work.repo, time.Since(work.since).Round(time.Second)))
				}
				laneMu.Unlock()
				sort.Strings(active)
				mi.logger.Info("deferred enrichment pool heartbeat",
					zap.Strings("active", active),
					zap.Int32("repos_done", completed.Load()),
					zap.Int("repos_total", len(queue)))
			}
		}
	}()
	var failures []error
	runOne := func(lane int, idx *Indexer) {
		// A repository reached after the warmup was cancelled does not
		// start: its pass is reported as stopped, and its pending marker
		// stays set for the next warmup.
		if ctx != nil && ctx.Err() != nil {
			laneMu.Lock()
			failures = append(failures, fmt.Errorf("%s: deferred enrichment not started: %w", idx.repoPrefix, ctx.Err()))
			laneMu.Unlock()
			completed.Add(1)
			return
		}
		laneMu.Lock()
		lanes[lane] = laneWork{repo: idx.repoPrefix, since: time.Now()}
		laneMu.Unlock()
		// The pool runs only for the daemon warmup's deferred passes, so a
		// file frontier takes the startup form (exports prepared first).
		err := idx.runDeferredEnrichErr(ctx, true)
		laneMu.Lock()
		delete(lanes, lane)
		if err != nil {
			failures = append(failures, err)
		}
		laneMu.Unlock()
		completed.Add(1)
	}

	if conc <= 1 {
		for _, idx := range queue {
			runOne(0, idx)
		}
		return errors.Join(failures...)
	}

	jobs := make(chan *Indexer)
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(lane int) {
			defer wg.Done()
			for idx := range jobs {
				runOne(lane, idx)
			}
		}(w)
	}
	for _, idx := range queue {
		jobs <- idx
	}
	close(jobs)
	wg.Wait()
	return errors.Join(failures...)
}

// goHeavyEnrichNodeThreshold splits Go repositories into two scheduling
// classes. At or above it, the repo's go/packages program is a heavyweight,
// minutes-scale run serialized by the go/types provider's heavy gate — such
// repos are queued first so the gate chain forms the pool's backbone. Below
// it the type-check is seconds-scale (a grammar repo's Go bindings, a tool
// repo's helper package) and the repo schedules like any other.
const goHeavyEnrichNodeThreshold = 8192

// deferredEnrichQueue orders the pool's work: heavy-Go repositories first, so
// the serialized go/packages chain — the schedule's backbone — starts on the
// first lane immediately and light repos fill the remaining lanes around it.
// Within each class the spec-grouped order is preserved for warm-server
// reuse. Pure so the schedule shape is directly testable.
func deferredEnrichQueue(indexers []*Indexer, langSets map[*Indexer][]string, goNodeCounts map[*Indexer]int) []*Indexer {
	heavy := make([]*Indexer, 0, len(indexers))
	light := make([]*Indexer, 0, len(indexers))
	for _, idx := range indexers {
		hasGo := false
		for _, language := range langSets[idx] {
			if language == "go" {
				hasGo = true
				break
			}
		}
		if hasGo && goNodeCounts[idx] >= goHeavyEnrichNodeThreshold {
			heavy = append(heavy, idx)
			continue
		}
		light = append(light, idx)
	}
	return append(heavy, light...)
}

// maxBatchProviders caps the temporary live-provider pool raise during
// batch enrichment. Even a batch touching many distinct language servers
// at high concurrency is held to this ceiling so warmup cannot spawn an
// unbounded number of LSP subprocesses at once.
const maxBatchProviders = 12

// batchLanguageSets returns each indexer's sorted set of present languages
// from one node-only repository projection. SQLite never joins or counts edges
// here; the sets drive both spec-grouped ordering and batch pool-raise sizing.
func (mi *MultiIndexer) batchLanguageSets(indexers []*Indexer) (map[*Indexer][]string, map[*Indexer]int) {
	out := make(map[*Indexer][]string, len(indexers))
	goNodes := make(map[*Indexer]int, len(indexers))
	prefixes := make([]string, 0, len(indexers))
	for _, idx := range indexers {
		prefixes = append(prefixes, idx.repoPrefix)
	}
	var counts map[string]map[string]int
	if mi.graph != nil {
		counts = graph.ReadRepoLanguageCounts(mi.graph, prefixes)
	}
	for _, idx := range indexers {
		langs := make([]string, 0, len(counts[idx.repoPrefix]))
		for language := range counts[idx.repoPrefix] {
			langs = append(langs, language)
		}
		sort.Strings(langs)
		out[idx] = langs
		goNodes[idx] = counts[idx.repoPrefix]["go"]
	}
	return out, goNodes
}

// orderIndexersBySpecGroup returns a stable, deterministic ordering of
// indexers grouped by their language set (so repos needing the same LSP
// servers run contiguously), breaking ties by repo prefix. It does not
// mutate the input slice.
func orderIndexersBySpecGroup(indexers []*Indexer, langSets map[*Indexer][]string) []*Indexer {
	out := make([]*Indexer, len(indexers))
	copy(out, indexers)
	sort.SliceStable(out, func(i, j int) bool {
		ki := strings.Join(langSets[out[i]], ",")
		kj := strings.Join(langSets[out[j]], ",")
		if ki != kj {
			return ki < kj
		}
		return out[i].repoPrefix < out[j].repoPrefix
	})
	return out
}

// distinctBatchSpecs counts the enabled, available LSP specs whose
// languages intersect any language present in the batch — i.e. how many
// distinct language servers the batch will actually drive.
func distinctBatchSpecs(langSets map[*Indexer][]string, router semantic.LSPRouter) int {
	langs := make(map[string]bool)
	for _, ls := range langSets {
		for _, l := range ls {
			langs[l] = true
		}
	}
	if len(langs) == 0 {
		return 0
	}
	seen := make(map[string]bool)
	for _, name := range router.EnabledSpecNames() {
		if !router.SpecAvailable(name) {
			continue
		}
		for _, l := range router.SpecLanguages(name) {
			if langs[l] {
				seen[name] = true
				break
			}
		}
	}
	return len(seen)
}

// scopeRouterPoolForBatch raises the LSP router's live-provider cap to
// enrichConcurrency × distinct-provider-specs (ceiling maxBatchProviders)
// for the duration of a batch enrichment pass, so the concurrent passes
// don't evict each other's warmed servers. It returns a restore closure
// that puts the cap back and logs the eviction churn observed during the
// batch. Safe no-op when no router is installed.
func (mi *MultiIndexer) scopeRouterPoolForBatch(langSets map[*Indexer][]string, conc int) func() {
	if mi.semanticMgr == nil {
		return func() {}
	}
	router := mi.semanticMgr.LSPRouter()
	if router == nil {
		return func() {}
	}
	before := router.EvictionCount()
	old := router.MaxAlive()
	raised := false
	if specs := distinctBatchSpecs(langSets, router); specs > 0 {
		needed := conc * specs
		if needed > maxBatchProviders {
			needed = maxBatchProviders
		}
		if needed > old {
			router.SetMaxAlive(needed)
			raised = true
			mi.logger.Info("LSP router pool temporarily raised for batch enrichment",
				zap.Int("from", old),
				zap.Int("to", needed),
				zap.Int("distinct_specs", specs),
				zap.Int("concurrency", conc),
			)
		}
	}
	return func() {
		if raised {
			router.SetMaxAlive(old)
		}
		mi.logger.Info("batch enrichment LSP provider churn",
			zap.Uint64("evictions", router.EvictionCount()-before),
			zap.Bool("pool_raised", raised),
		)
	}
}

// enrichConcurrency caps how many repos enrich at once during batch warmup.
// Half the CPUs, clamped to [1,4] and to the repo count — a few concurrent
// LSP servers background-index in parallel without a memory blow-up.
func enrichConcurrency(repos int) int {
	c := runtime.NumCPU() / 2
	if c > 4 {
		c = 4
	}
	if c < 1 {
		c = 1
	}
	if c > repos {
		c = repos
	}
	return c
}

// EndBatch turns off deferred-global-passes mode and runs the graph-
// wide derivation passes (InferImplements, InferOverrides,
// markTestSymbolsAndEmitEdges) once against the shared graph. Restores
// the per-Indexer flag too so a subsequent one-off TrackRepoCtx call
// runs the passes inline as expected.
// ArmBatchScope records the prefixes of the repos that re-indexed in the
// batch about to be ended, so the next shared global-pass run executes the
// per-repo clone-detection + clone-index Rebuild passes only for those
// repos instead of for every tracked repo. An empty set, or scoped global
// passes being disabled, leaves the scope nil (run all). Only the daemon
// warmup arms it; every other EndBatch caller keeps the whole-workspace
// behaviour.
func (mi *MultiIndexer) ArmBatchScope(changedPrefixes map[string]struct{}) {
	if mi == nil || len(changedPrefixes) == 0 || !mi.scopedGlobalPassesEnabled() {
		return
	}
	mi.mu.Lock()
	defer mi.mu.Unlock()
	if !mi.deferGlobalPasses {
		return
	}
	if mi.batchChangedPrefixes == nil {
		mi.batchChangedPrefixes = make(map[string]struct{}, len(changedPrefixes))
	}
	for prefix := range changedPrefixes {
		mi.batchChangedPrefixes[prefix] = struct{}{}
	}
}

// ArmBatchCensusEligible records the daemon's attestation that the active
// batch scope covers EVERY tracked repository (a cold index or a full warm
// reconciliation). EndBatch detaches this attestation together with the scope;
// a public global-pass call cannot consume either half of the armed state.
func (mi *MultiIndexer) ArmBatchCensusEligible() {
	if mi == nil {
		return
	}
	mi.mu.Lock()
	defer mi.mu.Unlock()
	if mi.deferGlobalPasses {
		mi.batchCensusEligible = true
	}
}

type batchGlobalPassState struct {
	scope          map[string]struct{}
	censusEligible bool
}

// detachBatchGlobalPassStateLocked transfers the one-shot scope and census as
// one unit. The caller holds mi.mu and owns the batch-transition write gate.
func (mi *MultiIndexer) detachBatchGlobalPassStateLocked() batchGlobalPassState {
	state := batchGlobalPassState{
		scope:          mi.batchChangedPrefixes,
		censusEligible: mi.batchCensusEligible,
	}
	mi.batchChangedPrefixes = nil
	mi.batchCensusEligible = false
	return state
}

// scopedGlobalPassesEnabled reports whether per-repo global passes may be
// scoped to the changed-repo set. GORTEX_INDEX_SCOPED_GLOBAL_PASSES
// overrides the config key; default ON, mirroring Indexer.scopedGlobalPassesEnabled.
func (mi *MultiIndexer) scopedGlobalPassesEnabled() bool {
	if v := os.Getenv("GORTEX_INDEX_SCOPED_GLOBAL_PASSES"); v != "" {
		return v == "1" || strings.EqualFold(v, "true")
	}
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	for _, idx := range mi.indexers {
		return idx.config.ScopedGlobalPassesEnabledOrDefault()
	}
	return true
}

func (mi *MultiIndexer) EndBatch() {
	_ = mi.EndBatchContext(context.Background())
}

// EndBatchContext releases batch mode and gives its derived work the owning
// producer's cancellation. ResetBatch remains the no-derived-work exit.
func (mi *MultiIndexer) EndBatchContext(ctx context.Context) error {
	mi.batchMutationGate.Lock()
	defer mi.batchMutationGate.Unlock()

	mi.mu.Lock()
	mi.deferGlobalPasses = false
	mi.deferResolve = false
	state := mi.detachBatchGlobalPassStateLocked()
	mode := multiIndexerBatchMode{}
	for _, idx := range mi.indexers {
		applyMultiIndexerBatchMode(idx, mode)
	}
	mi.mu.Unlock()

	// Keep the transition write side through the complete global pass: a
	// watcher admitted before or during EndBatch runs wholly before or after it.
	if err := ctx.Err(); err != nil {
		return err
	}
	return mi.repeatRefusedDerivation(ctx, func(g graph.Store) {
		mi.runGlobalGraphPasses(ctx, g, state.scope, state.censusEligible)
	})
}

// ResetBatch clears deferred-batch mode WITHOUT running the graph-wide
// derivation passes. It is the warm-restart fast-path counterpart to
// EndBatch: when the warmup reconcile loop observed zero changed files
// across every repo, the persistent backend already holds every resolved
// and derived edge from the prior run, so the shared global-pass pipeline (plus
// RunDeferredPassesAllResult / RunGlobalResolve, which the caller also skips) would
// only recompute what's already on disk — the work that turns a warm
// restart into a 30s–500s stall. The per-Indexer SetDeferGlobalPasses
// flag is still restored so a later watch-triggered TrackRepoCtx /
// incremental reconciliation runs its passes inline as normal.
func (mi *MultiIndexer) ResetBatch() {
	mi.batchMutationGate.Lock()
	defer mi.batchMutationGate.Unlock()

	mi.mu.Lock()
	defer mi.mu.Unlock()
	mi.deferGlobalPasses = false
	mi.deferResolve = false
	mi.batchChangedPrefixes = nil
	mi.batchCensusEligible = false
	mode := multiIndexerBatchMode{}
	for _, idx := range mi.indexers {
		applyMultiIndexerBatchMode(idx, mode)
	}
}

// runGlobalGraphPasses owns the reachability topology writer for callers that
// already hold the appropriate batch transition gate. Incremental pipelines
// that already own topology call runGlobalGraphPassesTopologyHeld directly.
func (mi *MultiIndexer) runGlobalGraphPasses(
	ctx context.Context,
	g graph.Store,
	scope map[string]struct{},
	censusEligible bool,
) {
	finishTopologyMutation := reach.BeginTopologyMutation(mi.graph)
	defer finishTopologyMutation(true)
	mi.runGlobalGraphPassesOn(ctx, g, scope, censusEligible)
}

// fullCoverageGlobalPass reports whether the pass frontier covers the complete
// tracked graph. A nil scope is the historical whole-graph form; a detached
// census attestation makes an explicit all-repository scope equivalent while
// preserving that scope for passes with per-repository state (notably clones).
func fullCoverageGlobalPass(scope map[string]struct{}, censusEligible bool) bool {
	return scope == nil || censusEligible
}

// runGlobalGraphPassesTopologyHeld runs with caller-owned topology and
// scope/census state. It never reads or consumes armed batch fields; EndBatch
// is their sole consumer.
func (mi *MultiIndexer) runGlobalGraphPassesTopologyHeld(
	ctx context.Context,
	scope map[string]struct{},
	censusEligible bool,
) {
	mi.runGlobalGraphPassesOn(ctx, mi.graph, scope, censusEligible)
}

func (mi *MultiIndexer) runGlobalGraphPassesOn(
	ctx context.Context,
	g graph.Store,
	scope map[string]struct{},
	censusEligible bool,
) {
	mi.globalPassMu.Lock()
	defer mi.globalPassMu.Unlock()
	if g == nil {
		return
	}
	fullCoverage := fullCoverageGlobalPass(scope, censusEligible)
	reporter := progress.FromContext(ctx)
	r := resolver.New(g)
	// Unconditional per-sub-pass timing. These global passes run serially and
	// were previously logged only when a pass emitted edges, so a slow but
	// low-yield pass left no breadcrumb — the source of the multi-minute
	// "silent" span after resolve on a cold index.
	globalStart := time.Now()

	// Acquire the changed-repo scope once for the whole run and derive the two
	// shapes the passes below consume. A nil scope means whole-graph — the
	// fresh-index / one-off behaviour every pass keeps as its fallback — so an
	// unscoped run is byte-identical to before. A non-nil scope (armed by the
	// daemon warmup / hourly janitor via ArmBatchScope) narrows each pass to the
	// repos that re-indexed this batch: an unchanged repo's derived edges are
	// already on disk and were never dropped, so re-deriving them is skipped.
	//   - changedPrefixes: the changed-repo prefix set, for the edge-driven passes
	//     (capability, test edges, framework synthesis, external calls), each of
	//     which owns an edge iff its FROM node is in a changed repo.
	//   - scopedTypeIfaceIDs: the changed repos' type/interface node IDs, for the
	//     implements/overrides inference. The scoped inference keeps a pair when
	//     EITHER endpoint is in this set, so a cross-repo override whose child is
	//     in a changed repo and whose parent is in an unchanged one (or vice
	//     versa) is still re-derived; structural implements never crosses repos
	//     (its same-repo gate), so scoping both its sides here is complete.
	var changedPrefixes map[string]bool
	var scopedTypeIfaceIDs map[string]bool
	var scopedRepoPrefixes []string
	if scope != nil {
		changedPrefixes = make(map[string]bool, len(scope))
		scopedRepoPrefixes = make([]string, 0, len(scope))
		for prefix := range scope {
			changedPrefixes[prefix] = true
			if prefix != "" {
				scopedRepoPrefixes = append(scopedRepoPrefixes, prefix)
			}
		}
		sort.Strings(scopedRepoPrefixes)
		if !fullCoverage {
			scopedTypeIfaceIDs = make(map[string]bool)
			for _, id := range graph.ReadRepoNodeIDsByKinds(
				g,
				scopedRepoPrefixes,
				[]graph.NodeKind{graph.KindType, graph.KindInterface},
			) {
				scopedTypeIfaceIDs[id] = true
			}
		}
	}

	// Full-coverage batches retain their explicit repository scope for
	// per-repository state and framework census ownership, but graph scans use
	// nil so SQLite can select its whole-store partial indexes instead of
	// materialising an all-repository join table.
	scanPrefixes := changedPrefixes
	scanRepoPrefixes := scopedRepoPrefixes
	if fullCoverage {
		scanPrefixes = nil
		scanRepoPrefixes = nil
	}

	// Start breadcrumb per pass: completion-only logging left every slow pass
	// silent until it finished, which is exactly when a breadcrumb is useless.
	passStart := func(pass string) {
		mi.logger.Info("global pass starting",
			zap.String("pass", pass),
			zap.Bool("scoped", scope != nil),
			zap.Bool("full_coverage", fullCoverage))
	}

	// The global passes below are the first big read sweeps after the
	// resolve/enrich write storm (a cold pass rewrites 600k+ edge rows).
	// Reading through a multi-GB WAL pays a wal-index lookup per page — a
	// census that takes ~11s against a checkpointed store was measured at
	// ~533s in-run. Drain the log once at this boundary so every pass below
	// reads the main file.
	if cp, ok := g.(interface{ CheckpointWAL() error }); ok {
		cpStart := time.Now()
		err := cp.CheckpointWAL()
		mi.logger.Info("global passes: WAL checkpoint at read boundary",
			zap.Duration("elapsed", time.Since(cpStart)),
			zap.Error(err))
	}

	passStart("infer_implements")
	implStart := time.Now()
	implAdded := 0
	switch {
	case fullCoverage:
		implAdded = r.InferImplements()
	case len(scopedTypeIfaceIDs) > 0:
		// Empty set => no type/interface changed in the batch => no inferred
		// implements edge could have been dropped, so the pass is skipped.
		implAdded = r.InferImplementsScoped(scopedTypeIfaceIDs, scopedTypeIfaceIDs)
	}
	mi.logger.Info("global pass: infer implements",
		zap.Int("added", implAdded),
		zap.Bool("scoped", scope != nil),
		zap.Duration("elapsed", time.Since(implStart)))
	passStart("infer_overrides")
	overStart := time.Now()
	overAdded := 0
	switch {
	case fullCoverage:
		overAdded = r.InferOverrides()
	case len(scopedTypeIfaceIDs) > 0:
		overAdded = r.InferOverridesScoped(scopedTypeIfaceIDs)
	}
	mi.logger.Info("global pass: infer overrides",
		zap.Int("added", overAdded),
		zap.Bool("scoped", scope != nil),
		zap.Duration("elapsed", time.Since(overStart)))
	passStart("entrypoint_hierarchy")
	ctrlStart := time.Now()
	// Seeds from already-stamped entry points, so cost is O(seed
	// subtree) and language-gated — safe to run unscoped here like the
	// other global passes; the watcher path uses the Scoped variant.
	if ctrl := entrypoints.PropagateEntryPointsDownHierarchy(g); ctrl > 0 {
		mi.logger.Info("global pass: entry-point hierarchy",
			zap.Int("stamped", ctrl),
			zap.Duration("elapsed", time.Since(ctrlStart)))
	}
	passStart("capability_edges")
	capStart := time.Now()
	capRe, capEp, capFa := synthesizeCapabilityEdgesScoped(g, scanPrefixes)
	mi.logger.Info("global pass: capability edges",
		zap.Int("reads_env", capRe),
		zap.Int("executes_process", capEp),
		zap.Int("accesses_field", capFa),
		zap.Duration("elapsed", time.Since(capStart)))
	// Clone detection is PER-REPOSITORY: each tracked repo gets its own
	// finalise + detect over its own nodes (scoped by RepoPrefix), so no
	// cross-repo candidate pair is ever formed and each repo's boilerplate
	// CMS / threshold is computed from that repo's bodies alone. This
	// matches the per-repo incremental maintainer (cloneIndex.Rebuild /
	// UpdateFuncs) so the batch and incremental edge sets agree.
	reporter.Report("clone detection pass (global)", 0, 0)
	mi.mu.RLock()
	cloneIdx := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		cloneIdx = append(cloneIdx, idx)
	}
	mi.mu.RUnlock()
	// Scope to the repos that re-indexed this batch when the warmup armed a
	// batch scope. An unchanged repo's clone edges are already on disk and
	// its incremental clone index is reseeded lazily on its first later edit
	// (indexFile: if !built → Rebuild), so skipping its full-graph detect +
	// Rebuild here is sound and cuts an N-repo warm restart from N full-graph
	// clone walks to just the changed repos'. A nil scope runs every repo. The
	// scope is taken once at the top of RunGlobalGraphPasses and shared by every
	// pass; the clone passes reuse it here (takeBatchScope must not be called
	// twice — it clears the armed scope on the first read).
	inCloneScope := func(prefix string) bool {
		if scope == nil {
			return true
		}
		_, ok := scope[prefix]
		return ok
	}
	passStart("clone_detect")
	clonePassStart := time.Now()
	cloneDetectElapsed := time.Duration(0)
	cloneRebuildElapsed := time.Duration(0)
	clonesDetected := 0
	clonesRebuilt := 0
	for _, idx := range cloneIdx {
		if !inCloneScope(idx.repoPrefix) {
			continue
		}
		clonesDetected++
		// Per-repo threshold, NOT a max-over-repos value: the batch must use
		// the same cutoff the per-repo incremental maintainer uses
		// (UpdateFuncs/Rebuild → idx.cloneThreshold()), or the batch and
		// incremental edge sets diverge for any repo whose configured
		// threshold differs from the workspace maximum.
		detectStart := time.Now()
		cs, cloneBaseline := detectClonesAndEmitEdgesWithBaselineCtx(ctx, g, idx.repoPrefix, idx.cloneThreshold(), nil)
		cloneDetectElapsed += time.Since(detectStart)
		if cs.Items > 0 {
			mi.logger.Info("clone edges emitted (global)",
				zap.String("repo", idx.repoPrefix),
				zap.Int("items", cs.Items),
				zap.Int("clone_pairs", cs.Pairs),
				zap.Int("edges", cs.Edges),
				zap.Int("skipped_buckets", cs.SkippedBuckets),
				zap.Int("skipped_bucket_items", cs.SkippedBucketItems),
				zap.Int("diffused_pairs", cs.DiffusedPairs),
				zap.Int("diffused_edges", cs.DiffusedEdges),
			)
		}
		// Adopt each repo's baseline immediately so the loop never retains
		// every repository's raw-shingle corpus at once. Invalid or incomplete
		// baselines take the existing bounded Rebuild fallback.
		rebuildStart := time.Now()
		if idx.cloneIndex != nil {
			idx.cloneIndex.AdoptBaselineOrRebuild(g, idx.repoPrefix, cloneBaseline)
			clonesRebuilt++
		}
		cloneRebuildElapsed += time.Since(rebuildStart)
	}
	// Aggregate timing for the clone passes — the historical field names are
	// retained for dashboards even though successful seeds are now adoptions.
	mi.logger.Info("clone passes done (global)",
		zap.Bool("scoped", scope != nil),
		zap.Int("repos_total", len(cloneIdx)),
		zap.Int("detected", clonesDetected),
		zap.Int("rebuilt", clonesRebuilt),
		zap.Duration("detect_elapsed", cloneDetectElapsed),
		zap.Duration("rebuild_elapsed", cloneRebuildElapsed),
		zap.Duration("elapsed", time.Since(clonePassStart)),
	)
	// Framework dynamic-dispatch synthesis (gRPC stubs, Temporal
	// workflow→activity, in-process / native event channels, native
	// bridges). After InferImplements/InferOverrides (the
	// interface-satisfaction signals) and before DetectCrossRepoEdges so
	// a cross-repo synthesized call gets its parallel cross_repo_calls
	// edge.
	reporter.Report("framework dispatch synthesis (global)", 0, 0)
	passStart("framework_synthesis")
	// A full-coverage batch (cold index / full-workspace reconciliation)
	// carries the caller's detached census attestation: admission censuses read
	// the raw whole store while synthesizer execution keeps the scoped view.
	fwStart := time.Now()
	fwRep := resolver.RunFrameworkSynthesizersScopedWithCensusAndSelection(
		g,
		changedPrefixes,
		censusEligible,
		mi.frameworkSynthesizerSelection(changedPrefixes),
	)
	mi.logger.Info("global pass: framework dispatch synthesis",
		zap.Int("edges", fwRep.Total),
		zap.Any("per_synthesizer", fwRep.Per),
		zap.Int64("census_ms", fwRep.CensusMillis),
		zap.Int64("scope_ms", fwRep.ScopeMillis),
		zap.Any("full_read_cache", fwRep.FullReadCache),
		zap.Int64("gate_ms", fwRep.GateMillis),
		zap.Int64("claim_ms", fwRep.ClaimMillis),
		zap.Int64("demote_ms", fwRep.DemoteMillis),
		zap.Duration("elapsed", time.Since(fwStart)))
	// As on a single-repository index, project test calls after the
	// framework passes bind them and before external placeholders.
	passStart("test_edges")
	testStart := time.Now()
	marked, emitted := markTestSymbolsAndEmitEdgesScoped(g, scanPrefixes)
	mi.logger.Info("global pass: test edges",
		zap.Int("test_symbols", marked),
		zap.Int("edges", emitted),
		zap.Duration("elapsed", time.Since(testStart)))
	// This projection covers every test caller in scanPrefixes (nil =
	// whole graph), so the retarget frontiers the per-repo ResolveAll
	// calls parked for those repos are already served - discard them, or
	// the first later incremental save drains the entire test corpus into
	// a scoped re-projection under ResolveMutex.
	if scanPrefixes == nil {
		mi.discardRetargetedTestCallFiles(nil)
	}
	// External-call placeholder synthesis (opt-in). Runs after the
	// stub passes so only genuinely un-indexed external targets are
	// left to materialise into call-chain terminals.
	reporter.Report("external-call synthesis (global)", 0, 0)
	passStart("external_call_synthesis")
	extStart := time.Now()
	extEnabled := mi.externalCallSynthesisEnabled()
	extCalls := 0
	if fullCoverage {
		extCalls = resolver.SynthesizeExternalCalls(g, extEnabled)
	} else {
		extCalls = resolver.SynthesizeExternalCallsForRepos(g, extEnabled, scanPrefixes)
	}
	mi.logger.Info("global pass: external-call synthesis",
		zap.Int("edges", extCalls),
		zap.Bool("scoped", scope != nil),
		zap.Duration("elapsed", time.Since(extStart)))
	// Content->code why-links: mint EdgeMotivates from content documents
	// (pdf / office / text chunks tagged data_class=content) to the code
	// symbols their text names. Per-repository like clone detection: each
	// indexer scans only its own content chunks, narrowed to the changed
	// repos under an armed batch scope (an unchanged repo's links are
	// already on disk). Runs before DetectCrossRepoEdges so a cross-repo
	// motivates edge picks up its cross_repo_motivates parallel. Re-running
	// is safe: AddBatch dedupes on the edge key.
	reporter.Report("content-code linking (global)", 0, 0)
	passStart("content_code_linking")
	contentStart := time.Now()
	// One lazy name-index holder per workspace, scoped to that workspace's
	// repositories: each workspace's index is built at most once, and only
	// if some repository in it actually has content. A document must never
	// link to a same-named symbol in a foreign workspace.
	namesByWorkspace := make(map[string]*lazySymbolNameIndex)
	for _, idx := range cloneIdx {
		if !fullCoverage && !inCloneScope(idx.repoPrefix) {
			continue
		}
		ws := idx.WorkspaceID()
		if ws == "" {
			ws = idx.repoPrefix
		}
		names, ok := namesByWorkspace[ws]
		if !ok {
			repos := mi.ReposInWorkspace(ws)
			repos[idx.repoPrefix] = true // never empty: an empty set means all repositories
			names = &lazySymbolNameIndex{repoPrefixes: repos}
			namesByWorkspace[ws] = names
		}
		idx.linkContentToCodeIndexed(g, names)
	}
	mi.logger.Info("global pass: content->code linking",
		zap.Bool("scoped", scope != nil),
		zap.Duration("elapsed", time.Since(contentStart)))
	// Cross-repo edge layer. Runs after InferImplements / InferOverrides
	// so the implements / extends edges they materialise across repo
	// boundaries pick up their parallel cross_repo_* edges.
	reporter.Report("cross-repo edges (global)", 0, 0)
	passStart("cross_repo_edges")
	crStart := time.Now()
	crossRepoEdges := 0
	skipped := false
	if fullCoverage {
		crossRepoEdges, skipped = resolver.DetectCrossRepoEdgesWithSkip(g)
	} else {
		crossRepoEdges = resolver.DetectCrossRepoEdgesForRepos(g, scanRepoPrefixes)
	}
	fields := []zap.Field{zap.Int("edges", crossRepoEdges)}
	if skipped {
		fields = append(fields, zap.String("skipped", "single_repo"))
	}
	fields = append(fields, zap.Duration("elapsed", time.Since(crStart)))
	mi.logger.Info("global pass: cross-repo edges", fields...)
	mi.logger.Info("global passes complete",
		zap.Duration("total", time.Since(globalStart)))
}

// externalCallSynthesisEnabled resolves whether external-call placeholder
// synthesis should run over the shared graph. The pass is graph-wide, so
// it is enabled when any tracked repo opted in — a repo that wants the
// external hops in its call chains gets them even when a sibling repo
// left the option off.
func (mi *MultiIndexer) externalCallSynthesisEnabled() bool {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	for _, idx := range mi.indexers {
		if idx.externalCallSynthesisEnabled() {
			return true
		}
	}
	return false
}

// NewMultiIndexer creates a MultiIndexer.
func NewMultiIndexer(
	g graph.Store,
	reg *parser.Registry,
	s search.Backend,
	cm *config.ConfigManager,
	logger *zap.Logger,
) *MultiIndexer {
	return &MultiIndexer{
		graph:           g,
		registry:        reg,
		search:          s,
		repos:           make(map[string]*RepoMetadata),
		indexers:        make(map[string]*Indexer),
		configMgr:       cm,
		logger:          logger,
		newIndexer:      New,
		shadowAdmission: processShadowAdmission,
	}
}

func (idx *Indexer) installGoResolverContext() {
	mi := idx.repositoryMutationOwner
	if mi == nil {
		return
	}
	// Cold lookup state belongs to this indexer's resolver lifetime. The
	// resolver serializes both callbacks under its own lock, and the cache is
	// dropped with the indexer instead of accumulating checkouts on mi.
	var cold goModuleColdCache
	idx.resolver.SetGoModuleLookup(func() map[string]string {
		// idx.rootPath and idx.repoPrefix are initialized after construction,
		// so read them at callback time. The cold cache uses the shared
		// tracked snapshot once this repository owns its identity and avoids
		// rereading/cloning the manifest on every resolution.
		return mi.withUnpublishedGoModules(idx, cold.lookupModules(mi, idx.repoPrefix, idx.rootPath))
	})
	idx.resolver.SetGoModuleReplacementLookup(func() map[string][]resolver.GoModuleReplacement {
		// Cold resolution precedes publication of this caller's root; the
		// replacement cache reuses snapshot invalidation (including tracked
		// provider-root changes) rather than rereading every manifest.
		return cold.lookupReplacements(mi, idx.repoPrefix, idx.rootPath)
	})
	// Construction can hold mi.mu. Initialize the cached lookup lazily at
	// first resolution, after construction and caller config loading finish.
	var once sync.Once
	var lookup resolver.CrossWorkspaceDepLookup
	idx.resolver.SetCrossWorkspaceDepLookup(func(workspace string) []resolver.CrossWorkspaceDepRule {
		once.Do(func() { lookup = mi.crossWorkspaceLookup() })
		rules := lookup(workspace)
		if mi.GetMetadata(idx.repoPrefix) != nil || workspace != idx.WorkspaceID() || mi.configMgr == nil {
			return rules
		}
		rules = append([]resolver.CrossWorkspaceDepRule(nil), rules...)
		for _, dep := range mi.configMgr.GetRepoConfig(idx.repoPrefix).CrossWorkspaceDeps {
			if dep.Workspace != "" {
				rules = append(rules, resolver.CrossWorkspaceDepRule{Workspace: dep.Workspace, Modules: append([]string(nil), dep.Modules...)})
			}
		}
		return rules
	})
}

// trackedGoModules caches module identities by config revision and go.mod stat,
// keyed by the go.mod's folder in the graph. Configured roots keep cold-shadow
// imports recognizable before publish.
func (mi *MultiIndexer) trackedGoModules() map[string]string {
	view := mi.goModuleSnapshotView()
	return view.modules
}

func (mi *MultiIndexer) goModuleSnapshot() (map[string]string, uint64) {
	view := mi.goModuleSnapshotView()
	return view.modules, view.generation
}

func goModuleRootsEqual(files, old map[string]goModuleFileStamp) bool {
	if len(files) != len(old) {
		return false
	}
	for prefix, stamp := range files {
		prev, ok := old[prefix]
		if !ok || prev.root != stamp.root {
			return false
		}
	}
	return true
}

// goModuleSnapshotView is the single snapshot builder behind
// goModuleSnapshot and the cold lookup caches. It returns the immutable
// tracked map, its generation, replacement rules, tracked roots, and the
// replacement/root invalidation generation.
func (mi *MultiIndexer) currentGoModuleSnapshotViewLocked() goModuleSnapshotView {
	return goModuleSnapshotView{
		modules:               mi.goModuleCache,
		generation:            mi.goModuleGeneration,
		replacements:          mi.goModuleReplacements,
		roots:                 mi.goModuleRoots,
		replacementGeneration: mi.goModuleReplacementGeneration,
	}
}

func (mi *MultiIndexer) goModuleSnapshotView() goModuleSnapshotView {
	mi.goModuleMu.Lock()
	defer mi.goModuleMu.Unlock()
	var revision uint64
	if mi.configMgr != nil {
		revision = mi.configMgr.Revision()
	}
	count := mi.crossWorkspaceRepoCount()
	now := time.Now()
	if mi.goModuleCache != nil && mi.goModuleRevision == revision && mi.goModuleRepoCount == count && now.Sub(mi.goModuleChecked) < time.Second {
		return mi.currentGoModuleSnapshotViewLocked()
	}
	mi.goModuleChecked = now
	roots := make(map[string]string)
	if mi.configMgr != nil {
		for _, entry := range mi.configMgr.Global().ReposSnapshot() {
			roots[config.ResolvePrefix(entry)] = entry.Path
		}
	}
	metadata := mi.AllMetadata()
	for prefix, meta := range metadata {
		if meta != nil && meta.RootPath != "" {
			roots[prefix] = meta.RootPath
		}
	}
	folders := mi.goModuleFoldersLocked(roots, metadata)
	files := make(map[string]goModuleFileStamp, len(folders))
	for folder, dir := range folders {
		files[folder] = goModuleRootStamp(dir)
	}
	if mi.goModuleCache != nil && mi.goModuleRevision == revision && mi.goModuleRepoCount == count && maps.Equal(mi.goModuleFiles, files) && !goModuleStampsRacy(mi.goModuleFiles, mi.goModuleStampedAt) {
		return mi.currentGoModuleSnapshotViewLocked()
	}
	modules := readTrackedGoModules(folders)
	replacements := mi.readGoModuleReplacements(roots)
	sameReplacements := maps.EqualFunc(replacements, mi.goModuleReplacements, slices.Equal[[]resolver.GoModuleReplacement])
	if !goModuleRootsEqual(files, mi.goModuleFiles) {
		mi.goModuleReplacementGeneration++
	}
	if !sameReplacements {
		mi.goModuleReplacementGeneration++
	}
	mi.goModuleReplacements = replacements
	mi.goModuleFiles, mi.goModuleStampedAt = files, now
	mi.goModuleRoots = roots
	sameRules := true
	if mi.configMgr != nil && (mi.goModuleCache == nil || mi.goModuleRevision != revision || mi.goModuleRepoCount != count) {
		rules, _ := mi.collectCrossWorkspaceRules()
		sameRules = maps.EqualFunc(rules, mi.goModuleRules, func(a, b []resolver.CrossWorkspaceDepRule) bool {
			return slices.EqualFunc(a, b, func(a, b resolver.CrossWorkspaceDepRule) bool {
				return a.Workspace == b.Workspace && slices.Equal(a.Modules, b.Modules)
			})
		})
		mi.goModuleRules = rules
	}
	mi.goModuleRevision, mi.goModuleRepoCount = revision, count
	if mi.goModuleCache != nil && maps.Equal(modules, mi.goModuleCache) && sameReplacements && sameRules {
		return mi.currentGoModuleSnapshotViewLocked()
	}
	mi.goModuleCache = modules
	mi.goModuleGeneration++
	return mi.currentGoModuleSnapshotViewLocked()
}

type goModuleFileStamp struct {
	root           string
	size, modified int64
}

// goModuleStampsRacy reports whether any go.mod changed within
// manifestRacyWindow of when its stamp was taken. Such a stamp cannot prove
// the file unchanged, so the snapshot reads the files again; equal contents
// keep the cached map and its generation.
func goModuleStampsRacy(files map[string]goModuleFileStamp, stampedAt time.Time) bool {
	racy := stampedAt.Add(-manifestRacyWindow).UnixNano()
	for _, stamp := range files {
		if stamp.modified >= racy {
			return true
		}
	}
	return false
}

func readTrackedGoModules(folders map[string]string) map[string]string {
	modules := make(map[string]string, len(folders))
	for folder, dir := range folders {
		if name := readGoModModule(dir); name != "" {
			modules[folder] = name
		}
	}
	dropUnusableGoModules(modules)
	return modules
}

// readGoModModule reads the module path from a go.mod file.
func readGoModModule(repoPath string) string {
	data, err := os.ReadFile(filepath.Join(repoPath, "go.mod"))
	if err != nil {
		return ""
	}
	return modfile.ModulePath(data)
}

// IndexRepo re-indexes a single repo by prefix. Evicts existing data first.
func (mi *MultiIndexer) IndexRepo(repoPrefix string) (*IndexResult, error) {
	return mi.IndexRepoCtx(context.Background(), repoPrefix)
}

// IndexRepoCtx is IndexRepo for a caller with a request context.
//
// ctx can cancel the call only until the re-index starts replacing the
// repository: on entry, and once the repository lane is held, so a call
// that was cancelled while it queued behind another mutation never starts
// a full re-index nobody is waiting for. From the eviction on, the work
// runs to completion whatever ctx does — stopping between the eviction and
// the rebuild would leave the repository with no rows. A progress.Reporter
// on ctx receives the re-index's progress.
func (mi *MultiIndexer) IndexRepoCtx(ctx context.Context, repoPrefix string) (*IndexResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reporter := progress.FromContext(ctx)
	mi.mu.RLock()
	_, ok := mi.repos[repoPrefix]
	mi.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("repository not found: %s", repoPrefix)
	}
	var result *IndexResult
	var indexErr error
	// The third door into generation zero: a direct lane acquisition that does
	// not go through Indexer.coordinateRepositoryMutation. It names its output
	// generation through the same authority, inside the lane.
	target := legacyOutputTargetFor(outputStoreIdentity(mi.graph), repoPrefix, mi.repoRootPath(repoPrefix), "prefix:"+repoPrefix)
	err := mi.repositoryMutationCoordinator(repoPrefix).runExclusiveFor(context.Background(), OutputEntryIndexRepo, func() error {
		// Last point at which cancelling is safe: nothing has been
		// replaced yet.
		if err := ctx.Err(); err != nil {
			return err
		}
		receipt, receiptErr := mi.outputGenerationAuthority().Begin(
			context.Background(), OutputEntryIndexRepo, target)
		if receiptErr != nil {
			return receiptErr
		}
		if err := runUnderOutputReceipt(receipt, func() error {
			finishTopologyMutation := reach.BeginTopologyMutation(mi.graph)
			defer finishTopologyMutation(true)
			result, indexErr = mi.indexRepoRaw(repoPrefix, reporter)
			return indexErr
		}); err != nil {
			return err
		}
		// The outer receipt has settled: accept the cold namespace's journal
		// inside the lane, as every other cold door does, and announce it.
		return mi.acceptInstalledContractCoreInputs(context.Background(), repoPrefix)
	})
	if err != nil {
		return result, err
	}
	return result, indexErr
}

// repoRootPath reports one tracked repository's root, empty when it is not
// tracked. It takes only the registry read lock and never waits on a lane.
func (mi *MultiIndexer) repoRootPath(repoPrefix string) string {
	if mi == nil {
		return ""
	}
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	if meta := mi.repos[repoPrefix]; meta != nil {
		return meta.RootPath
	}
	return ""
}

// indexRepoRaw replaces one live Indexer while its stable repository lane is held.
// reporter receives the re-index's progress; it never carries cancellation.
func (mi *MultiIndexer) indexRepoRaw(repoPrefix string, reporter progress.Reporter) (*IndexResult, error) {
	mi.mu.RLock()
	meta, ok := mi.repos[repoPrefix]
	oldIdx := mi.indexers[repoPrefix]
	mi.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("repository not found: %s", repoPrefix)
	}
	if oldIdx != nil {
		// Its edits' tickets and evidence live on this Indexer, which either
		// goes away or, when the re-index fails, stays over evicted rows.
		oldIdx.finishParkedCatchup()
	}

	// Replace only the base handle's generation before re-indexing. A lone repo
	// is stored prefixed from its first index, but immutable commit/dirty/ref
	// payload generations may carry the same prefix and must remain intact.

	mi.configMgr.LoadWorkspaceConfig(repoPrefix, meta.RootPath)
	cfg := mi.configMgr.GetRepoConfig(repoPrefix)
	idx := mi.newPerRepoIndexerGuarded(cfg.Index)
	installed := false
	defer func() {
		if !installed {
			idx.Close()
		}
	}()
	// Always stamp the repo prefix, even when this is the only tracked repo.
	// First registration also prefixes unconditionally; gating re-indexing
	// on repo count left the
	// two paths producing different id / path shapes for the same repo, so
	// adding a second repo turned the first from bare into prefixed — a lossy
	// whole-graph rewrite. Uniform prefixing removes the single/multi data-shape
	// split: a repo is prefixed from its first index, and adding another is
	// purely additive.
	idx.SetRepoPrefix(repoPrefix)
	entry := mi.configMgr.RepoPathLookup()(meta.RootPath)
	mi.applyRepoSlugGrants(idx, entry, cfg, repoPrefix, meta.RootPath)

	if _, err := idx.beginInstalledContractCoreInputs(context.Background()); err != nil {
		return nil, err
	}
	if journal := idx.contractCoreInputs; journal != nil {
		if backend, ok := journal.backend.(*contractCoreStorageBackend); ok {
			if err := backend.beginFullCoreNamespace(context.Background()); err != nil {
				return nil, err
			}
		}
	}
	// From the eviction until the rebuild has re-added and resolved the
	// repository, its files have no rows: mark that gap for readers that
	// must not act on it.
	endReplace := mi.repositoryReindex.begin(repoPrefix)
	defer endReplace()
	// The replacement starts here: record it before the restub and the
	// eviction below, so a kill before the rebuild publishes is found by the
	// next start instead of serving an empty repository as fresh.
	// IndexRepo is an explicit request, never an automatic recovery: the
	// recovery bound starts over.
	idx.resetRecoveryAttempts(mi.graph)
	if err := idx.beginRepoReplacement(withReplacementIndex(context.Background()), mi.graph); err != nil {
		return nil, err
	}
	if _, _, err := evictRepoCurrentGeneration(mi.graph, repoPrefix); err != nil {
		return nil, idx.rebindAfterFailedReplacement(err)
	}
	killpoint.Reached("indexrepo_evicted")
	inStructuralReplaceWindow("repository", []string{repoPrefix})
	indexCtx := context.Background()
	if reporter != nil {
		indexCtx = progress.WithReporter(indexCtx, reporter)
	}
	result, err := idx.indexCtxRaw(WithIndexOrigin(indexCtx, "index_repo"), meta.RootPath)
	if err != nil {
		return nil, fmt.Errorf("indexing %s: %w", meta.RootPath, err)
	}
	if result == nil {
		return nil, fmt.Errorf("indexing %s returned a nil result", meta.RootPath)
	}

	fileMtimes := idx.publishFileMtimes()
	mi.mu.Lock()
	mi.repos[repoPrefix] = &RepoMetadata{
		RepoPrefix:    repoPrefix,
		RootPath:      meta.RootPath,
		Identity:      meta.Identity,
		LastIndexTime: time.Now(),
		FileCount:     result.FileCount,
		NodeCount:     result.NodeCount,
		EdgeCount:     result.EdgeCount,
		ParseErrors:   result.Errors,
		FileMtimes:    fileMtimes,

		IsWorktree: meta.IsWorktree,
	}
	// The replaced indexer's deferred enrichment may still be running; the
	// new one shares its fence, so a later untrack withdraws both passes.
	idx.inheritDeferredEnrichFence(oldIdx)
	mi.indexers[repoPrefix] = idx
	mi.releaseBoundRecoveryRelationsLocked(repoPrefix, idx)
	mi.setLiveContractWorkspace(repoPrefix, idx.contractWorkspace)
	mi.mu.Unlock()
	installed = true
	if oldIdx != nil && oldIdx != idx {
		oldIdx.Close()
	}

	mi.runCrossRepoResolveFiles(mi.npmConsumerFilesForRepo(repoPrefix))
	if err := mi.postPublishGoModules(context.Background(), idx, false); err != nil {
		mi.logger.Warn("post-publish Go module follow-up", zap.Error(err))
	}

	mi.ReconcileContractEdges()

	return result, nil
}

// RefreshRepoConfigs re-reads every tracked repo's `.gortex.yaml` and
// pushes the refreshed effective exclude list into that repo's live
// Indexer. Returns the number of repos whose config was re-read.
//
// This is the deterministic re-read path for an already-tracked repo.
// Track and index both load the workspace config on their way in, but a
// repo that is already tracked short-circuits before that — so an edit to
// `.gortex.yaml` had no way to reach a running daemon. Pushing the
// exclude list into the live Indexer matters just as much: it is reused
// by every incremental and scoped re-index, and it froze its ignore list
// at construction.
func (mi *MultiIndexer) RefreshRepoConfigs() int {
	if mi == nil || mi.configMgr == nil {
		return 0
	}

	mi.mu.RLock()
	roots := make(map[string]string, len(mi.repos))
	for prefix, meta := range mi.repos {
		if meta != nil && meta.RootPath != "" {
			roots[prefix] = meta.RootPath
		}
	}
	mi.mu.RUnlock()

	for prefix, root := range roots {
		mi.configMgr.LoadWorkspaceConfig(prefix, root)

		cfg := mi.configMgr.GetRepoConfig(prefix)
		if cfg == nil {
			continue
		}
		mi.mu.RLock()
		idx := mi.indexers[prefix]
		mi.mu.RUnlock()
		if idx != nil {
			idx.SetIgnorePatterns(cfg.Index.Exclude, cfg.Index.Include)
		}
	}
	mi.scheduleSlugReconcile()
	return len(roots)
}

// IncrementalReindexRepo incrementally re-indexes a single tracked repo
// by prefix: only the files that changed since the last pass are
// re-parsed and deleted files are evicted, against the repo's existing
// per-repo Indexer (so its mtime snapshot is preserved). Unlike
// IndexRepo it does NOT evict the whole repo first.
//
// When paths is non-empty the pass is scoped to those files /
// directories; otherwise the whole repo root is scanned. Returns an
// error when the prefix is not a tracked repo.
func (mi *MultiIndexer) IncrementalReindexRepo(repoPrefix string, paths []string) (*IndexResult, error) {
	return mi.IncrementalReindexRepoObserved(repoPrefix, paths, nil)
}

// IncrementalReindexRepoObserved retains the ordinary reconciliation behavior.
// Observation belongs to the executed coordinator drain, not the reader RPC.
func (mi *MultiIndexer) IncrementalReindexRepoObserved(repoPrefix string, paths []string, observer *ReadRepairObserver) (*IndexResult, error) {
	return mi.reconcileRepo(repoPrefix, paths, observer, nil)
}

func (mi *MultiIndexer) reconcileRepo(repoPrefix string, paths []string, observer *ReadRepairObserver, stop context.Context) (*IndexResult, error) {
	var request *repositoryReadRepairRequest
	if observer != nil && observer.Complete != nil {
		request = &repositoryReadRepairRequest{
			session: observer.Session, requestIDKey: observer.RequestIDKey, complete: observer.Complete,
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		mi.mu.RLock()
		meta, ok := mi.repos[repoPrefix]
		idx := mi.indexers[repoPrefix]
		mi.mu.RUnlock()
		if !ok || meta == nil {
			return nil, fmt.Errorf("repository not found: %s", repoPrefix)
		}
		canonical, err := canonicalRepositoryMutationPaths(meta.RootPath, paths)
		if err != nil {
			return nil, err
		}
		if idx == nil {
			return mi.IndexRepo(repoPrefix)
		}

		coordinator, current := mi.repositoryMutationCoordinatorForSnapshot(repoPrefix, meta, idx)
		if !current {
			continue
		}
		result, err := coordinator.reconcileWaiter(context.Background(), canonical, request, stop)
		if err == errRepositoryMutationCoordinatorClosed {
			continue
		}
		return result, err
	}
	return nil, fmt.Errorf("repository changed while admitting reindex: %s", repoPrefix)
}

// incrementalDiscoverRepo performs additive-only directory discovery. The
// watcher coalesces directory paths before calling this method; runExclusive
// preserves delete-event ownership while sharing the stable repository lane.
func (mi *MultiIndexer) incrementalDiscoverRepo(repoPrefix string, paths []string) (*IndexResult, error) {
	for attempt := 0; attempt < 3; attempt++ {
		mi.mu.RLock()
		meta, ok := mi.repos[repoPrefix]
		idx := mi.indexers[repoPrefix]
		mi.mu.RUnlock()
		if !ok || meta == nil || idx == nil {
			return nil, fmt.Errorf("repository not found: %s", repoPrefix)
		}
		coordinator, current := mi.repositoryMutationCoordinatorForSnapshot(repoPrefix, meta, idx)
		if !current {
			continue
		}
		var result *IndexResult
		err := coordinator.runExclusiveFor(context.Background(), OutputEntryIncrementalDiscoverRepo, func() error {
			return idx.withOutputGeneration(context.Background(), OutputEntryIncrementalDiscoverRepo, func() error {
				var rawErr error
				result, rawErr = mi.incrementalDiscoverRepoRaw(repoPrefix, paths)
				return rawErr
			})
		})
		if err == errRepositoryMutationCoordinatorClosed {
			continue
		}
		return result, err
	}
	return nil, fmt.Errorf("repository changed while admitting discovery: %s", repoPrefix)
}

// incrementalReindexRepoRaw is the coordinator executor. It must never submit
// back into IncrementalReindexRepo or the same repository lane would deadlock.
func (mi *MultiIndexer) incrementalReindexRepoRaw(repoPrefix string, paths []string) (*IndexResult, error) {
	return mi.incrementalReindexRepoRawMode(repoPrefix, paths, incrementalPathMode{detectDeletions: true})
}

func (mi *MultiIndexer) incrementalDiscoverRepoRaw(repoPrefix string, paths []string) (*IndexResult, error) {
	return mi.incrementalReindexRepoRawMode(repoPrefix, paths, incrementalPathMode{})
}

// incrementalPointRepoRaw is called only after the stable per-repository lane
// is held by Watcher. It resolves the current registered Indexer and runs the
// full shared resolver, semantic, metadata, and precise derived tail without
// submitting back into a coordinated public API.
func (mi *MultiIndexer) incrementalPointRepoRaw(repoPrefix, path string) (*IndexResult, error) {
	return mi.incrementalPointRepoRawObserved(repoPrefix, path, nil)
}

func (mi *MultiIndexer) incrementalPointRepoRawObserved(repoPrefix, path string, stamps *PublicationStamps) (*IndexResult, error) {
	return mi.incrementalReindexRepoRawMode(repoPrefix, []string{path}, incrementalPathMode{
		detectDeletions:    true,
		forceExplicitFiles: true,
		publication:        stamps,
	})
}

// incrementalEvictRepoRaw is the MultiIndexer already-held-lane forced deletion
// executor. It selects the current registered Indexer after admission and keeps
// the shared resolver, metadata, and derived tails inside the same topology
// transaction.
func (mi *MultiIndexer) incrementalEvictRepoRaw(repoPrefix, path string) (nodesRemoved, edgesRemoved int, err error) {
	return mi.incrementalEvictRepoRawMode(repoPrefix, path, evictForDeletion)
}

func (mi *MultiIndexer) incrementalEvictRepoRawMode(repoPrefix, path string, reason fileEvictionReason) (nodesRemoved, edgesRemoved int, err error) {
	mi.mu.RLock()
	meta, ok := mi.repos[repoPrefix]
	idx := mi.indexers[repoPrefix]
	mi.mu.RUnlock()
	if !ok || meta == nil {
		return 0, 0, fmt.Errorf("repository not found: %s", repoPrefix)
	}
	if idx == nil {
		return 0, 0, fmt.Errorf("repository mutation executor has no live indexer: %s", repoPrefix)
	}

	finishTopologyMutation := reach.BeginRepoTopologyMutation(mi.graph, repoPrefix)
	topologyChanged := true
	var topologyFrontier []string
	carried := idx.finishParkedCatchup()
	defer func() {
		if carried {
			topologyChanged, topologyFrontier = true, nil
		}
		finishTopologyMutation(topologyChanged, topologyFrontier)
	}()

	eviction := idx.evictFileIncrementalRawMode(path, reason)
	result := eviction.result
	if result == nil {
		return eviction.nodesRemoved, eviction.edgesRemoved, fmt.Errorf(
			"evicting %s from %s returned a nil result", path, repoPrefix,
		)
	}
	if result.mutationErr != nil {
		return 0, 0, result.mutationErr
	}
	if result.DeletedFileCount > 0 {
		topologyFrontier = mi.resolveIncrementalRepoMutation(repoPrefix, result, nil, eviction.batch)
	}
	eviction.batch.resolution.alwaysSuppressRefusal = true
	if err := idx.finishResolutionPass(eviction.batch.resolution); err != nil {
		return eviction.nodesRemoved, eviction.edgesRemoved, err
	}

	fileMtimes := idx.publishFileMtimes()
	mi.mu.Lock()
	mi.repos[repoPrefix] = &RepoMetadata{
		fullIndex:     meta.fullIndexTime(),
		RepoPrefix:    repoPrefix,
		RootPath:      meta.RootPath,
		Identity:      meta.Identity,
		LastIndexTime: time.Now(),
		FileCount:     result.FileCount,
		NodeCount:     result.NodeCount,
		EdgeCount:     result.EdgeCount,
		ParseErrors:   result.Errors,
		FileMtimes:    fileMtimes,

		IsWorktree: meta.IsWorktree,
	}
	mi.mu.Unlock()

	if result.DeletedFileCount > 0 {
		idx.observeIncrementalCatchup("derived", result.DerivedInvalidation.Files)
		mi.runIncrementalDerivedPassesTopologyHeld(context.Background(), map[string]DerivedInvalidationPlan{
			repoPrefix: result.DerivedInvalidation,
		})
	}
	topologyChanged = incrementalTopologyChanged(result)
	return eviction.nodesRemoved, eviction.edgesRemoved, nil
}

func (mi *MultiIndexer) incrementalReindexRepoRawMode(repoPrefix string, paths []string, mode incrementalPathMode) (*IndexResult, error) {
	mi.mu.RLock()
	meta, ok := mi.repos[repoPrefix]
	idx := mi.indexers[repoPrefix]
	mi.mu.RUnlock()
	if !ok || meta == nil {
		return nil, fmt.Errorf("repository not found: %s", repoPrefix)
	}
	if idx == nil {
		return nil, fmt.Errorf("repository mutation executor has no live indexer: %s", repoPrefix)
	}
	if mode.readRepair != nil {
		mode.readRepair.owner = weak.Make(idx)
	}

	// Refresh the producer under its already-held repository lane. A watcher
	// admission refresh alone would still leave unignored source excluded by
	// the long-lived Indexer's construction-time matcher.
	if mi.configManagedExcludes.Load() {
		idx.refreshEffectiveExcludePatterns(mi.configMgr.EffectiveExclude(repoPrefix), mi.configMgr.EffectiveInclude(repoPrefix))
	}

	// The stable per-repository lane is held before this executor runs. Take
	// the repository's reachability topology gates second and keep them through
	// the resolver, metadata, and derived tails to avoid lane/gate inversion.
	gate := mode.publication.beginPatchLap(patchGateWait)
	finishTopologyMutation := reach.BeginRepoTopologyMutation(mi.graph, repoPrefix)
	gate.end()
	topology := &catchupTopology{unknown: true}
	defer func() {
		finishTopologyMutation(topology.changed || topology.unknown, topology.repoFrontier())
	}()

	mi.noteSavedGoModules(idx, repoPrefix, meta, paths)
	var own *catchupWork
	result, err := idx.applyAndRunCatchup(meta.RootPath, paths, mode, topology, func(work *catchupWork) *catchupRun {
		own = work
		return mi.startRepoCatchup(repoPrefix, idx, work)
	})
	if err != nil {
		if result == nil {
			return nil, fmt.Errorf("reindexing %s: %w", meta.RootPath, err)
		}
		return result, err
	}
	if result.catchupParked {
		// The parked tail publishes the metadata again with its own counts.
		mi.publishIncrementalRepoMetadata(repoPrefix, idx, result, len(paths) == 0)
	}
	if edits := mode.sourceEditReads; edits != nil && own != nil {
		edits.tailErr = own.batch.resolution.catchupErr
		if edits.tailErr == nil && own.batch.pointRebindRefused {
			edits.tailErr = resolver.ErrReindexWriteRefused
		}
		for _, path := range result.FailedFiles {
			delete(edits.files, idx.relKey(path))
		}
	}
	return result, nil
}

// publishIncrementalRepoMetadata records one incremental pass's counts and
// file mtimes as the repository's live metadata. wholeRepo is set for a pass
// that walked the repository instead of naming its files.
func (mi *MultiIndexer) publishIncrementalRepoMetadata(repoPrefix string, idx *Indexer, result *IndexResult, wholeRepo bool) {
	fileMtimes := idx.publishFileMtimes()
	mi.mu.Lock()
	defer mi.mu.Unlock()
	meta := mi.repos[repoPrefix]
	if meta == nil {
		return
	}
	var fullIndex time.Time
	if !wholeRepo {
		fullIndex = meta.fullIndexTime()
	}
	mi.repos[repoPrefix] = &RepoMetadata{
		fullIndex:     fullIndex,
		RepoPrefix:    repoPrefix,
		RootPath:      meta.RootPath,
		Identity:      meta.Identity,
		LastIndexTime: time.Now(),
		FileCount:     result.FileCount,
		NodeCount:     result.NodeCount,
		EdgeCount:     result.EdgeCount,
		ParseErrors:   result.Errors,
		FileMtimes:    fileMtimes,

		// Carried over from the prior metadata: this pass doesn't change
		// it, and dropping it here (zero value on a fresh struct literal)
		// used to silently flip a worktree back to its false default on
		// the very first watcher-triggered incremental update, defeating
		// callers that key behaviour off it.
		IsWorktree: meta.IsWorktree,
	}
}

// startRepoCatchup plans the same-repo and cross-repo resolver tails, the
// metadata publication and the derived passes of one applied mutation. Each
// runs exactly once after the bounded parse/evict batch. Complete mutation
// receipts provide the precise changed/definition file frontier; only an
// incomplete receipt falls back to conservative scoped-global resolution.
// Derived invalidations run once after both binding layers are current.
func (mi *MultiIndexer) startRepoCatchup(repoPrefix string, idx *Indexer, work *catchupWork) *catchupRun {
	result, mode := work.result, &work.mode
	tail := mi.planIncrementalRepoResolution(repoPrefix, result, work.receipt, work.batch, mode.exactPointSemantic, len(work.bodies) > 0)
	run := &catchupRun{work: work, steps: tail.steps}
	run.steps = append(run.steps, func() {
		// Module changes and full retracks may rebind edges outside the frontier.
		if !work.goModChanged && !result.FullRetrack {
			run.frontier = tail.crossRepoFrontier
		}
		mtimes := work.batch.publicationStamps().beginPatchLap(patchMtimes)
		mi.publishIncrementalRepoMetadata(repoPrefix, idx, result, work.wholeRepo)
		mtimes.end()

		work.batch.includeParentRebinds(&result.DerivedInvalidation)
		work.publishRelations()
		idx.observeIncrementalCatchup("derived", result.DerivedInvalidation.Files)
		result.derivedWAL = mode.runDerivedPatchLap(mi.graph, func() {
			mi.runIncrementalDerivedPassesWithPriorTopologyHeld(context.Background(), map[string]DerivedInvalidationPlan{
				repoPrefix: result.DerivedInvalidation,
			}, result.capabilityPrior)
		})
		if mode.onRepairedFiles != nil && result.resolutionErr == nil && (tail.repairedAll || len(tail.repairedFiles) > 0) {
			mode.onRepairedFiles(idx.absPathsForGraphPaths(tail.repairedFiles), tail.repairedAll)
		}
	})
	run.finish = func() error {
		run.topologyChanged = incrementalTopologyChanged(result)
		return idx.finishCatchupResolution(work)
	}
	return run
}

// PrefixCollisionError reports a prefix already owned by another repository.
type PrefixCollisionError struct {
	Prefix       string
	ExistingPath string
	Path         string
	OwnerMissing bool
	// OwnerState is immutable evidence from the admission observation:
	// present, missing (ENOENT only), or unknown (timeout/permission/absence
	// of an owner witness). Formatting never re-probes the filesystem.
	OwnerState string
}

// NewPrefixCollisionError samples owner availability once, outside formatting.
func NewPrefixCollisionError(prefix, owner, root string) *PrefixCollisionError {
	info, err := os.Stat(owner)
	return newObservedPrefixCollision(prefix, owner, root, prefixStatResult{info: info, err: err})
}

func (e *PrefixCollisionError) Error() string {
	if e.ExistingPath == "" {
		return fmt.Sprintf("repository root %s has no confirmed registered owner for prefix %q; no checkout or watcher was recorded", e.Path, e.Prefix)
	}
	if e.OwnerMissing {
		return fmt.Sprintf("repository prefix %q is already used by %s, which no longer exists; inspect `gortex untrack %s` before tracking %s again",
			e.Prefix, e.ExistingPath, e.ExistingPath, e.Path)
	}
	return fmt.Sprintf("repository prefix %q is already used by %s; use `gortex track --name <other> %s` for a new entry, or set a unique name in the global config and reload", e.Prefix, e.ExistingPath, e.Path)
}

// logCollision warns about a configured repository that is not loaded
// because another repository owns its prefix.
func (mi *MultiIndexer) logCollision(err error) {
	if err == nil || mi.logger == nil {
		return
	}
	if _, logged := mi.loggedCollisions.LoadOrStore(err.Error(), struct{}{}); !logged {
		mi.logger.Warn("repository not loaded", zap.Error(err))
	}
}

// sameDirectory reports whether two existing paths are the same directory,
// for example a symlinked spelling. It stats both paths.
func sameDirectory(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// TrackRepo validates the path, detects identity, indexes, and adds to config.
func (mi *MultiIndexer) TrackRepo(entry config.RepoEntry) (*IndexResult, error) {
	return mi.TrackRepoCtx(context.Background(), entry)
}

// resolveTrackPrefix prepares workspace config and resolves workspace/forced
// instancing when the caller has not pinned Name. CheckoutLifecycle.Register
// pins existing and family admin-name prefixes before reaching this fallback.
// The prepared config is published only after live and configured ownership
// checks succeed. A derived instance name is written back to entry for config.
type trackPrefixResolution struct {
	prefix    string
	cfg       *config.Config
	ownership prefixOwnershipObservation
}

func (mi *MultiIndexer) resolveTrackPrefix(entry *config.RepoEntry, absPath string, identity *RepoIdentity, lookup config.RepoPathLookup, checkConfigured func(string, string) error) (string, *config.Config) {
	resolved, err := mi.resolveTrackPrefixContext(context.Background(), entry, absPath, identity, lookup, checkConfigured, time.Now().Add(prefixOwnershipTimeout), nil)
	if err != nil && mi.configMgr != nil {
		return resolved.prefix, mi.configMgr.GetRepoConfig(resolved.prefix)
	}
	return resolved.prefix, resolved.cfg
}

func (mi *MultiIndexer) resolveTrackPrefixContext(ctx context.Context, entry *config.RepoEntry, absPath string, identity *RepoIdentity, lookup config.RepoPathLookup, checkConfigured func(string, string) error, before time.Time, candidate *prefixStatResult) (trackPrefixResolution, error) {
	base := config.ResolvePrefix(*entry)
	if base == "" || base == "." {
		if identity != nil {
			base = identity.RepoPrefix
		}
	}
	if mi.configMgr == nil {
		observation, err := mi.observePrefixOwnershipBefore(ctx, base, absPath, before, candidate)
		return trackPrefixResolution{prefix: base, cfg: config.Default(), ownership: observation}, err
	}
	configuration := mi.configMgr.RepoTrackSnapshot()

	// Read the workspace once, before acquiring the registry lock. The same
	// snapshot supplies both membership and the eventual config publication.
	if lookup == nil {
		configured, err := mi.configuredTrackEntry(ctx, absPath, before, base)
		if err != nil {
			return trackPrefixResolution{prefix: base}, err
		}
		lookup = func(string) *config.RepoEntry { return configured }
	}
	cfg, publish := mi.configMgr.PrepareWorkspaceConfig(base, absPath, lookup)
	declaredWS := entry.Workspace
	if declaredWS == "" {
		declaredWS = cfg.Workspace
	}

	prefix := base
	if entry.Name == "" {
		if name, separate := WorktreeInstanceName(absPath, base, declaredWS, entry.AsWorktree); separate {
			prefix = name
			observation, err := mi.observePrefixOwnershipBefore(ctx, prefix, absPath, before, candidate)
			if err != nil {
				var collision *PrefixCollisionError
				if !errors.As(err, &collision) || collision.OwnerState == "unknown" {
					return trackPrefixResolution{prefix: prefix, cfg: cfg}, err
				}
				prefix = WorktreeInstanceCollisionName(name, absPath)
			} else if observation.registeredPrefix != "" {
				return trackPrefixResolution{prefix: prefix, cfg: cfg, ownership: observation}, nil
			}
			entry.Name = prefix // persist the decision so warmup reproduces it
		}
	}

	observation, err := mi.observePrefixOwnershipBefore(ctx, prefix, absPath, before, candidate)
	resolution := trackPrefixResolution{prefix: prefix, cfg: cfg, ownership: observation}
	if err != nil {
		return resolution, err
	}
	// Configured owners can be absent from the live registry during warmup.
	// An exact live registration under another name remains a no-op even if
	// this request's default basename belongs to a different configured root.
	if observation.registeredPrefix == "" {
		if err := checkConfigured(prefix, absPath); err != nil {
			return resolution, err
		}
	}
	// Prepared config publication is memory-only. Revalidate its exact owner
	// witness under mu; no filesystem callback or Stat runs under this lock.
	mi.mu.Lock()
	if mi.configMgr.RepoTrackSnapshot() != configuration {
		mi.mu.Unlock()
		return resolution, errPrefixConfigChanged
	}
	if !observation.snapshot.matchesLocked(mi) {
		mi.mu.Unlock()
		return resolution, errPrefixOwnerChanged
	}
	if observation.registeredPrefix != "" && observation.registeredPrefix != prefix {
		mi.mu.Unlock()
		return resolution, nil
	}
	publish(prefix)
	mi.mu.Unlock()
	// Hand the indexer the manager's shared exclude snapshot, as main does by
	// rebuilding after publication: policy refreshes compare slice identity,
	// so a private copy would read as a changed policy on the first pass.
	// Another root can publish the same prefix after the unlock; keep the
	// prepared list unless the shared one has the same content.
	if effective := mi.configMgr.EffectiveExclude(prefix); slices.Equal(effective, cfg.Exclude) {
		cfg.Exclude, cfg.Index.Exclude, cfg.Watch.Exclude = effective, effective, effective
	}
	return resolution, nil
}

// EffectiveRepoPrefix returns the prefix a repo entry is tracked under,
// accounting for git-worktree instancing — the same value
// resolveTrackPrefix registers, minus the (rare) collision-guard suffix
// it cannot reproduce without the live registry. Warm-restart keying
// (the snapshot-store mtime lookup, the resolve-time LSP helper
// registry) uses this instead of config.ResolvePrefix so a disk-backed
// reconcile finds the worktree instance's own persisted state rather
// than the canonical checkout's. For a plain repo it equals
// config.ResolvePrefix(entry). cm may be nil (then only an explicit
// RepoEntry.Workspace override can trigger instancing).
func EffectiveRepoPrefix(cm *config.ConfigManager, entry config.RepoEntry) string {
	base := config.ResolvePrefix(entry)
	if base == "" || base == "." || entry.Name != "" {
		return base
	}
	absPath, err := filepath.Abs(entry.Path)
	if err != nil {
		return base
	}
	declaredWS := entry.Workspace
	if declaredWS == "" && cm != nil {
		// Read only the workspace name. On a malformed or
		// unreadable file, use the last good parse for this root.
		if cfg, err := config.ParseWorkspaceFile(filepath.Join(absPath, ".gortex.yaml")); err == nil {
			declaredWS = cfg.Workspace
		} else if !os.IsNotExist(err) {
			if ws := cm.LastGoodWorkspace(base, absPath); ws != nil {
				declaredWS = ws.Workspace
			}
		}
	}
	name, _ := WorktreeInstanceName(absPath, base, declaredWS, entry.AsWorktree)
	return name
}

// TrackRepoCtx is TrackRepo with a context, allowing callers to pipe progress
// reporters (via progress.WithReporter) through to the underlying Index call.
func (mi *MultiIndexer) TrackRepoCtx(ctx context.Context, entry config.RepoEntry) (*IndexResult, error) {
	return mi.trackRepoSourceCtx(ctx, entry, nil)
}

// trackRepoSourceCtx is TrackRepoCtx with a borrowed immutable content source.
// A nil source preserves the legacy filesystem-backed behavior. The caller owns
// the source and must keep it open until this method returns.
func (mi *MultiIndexer) trackRepoSourceCtx(
	ctx context.Context, entry config.RepoEntry, content source.ContentSource,
) (result *IndexResult, err error) {
	defer func() {
		if err == nil {
			mi.scheduleSlugReconcile()
		}
	}()
	defer func() {
		var collision *PrefixCollisionError
		if errors.As(err, &collision) {
			mi.logCollision(collision)
		}
	}()
	prepared, err := mi.prepareTrackRepoContext(ctx, entry)
	if err != nil || prepared == nil {
		return nil, err
	}
	return mi.trackPreparedRepoSourceCtx(ctx, prepared, content)
}

// preparedTrackRepo carries one tracking attempt, not a namespace reservation
// or an immutable configuration snapshot. It must not be cached across attempts.
type preparedTrackRepo struct {
	entry           config.RepoEntry
	absPath         string
	identity        *RepoIdentity
	prefix          string
	cfg             *config.Config
	checkConfigured func(string, string) error
}

// configuredAllowsBroadRoot reports whether the global config already holds
// an allow_broad_root opt-in for absPath.
func (mi *MultiIndexer) configuredAllowsBroadRoot(absPath string) bool {
	if mi.configMgr == nil {
		return false
	}
	entry := mi.configMgr.Global().FindRepoByPath(absPath)
	return entry != nil && entry.AllowBroadRoot
}

// prepareTrackRepo resolves the existing pre-index inputs and runs the existing
// hook. It does not itself construct or register an Indexer; config loading and
// the hook remain side effects, so this is not a pure preflight operation.
func (mi *MultiIndexer) prepareTrackRepo(entry config.RepoEntry) (*preparedTrackRepo, error) {
	return mi.prepareTrackRepoContext(context.Background(), entry)
}

func (mi *MultiIndexer) prepareTrackRepoContext(ctx context.Context, entry config.RepoEntry) (*preparedTrackRepo, error) {
	before := identityDeadline(ctx)
	absPath, err := filepath.Abs(entry.Path)
	if err != nil {
		return nil, fmt.Errorf("resolving path %s: %w", entry.Path, err)
	}
	// Normalise the volume (upper-case a Windows drive letter) so a newly
	// tracked path converges with os.Getwd's convention. The volume is
	// never part of a repo basename, so this cannot rotate a repo prefix;
	// no-op on POSIX.
	absPath = pathkey.NormalizeVolume(absPath)

	// Candidate validation and all owner stats/rechecks share one budget.
	statCtx, cancelStat := context.WithDeadline(ctx, before)
	candidate := mi.prefixStats.observe(statCtx, absPath)
	cancelStat()
	if candidate.err != nil {
		if errors.Is(candidate.err, os.ErrNotExist) {
			return nil, fmt.Errorf("path does not exist: %s: %w", absPath, candidate.err)
		}
		return nil, fmt.Errorf("cannot inspect repository path %s: %w", absPath, candidate.err)
	}
	if candidate.info == nil || !candidate.info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", absPath)
	}

	if reason, blocked := unsafeRootBlocked(absPath, false); blocked {
		if !entry.Force && !entry.AllowBroadRoot && !mi.configuredAllowsBroadRoot(absPath) {
			return nil, fmt.Errorf("%s; %s", reason, broadRootRemedy(absPath))
		}
		// Persist the opt-in with the entry: Force is transient, and warmup
		// re-tracks from the saved config without it.
		entry.AllowBroadRoot = true
	}
	entry, err = mi.resolveConfiguredTrackAnchor(ctx, entry, absPath, before)
	if err != nil {
		return nil, err
	}
	if entry.Path != absPath {
		absPath = entry.Path
		statCtx, cancel := context.WithDeadline(ctx, before)
		candidate = mi.prefixStats.observe(statCtx, absPath)
		cancel()
		if candidate.err != nil || candidate.info == nil || !candidate.info.IsDir() {
			return nil, fmt.Errorf("%w: configured root changed during alias admission", errPrefixIdentityUnknown)
		}
	}

	identity, err := DetectIdentity(absPath)
	if err != nil {
		return nil, fmt.Errorf("detecting identity for %s: %w", absPath, err)
	}

	// Resolve the prefix (honouring git-worktree instancing) and load the
	// per-repo `.gortex.yaml` BEFORE the already-tracked check, so a
	// worktree that joins a different workspace than the canonical gets
	// its own `<base>@<tag>` prefix instead of coalescing into it. cfg is
	// keyed to the final prefix; entry.Name is set when a separate
	// instance is created so the decision persists to config. Loading the
	// `.gortex.yaml` here also gives GetRepoConfig the workspace / project
	// slugs declared inside the repo (without it every repo would fall
	// back to `workspace = repoPrefix`, making shared-workspace cross-repo
	// matching impossible to express).
	checkConfigured := mi.configuredPrefixCheckContext(ctx, before)
	resolved, err := mi.resolveTrackPrefixContext(ctx, &entry, absPath, identity, nil, checkConfigured, before, &candidate)
	if err != nil {
		return nil, err
	}
	prefix, cfg := resolved.prefix, resolved.cfg
	if resolved.ownership.registeredPrefix != "" {
		return nil, nil
	}
	mi.mu.RLock()
	hook := mi.onRepoTracked
	mi.mu.RUnlock()

	if hook != nil {
		hook(prefix, absPath)
	}

	return &preparedTrackRepo{
		entry:           entry,
		absPath:         absPath,
		identity:        identity,
		prefix:          prefix,
		cfg:             cfg,
		checkConfigured: checkConfigured,
	}, nil
}

// trackPreparedRepoSourceCtx consumes a nonnil preparation for this attempt.
// The coordinated second deduplication remains the authority to install it.
func (mi *MultiIndexer) trackPreparedRepoSourceCtx(
	ctx context.Context, prepared *preparedTrackRepo, content source.ContentSource,
) (*IndexResult, error) {
	entry := prepared.entry
	absPath := prepared.absPath
	identity := prepared.identity
	prefix := prepared.prefix
	cfg := prepared.cfg
	checkConfigured := prepared.checkConfigured
	var err error

	// Every repo is prefixed, including the first one. There is no
	// repo-count gate here any more: a lone repo is just the first tracked
	// repo, so one ID scheme covers the whole graph whether the workspace
	// holds one repo or twenty. Gating on the count produced two schemes for
	// one graph, and every consumer that keyed on ownership — per-repo
	// counters, scope filters, the nodes_by_repo partial index, warm-restart
	// mtime lookups — had to carry a branch for the unprefixed shape.
	idx := mi.newPerRepoIndexerForMutation(ctx, cfg.Index)
	idx.SetRepoPrefix(prefix)
	setTrackContentSource(idx, content)
	// Workspace / project slugs stamped on every node. Resolution
	// order (highest priority first): RepoEntry.Workspace from the
	// global config (lets users pin OSS repos without committing a
	// `.gortex.yaml`) → `.gortex.yaml::workspace` → repoPrefix
	// (default). resolveWorkspaceID encodes the precedence; the
	// WorkspaceID-keyed contract registry and the boundary-enforced
	// matcher both consume the result.
	entryCopy := entry
	mi.applyRepoSlugGrants(idx, &entryCopy, cfg, prefix, absPath)

	var result *IndexResult
	installed := false
	err = mi.coordinateRepositoryTopologyMutation(ctx, idx, func() error {
		// Construction can precede a queued batch transition. Once the stable
		// lane and transition generation are held, reapply the authoritative mode.
		batchMode := mi.reapplyBatchModeForMutation(idx)
		finishTopologyMutation := mi.beginRepositoryTopologyMutation(ctx)
		topologyChanged := false
		defer func() { finishTopologyMutation(topologyChanged) }()

		// A concurrent track for the same resolved prefix — or for the same
		// directory through a case/Unicode spelling that resolved to another
		// prefix lane — may have completed while this caller waited.
		ownership, collisionErr := mi.observePrefixOwnership(ctx, prefix, absPath)
		if collisionErr != nil {
			return collisionErr
		}
		if ownership.registeredPrefix != "" {
			return nil
		}
		if err := checkConfigured(prefix, absPath); err != nil {
			return err
		}
		if err := mi.checkTrackStoreSpace(ctx, idx, absPath, content); err != nil {
			return err
		}
		finishRecovery, recoveryErr := idx.trackRecoveryStart(ctx)
		if recoveryErr != nil {
			return recoveryErr
		}
		topologyChanged = true
		if batchMode.deferResolve {
			mi.batchTracks.Add(1)
			defer mi.batchTracks.Add(-1)
		}

		var indexErr error
		result, indexErr = idx.indexCtxRaw(ctx, absPath)
		finishRecovery(ctx, indexErr)
		if indexErr != nil {
			return fmt.Errorf("indexing %s: %w", absPath, indexErr)
		}
		if result == nil {
			return fmt.Errorf("indexing %s returned a nil result", absPath)
		}
		result.RepoPrefix = prefix

		fileMtimes := idx.publishFileMtimes()
		// Restore the winner's config after any competing prefix resolution.
		_, publish := mi.configMgr.PrepareWorkspaceConfig(prefix, absPath, nil)
		isWorktree := ResolveWorktree(absPath).IsWorktree
		mi.mu.Lock()
		publish(prefix)
		mi.repos[prefix] = &RepoMetadata{
			RepoPrefix:    prefix,
			RootPath:      absPath,
			Identity:      identity,
			LastIndexTime: time.Now(),
			FileCount:     result.FileCount,
			NodeCount:     result.NodeCount,
			EdgeCount:     result.EdgeCount,
			ParseErrors:   result.Errors,
			FileMtimes:    fileMtimes,

			IsWorktree: isWorktree,
		}
		mi.indexers[prefix] = idx
		mi.releaseBoundRecoveryRelationsLocked(prefix, idx)
		recordRecoveryOwnerCapture(ctx, prefix, idx)
		mi.setLiveContractWorkspace(prefix, idx.contractWorkspace)
		mi.mu.Unlock()
		installed = true
		// The exists check above holds the stable lane, so this is the
		// repository's first registration, never a rewrite of an entry.
		mi.markRepoRegistered(prefix, absPath)
		mi.runCrossRepoResolveFiles(mi.npmConsumerFilesForRepoContext(ctx, prefix))

		// Add to global config.
		entry.Path = absPath
		mi.recordTrackedRepo(entry)

		// Skip the per-repo contract reconcile when batching: it walks every
		// edge in the shared graph to evict stale EdgeMatches and rebuilds
		// the matcher across every indexer, so paying it once per repo on a
		// warmup over 100+ repos is O(R · E). The batch caller runs it once
		// after the loop (RunGlobalResolve does this for daemon warmup).
		if !batchMode.deferGlobalPasses {
			mi.ReconcileContractEdges()
			if err := mi.postPublishGoModules(ctx, idx, true); err != nil {
				mi.logger.Warn("post-publish Go module follow-up", zap.Error(err))
			}
		}
		return nil
	})
	if !installed {
		idx.Close()
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// awaitWarmupWAL is the WAL boundary for warmup and durable drains. Tests
// inject a refusal here without having to pin a real reader for 30 seconds.
var awaitWarmupWAL = (*store_sqlite.Store).AwaitWarmupWAL

// ReconcileRepoCtx registers a repo that already has nodes in the graph
// (typically restored from a daemon snapshot) and brings it back into
// agreement with the filesystem without a full re-index. priorMtimes
// carries the mtimes recorded at the time the snapshot was taken;
// IncrementalReindexPaths uses them to detect files that changed offline
// (re-indexes) and files that were deleted offline (evicts).
//
// Falls back to TrackRepoCtx when the repo is not yet tracked AND no
// prior mtimes are available — in that case there's nothing to
// reconcile against and a full index is the correct path.
func (mi *MultiIndexer) ReconcileRepoCtx(ctx context.Context, entry config.RepoEntry, priorMtimes map[string]int64) (*IndexResult, error) {
	before := identityDeadline(ctx)
	start := time.Now()
	setupTiming := mi.startReconcilePhase(mi.logger, entry.Name, "repository_setup",
		zap.Int("prior_files", len(priorMtimes)))
	defer setupTiming.abort()

	absPath, err := filepath.Abs(entry.Path)
	if err != nil {
		return nil, fmt.Errorf("resolving path %s: %w", entry.Path, err)
	}
	// Normalise the volume (upper-case a Windows drive letter) to converge
	// with os.Getwd's convention. Cosmetic; never touches the basename.
	absPath = pathkey.NormalizeVolume(absPath)
	statCtx, cancelStat := context.WithDeadline(ctx, before)
	candidate := mi.prefixStats.observe(statCtx, absPath)
	cancelStat()
	if candidate.err != nil {
		if errors.Is(candidate.err, os.ErrNotExist) {
			return nil, fmt.Errorf("path does not exist: %s: %w", absPath, candidate.err)
		}
		return nil, fmt.Errorf("cannot inspect repository path %s: %w", absPath, candidate.err)
	}
	if candidate.info == nil || !candidate.info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", absPath)
	}
	entry, err = mi.resolveConfiguredTrackAnchor(ctx, entry, absPath, before)
	if err != nil {
		return nil, err
	}
	if entry.Path != absPath {
		absPath = entry.Path
		statCtx, cancel := context.WithDeadline(ctx, before)
		candidate = mi.prefixStats.observe(statCtx, absPath)
		cancel()
		if candidate.err != nil || candidate.info == nil || !candidate.info.IsDir() {
			return nil, fmt.Errorf("%w: configured root changed during alias admission", errPrefixIdentityUnknown)
		}
	}
	identity, err := DetectIdentity(absPath)
	if err != nil {
		return nil, fmt.Errorf("detecting identity for %s: %w", absPath, err)
	}

	// Resolve the prefix (honouring git-worktree instancing) and load the
	// per-repo `.gortex.yaml` before the already-tracked check. Mirrors
	// TrackRepoCtx so a worktree instance keeps its derived prefix on the
	// reconcile path too; config can change between sessions and warmup-
	// time reconcile runs after a daemon restart.
	checkConfigured := mi.configuredPrefixCheckContext(ctx, before)
	resolved, ownershipErr := mi.resolveTrackPrefixContext(ctx, &entry, absPath, identity, nil, checkConfigured, before, &candidate)
	prefix, cfg := resolved.prefix, resolved.cfg
	setupTiming.complete(ownershipErr, zap.String("prefix", prefix))
	if ownershipErr != nil {
		var collision *PrefixCollisionError
		if errors.As(ownershipErr, &collision) {
			mi.logCollision(collision)
			return nil, repositoryCollisionSkip(ownershipErr)
		}
		return nil, ownershipErr
	}
	if resolved.ownership.registeredPrefix != "" {
		return nil, nil
	}

	// Fall back to full TrackRepoCtx when we have no prior mtimes:
	// there's nothing meaningful to reconcile against, and
	// an incremental pass would treat every file as stale, producing
	// the same duplicate-writes problem we're fixing. entry.Name is
	// already pinned by resolveTrackPrefix, so the fallback reproduces
	// the same prefix.
	if len(priorMtimes) == 0 {
		result, err := mi.TrackRepoCtx(ctx, entry)
		return result, repositoryCollisionSkip(err)
	}

	// Prefix unconditionally, as TrackRepoCtx does — see the note there.
	restoreTiming := mi.startReconcilePhase(mi.logger, prefix, "indexer_restore")
	defer restoreTiming.abort()
	idx := mi.newPerRepoIndexerForMutation(ctx, cfg.Index)
	idx.SetRepoPrefix(prefix)
	entryCopy := entry
	mi.applyRepoSlugGrants(idx, &entryCopy, cfg, prefix, absPath)
	idx.SetRootPath(absPath)
	// The project name shapes every symbol's search text. Only a whole index
	// detects it, and a restored repository does not run one.
	idx.projectName = search.DetectProjectName(absPath)
	idx.SetFileMtimes(priorMtimes)
	if store, ok := mi.graph.(*store_sqlite.Store); ok {
		waitCtx := store_sqlite.WithStartupWALWait(ctx, func() bool { return idx.repositoryMutations().editQueued() })
		idx.warmupWriteBoundary = func() error { return awaitWarmupWAL(store, waitCtx) }
		defer func() {
			if idx.warmupWriteBoundary != nil {
				idx.warmupWriteBoundary = nil
			}
		}()
	}
	restoreTiming.complete(nil)

	var result *IndexResult
	installed := false
	admissionTiming := mi.startReconcilePhase(mi.logger, prefix, "topology_admission")
	defer admissionTiming.abort()
	err = mi.coordinateRepositoryTopologyMutation(ctx, idx, func() error {
		admissionTiming.complete(nil)
		admittedSetupTiming := mi.startReconcilePhase(mi.logger, prefix, "admitted_setup")
		defer admittedSetupTiming.abort()
		// Construction can precede a queued batch transition. Once the stable
		// lane and transition generation are held, reapply the authoritative mode.
		batchMode := mi.reapplyBatchModeForMutation(idx)
		finishTopologyMutation := mi.beginRepositoryTopologyMutation(ctx)
		topologyChanged := false
		defer func() { finishTopologyMutation(topologyChanged) }()

		// Snapshot restoration may race another admission for this prefix or
		// the same directory through a case/Unicode spelling on another lane.
		// Recheck both identities only after owning the stable lane.
		ownership, ownershipErr := mi.observePrefixOwnership(ctx, prefix, absPath)
		if ownershipErr != nil {
			var collision *PrefixCollisionError
			if errors.As(ownershipErr, &collision) {
				mi.logCollision(collision)
				return repositoryCollisionSkip(ownershipErr)
			}
			return ownershipErr
		}
		if ownership.registeredPrefix != "" {
			return nil
		}
		if collision := checkConfigured(prefix, absPath); collision != nil {
			mi.logCollision(collision)
			return repositoryCollisionSkip(collision)
		}
		topologyChanged = true

		// Choose the reconcile strategy from a census of what changed on disk
		// while the daemon was down. Scoped incremental is the default: re-index
		// only the changed files and evict only the deleted ones, leaving the
		// rest of the already-persisted graph untouched. A whole-repo re-track
		// (IndexCtx — which evicts and re-parses every file, then bulk-drains)
		// is reserved for cases where scoped replacement is not worth it: churn is
		// a large fraction of the repo, or an operator forced it via
		// GORTEX_WARMUP_FULL_RETRACK. A failed census falls back to the preserving
		// full-root incremental path. A repo with zero changes and a current
		// extractor-version snapshot returns directly from an authoritative
		// non-Merkle census instead of repeating the same full-tree walk in the
		// incremental pipeline.
		var (
			receipt *graph.MutationReceipt
			batch   *reparsePendingEnrichmentBatch
			route   string
		)
		// fullRetrack is the whole-repo re-track — the ONE place FullRetrack is
		// stamped. StaleFileCount keeps its honest incremental-work meaning (0
		// here) because the changed-file set is not enumerated on this path, so
		// callers must key "did this repo change" off FullRetrack instead.
		fullRetrack := func() (*IndexResult, error) {
			retrackCtx := withReplacementIndex(ctx)
			// Mark the repository rebuilding before the evict step, so its
			// refusals name this rebuild and its progress for the whole
			// evict-to-publish window. Publication or a failed job ends it.
			if rebuild := mi.BeginRepoRebuild(absPath); rebuild != nil {
				retrackCtx = progress.WithReporter(retrackCtx, teeReporter{rebuild, progress.FromContext(retrackCtx)})
			}
			r, e := idx.indexCtxRaw(retrackCtx, absPath)
			if e == nil && r != nil {
				r.FullRetrack = true
			}
			return r, e
		}
		admittedSetupTiming.complete(nil)
		changed, deleted, detected, censusErr := idx.changedSinceMtimesCensus(absPath)
		churn := len(changed) + len(deleted)
		priorCount := len(priorMtimes)
		forceFull := os.Getenv("GORTEX_WARMUP_FULL_RETRACK") == "1"
		manifestOnly := churn > 0
		for _, relPath := range append(append([]string(nil), changed...), deleted...) {
			absChangedPath := filepath.Join(absPath, filepath.FromSlash(relPath))
			if !idx.isIncrementalContractManifest(absChangedPath) {
				manifestOnly = false
				break
			}
		}
		applyTiming := mi.startReconcilePhase(mi.logger, prefix, "apply",
			zap.Int("changed_files", len(changed)), zap.Int("deleted_files", len(deleted)),
			zap.Bool("force_full", forceFull), zap.Bool("census_failed", censusErr != nil))
		defer applyTiming.abort()
		// Durable work-outstanding records outrank the census: they exist
		// precisely because a kill can leave every mtime current over a
		// repository whose replacement, first index or deferred passes never
		// finished (work_outstanding.go). A record whose automatic recovery
		// has stopped forces nothing; it stays for status and the log.
		marker := idx.markerRouteAtBoot()
		idx.logMarkerRoute(marker)
		finishRecovery := func(context.Context, error) {}
		if marker.counted() {
			finishRecovery = beginMarkerRecovery(idx.repoWorkStoreFor(idx.graph), marker.row, idx.logger)
		}
		recoveryReason := ""
		// Only the full-root pass reads a language again whose extractor
		// version changed. It takes the files changed meanwhile along.
		versionsStale := len(idx.extractorVersionStaleLangSet()) > 0
		switch {
		case marker.fullRetrack:
			// Ahead of a failed census too: the preserving full-root
			// incremental pass re-parses only stale files and cannot refill
			// rows a cut-short replacement evicted.
			route = "full_retrack"
			recoveryReason = marker.reason
			result, err = fullRetrack()
		case censusErr != nil:
			// A partial filesystem census cannot safely authorize replacement:
			// preserve rows below unreadable paths through the existing
			// full-root incremental pipeline.
			route = "incremental"
			result, receipt, batch, err = idx.incrementalReindexPathsWithReceipt(absPath, nil, true)
		case forceFull:
			route = "full_retrack"
			result, err = fullRetrack()
		case churn == 0 && !marker.resumeFirstIndex && !idx.merkleEnabled() && !versionsStale && idx.censusResolutionCurrent(absPath):
			route = "census_noop"
			result, err = idx.cleanCensusResult(ctx, detected, start)
		case churn == 0:
			// The mtime census cannot prove a Merkle-enabled repository clean:
			// a missing baseline or extractor-salt change still requires the
			// content-addressed full-tree incremental check. A non-Merkle
			// repository also comes here for stale extractor versions or unknown
			// or changed resolution inputs, neither of which touches source mtimes.
			route = "incremental"
			result, receipt, batch, err = idx.incrementalReindexPathsWithReceipt(absPath, nil, true)
		case manifestOnly && (idx.merkleEnabled() || versionsStale):
			// Keep the Merkle baseline repository-wide; a scoped tree would
			// replace it with the manifest-only projection.
			route = "incremental"
			result, receipt, batch, err = idx.incrementalReindexPathsWithReceipt(absPath, nil, true)
		case manifestOnly:
			// Root contract manifests are not part of the source-file count, so
			// one changed go.mod must not look like >40% source churn in a tiny
			// repository. The scoped refresh records its mtime and converges.
			route = "scoped"
			result, receipt, batch, err = idx.incrementalReindexPathsWithReceiptMode(absPath, append(changed, deleted...), incrementalPathMode{detectDeletions: true, forceExplicitFiles: true})
		case priorCount > 0 && churn*100 > priorCount*40:
			route = "full_retrack"
			result, err = fullRetrack()
		case versionsStale:
			route = "incremental"
			result, receipt, batch, err = idx.incrementalReindexPathsWithReceipt(absPath, nil, true)
		default:
			route = "scoped"
			result, receipt, batch, err = idx.incrementalReindexPathsWithReceiptMode(absPath, append(changed, deleted...), incrementalPathMode{detectDeletions: true, forceExplicitFiles: true})
		}
		applyTiming.complete(err, zap.String("route", route))
		finishRecovery(ctx, err)
		if err != nil {
			return fmt.Errorf("reconciling %s: %w", absPath, err)
		}
		if result == nil {
			return fmt.Errorf("reconciling %s returned a nil result", absPath)
		}
		switch {
		case marker.resumeFirstIndex && !result.FullRetrack:
			// The census route resumed a cut-short first index; publish its
			// end, which the cut-short index never reached.
			owed, pubErr := idx.finishFirstIndexResume(ctx, absPath, result, batchMode.deferResolve)
			if pubErr != nil {
				return fmt.Errorf("reconciling %s: %w", absPath, pubErr)
			}
			result.RearmedDeferredPasses = owed
		case len(marker.rearm) > 0 && !result.FullRetrack:
			if marker.row.HasPass(graph.DeferredPassModules) {
				// The reconciled graph already holds the imports. Only the
				// manifests need reading, with no workspace pass to re-arm.
				if err := idx.extractExternalModules(); err != nil {
					// Keep the marker for the next start without blocking registration.
					mi.logger.Warn("indexer: restoring module links failed",
						zap.String("repo", prefix), zap.Error(err))
				} else {
					idx.clearDeferredPass(graph.DeferredPassModules)
				}
				marker.rearm = withoutPass(marker.rearm, graph.DeferredPassModules)
			}
			// Deferred passes owed without a re-parse: the batch caller
			// counts the repository as changed so its passes run again.
			result.RearmedDeferredPasses = append([]string(nil), marker.rearm...)
		}
		publishTiming := mi.startReconcilePhase(mi.logger, prefix, "publish_and_catchup", zap.String("route", route))
		defer publishTiming.abort()
		// A scoped snapshot reconcile cannot derive its total from the walked
		// scope. Its post-mutation tracked count is the repository-wide baseline.
		if idx.totalDetected == 0 {
			idx.totalDetected = result.FileCount
		}
		result.RepoPrefix = prefix

		fileMtimes := idx.publishFileMtimes()
		idx.warmupWriteBoundary = nil
		// Restore the winner's config after any competing prefix resolution.
		_, publish := mi.configMgr.PrepareWorkspaceConfig(prefix, absPath, nil)
		isWorktree := ResolveWorktree(absPath).IsWorktree
		mi.mu.Lock()
		publish(prefix)
		mi.repos[prefix] = &RepoMetadata{
			RepoPrefix:    prefix,
			RootPath:      absPath,
			Identity:      identity,
			LastIndexTime: time.Now(),
			FileCount:     result.FileCount,
			NodeCount:     result.NodeCount,
			EdgeCount:     result.EdgeCount,
			ParseErrors:   result.Errors,
			FileMtimes:    fileMtimes,

			IsWorktree: isWorktree,
		}
		mi.indexers[prefix] = idx
		mi.releaseBoundRecoveryRelationsLocked(prefix, idx)
		recordRecoveryOwnerCapture(ctx, prefix, idx)
		mi.setLiveContractWorkspace(prefix, idx.contractWorkspace)
		mi.mu.Unlock()
		installed = true
		mi.markRepoRegistered(prefix, absPath)

		// Warm routes other than census_noop (which restores via
		// cleanCensusResult) and full_retrack (which publishes via
		// indexCtxRaw) never publish to the vector channel, leaving a
		// daemon with a durable corpus serving text-only (#790).
		// Restore the durable corpus so the shared search backend
		// carries the hybrid on every warm route.
		if mi.embedder != nil && route != "census_noop" && route != "full_retrack" {
			restored, rErr := idx.restoreDurableVectorBackend(ctx, mi.graph)
			switch {
			case rErr != nil:
				mi.logger.Warn("durable vector restore after warm reconcile failed",
					zap.String("repo", prefix), zap.String("route", route), zap.Error(rErr))
			case restored:
				mi.logger.Info("restored durable vector corpus after warm reconcile",
					zap.String("repo", prefix), zap.String("route", route))
			}
		}

		entry.Path = absPath
		mi.recordTrackedRepo(entry)

		// A restored incremental route parsed against an Indexer that was not yet
		// registered. Once registration makes it visible to the shared resolver,
		// consume its receipt and exact derived plan through this MultiIndexer.
		// Parallel warmup deliberately defers both tails to its later workspace
		// resolve/global phases. A full retrack already ran its own resolve/derived
		// pipeline and only needs the existing cross-repository contract reconcile.
		if !result.FullRetrack && !batchMode.deferResolve {
			mi.resolveIncrementalRepoMutation(prefix, result, receipt, batch)
			if !batchMode.deferGlobalPasses {
				idx.observeIncrementalCatchup("derived", result.DerivedInvalidation.Files)
				mi.runIncrementalDerivedPassesTopologyHeld(context.Background(), map[string]DerivedInvalidationPlan{
					prefix: result.DerivedInvalidation,
				})
			}
		} else if result.FullRetrack {
			if !batchMode.deferResolve {
				mi.runCrossRepoResolveFiles(mi.npmConsumerFilesForRepoContext(ctx, prefix))
			}
			if !batchMode.deferGlobalPasses {
				if err := mi.postPublishGoModules(ctx, idx, false); err != nil {
					mi.logger.Warn("post-publish Go module follow-up", zap.Error(err))
				}
				mi.ReconcileContractEdges()
			}
		}
		if batch != nil {
			batch.resolution.warm = batchMode.deferResolve && (result.StaleFileCount > 0 || result.DeletedFileCount > 0)
			if batch.resolution.warm && receipt != nil && receipt.Complete {
				// Parallel warmup skips the normal receipt tail. A file that now
				// re-exports a type no longer declares its methods' names.
				batch.resolution.vanished = vanishedReceiptNames(mi.graph, receipt)
			}
			if err := idx.finishResolutionPass(batch.resolution); err != nil {
				return err
			}
		}

		publishTiming.complete(nil)
		// Total includes nested phase timings: do not sum it with them.
		reconciledFields := []zap.Field{
			zap.String("prefix", prefix),
			zap.String("route", route),
			zap.Int("changed", len(changed)),
			zap.Int("deleted", len(deleted)),
			zap.Bool("full_retrack", result.FullRetrack),
			zap.Int("stale_files_reindexed", result.StaleFileCount),
			zap.Duration("elapsed", time.Since(start)),
		}
		if recoveryReason != "" {
			reconciledFields = append(reconciledFields, zap.String("reason", recoveryReason))
		}
		if len(result.RearmedDeferredPasses) > 0 {
			reconciledFields = append(reconciledFields, zap.Strings("rearmed_passes", result.RearmedDeferredPasses))
		}
		mi.logger.Info("daemon: reconciled repo from snapshot", reconciledFields...)
		if len(changed) > 0 || len(deleted) > 0 {
			mi.logger.Debug("daemon: reconcile changed-file census",
				zap.String("prefix", prefix),
				zap.Strings("changed", firstNStrings(changed, 5)),
				zap.Strings("deleted", firstNStrings(deleted, 5)))
		}
		topologyChanged = incrementalTopologyChanged(result)
		return nil
	})
	if !installed {
		idx.Close()
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// firstNStrings returns at most the first n elements of s — used to cap the
// changed/deleted samples in the reconcile debug log so a large-churn repo
// does not dump thousands of paths into the log line.
func firstNStrings(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ReconcileAll runs the modern full-tree pipeline on every tracked repo. Used by
// the daemon's periodic janitor to catch files whose mutations slipped
// past fsnotify — inotify watch limits, NFS / SMB mounts, kernel event
// queue overflow, or daemon downtime where edits happened while nobody
// was listening. Cheap on steady-state repos (one filepath.WalkDir +
// per-file os.Stat per repo), and correctness is self-healing: whatever
// was missed gets picked up on the next tick.
//
// Returns a map of prefix → IndexResult for logging / metrics. Errors
// per repo are logged and do not abort the rest of the sweep — a broken
// permission bit on one repo should not starve reconciliation on the
// others.
func (mi *MultiIndexer) ReconcileAll() map[string]*IndexResult {
	return mi.ReconcileAllCtx(context.Background())
}

// ReconcileAllCtx is ReconcileAll with cooperative cancellation between
// repositories and while waiting for each repository mutation lane.
func (mi *MultiIndexer) ReconcileAllCtx(ctx context.Context) map[string]*IndexResult {
	mi.mu.RLock()
	prefixes := make([]string, 0, len(mi.indexers))
	for prefix := range mi.indexers {
		prefixes = append(prefixes, prefix)
	}
	mi.mu.RUnlock()
	sort.Strings(prefixes)

	results := make(map[string]*IndexResult, len(prefixes))
	for _, prefix := range prefixes {
		if ctx != nil {
			select {
			case <-ctx.Done():
				return results
			default:
			}
		}

		mi.mu.RLock()
		idx := mi.indexers[prefix]
		meta := mi.repos[prefix]
		mi.mu.RUnlock()
		if idx == nil || meta == nil || meta.RootPath == "" {
			continue
		}

		// A nil scope is an explicit full-tree reconciliation. Admission goes
		// through the stable prefix lane, so watcher/Git/MCP requests arriving
		// during discovery advance the dirty generation and run once more after
		// this pass. The coordinator executor owns resolution, metadata, and
		// exact derived invalidation; no shared batch flags can leak to another
		// repository's concurrent mutation.
		coordinator, current := mi.repositoryMutationCoordinatorForSnapshot(prefix, meta, idx)
		if !current {
			continue
		}
		result, err := coordinator.reconcile(ctx, nil)
		if err == errRepositoryMutationCoordinatorClosed {
			continue
		}
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return results
			}
			mi.logger.Warn("janitor: reconcile failed",
				zap.String("prefix", prefix), zap.Error(err))
			continue
		}
		results[prefix] = result
		if result != nil && (result.StaleFileCount > 0 || result.DeletedFileCount > 0) {
			mi.logger.Info("janitor: reconciled repo",
				zap.String("prefix", prefix),
				zap.Int("stale_files_reindexed", result.StaleFileCount),
				zap.Int("deleted_files_evicted", result.DeletedFileCount))
		}
	}
	return results
}

// UntrackRepo evicts a repo from the graph and removes it from config.
func (mi *MultiIndexer) UntrackRepo(repoPrefix string) (int, int) {
	defer mi.scheduleSlugReconcile()
	nodesRemoved, edgesRemoved, err := mi.untrackRepoChecked(
		context.Background(), repoPrefix, false,
		func(meta *RepoMetadata) error {
			if meta == nil || meta.RootPath == "" || mi.configMgr == nil {
				return nil
			}
			removed, err := mi.configMgr.Global().RemoveRepoAndSaveIfPresent(meta.RootPath)
			if err == nil && removed {
				mi.logger.Info("config: removed tracked repo", zap.String("root", meta.RootPath), zap.String("cause", "untrack"), zap.String("caller", "UntrackRepo"))
			}
			return err
		},
	)
	if err != nil {
		mi.logger.Error("repository untrack remains pending",
			zap.String("prefix", repoPrefix), zap.Error(err))
	}
	return nodesRemoved, edgesRemoved
}

// GetMetadata returns the metadata for a specific repo, or nil if not found.
func (mi *MultiIndexer) GetMetadata(repoPrefix string) *RepoMetadata {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	return mi.repos[repoPrefix]
}

// FileMtimes returns an owned copy of the repository's committed mtime
// snapshot. Internal poller and daemon paths use the immutable RepoMetadata
// snapshot directly; this public accessor keeps callers from mutating it.
func (mi *MultiIndexer) FileMtimes(repoPrefix string) map[string]int64 {
	mi.mu.RLock()
	meta := mi.repos[repoPrefix]
	if meta == nil {
		mi.mu.RUnlock()
		return nil
	}
	published := meta.FileMtimes
	mi.mu.RUnlock()

	out := make(map[string]int64, len(published))
	for path, mtime := range published {
		out[path] = mtime
	}
	return out
}

// AllMetadata returns a copy of all repo metadata.
func (mi *MultiIndexer) AllMetadata() map[string]*RepoMetadata {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	out := make(map[string]*RepoMetadata, len(mi.repos))
	for k, v := range mi.repos {
		out[k] = v
	}
	return out
}

// IsMultiRepo returns true when more than one repo is tracked.
func (mi *MultiIndexer) IsMultiRepo() bool {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	return len(mi.repos) > 1
}

// RepoForFile returns the repo prefix for a given file path by checking
// which repo root contains it. Returns empty string if no match.
func (mi *MultiIndexer) RepoForFile(filePath string) string {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return ""
	}

	mi.mu.RLock()
	defer mi.mu.RUnlock()

	// The shared resolver does one complete lexical pass before its
	// canonical fallback, so the common path performs no filesystem I/O even
	// when many unrelated repositories precede the matching one.
	return mi.bestRepoPrefixForPathLocked(absPath)
}

// GetIndexer returns the Indexer for a specific repo prefix, or nil.
func (mi *MultiIndexer) GetIndexer(repoPrefix string) *Indexer {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	return mi.indexers[repoPrefix]
}

type grepRepoJob struct {
	prefix string
	idx    *Indexer
}

func (mi *MultiIndexer) grepRepoJobs(repoAllow map[string]bool) []grepRepoJob {
	if mi == nil {
		return nil
	}
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	capHint := len(mi.indexers)
	if repoAllow != nil {
		capHint = len(repoAllow)
	}
	jobs := make([]grepRepoJob, 0, capHint)
	for prefix, idx := range mi.indexers {
		if idx == nil {
			continue
		}
		if repoAllow != nil && !repoAllow[prefix] {
			continue
		}
		jobs = append(jobs, grepRepoJob{prefix: prefix, idx: idx})
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].prefix < jobs[j].prefix })
	return jobs
}

func singleAllowedRepo(repoAllow map[string]bool) (string, bool) {
	if repoAllow == nil {
		return "", false
	}
	var only string
	count := 0
	for prefix, allowed := range repoAllow {
		if !allowed {
			continue
		}
		only = prefix
		count++
	}
	return only, count == 1
}

func stampGrepMatchPaths(prefix string, hits []trigram.Match) []trigram.Match {
	if prefix == "" {
		return hits
	}
	for i := range hits {
		hits[i].Path = prefix + "/" + hits[i].Path
	}
	return hits
}

func capGrepMatches(matches []trigram.Match, limit int) []trigram.Match {
	if limit > 0 && len(matches) > limit {
		return matches[:limit]
	}
	return matches
}

// GrepText fans out a trigram-accelerated literal search across every
// tracked per-repo Indexer and returns the union, capped at limit.
// Match paths are re-stamped from repo-root-relative to repo-prefixed
// (e.g. "internal/foo.go" → "gortex/internal/foo.go") so callers can
// route hits back to the right working tree without consulting the
// MultiIndexer afterwards. A non-positive limit returns every match.
// Returns nil when no per-repo indexer can serve the query — the
// single-Indexer path (Indexer.GrepText) is used by callers without a
// MultiIndexer.
func (mi *MultiIndexer) GrepText(ctx context.Context, query string, limit int) []trigram.Match {
	return capGrepMatches(mi.GrepTextForReposPaths(ctx, query, nil, nil, nil, limit), limit)
}

// GrepTextForRepos is the scoped variant of GrepText. When repoAllow is
// non-nil, only those repo prefixes are searched. perRepoLimit caps each
// searched repo independently; the returned union is intentionally not
// globally capped so callers can apply path / graph-scope filters first.
func (mi *MultiIndexer) GrepTextForRepos(ctx context.Context, query string, repoAllow map[string]bool, perRepoLimit int) []trigram.Match {
	return mi.GrepTextForReposPaths(ctx, query, repoAllow, nil, nil, perRepoLimit)
}

// GrepTextForReposPaths is GrepTextForRepos with an in-search path
// restriction applied inside each per-repo search BEFORE that repo's
// perRepoLimit cut, so a repo whose unscoped head is all out-of-scope
// files still contributes its in-scope matches (issue #827).
//
// sharedPathPrefixes are repo-relative forward-slash prefixes every
// searched repo applies. perRepoPathPrefixes routes repo-qualified
// filters ("alpha/pkg/sub" — the spelling every graph tool returns) to
// that repo alone as repo-relative remainders, so a repo-prefixed path
// no longer fans out to every repo and zeroes the result there (#845).
// A repo's effective set is the union of both; an empty string inside a
// repo's set means the whole repo (unscoped). nil sets mean unscoped.
func (mi *MultiIndexer) GrepTextForReposPaths(ctx context.Context, query string, repoAllow map[string]bool, sharedPathPrefixes []string, perRepoPathPrefixes map[string][]string, perRepoLimit int) []trigram.Match {
	if mi == nil || query == "" {
		return nil
	}
	if prefix, ok := singleAllowedRepo(repoAllow); ok {
		idx := mi.GetIndexer(prefix)
		if idx == nil {
			return nil
		}
		prefixes, inScope := EffectivePathPrefixes(prefix, sharedPathPrefixes, perRepoPathPrefixes)
		if !inScope {
			return nil
		}
		return stampGrepMatchPaths(prefix, idx.GrepTextPaths(ctx, query, prefixes, perRepoLimit))
	}

	// Per-repo cap mirrors the caller's page size when set. The caller
	// applies the final cap after any path / graph-scope filters, so a
	// repo outside those filters cannot consume the page first. Zero /
	// negative means no per-repo cap (let each searcher return everything).
	jobs := mi.grepRepoJobs(repoAllow)
	out := make([]trigram.Match, 0, len(jobs)*8)
	for _, j := range jobs {
		prefixes, inScope := EffectivePathPrefixes(j.prefix, sharedPathPrefixes, perRepoPathPrefixes)
		if !inScope {
			continue
		}
		hits := j.idx.GrepTextPaths(ctx, query, prefixes, perRepoLimit)
		if len(hits) == 0 {
			continue
		}
		// Trigram emits forward-slash repo-relative paths. Stamp the repo
		// prefix so downstream tools (resolveGraphPath, path-prefix filters)
		// see the same shape they get from the graph nodes.
		out = append(out, stampGrepMatchPaths(j.prefix, hits)...)
	}
	return out
}

// EffectivePathPrefixes resolves one repo's in-search path restriction
// and whether the repo participates in the search at all. The bool is
// false — skip the repo — when every filter is repo-qualified (shared
// is empty) and none of them names this repo: searching it unscoped
// would fan hits into rawMatches that the post-filter then drops,
// inflating the count and tripping a false _truncated_by_limit on a
// complete result (#845 round-2 review). An empty string in the repo's
// qualified set (a filter naming the repo itself, e.g. `path: alpha`)
// makes the repo unscoped — the filter selects the whole repo. A repo
// with no qualified entry applies just the shared set; a repo WITH a
// qualified entry applies the union, matching the additive semantics
// of the expanded post-filter.
func EffectivePathPrefixes(repo string, shared []string, perRepo map[string][]string) ([]string, bool) {
	if len(perRepo) == 0 {
		return shared, true
	}
	own, ok := perRepo[repo]
	if !ok || len(own) == 0 {
		if len(shared) == 0 {
			return nil, false
		}
		return shared, true
	}
	for _, p := range own {
		if p == "" {
			return nil, true
		}
	}
	out := make([]string, 0, len(shared)+len(own))
	out = append(out, shared...)
	out = append(out, own...)
	return out, true
}

// GrepRegexp fans out a trigram-accelerated regex search across every
// tracked per-repo Indexer and returns the union, capped at limit.
// Mirrors GrepText: match paths are re-stamped from repo-root-relative
// to repo-prefixed so downstream tools route hits back to the right
// working tree. pathPrefix, when non-empty, restricts the scan to
// files under that prefix on each indexer. A pattern that does not
// compile in any indexer is reported once; per-indexer errors after
// the first compile are otherwise treated as no-match.
func (mi *MultiIndexer) GrepRegexp(ctx context.Context, pattern, pathPrefix string, limit int) ([]trigram.Match, error) {
	hits, err := mi.GrepRegexpForRepos(ctx, pattern, pathPrefix, nil, limit)
	if err != nil {
		return nil, err
	}
	return capGrepMatches(hits, limit), nil
}

// GrepRegexpPaths is GrepRegexp restricted to repo-relative
// forward-slash path prefixes, matched on segment boundaries and
// applied inside each per-repo search BEFORE the limit cut (#845).
// Empty prefixes mean unscoped.
func (mi *MultiIndexer) GrepRegexpPaths(ctx context.Context, pattern string, pathPrefixes []string, limit int) ([]trigram.Match, error) {
	return mi.GrepRegexpForReposPaths(ctx, pattern, nil, pathPrefixes, nil, limit)
}

// GrepRegexpForRepos is the scoped variant of GrepRegexp. repoAllow and
// perRepoLimit have the same semantics as GrepTextForRepos.
func (mi *MultiIndexer) GrepRegexpForRepos(ctx context.Context, pattern, pathPrefix string, repoAllow map[string]bool, perRepoLimit int) ([]trigram.Match, error) {
	if mi == nil || pattern == "" {
		return nil, nil
	}
	if prefix, ok := singleAllowedRepo(repoAllow); ok {
		idx := mi.GetIndexer(prefix)
		if idx == nil {
			return nil, nil
		}
		hits, err := idx.GrepRegexp(ctx, pattern, pathPrefix, perRepoLimit)
		if err != nil {
			return nil, err
		}
		return stampGrepMatchPaths(prefix, hits), nil
	}

	jobs := mi.grepRepoJobs(repoAllow)
	out := make([]trigram.Match, 0, len(jobs)*8)
	for _, j := range jobs {
		hits, err := j.idx.GrepRegexp(ctx, pattern, pathPrefix, perRepoLimit)
		if err != nil {
			// First compile error short-circuits — the pattern is the
			// caller's fault and won't compile in any other indexer
			// either (the trigram searcher uses the same regexp engine).
			return nil, err
		}
		if len(hits) == 0 {
			continue
		}
		out = append(out, stampGrepMatchPaths(j.prefix, hits)...)
	}
	return out, nil
}

// GrepRegexpForReposPaths is GrepRegexpForRepos with the in-search path
// restriction GrepTextForReposPaths applies to literal searches:
// sharedPathPrefixes and perRepoPathPrefixes have the same union and
// whole-repo ("") semantics, and the restriction lands BEFORE each
// repo's perRepoLimit cut — so "Closes #827" holds for regexp queries
// too, not just literals (#845). When every filter is repo-qualified,
// a repo none of them names is skipped outright, not searched
// unscoped (see EffectivePathPrefixes).
func (mi *MultiIndexer) GrepRegexpForReposPaths(ctx context.Context, pattern string, repoAllow map[string]bool, sharedPathPrefixes []string, perRepoPathPrefixes map[string][]string, perRepoLimit int) ([]trigram.Match, error) {
	if mi == nil || pattern == "" {
		return nil, nil
	}
	if prefix, ok := singleAllowedRepo(repoAllow); ok {
		idx := mi.GetIndexer(prefix)
		if idx == nil {
			return nil, nil
		}
		prefixes, inScope := EffectivePathPrefixes(prefix, sharedPathPrefixes, perRepoPathPrefixes)
		if !inScope {
			return nil, nil
		}
		hits, err := idx.GrepRegexpPaths(ctx, pattern, prefixes, perRepoLimit)
		if err != nil {
			return nil, err
		}
		return stampGrepMatchPaths(prefix, hits), nil
	}

	jobs := mi.grepRepoJobs(repoAllow)
	out := make([]trigram.Match, 0, len(jobs)*8)
	for _, j := range jobs {
		prefixes, inScope := EffectivePathPrefixes(j.prefix, sharedPathPrefixes, perRepoPathPrefixes)
		if !inScope {
			continue
		}
		hits, err := j.idx.GrepRegexpPaths(ctx, pattern, prefixes, perRepoLimit)
		if err != nil {
			// First compile error short-circuits — the pattern is the
			// caller's fault and won't compile in any other indexer
			// either (the trigram searcher uses the same regexp engine).
			return nil, err
		}
		if len(hits) == 0 {
			continue
		}
		out = append(out, stampGrepMatchPaths(j.prefix, hits)...)
	}
	return out, nil
}

// IndexerForFile routes an absolute path to the per-repo Indexer that
// owns it. Returns (nil, "") when no tracked repo contains the path.
// Used by the MCP overlay middleware to find the right Indexer for a
// pushed file when constructing the per-request overlay layer.
func (mi *MultiIndexer) IndexerForFile(absPath string) (*Indexer, string) {
	prefix := mi.RepoForFile(absPath)
	if prefix == "" {
		return nil, ""
	}
	return mi.GetIndexer(prefix), prefix
}

// ResolveFilePath takes a repo-prefixed relative path (e.g. "ade/internal/foo.go")
// and returns the absolute filesystem path by looking up the repo's root directory.
// Returns empty string if the repo prefix is not found.
func (mi *MultiIndexer) ResolveFilePath(prefixedPath string) string {
	mi.mu.RLock()
	defer mi.mu.RUnlock()

	bestPrefix, meta := mi.graphFileRepoLocked(prefixedPath)
	if bestPrefix == "" {
		// No known prefix leads this path. Graph paths are always prefixed,
		// so this is a caller-supplied repo-relative path — an agent naming
		// `internal/foo.go` without the prefix. With exactly one tracked
		// repo that is unambiguous, so anchor it there; with several it is
		// genuinely ambiguous and must fail closed.
		if meta := mi.loneRepoLocked(); meta != nil && meta.RootPath != "" {
			return filepath.Join(meta.RootPath, prefixedPath)
		}
		return ""
	}
	return filepath.Join(meta.RootPath, strings.TrimPrefix(prefixedPath, bestPrefix+"/"))
}

// Walk whole graph-path segments from the innermost repository out. The caller
// holds mi.mu; no metadata copy or filesystem lookup is needed.
func (mi *MultiIndexer) graphFileRepoLocked(file string) (string, *RepoMetadata) {
	for {
		i := strings.LastIndexByte(file, '/')
		if i <= 0 {
			return "", nil
		}
		file = file[:i]
		if meta := mi.repos[file]; meta != nil {
			return file, meta
		}
	}
}

// RepoPrefixes returns the set of registered repo prefixes. The returned
// slice is a snapshot — safe to retain and iterate concurrently with
// other multi-indexer operations. Order is unspecified; callers that
// need stability should sort.
func (mi *MultiIndexer) RepoPrefixes() []string {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	prefixes := make([]string, 0, len(mi.repos))
	for prefix := range mi.repos {
		prefixes = append(prefixes, prefix)
	}
	return prefixes
}

// RepoRoot returns the local filesystem root for the given repo prefix.
// ok is true only when the prefix is registered AND meta.RootPath is non-empty.
// Caller is responsible for joining repo-relative file paths against the root.
//
// The empty prefix resolves to the lone registered repo when exactly one is
// tracked: single-repo mode indexes nodes without a repo prefix (see
// indexSingleRepo) while registering its metadata under the repo's real
// prefix, so every node the single-repo indexer mints carries RepoPrefix=""
// — refusing the empty prefix would orphan all of them. With two or more
// repos the empty prefix is ambiguous and stays a miss.
func (mi *MultiIndexer) RepoRoot(repoPrefix string) (string, bool) {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	if repoPrefix == "" {
		if meta := mi.loneRepoLocked(); meta != nil && meta.RootPath != "" {
			return meta.RootPath, true
		}
		return "", false
	}
	meta, ok := mi.repos[repoPrefix]
	if !ok || meta == nil || meta.RootPath == "" {
		return "", false
	}
	return meta.RootPath, true
}

// loneRepoLocked returns the metadata of the only registered repo when
// exactly one repo is tracked, and nil otherwise. Caller must hold mi.mu.
//
// This is what makes an unqualified path resolve: with one tracked repo
// there is no ambiguity about which repo `internal/foo.go` means, so agents
// (and hooks, and the review pack) can keep naming files without first
// learning the prefix. With two or more repos the same path IS ambiguous and
// callers must fail closed rather than pick one.
//
// It used to additionally require that the repo had been indexed unprefixed,
// because a lone repo's nodes then carried raw relative paths and the
// provenance check kept stale unprefixed nodes from a departed repo from
// resolving against the wrong checkout. Every repo is prefixed now, so there
// is no second ID shape to disambiguate and the repo count is the whole
// question.
func (mi *MultiIndexer) loneRepoLocked() *RepoMetadata {
	if len(mi.repos) != 1 {
		return nil
	}
	for _, meta := range mi.repos {
		if meta != nil {
			return meta
		}
	}
	return nil
}

// LinkedWorktreeRoots returns the on-disk roots of every tracked linked
// git worktree that shares its .git common directory with the checkout
// at mainRepoPath — i.e. the worktree siblings of that main repo. The
// query is keyed on the resolved MainRepoPath so it matches whether the
// caller passes a main checkout or one of its worktrees.
//
// Used by the edit-tool file resolver: because all worktrees of one
// repo reuse a single index identity, a repo-relative path can resolve
// against a sibling checkout. When the resolved file belongs to a
// linked worktree, the resolver re-roots the write there so an edit
// lands in the worktree's copy rather than the main checkout's.
func (mi *MultiIndexer) LinkedWorktreeRoots(mainRepoPath string) []string {
	if mainRepoPath == "" {
		return nil
	}
	wantMain := resolvedMainRepo(mainRepoPath)

	mi.mu.RLock()
	defer mi.mu.RUnlock()
	var out []string
	for _, meta := range mi.repos {
		if meta == nil || meta.RootPath == "" || !meta.IsWorktree {
			continue
		}
		if resolvedMainRepo(meta.RootPath) == wantMain {
			out = append(out, meta.RootPath)
		}
	}
	return out
}

// resolvedMainRepo resolves a checkout path to its repo's main worktree
// root with symlinks evaluated. ResolveWorktree derives the main path
// two different ways — filepath.Abs for a main checkout vs git's
// canonicalized `commondir` for a linked worktree — and on platforms
// where the temp / home tree is a symlink (macOS /var -> /private/var)
// those two forms differ for the same repo. Evaluating symlinks on the
// result gives one stable identity that both inputs agree on.
func resolvedMainRepo(path string) string {
	main := ResolveWorktree(path).MainRepoPath
	if resolved, err := filepath.EvalSymlinks(main); err == nil {
		return resolved
	}
	return main
}

// MergedContractRegistry combines contract registries from all per-repo
// indexers into a single registry. In multi-repo mode each repo's indexer
// runs extractContracts independently; this merges the results.
func (mi *MultiIndexer) MergedContractRegistry() *contracts.Registry {
	mi.mu.RLock()
	defer mi.mu.RUnlock()

	merged := contracts.NewRegistry()
	for repoPrefix, idx := range mi.indexers {
		cr := idx.ContractRegistry()
		if cr == nil {
			continue
		}
		// Re-stamp the workspace/project slugs from the indexer
		// alongside the repo prefix on merge. The contracts already
		// carry these slugs from
		// their source registry, but AddAllScoped is idempotent (skips
		// non-empty existing values) so this stays correct even if a
		// future code path forgets the stamp on first insert.
		merged.AddAllScoped(cr.All(), repoPrefix, idx.WorkspaceID(), idx.ProjectID())
	}
	return merged
}

// attachInlinedShapes folds the field shape of each contract's
// response_type / request_type into the contract's Meta so the
// dashboard can render the expanded field list. Targets contracts
// where the type has been resolved to a graph node ID (contains
// "::") AND the type node has a shape stored in its Meta.
//
// Type-shape extraction normally runs in commitContracts via
// snapshotContractShapes + inlineEnvelopeShapes — but those passes
// run during the initial extract and miss contracts added later by
// InlineWrappers. This is the post-inline equivalent: it doesn't
// re-extract shapes (the type nodes already have them from
// snapshotContractShapes if they were referenced anywhere), it just
// attaches them to the new contract entries.
func (mi *MultiIndexer) attachInlinedShapes(cr *contracts.Registry, g graph.Store) {
	idsToTouch := map[string]bool{}
	typeIDs := map[string]struct{}{}
	bareTypeNames := map[string]struct{}{}
	collectType := func(raw any) {
		value, _ := raw.(string)
		if value == "" {
			return
		}
		if strings.Contains(value, "::") {
			typeIDs[value] = struct{}{}
		} else {
			bareTypeNames[value] = struct{}{}
		}
	}
	for _, c := range cr.All() {
		if c.Meta == nil {
			continue
		}
		for _, key := range []string{"response_type", "request_type"} {
			if v, _ := c.Meta[key].(string); v != "" && strings.Contains(v, "::") {
				idsToTouch[c.ID] = true
			}
			collectType(c.Meta[key])
		}
		if env, ok := c.Meta["response_envelope"].([]map[string]any); ok && len(env) > 0 {
			// Touch any contract that has an envelope, even when
			// the rows still carry bare type names — the loop below
			// upgrades them. Otherwise we skip them and lose the
			// shape attachment for sibling-file types.
			idsToTouch[c.ID] = true
			for _, row := range env {
				collectType(row["type"])
			}
		}
	}
	fullIDs := make([]string, 0, len(typeIDs))
	for id := range typeIDs {
		fullIDs = append(fullIDs, id)
	}
	resolvedNodes := g.GetNodesByIDs(fullIDs)
	bareNames := make([]string, 0, len(bareTypeNames))
	for name := range bareTypeNames {
		bareNames = append(bareNames, name)
	}
	bareCandidates := g.FindNodesByNames(bareNames)
	srcCache := map[string][]byte{}
	shapeUpdates := map[string]*graph.Node{}
	resolveShape := func(typeID string) any {
		if typeID == "" || !strings.Contains(typeID, "::") {
			return nil
		}
		node := resolvedNodes[typeID]
		if node == nil {
			return nil
		}
		if node.Kind != graph.KindType && node.Kind != graph.KindInterface {
			return nil
		}
		if node.Meta == nil {
			node.Meta = map[string]any{}
		}
		if shape, ok := node.Meta["shape"]; ok && shape != nil {
			return shape
		}
		// Lazy-extract: snapshotContractShapes only walks types
		// referenced by the initial bulk extract. Types referenced
		// ONLY by wrapper-inlined contracts need this fallback or
		// their fields stay unread.
		src := srcCache[node.FilePath]
		if src == nil {
			data, ok := mi.readNodeSource(node)
			if !ok {
				srcCache[node.FilePath] = []byte{}
				return nil
			}
			src = data
			srcCache[node.FilePath] = src
		}
		if len(src) == 0 {
			return nil
		}
		extracted := contracts.ExtractShape(node.FilePath, src, node.StartLine, node.EndLine)
		if extracted == nil {
			return nil
		}
		node.Meta["shape"] = extracted
		shapeUpdates[node.ID] = node
		return extracted
	}
	for id := range idsToTouch {
		items := cr.ByID(id)
		changed := false
		for i := range items {
			if items[i].Meta == nil {
				continue
			}
			// Top-level request/response type shapes.
			for _, pair := range []struct{ typeKey, shapeKey string }{
				{"response_type", "response_shape"},
				{"request_type", "request_shape"},
			} {
				if _, has := items[i].Meta[pair.shapeKey]; has {
					continue
				}
				typeID, _ := items[i].Meta[pair.typeKey].(string)
				if shape := resolveShape(typeID); shape != nil {
					items[i].Meta[pair.shapeKey] = shape
					changed = true
				}
			}
			// Envelope rows — upgrade bare type names to graph IDs
			// (so the shape lookup hits) and attach shapes.
			if env, ok := items[i].Meta["response_envelope"].([]map[string]any); ok && len(env) > 0 {
				envChanged := false
				for ri, row := range env {
					typeID, _ := row["type"].(string)
					// Upgrade bare type name → graph ID when the
					// in-file resolveTypeInFile pass left it bare
					// (the type lives in a sibling file).
					if typeID != "" && !strings.Contains(typeID, "::") {
						matches := bareCandidates[typeID]
						var resolved string
						for _, n := range matches {
							if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
								continue
							}
							// Callers hold mi.mu (read).
							if !mi.contractTypeVisibleLocked(n, items[i].RepoPrefix) {
								continue
							}
							resolved = n.ID
							resolvedNodes[n.ID] = n
							if items[i].RepoPrefix != "" && strings.HasPrefix(n.ID, items[i].RepoPrefix+"/") {
								break // prefer same-repo
							}
						}
						if resolved != "" {
							env[ri]["type"] = resolved
							typeID = resolved
							envChanged = true
						}
					}
					if _, has := row["shape"]; has {
						continue
					}
					if shape := resolveShape(typeID); shape != nil {
						env[ri]["shape"] = shape
						envChanged = true
					}
				}
				if envChanged {
					items[i].Meta["response_envelope"] = env
					changed = true
				}
			}
		}
		if changed {
			cr.ReplaceByID(id, items)
		}
	}
	if len(shapeUpdates) > 0 {
		nodes := make([]*graph.Node, 0, len(shapeUpdates))
		for _, node := range shapeUpdates {
			nodes = append(nodes, node)
		}
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
		g.AddBatch(nodes, nil)
	}
}

// readNodeSource returns the source bytes of the file the node lives
// in, resolving the repo prefix to a real disk path via tracked-repo
// metadata. Mirrors wrapperSourceReader's path-resolution dance.
func (mi *MultiIndexer) readNodeSource(node *graph.Node) ([]byte, bool) {
	if node == nil || node.FilePath == "" {
		return nil, false
	}
	rel := node.FilePath
	if node.RepoPrefix != "" {
		meta := mi.GetMetadata(node.RepoPrefix)
		if meta == nil || meta.RootPath == "" {
			return nil, false
		}
		rel = strings.TrimPrefix(rel, node.RepoPrefix+"/")
		data, err := readFileWithinRoot(meta.RootPath, filepath.Join(meta.RootPath, rel))
		if err != nil {
			return nil, false
		}
		return data, true
	}
	for _, m := range mi.AllMetadata() {
		data, err := readFileWithinRoot(m.RootPath, filepath.Join(m.RootPath, rel))
		if err == nil {
			return data, true
		}
	}
	return nil, false
}

// wrapperSourceReader returns a SourceReader closure that maps a graph
// node back to its on-disk bytes by joining the node's repo-relative
// FilePath with the repo's RootPath from MultiIndexer metadata. In
// single-repo mode (no RepoPrefix on nodes) the indexer's sole root is
// used. Read results are memoized inside the closure so multi-caller
// wrappers don't trigger N disk reads per file.
func (mi *MultiIndexer) wrapperSourceReader() contracts.SourceReader {
	cache := make(map[string][]byte)
	miss := make(map[string]struct{})

	// root is the repository the path was joined onto; a path whose real
	// location has left it is not read. An empty root (the absolute-path
	// test fallback below) confines nothing.
	readFile := func(root, absPath string) ([]byte, bool) {
		if b, ok := cache[absPath]; ok {
			return b, true
		}
		if _, skipped := miss[absPath]; skipped {
			return nil, false
		}
		b, err := readFileWithinRoot(root, absPath)
		if err != nil {
			miss[absPath] = struct{}{}
			return nil, false
		}
		cache[absPath] = b
		return b, true
	}

	return func(n *graph.Node) ([]byte, bool) {
		if n == nil || n.FilePath == "" {
			return nil, false
		}
		// Multi-repo case: strip "<repo-prefix>/" from the FilePath and
		// join with the repo's recorded root.
		if n.RepoPrefix != "" {
			meta := mi.GetMetadata(n.RepoPrefix)
			if meta == nil || meta.RootPath == "" {
				return nil, false
			}
			rel := strings.TrimPrefix(n.FilePath, n.RepoPrefix+"/")
			return readFile(meta.RootPath, filepath.Join(meta.RootPath, rel))
		}
		// Single-repo fallback: a node without a RepoPrefix carries its
		// path relative to the sole indexer root. Try each known repo
		// root since the single-repo path wraps through indexSingleRepo.
		for _, meta := range mi.AllMetadata() {
			if b, ok := readFile(meta.RootPath, filepath.Join(meta.RootPath, n.FilePath)); ok {
				return b, true
			}
		}
		// Last resort: treat FilePath as already absolute (tests).
		return readFile("", n.FilePath)
	}
}

// ReconcileContractEdges walks the merged contract registry, runs the
// consumer↔provider matcher, and writes the results into the graph as
// EdgeMatches edges pointing from consumer-contract nodes to their matched
// provider-contract nodes. Every call evicts the prior set of EdgeMatches
// first so the edges stay in sync with the current contract view; that's
// correct after track / untrack / re-index / watcher re-scan. Returns the
// number of match edges added so callers can log or test the effect.
//
// This is what makes get_call_chain traverse service boundaries: without a
// persisted contract→contract edge, the matcher's result is only visible
// via the `contracts check` tool and traversals stop at each service's
// boundary.
func (mi *MultiIndexer) ReconcileContractEdges() int {
	_, added := mi.reconcileContractEdgesTracked()
	return added
}

func (mi *MultiIndexer) reconcileContractEdgesTracked() (changed bool, added int) {
	if mi.contractCoreRuntime.Load() != nil {
		return false, 0
	}
	// Serialise the whole pass: the evict-then-mint of EdgeMatches, topic
	// edges, and the bridge subgraph spans many non-atomic store writes,
	// and several goroutines call this concurrently (see reconcileMu).
	mi.reconcileMu.Lock()
	defer mi.reconcileMu.Unlock()

	g := mi.Graph()
	if g == nil {
		return false, 0
	}

	// reconcileMu excludes other reconciles; it says nothing about a resolve.
	// A resolve pass mutates To / Kind / Origin on the *Edge values the store
	// already holds and only then hands them to ReindexEdges, so on the
	// in-memory backend every edge pointer this pass walks is live memory a
	// concurrent ResolveAll is writing. ResolveMutex is the only thing
	// ordering those writes, so every whole-graph derived pass takes it —
	// clone detection, test edges, capability edges — and so must this one.
	g.ResolveMutex().Lock()
	defer g.ResolveMutex().Unlock()

	// Replace the three derived edge generations with one backend delete. The
	// old collect+RemoveEdge loops opened one SQLite mutation per relationship.
	evicted := graph.EvictEdgesByKinds(g, []graph.EdgeKind{
		graph.EdgeMatches,
		graph.EdgeProducesTopic,
		graph.EdgeConsumesTopic,
	})

	merged := mi.MergedContractRegistry()
	if merged == nil {
		return evicted > 0, 0
	}

	// Inline HTTP wrapper callers (T2.4). Codebases that route every
	// endpoint through a helper like `request(path, ...)` produce one
	// parametric consumer contract per wrapper at extraction time —
	// useless for matching. InlineWrappers walks incoming call edges
	// of each wrapper, re-reads the caller's source, and emits a
	// specific consumer contract per literal path. The returned
	// contracts are also persisted into their owning repo's per-repo
	// registry so subsequent `contracts list`/`check` calls see them
	// (MergedContractRegistry rebuilds fresh each call and would
	// otherwise lose them).
	inlined := contracts.InlineWrappers(merged, g, mi.wrapperSourceReader())
	if len(inlined) > 0 {
		mi.mu.RLock()
		for _, c := range inlined {
			if c.RepoPrefix == "" {
				continue
			}
			idx, ok := mi.indexers[c.RepoPrefix]
			if !ok {
				continue
			}
			cr := idx.ContractRegistry()
			if cr == nil {
				continue
			}
			// Skip if the same contract is already persisted —
			// ReconcileContractEdges runs on every repo change, and
			// appending the same inlined contract on every pass would
			// blow up the registry with duplicates. Compare on the
			// Registry.All() dedupe key.
			alreadyPersisted := false
			for _, existing := range cr.ByID(c.ID) {
				if existing.SymbolID == c.SymbolID &&
					existing.FilePath == c.FilePath &&
					existing.Role == c.Role {
					alreadyPersisted = true
					break
				}
			}
			if !alreadyPersisted {
				cr.Add(c)
			}
		}
		mi.mu.RUnlock()

		// Wrapper-inlined contracts arrive AFTER commitContracts ran
		// its UpgradeBareTypeRefs pass, so their response_type /
		// request_type still carries bare names like "ToolInfo".
		// Re-run the upgrade against the merged graph so downstream
		// snapshotContractShapes finds the type node and the
		// dashboard sees fields instead of a string.
		mi.mu.RLock()
		registries := make([]*contracts.Registry, 0, len(mi.indexers))
		bareTypeNames := map[string]struct{}{}
		for _, idx := range mi.indexers {
			cr := idx.ContractRegistry()
			if cr == nil {
				continue
			}
			registries = append(registries, cr)
			for _, contract := range cr.All() {
				if contract.Meta == nil {
					continue
				}
				for _, key := range []string{"request_type", "response_type"} {
					name, _ := contract.Meta[key].(string)
					if name != "" && !strings.Contains(name, "::") {
						bareTypeNames[name] = struct{}{}
					}
				}
			}
		}
		names := make([]string, 0, len(bareTypeNames))
		for name := range bareTypeNames {
			names = append(names, name)
		}
		lookup := mi.contractTypeLookupLocked(mi.graph.FindNodesByNames(names))
		for _, cr := range registries {
			cr.UpgradeBareTypeRefs(lookup)
		}
		// UpgradeBareTypeRefs leaves names with ≥2 candidates alone
		// (e.g. a TS app declaring `DashboardSnapshot` in both
		// `lib/schema.ts` and `lib/types.ts`). disambiguateBareTypesViaImports
		// re-reads the consumer's source, parses its `import` lines,
		// and picks the candidate whose graph FilePath matches an
		// imported module. Runs before attachInlinedShapes so the
		// shape attachment sees fully-qualified IDs.
		mi.disambiguateBareTypesViaImportsBatch(registries, mi.graph)
		// Now that response_type / request_type point at real graph
		// nodes, fold each referenced type's shape (struct fields)
		// into the contract's Meta so the dashboard renders the
		// expanded field list instead of just the type name. Mirrors
		// what snapshotContractShapes + inlineEnvelopeShapes do for
		// initially-extracted contracts.
		for _, cr := range registries {
			mi.attachInlinedShapes(cr, mi.graph)
		}
		mi.mu.RUnlock()
	}

	// Bind provider-contract SymbolIDs that came from spec files
	// (.proto for gRPC, OpenAPI YAML/JSON for HTTP). Without this
	// step the matcher finds pairs but the bridge-emission check
	// below skips them because provider SymbolID is empty. Must run
	// before Match so Match sees the updated records.
	contracts.BindProviderSymbols(merged, g)

	result := contracts.Match(merged)
	// Track which topic nodes we've already materialised so the loop
	// emits one node per (broker, topic) bucket even when a topic has
	// fan-out across many consumers. The dedupe key is the topic
	// node's ID — its repo-prefix is already encoded in Contract.ID.
	topicNodes := make(map[string]struct{})
	var reconcileNodes []*graph.Node
	var reconcileEdges []*graph.Edge
	for _, m := range result.Matched {
		// Connect the consumer's enclosing symbol directly to the
		// provider's enclosing symbol. Contract nodes in the graph are
		// deduped by Contract.ID, so a provider and a consumer that share
		// the same ID collapse into one node — a contract→contract edge
		// would be a self-loop. Symbol→symbol bypasses that and gives
		// get_call_chain the traversal it needs: saveTuck (extension) →
		// Handler.CreateTuck (core-api).
		if m.Provider.SymbolID == "" || m.Consumer.SymbolID == "" {
			continue
		}
		if m.Provider.SymbolID == m.Consumer.SymbolID {
			continue
		}
		reconcileEdges = append(reconcileEdges, &graph.Edge{
			From:            m.Consumer.SymbolID,
			To:              m.Provider.SymbolID,
			Kind:            graph.EdgeMatches,
			FilePath:        m.Consumer.FilePath,
			Line:            m.Consumer.Line,
			Confidence:      1.0,
			ConfidenceLabel: "EXTRACTED",
			Origin:          graph.OriginASTResolved,
			CrossRepo:       m.CrossRepo,
		})
		added++

		// Materialise the broker topic node + producer/consumer
		// edges. Only fires for ContractTopic matches; HTTP / gRPC /
		// WS / GraphQL / env contracts fall through with just the
		// EdgeMatches edge above.
		if m.Provider.Type == contracts.ContractTopic {
			appendTopicEdges(m, topicNodes, &reconcileNodes, &reconcileEdges)
		}
	}
	if len(reconcileNodes) > 0 || len(reconcileEdges) > 0 {
		g.AddBatch(reconcileNodes, reconcileEdges)
	}

	// Persist the matched contract groups as the bridge subgraph: one
	// KindContractBridge node per group plus EdgeBridges fan-out to
	// the participating contract nodes. The pass evicts the previous
	// bridge generation internally, so it stays idempotent across
	// reconciles and drops bridges whose contracts disappeared.
	bridges := MaterializeContractBridges(g, result.Matched)

	// Topic nodes whose producer and consumer edges all evaporated
	// since the previous reconcile remain in the graph as leaf
	// nodes — Graph has no public RemoveNode and the next reconcile
	// upserts them anyway. A topic that lost every callsite is an
	// invisible-but-harmless cost (a single KindTopic node with no
	// neighbors). Worth revisiting if topic churn ever bloats the
	// graph; in the meantime we lean on EvictRepo / EvictFile to
	// reclaim memory when a whole repo's topic vocabulary changes.
	return evicted > 0 || len(reconcileEdges) > 0 || bridges > 0, added
}

// appendTopicEdges stages one topic match into the reconciliation generation.
// The caller publishes all nodes and edges with one AddBatch after matching,
// avoiding one node write plus two edge transactions per match on SQLite.
func appendTopicEdges(
	m contracts.CrossLink,
	topicNodes map[string]struct{},
	nodes *[]*graph.Node,
	edges *[]*graph.Edge,
) {
	// Trust the matcher to bucket only same-broker contracts together
	// because Contract.ID already includes the broker token; if the
	// broker isn't on the provider Meta, fall through to the contract
	// ID's middle segment so the node carries something useful.
	broker, _ := m.Provider.Meta["broker"].(string)
	topicName, _ := m.Provider.Meta["topic"].(string)
	if broker == "" || topicName == "" {
		// Defensive fallback — extract from the Contract.ID shape
		// `topic::<broker>::<name>`. If the ID isn't structured we
		// skip rather than emit a node with an unidentifiable broker
		// (such an edge would be misleading in cross-broker queries).
		broker2, name2, ok := parseTopicContractID(m.Provider.ID)
		if !ok {
			return
		}
		if broker == "" {
			broker = broker2
		}
		if topicName == "" {
			topicName = name2
		}
	}

	topicID := m.Provider.ID // canonical: topic::<broker>::<name>
	if _, ok := topicNodes[topicID]; !ok {
		topicNodes[topicID] = struct{}{}
		// Preserve any existing node (a prior reconcile may have
		// created it) but always refresh Meta so a broker rename
		// isn't sticky across reconciles. AddNode in this codebase
		// is upsert-style — see graph.Graph.AddNode.
		*nodes = append(*nodes, &graph.Node{
			ID:          topicID,
			Kind:        graph.KindTopic,
			Name:        topicName,
			FilePath:    m.Provider.FilePath,
			Language:    "contract",
			RepoPrefix:  m.Provider.RepoPrefix,
			WorkspaceID: m.Provider.EffectiveWorkspace(),
			ProjectID:   m.Provider.EffectiveProject(),
			Meta: map[string]any{
				"broker": broker,
				"name":   topicName,
			},
		})
	}

	*edges = append(*edges, &graph.Edge{
		From:            m.Provider.SymbolID,
		To:              topicID,
		Kind:            graph.EdgeProducesTopic,
		FilePath:        m.Provider.FilePath,
		Line:            m.Provider.Line,
		Confidence:      1.0,
		ConfidenceLabel: "EXTRACTED",
		Origin:          graph.OriginASTResolved,
		CrossRepo:       false,
		Meta: map[string]any{
			"broker": broker,
		},
	})
	*edges = append(*edges, &graph.Edge{
		From:            m.Consumer.SymbolID,
		To:              topicID,
		Kind:            graph.EdgeConsumesTopic,
		FilePath:        m.Consumer.FilePath,
		Line:            m.Consumer.Line,
		Confidence:      1.0,
		ConfidenceLabel: "EXTRACTED",
		Origin:          graph.OriginASTResolved,
		CrossRepo:       m.CrossRepo,
		Meta: map[string]any{
			"broker": broker,
		},
	})
}

// parseTopicContractID splits a Contract.ID of the form
// `topic::<broker>::<name>` (or its repo-prefixed counterpart
// `<repo>/topic::<broker>::<name>`) into broker + name. Returns
// ok==false for any other shape so callers can skip ill-formed
// topic contracts rather than fabricate a broker label.
func parseTopicContractID(id string) (broker, name string, ok bool) {
	// Strip any leading repo-prefix segment ("repo/topic::..."). The
	// applyRepoPrefix step prepends `<repo>/` to synthetic IDs of
	// the form `topic::...`, so we look for the inner `topic::`
	// marker rather than splitting on the leading slash.
	idx := strings.Index(id, "topic::")
	if idx < 0 {
		return "", "", false
	}
	rest := id[idx+len("topic::"):]
	sep := strings.Index(rest, "::")
	if sep <= 0 || sep == len(rest)-2 {
		return "", "", false
	}
	return rest[:sep], rest[sep+2:], true
}

// Graph returns the underlying shared graph.
func (mi *MultiIndexer) Graph() graph.Store {
	return mi.graph
}

// SetRemoteStitch enables cross-daemon proxy-edge minting on every
// CrossRepoResolver this MultiIndexer constructs. Called once by the
// daemon entry point when federation.edges.enabled; a nil prober leaves
// the resolvers on read-only federation.
func (mi *MultiIndexer) SetRemoteStitch(prober resolver.RemoteDeclarationProber, budget int) {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	mi.stitchProber = prober
	mi.proxyBudget = budget
}

// applyRemoteStitch wires the proxy-edge mint into a freshly built resolver
// when a prober is installed.
func (mi *MultiIndexer) applyRemoteStitch(cr *resolver.CrossRepoResolver) {
	mi.mu.RLock()
	prober, budget := mi.stitchProber, mi.proxyBudget
	mi.mu.RUnlock()
	if prober != nil {
		cr.EnableRemoteStitch(prober, budget)
	}
}

// Search returns the shared search backend.
func (mi *MultiIndexer) Search() search.Backend {
	return mi.search
}

// canCertifySingleRepoAtRefFacts reports whether a repository's catch-up may
// certify its resolution inputs at its ref-facts write, ahead of cross_repo:
// with one repository and no remote stitching, cross_repo has nothing to bind
// that the master resolve did not, and no cross-repo retry is outstanding.
func (mi *MultiIndexer) canCertifySingleRepoAtRefFacts() bool {
	mi.mu.RLock()
	single := len(mi.repos) <= 1 && len(mi.indexers) <= 1 && mi.stitchProber == nil
	mi.mu.RUnlock()
	return single && !mi.hasPendingMasterRepoRetry.Load() && !mi.hasPendingCrossRepoRetry.Load()
}
