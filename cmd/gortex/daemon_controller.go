package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/blame"
	"github.com/zzet/gortex/internal/churn"
	"github.com/zzet/gortex/internal/cochange"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/coverage"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/killpoint"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/releases"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// realController is the production daemon.Controller implementation. It
// wraps the MultiIndexer and ConfigManager so track/untrack/reload/status
// operations go through the same code paths the current `gortex mcp`
// command uses.
//
// Methods are serialized via a mutex — track/reload can race with status
// otherwise. The mutex is coarse; finer locking is a later optimization.
type realController struct {
	mu sync.Mutex
	// graph is assigned once when the controller is constructed and never
	// reassigned, so reading it requires no synchronisation — and must not
	// take mu. Taking mu for a handle that cannot change bought nothing and
	// cost everything: mu is held for the entire duration of a track /
	// reload / enrichment, so the "cheap probe path" the hooks depend on
	// (SearchSymbols) queued behind minutes of indexing. Measured, the
	// UserPromptSubmit probe exceeded its 800ms budget on 82.6% of turns.
	//
	// Mutating operations still take mu; they serialise indexer work, not
	// this pointer. If this field ever becomes reassignable, it needs an
	// atomic — not mu — for the same reason multiWatcher already uses one.
	graph graph.Store
	// servingGraph is the non-owning withdrawal-filtered handle derived once at
	// controller construction for Status and hook probe reads. When a test
	// constructs a realController literal without setting servingGraph,
	// servingGraphOnce derives it lazily once without per-call Store copies.
	servingGraph         graph.Store
	servingGraphOnce     sync.Once
	servingGraphFallback graph.Store
	indexer              *indexer.Indexer
	multiIndexer         *indexer.MultiIndexer
	configManager        *config.ConfigManager
	// lifecycle owns every checkout lifecycle side effect. It is the same
	// instance the MCP tools drive, so a track over the control socket and a
	// track over MCP leave identical state behind. Nil only in tests that
	// build a controller by hand; the methods that need it say so.
	lifecycle *indexer.CheckoutLifecycle
	// viewMaterializer composes the routed stack a probing path reads. It
	// MUST be the one the rest of the stack materializes through: retirement
	// runs with that instance's lease manager as its in-use predicate, so a
	// probe leasing through a second manager would be invisible to the sweep
	// and could have its generations deleted mid-read. Nil leaves every probe
	// on the base corpus.
	viewMaterializer *graphview.Materializer
	// buildGate is the daemon-wide view-build lane the lifecycle was given
	// (SetBuildGate). Status reads its holder and queues; nil leaves the
	// build-lane block out.
	buildGate *indexer.ViewBuildGate
	// health answers /v1/health, /healthz and the status health block. Nil
	// in controllers built by hand; the status then omits the block.
	health *healthMonitor

	// Probe-only filesystem discovery is coalesced and bounded separately from
	// the controller lock. A stalled mount must not pin a probe or grow workers.
	probeDiscoveryMu sync.Mutex
	probeDiscoveries map[string]*probeCheckoutDiscovery
	probeGitRoot     func(string) (string, bool)

	// probeNudgeMu guards probeNudgedAt alone. It is deliberately not mu: the
	// whole point of the nudge is to be raised from the probe path, which
	// must never queue behind a track / reload / enrichment.
	probeNudgeMu  sync.Mutex
	probeNudgedAt map[string]time.Time
	// topologyNudgeMu owns the event-driven reconciliation single-flight.
	// Filesystem topology events must not share the probe's 30-second rate
	// limiter: the final event can be the removal of the watched directory,
	// so dropping it can leave a stale checkout until the hourly janitor.
	// A running family records one trailing pass, coalescing event bursts
	// without losing their final state.
	topologyNudgeMu sync.Mutex
	topologyNudges  map[string]*topologyNudgeState
	// probeReconcile is the reconciliation a probe asks for when a working
	// copy has no composed view. nil routes to the lifecycle's own per-family
	// path; tests substitute it to observe the debounce.
	probeReconcile func(familyID string)
	// probeActivateCheckout activates one checkout's coordinator when a probe
	// selects a ready, automatic, unrouted working copy. nil in production →
	// the real lifecycle call; a test substitutes it to observe the nudge.
	probeActivateCheckout func(string) bool
	// probeViewBindingRead runs after a probe's binding found a ready route
	// and before MaterializeCheckout reads the route again, with the checkout
	// id. nil in production; a test moves the route inside that window.
	probeViewBindingRead func(ctx context.Context, checkoutID string)
	// A slot owns the watcher before Start, but readers see it only after
	// publication. A non-nil slot with no watcher is the terminal stopped
	// state. Stop can revoke an in-flight start without taking mu or holding
	// a handoff mutex across watcher I/O or callbacks.
	multiWatcher atomic.Pointer[daemonWatcherSlot]
	logger       *zap.Logger

	// liveRouter is the multi-server Router currently wired into the
	// dispatch path (nil for a local-only daemon with no roster).
	// localExecute + publishRouter let ReloadServers build and publish
	// a router live when the first remote is added after startup, or
	// tear it down when the last remote is removed — all without a
	// daemon restart. Guarded by mu.
	liveRouter    *daemon.Router
	localExecute  daemon.LocalExecutor
	publishRouter func(*daemon.Router)

	// onShutdown is invoked by the Shutdown method. Used by the daemon
	// main to flush savings, close the snapshot store, etc.
	//
	// Guarded by its own mutex, deliberately NOT by mu. Shutdown is the
	// one control RPC that has to work when the daemon is at its least
	// healthy, and mu is held for the entire duration of a track / reload /
	// enrichment — minutes on a large workspace. Reading this field under
	// mu made `gortex daemon stop` queue behind exactly the condition it
	// exists to escape.
	shutdownMu sync.Mutex
	onShutdown func() error

	// toolSurface reports the active tool-surface preset + mode and the
	// per-workspace learned-promotion count for `gortex daemon status`.
	// Nil when the MCP server isn't wired (control-only daemon).
	toolSurface func() (preset, mode string, learned int)
	// Immutable before publication; production explicit cochange writes share
	// MCP's cancellation/admission and actual terminal-write ownership.
	maintenance *gortexmcp.Server

	// ready flips to true once references are resolved and the graph is
	// queryable — find_usages / get_callers return complete results from
	// this point. The socket accepts connections before this; queries
	// against not-yet-resolved repos return partial results until ready.
	// warmupSeconds records how long the parse + resolve stage took.
	//
	// enriched flips to true once the slow semantic-enrichment pass and the
	// graph-wide derivation passes finish in the background, after ready.
	// Background timers that must not fight the enrichment pipeline for
	// shard locks (the periodic snapshotter) gate on enriched, not ready.
	// enrichSeconds records the full warmup duration.
	//
	// warmupIncomplete is the other outcome: the warmup tail finished but a
	// startup resolve pass failed, so the daemon serves a queryable graph
	// without claiming enrichment while the failed catch-up is retried. A
	// successful retry moves it to enriched. incompleteReason is the short,
	// client-facing reason. enrichmentPartial is the detail of an enriched
	// warmup whose semantic enrichment did not cover every repository.
	ready             atomic.Bool
	warmupSeconds     atomic.Int64
	enriched          atomic.Bool
	enrichSeconds     atomic.Int64
	warmupIncomplete  atomic.Bool
	incompleteReason  atomic.Pointer[string]
	enrichmentPartial atomic.Pointer[string]

	// lastAggregate is the mutex-guarded half of the last status pass that
	// managed to take mu: the repo table, the workspace rollup and the rest
	// of what the indexer registry decides. A status caller that cannot get
	// mu inside its budget serves this instead of timing out — see Status.
	//
	// Atomic, deliberately not guarded by mu: the entire point of the cache
	// is to be readable while a minutes-long track holds mu.
	lastAggregate atomic.Pointer[statusAggregate]
}

type daemonWatcherSlot struct {
	watcher *indexer.MultiWatcher
	ready   bool
}

// PreflightTrack checks authoritative ownership without indexing, persisting,
// or taking the controller mutation lock. A clear answer grants no registration.
func (c *realController) PreflightTrack(ctx context.Context, p daemon.TrackParams) error {
	if c.multiIndexer == nil || c.lifecycle == nil {
		return fmt.Errorf("checkout lifecycle not initialized")
	}
	return c.lifecycle.PreflightTrack(ctx, config.RepoEntry{
		Path: p.Path, Name: p.Name, Ref: p.Ref, AsWorktree: p.AsWorktree,
	})
}

// Track indexes a new repository and persists it to the global config.
// Path is resolved to an absolute form before the MultiIndexer sees it.
func (c *realController) Track(ctx context.Context, p daemon.TrackParams) (json.RawMessage, error) {
	if c.multiIndexer == nil {
		return nil, fmt.Errorf("multi-repo indexer not initialized")
	}
	absPath, err := filepath.Abs(p.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}
	if c.lifecycle == nil {
		return nil, fmt.Errorf("checkout lifecycle not initialized")
	}
	entry := config.RepoEntry{Path: absPath, Name: p.Name, Ref: p.Ref, AsWorktree: p.AsWorktree, Force: p.Force}
	if err := c.lifecycle.PreflightTrack(ctx, entry); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	// Project association from TrackParams.Project isn't wired yet — the
	// config package doesn't expose an AddRepoToProject helper. Callers
	// who need project scoping can edit ~/.gortex/config.yaml and
	// run `gortex daemon reload`; track from the daemon-v1 surface just
	// adds to the top-level repo list.
	//
	// Everything else — the index, the catalog identity, the CLI tracking
	// intent, the watcher attach, the config flush and the session
	// invalidation — is the shared registration path, so this surface and
	// the MCP tool leave the same state behind.
	result, err := c.lifecycle.Register(ctx, entry, indexer.TrackSourceCLI)
	if err != nil {
		return nil, err
	}
	if result.CatalogErr != nil {
		c.logger.Warn("track: recording the checkout identity failed",
			zap.String("path", absPath), zap.Error(result.CatalogErr))
	}
	if result.AlreadyTracked {
		// Already tracked — idempotent.
		return json.RawMessage(fmt.Sprintf(`{"status":"already_tracked","path":%q}`, absPath)), nil
	}

	return json.Marshal(map[string]any{
		"status":     "tracked",
		"path":       absPath,
		"prefix":     result.Prefix,
		"file_count": result.Index.FileCount,
		"node_count": result.Index.NodeCount,
		"edge_count": result.Index.EdgeCount,
	})
}

// EnrichChurn runs the churn enricher in-process against the daemon's
// graph. We hold c.mu for the duration so a concurrent Track/Untrack
// can't reshape the set of files while the enricher walks them. The
// caller (CLI / git hook) picks the params; an empty Path means "every
// tracked repo", an empty Branch means "resolve each repo's default
// branch from its working tree".
func (c *realController) EnrichChurn(ctx context.Context, p daemon.EnrichChurnParams) (daemon.EnrichChurnResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.graph == nil {
		return daemon.EnrichChurnResult{}, fmt.Errorf("graph not initialized")
	}
	if c.multiIndexer == nil {
		return daemon.EnrichChurnResult{}, fmt.Errorf("multi-repo indexer not initialized")
	}

	// Resolve the set of repo roots the call targets. Empty Path =
	// every tracked repo. A path or prefix narrows to one.
	type target struct {
		prefix string
		root   string
	}
	var targets []target
	want := strings.TrimSpace(p.Path)
	for prefix, meta := range c.multiIndexer.AllMetadata() {
		if want != "" && want != prefix && want != meta.RootPath {
			continue
		}
		targets = append(targets, target{prefix: prefix, root: meta.RootPath})
	}
	if len(targets) == 0 {
		return daemon.EnrichChurnResult{}, fmt.Errorf("no tracked repo matches %q", p.Path)
	}

	started := time.Now()
	var combined daemon.EnrichChurnResult
	for _, t := range targets {
		branch := strings.TrimSpace(p.Branch)
		if branch == "" {
			branch = gitDefaultBranch(t.root)
		}
		if branch == "" {
			c.logger.Warn("enrich churn: no default branch resolved",
				zap.String("prefix", t.prefix), zap.String("root", t.root))
			continue
		}
		out, err := c.beginBaseEnrichment(ctx, gortexmcp.EnrichProducerChurn, t.prefix, t.root)
		if err != nil {
			return daemon.EnrichChurnResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		res, err := churn.EnrichGraph(ctx, out.Store, out.Root, churn.Options{Branch: branch})
		if err != nil {
			out.Abandon()
			return daemon.EnrichChurnResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		superseded, err := out.Settle()
		if err != nil {
			return daemon.EnrichChurnResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		combined.Superseded = combined.Superseded || superseded
		c.logSupersededEnrichment(gortexmcp.EnrichProducerChurn, t.prefix, superseded)
		combined.Files += res.Files
		combined.Symbols += res.Symbols
		combined.Branch = res.Branch
		combined.HeadSHA = res.HeadSHA
	}
	combined.DurationMS = time.Since(started).Milliseconds()
	return combined, nil
}

// EnrichReleases runs the per-file release enricher against the
// daemon's graph. Mirrors EnrichChurn — c.mu is held for the duration,
// targets resolve via the multi-indexer, and an empty Branch lets
// each repo's default branch be resolved on demand (so feature-branch
// tags don't leak into the timeline).
func (c *realController) EnrichReleases(ctx context.Context, p daemon.EnrichReleasesParams) (daemon.EnrichReleasesResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.graph == nil {
		return daemon.EnrichReleasesResult{}, fmt.Errorf("graph not initialized")
	}
	if c.multiIndexer == nil {
		return daemon.EnrichReleasesResult{}, fmt.Errorf("multi-repo indexer not initialized")
	}

	type target struct {
		prefix string
		root   string
	}
	var targets []target
	want := strings.TrimSpace(p.Path)
	for prefix, meta := range c.multiIndexer.AllMetadata() {
		if want != "" && want != prefix && want != meta.RootPath {
			continue
		}
		targets = append(targets, target{prefix: prefix, root: meta.RootPath})
	}
	if len(targets) == 0 {
		return daemon.EnrichReleasesResult{}, fmt.Errorf("no tracked repo matches %q", p.Path)
	}

	started := time.Now()
	var combined daemon.EnrichReleasesResult
	for _, t := range targets {
		branch := strings.TrimSpace(p.Branch)
		if branch == "" {
			branch = gitDefaultBranch(t.root)
			// Empty branch is still legal — releases.EnrichGraphForBranch
			// treats "" as "every tag", which is the right default when
			// no default branch can be resolved (e.g. a clone without
			// origin/HEAD set yet).
		}
		out, err := c.beginBaseEnrichment(ctx, gortexmcp.EnrichProducerReleases, t.prefix, t.root)
		if err != nil {
			return daemon.EnrichReleasesResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		count, err := releases.EnrichGraphForBranch(out.Store, out.Root, t.prefix, branch)
		if err != nil {
			out.Abandon()
			return daemon.EnrichReleasesResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		superseded, err := out.Settle()
		if err != nil {
			return daemon.EnrichReleasesResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		combined.Superseded = combined.Superseded || superseded
		c.logSupersededEnrichment(gortexmcp.EnrichProducerReleases, t.prefix, superseded)
		combined.Files += count
		combined.Branch = branch
	}
	combined.DurationMS = time.Since(started).Milliseconds()
	return combined, nil
}

// enrichTarget is one (prefix, root) pair the enrichers run against.
type enrichTarget struct {
	prefix string
	root   string
}

// resolveEnrichTargets maps the caller-supplied path scope onto the set
// of tracked repos to enrich. An empty path means "every tracked repo";
// a non-empty path narrows to the one repo whose prefix or root matches.
// Returns an error when nothing matches so the control caller gets a
// clear "no tracked repo" message rather than a silent zero-count
// success. Caller must hold c.mu.
func (c *realController) resolveEnrichTargets(path string) ([]enrichTarget, error) {
	if c.graph == nil {
		return nil, fmt.Errorf("graph not initialized")
	}
	if c.multiIndexer == nil {
		return nil, fmt.Errorf("multi-repo indexer not initialized")
	}
	var targets []enrichTarget
	want := strings.TrimSpace(path)
	for prefix, meta := range c.multiIndexer.AllMetadata() {
		if meta == nil || meta.RootPath == "" {
			continue
		}
		if want != "" && want != prefix && want != meta.RootPath {
			continue
		}
		targets = append(targets, enrichTarget{prefix: prefix, root: meta.RootPath})
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no tracked repo matches %q", path)
	}
	return targets, nil
}

// enrichmentAuthority is the one output-generation authority every mutation in
// this process admits through — the same one the MCP tool surface and the
// indexer lanes resolve to.
func (c *realController) enrichmentAuthority() *indexer.OutputGenerationAuthority {
	if c == nil || c.multiIndexer == nil {
		return nil
	}
	return c.multiIndexer.ResolvedOutputGenerationAuthority()
}

// beginBaseEnrichment names this control-socket enrichment's output generation.
//
// The control socket has no request view: `gortex enrich` runs against the
// indexed CORPUS, so it declares generation zero explicitly rather than writing
// base because nothing selected anything else. That declaration is the whole
// point — the write is the same write it always was, but it is now a named
// output with an owner the authority can order and supersede, instead of an
// unattributed mutation of whatever `c.graph` happened to be.
func (c *realController) beginBaseEnrichment(
	ctx context.Context, producer, repoPrefix, root string,
) (*gortexmcp.EnrichmentOutput, error) {
	return gortexmcp.BeginBaseEnrichment(ctx, c.enrichmentAuthority(), c.graph, producer, repoPrefix, root)
}

// logSupersededEnrichment records the one settled outcome that is neither a
// success to count nor a failure to report: the producer wrote everything it
// was going to write, and a newer run of the same producer over the same corpus
// took the authority before this one settled.
//
// It exists so the control socket says exactly what the tool surface says. Both
// doors admit through one authority with one owner key per (producer, corpus),
// BY DESIGN — that is why the producer names are shared constants — so an agent
// running `analyze kind=blame` while a hook runs `gortex enrich blame`
// supersedes one of them every time. The tool surface reports that as
// `superseded: true` beside the counts; this door used to turn it into a hard
// error AND discard the repositories it had already enriched, which is a
// failure mode the pre-item code could not produce.
func (c *realController) logSupersededEnrichment(producer, prefix string, superseded bool) {
	if !superseded || c == nil || c.logger == nil {
		return
	}
	c.logger.Debug("daemon: enrichment superseded by a newer run; its stamps are written",
		zap.String("producer", producer), zap.String("repo", prefix))
}

// EnrichBlame runs the git-blame authorship enricher against the
// daemon's graph. Mirrors EnrichChurn — c.mu is held for the duration
// and targets resolve via the multi-indexer.
//
// Output generation: BASE (generation zero), declared explicitly. The control
// socket serves the corpus; a routed checkout generation is enriched through
// the MCP tool surface, which is where a request view exists.
func (c *realController) EnrichBlame(ctx context.Context, p daemon.EnrichBlameParams) (daemon.EnrichBlameResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	targets, err := c.resolveEnrichTargets(p.Path)
	if err != nil {
		return daemon.EnrichBlameResult{}, err
	}

	started := time.Now()
	var combined daemon.EnrichBlameResult
	for _, t := range targets {
		out, err := c.beginBaseEnrichment(ctx, gortexmcp.EnrichProducerBlame, t.prefix, t.root)
		if err != nil {
			return daemon.EnrichBlameResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		// t.prefix scopes the pass: without it the walk over one repo's root
		// can stamp another repo's identically-pathed nodes.
		count, err := blame.EnrichGraph(out.Store, out.Root, t.prefix)
		if err != nil {
			out.Abandon()
			return daemon.EnrichBlameResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		superseded, err := out.Settle()
		if err != nil {
			return daemon.EnrichBlameResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		combined.Superseded = combined.Superseded || superseded
		c.logSupersededEnrichment(gortexmcp.EnrichProducerBlame, t.prefix, superseded)
		combined.Nodes += count
	}
	combined.DurationMS = time.Since(started).Milliseconds()
	return combined, nil
}

// EnrichCoverage projects the caller-parsed cover-profile segments onto
// the daemon's graph. The CLI parses the profile (the path is relative
// to the caller's cwd, not the daemon's), so the daemon only needs the
// segments and resolves each repo's module path from its working tree.
func (c *realController) EnrichCoverage(ctx context.Context, p daemon.EnrichCoverageParams) (daemon.EnrichCoverageResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	targets, err := c.resolveEnrichTargets(p.Path)
	if err != nil {
		return daemon.EnrichCoverageResult{}, err
	}

	segments := make([]coverage.Segment, len(p.Segments))
	for i, s := range p.Segments {
		segments[i] = coverage.Segment{
			File:      s.File,
			StartLine: s.StartLine,
			EndLine:   s.EndLine,
			NumStmt:   s.NumStmt,
			Count:     s.Count,
		}
	}

	started := time.Now()
	var combined daemon.EnrichCoverageResult
	combined.Segments = len(segments)
	for _, t := range targets {
		out, err := c.beginBaseEnrichment(ctx, gortexmcp.EnrichProducerCoverage, t.prefix, t.root)
		if err != nil {
			return daemon.EnrichCoverageResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		modulePath := coverage.ReadModulePath(out.Root)
		combined.Symbols += coverage.EnrichGraph(out.Store, segments, modulePath)
		superseded, err := out.Settle()
		if err != nil {
			return daemon.EnrichCoverageResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		combined.Superseded = combined.Superseded || superseded
		c.logSupersededEnrichment(gortexmcp.EnrichProducerCoverage, t.prefix, superseded)
	}
	combined.DurationMS = time.Since(started).Milliseconds()
	return combined, nil
}

// EnrichCochange mines co-change edges against the daemon's graph.
// Mirrors EnrichChurn — c.mu is held for the duration and targets
// resolve via the multi-indexer. The repo prefix scopes the file-node
// match in multi-repo graphs.
func (c *realController) EnrichCochange(ctx context.Context, p daemon.EnrichCochangeParams) (daemon.EnrichCochangeResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	targets, err := c.resolveEnrichTargets(p.Path)
	if err != nil {
		return daemon.EnrichCochangeResult{}, err
	}
	started := time.Now()
	var combined daemon.EnrichCochangeResult
	for _, t := range targets {
		if c.maintenance != nil {
			count, superseded, err := c.maintenance.EnrichCochange(ctx, t.prefix, t.root)
			if err != nil {
				return daemon.EnrichCochangeResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
			}
			combined.Edges += count
			combined.Superseded = combined.Superseded || superseded
			c.logSupersededEnrichment(gortexmcp.EnrichProducerCochange, t.prefix, superseded)
			continue
		}
		// A control-only caller still propagates cancellation through the producer.
		out, err := c.beginBaseEnrichment(ctx, gortexmcp.EnrichProducerCochange, t.prefix, t.root)
		if err != nil {
			return daemon.EnrichCochangeResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		count, err := cochange.EnrichGraphContext(ctx, out.Store, out.Root, t.prefix)
		if err != nil {
			out.Abandon()
			return daemon.EnrichCochangeResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		superseded, err := out.Settle()
		if err != nil {
			return daemon.EnrichCochangeResult{}, fmt.Errorf("enrich %s: %w", t.prefix, err)
		}
		combined.Superseded = combined.Superseded || superseded
		c.logSupersededEnrichment(gortexmcp.EnrichProducerCochange, t.prefix, superseded)
		combined.Edges += count
	}
	combined.DurationMS = time.Since(started).Milliseconds()
	return combined, nil
}

// Untrack evicts a repo from the graph and drops it from config.
// PathOrPrefix accepts either an absolute path or a repo prefix.
//
// What an untrack does is a property of the checkout's family, so the plan is
// read before anything is torn down and the destructive ones are shown rather
// than run. The control socket carries the same gate as the tool surface for
// one reason: an older CLI binary against a newer daemon sends nothing but a
// path, and a request it means as "drop this one checkout" must not become a
// retirement of the family's whole automatic lane because the daemon learned
// how to do that.
func (c *realController) Untrack(ctx context.Context, p daemon.UntrackParams) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.multiIndexer == nil {
		return nil, fmt.Errorf("multi-repo indexer not initialized")
	}
	if c.lifecycle == nil {
		return nil, fmt.Errorf("checkout lifecycle not initialized")
	}

	preview, err := c.lifecycle.PreviewUntrack(ctx, p.PathOrPrefix)
	if err != nil {
		return nil, err
	}
	if !p.Confirm && destructiveUntrackPlan(preview.Plan) {
		return json.Marshal(untrackPreviewPayload(preview))
	}

	// The lifecycle revokes every revocable tracking intent and runs the
	// plan's saga — which detaches the watcher before evicting from the graph
	// (a late fsnotify event must not race the eviction), then persists the
	// config and invalidates every session.
	result, err := c.lifecycle.ApplyUntrack(ctx, preview)
	if err != nil {
		return nil, err
	}

	status := "untracked"
	switch {
	case result.Pending:
		status = "untracking"
	case result.Demoted:
		status = "demoted"
	}
	payload := map[string]any{
		"status":        status,
		"plan":          string(result.Plan),
		"prefix":        result.Prefix,
		"nodes_removed": result.NodesRemoved,
		"edges_removed": result.EdgesRemoved,
	}
	if result.Pending {
		payload["pending"] = true
	}
	if len(result.Revoked) > 0 {
		payload["revoked_intents"] = result.Revoked
	}
	if len(result.Dependents) > 0 {
		payload["dependents"] = dependentDetails(result.Dependents)
	}
	return json.Marshal(payload)
}

// destructiveUntrackPlan reports whether a plan removes rows a caller has to be
// asked about. A plan that keeps the checkout — an eviction of a repository
// with no catalog identity, or a demotion into the family's automatic lane —
// is the ordinary untrack and runs as it always has.
func destructiveUntrackPlan(plan indexer.UntrackPlan) bool {
	switch plan {
	case indexer.UntrackPlanForget, indexer.UntrackPlanPrimaryClosure:
		return true
	default:
		return false
	}
}

// untrackPreviewPayload renders a plan that was shown instead of run.
func untrackPreviewPayload(preview indexer.UntrackPreview) map[string]any {
	payload := map[string]any{
		"status":           "preview",
		"plan":             string(preview.Plan),
		"prefix":           preview.Prefix,
		"is_primary":       preview.IsPrimary,
		"confirm_required": true,
		"detail": "nothing was written; repeat the untrack with confirm to run this plan, " +
			"or use the untrack_repository / forget_checkout tools",
	}
	if preview.IsPrimary {
		payload["sole_primary"] = preview.SolePrimary
	}
	if len(preview.Closure) > 0 {
		payload["closure"] = dependentDetails(preview.Closure)
	}
	if len(preview.Preserved) > 0 {
		payload["preserved"] = dependentDetails(preview.Preserved)
	}
	return payload
}

// dependentDetails flattens closure rows to the one-line statements the control
// socket has always carried.
func dependentDetails(dependents []reconcile.Dependent) []string {
	out := make([]string, 0, len(dependents))
	for _, dep := range dependents {
		out = append(out, dep.Detail)
	}
	return out
}

// Reload re-reads the global config, indexes new repos that were added
// via direct config-file edits, and untracks any that were removed.
// Existing, unchanged tracked repos keep their current state.
// ReloadServers re-reads servers.toml and applies the change to the
// running daemon's Router without a restart: an in-place atomic swap
// when a router already exists, a fresh build-and-publish when the first
// remote is added after a router-less startup, or a teardown when the
// last remote is removed.
func (c *realController) ReloadServers(_ context.Context) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	scfg, err := daemon.LoadServersConfig("")
	if err != nil {
		return nil, fmt.Errorf("reload servers.toml: %w", err)
	}
	count := 0
	if scfg != nil {
		count = len(scfg.Server)
	}

	wired := false
	switch {
	case count == 0 && c.liveRouter != nil:
		// Last remote removed — tear the router down so local dispatch
		// returns to the direct in-process path.
		c.liveRouter = nil
		daemon.ClearRemoteWorkspaces()
		if c.publishRouter != nil {
			c.publishRouter(nil)
		}
	case count == 0:
		// No router and no remotes — nothing to wire.
	case c.liveRouter != nil:
		// In-place atomic swap; the stable *Router pointer keeps every
		// dispatch site (and any in-flight call) consistent.
		c.liveRouter.ReloadConfig(scfg, daemon.NewWorkspaceRosterCache(60*time.Second))
		wired = true
	default:
		// First remote added after a router-less startup — build and
		// publish a fresh router into the dispatch path.
		c.liveRouter = daemon.NewRouter(daemon.RouterConfig{
			Servers:         scfg,
			Rosters:         daemon.NewWorkspaceRosterCache(60 * time.Second),
			CwdResolver:     daemon.GrantedWorkspaceResolver(c.multiIndexer),
			OnRosterLearned: c.multiIndexer.RefreshSlugAssignments,
			LocalSlug:       daemon.LocalServerSentinel,
			LocalExecute:    c.localExecute,
			Logger:          c.logger,
			Federation:      resolveFederationConfig(),
		})
		if c.publishRouter != nil {
			c.publishRouter(c.liveRouter)
		}
		wired = true
	}
	if c.multiIndexer != nil {
		// The set of remote-hosted names changed with the servers config.
		c.multiIndexer.RefreshSlugAssignments()
	}
	return json.Marshal(map[string]any{"servers": count, "router_wired": wired})
}

func (c *realController) Reload(ctx context.Context) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.configManager == nil {
		return nil, fmt.Errorf("config manager not initialized")
	}
	if err := c.configManager.Reload(); err != nil {
		return nil, fmt.Errorf("reload config: %w", err)
	}
	healDuplicateRepos(c.configManager.Global(), c.logger)
	if c.lifecycle == nil {
		return nil, fmt.Errorf("checkout lifecycle not initialized")
	}

	// The diff itself is unchanged — configured entries are matched to
	// tracked instances by root path, never by a recomputed prefix — but both
	// halves now run through the lifecycle: an added entry gets the same
	// identity, watcher and invalidation an explicit track would give it, and
	// a removed one goes through the reconciler's retirement rule instead of
	// a direct eviction, so a config edit can no longer delete a corpus that
	// nothing else can serve.
	result, err := c.lifecycle.ApplyReload(ctx)
	if err != nil {
		return nil, err
	}

	out := map[string]any{
		"added":     result.Added,
		"removed":   result.Removed,
		"pending":   result.Pending,
		"refreshed": result.Refreshed,
	}
	if len(result.Errors) > 0 {
		out["errors"] = result.Errors
	}
	return json.Marshal(out)
}

// trigramCacheForResponse snapshots the process-wide trigram searcher
// cache for `daemon status`. It is reported separately from
// SearchBackend because the two are different indexes with different
// lifetimes: the symbol backend can be disk-resident while this one holds
// the largest in-memory structure in the daemon.
func trigramCacheForResponse() *daemon.TrigramCacheStats {
	s := indexer.TrigramCacheSnapshot()
	return &daemon.TrigramCacheStats{
		Live:      s.Live,
		MaxLive:   s.MaxLive,
		Bytes:     s.Bytes,
		MaxBytes:  s.MaxBytes,
		IdleTTLMs: s.IdleTTL.Milliseconds(),
		BuildsOff: s.BuildsOff,
		Evictions: s.Evictions,
	}
}

// searchBackendInfo bundles the daemon.SearchBackendStats payload with
// the separate text/vector byte counts we need to split per-repo.
type searchBackendInfo struct {
	daemon.SearchBackendStats
	vectorBytes uint64
}

// resolveSearchBackend inspects the live search backend and produces
// the stats needed by status rendering: which backend is active, total
// document count, and its heap footprint.
//
// Real-world unwrap order: Swappable → HybridBackend → (text, vector).
// Both layers have to be peeled; if we stop early we fall into the
// default branch and the status reports "unknown" — which was the bug
// users saw. The text side is a concrete backend that has to be matched
// explicitly, or it lands in that same "unknown" default: the indexer
// wires up a *search.SymbolSearcherBackend when the store implements
// graph.SymbolSearcher and a *search.NullBackend when it does not (see
// initialSearchBackend in internal/indexer/indexer.go).
func resolveSearchBackend(b search.Backend) searchBackendInfo {
	out := searchBackendInfo{}
	if b == nil {
		return out
	}

	// 1) Pin Swappable so the inspected backend cannot be retired while
	// status derives its type, counts, and sizes.
	inner := b
	if sw, ok := inner.(*search.Swappable); ok {
		var release func()
		inner, release = sw.AcquireBackend()
		defer release()
	}
	// 2) If Hybrid is in play, split its text/vector sizes and keep
	//    drilling into the text side for name/doc-count identification.
	if hyb, ok := inner.(*search.HybridBackend); ok {
		out.vectorBytes = hyb.VectorSizeBytes()
		out.Hybrid = true
		if vi := hyb.VectorIndex(); vi != nil {
			out.VectorCount = vi.Count()
		}
		inner = hyb.TextBackend()
		// TextBackend() itself could be a Swappable in some setups. Pin it
		// too so a nested replacement cannot invalidate this inspection.
		if sw, ok := inner.(*search.Swappable); ok {
			var release func()
			inner, release = sw.AcquireBackend()
			defer release()
		}
	}

	switch back := inner.(type) {
	case *search.SymbolSearcherBackend:
		// The FTS5 index lives inside the graph store's own file, not a
		// separate in-memory structure — there is no honest byte count
		// to report here. Report the backend truthfully as disk-resident
		// instead of printing a fabricated "heap=0 B".
		//
		// The document count comes from the index itself, never from
		// Count(): that is a since-construction Add/Remove delta, which
		// is not a corpus size and goes negative as soon as an eviction
		// path drops more than the admit predicate ever added. When the
		// index cannot answer, the figure is omitted rather than filled
		// in with the delta.
		out.Name = "sqlite-fts5"
		out.DiskResident = true
		out.DocCount, out.DocCountKnown = back.DocCount()
	case *search.NullBackend:
		// A store with no native symbol search gets the null text
		// backend: it indexes nothing and the engine falls back to its
		// substring path. Say so — an empty backend is a fact worth
		// reporting, whereas the "unknown" default would imply we failed
		// to recognise whatever is serving queries. Doc count and heap
		// stay zero because both are honestly zero.
		out.Name = "none"
		out.DocCountKnown = true
	default:
		out.Name = "unknown"
		out.DocCount = inner.Count()
		out.DocCountKnown = true
		out.Bytes = search.BackendSize(inner)
	}
	return out
}

// Status gathers per-repo stats and basic process metrics. Daemon-level
// fields (PID, uptime, socket, session count) are filled in by the
// daemon itself before the response goes out.
// Probe answers "is the daemon up, is it ready, and what does it track"
// without taking c.mu and without reading the store.
//
// This is the whole point of the call. Status takes c.mu, and c.mu is held
// for the entire duration of a track / reload / enrichment — the same
// reasoning that already keeps multiWatcher and onShutdown off that mutex.
// Measured on a 44-repo workspace, serial Status calls with no concurrent
// load returned the identical payload in 156 ms to 11.5 s depending only on
// what the indexer was doing. Callers on a sub-second budget therefore
// concluded the daemon was unreachable while it was perfectly healthy.
//
// So: no c.mu, no graph handle, no runtime.ReadMemStats, and no per-repo
// stat. ready/enriched are already atomics, and the tracked-repo registry is
// the config — which is the membership source of truth anyway, since a
// status row for a repo the daemon holds no index for is itself synthesised
// from it. The config is read from its published snapshot, so Probe never
// waits on the config mutex a durable config write holds.
//
// The loaded-root snapshot takes only the registry's short read lock, not
// the controller's mutation mutex. Store reads or c.mu would reintroduce
// the stall this exists to avoid; TestProbeAnswersDuringLongMutation
// pins that.
func (c *realController) Probe(ctx context.Context) (daemon.ProbeResponse, error) {
	if err := ctx.Err(); err != nil {
		return daemon.ProbeResponse{}, err
	}

	resp := daemon.ProbeResponse{
		Ready:                  c.ready.Load(),
		Enriched:               c.enriched.Load(),
		RelationsPending:       c.multiIndexer != nil && c.multiIndexer.RelationsPending(),
		WarmupIncomplete:       c.warmupIncomplete.Load(),
		WarmupIncompleteReason: loadString(&c.incompleteReason),
		EnrichmentPartial:      loadString(&c.enrichmentPartial),
	}
	if policy, ok := c.graph.(interface{ CloseCheckpointPolicy() string }); ok {
		resp.CloseCheckpointPolicy = policy.CloseCheckpointPolicy()
	}
	if c.multiIndexer != nil {
		roots := make([]string, 0)
		for _, meta := range c.multiIndexer.AllMetadata() {
			if meta != nil {
				roots = append(roots, meta.RootPath)
			}
		}
		resp.LoadedRoots = &roots
	}
	if c.configManager == nil {
		return resp, nil
	}
	gc := c.configManager.Global()
	if gc == nil {
		return resp, nil
	}

	seen := make(map[string]bool)
	add := func(e config.RepoEntry) {
		path := strings.TrimSpace(e.Path)
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		repo := daemon.ProbeRepo{
			Path:      path,
			Prefix:    config.ResolvePrefix(e),
			Name:      e.Name,
			Workspace: e.Workspace,
			Project:   e.Project,
		}
		// The load state is a lock-free snapshot, so it keeps this call's
		// no-mutex, no-store contract; it is never read from the registry,
		// whose lock topology mutations hold.
		if rec, ok := c.multiIndexer.RepoLoadFor(path); ok {
			repo.State = publicRepoState(rec.State)
			repo.StateReason = rec.Reason
			repo.RetryStopped = rec.RetryStopped
			if rec.ErrorCode == daemon.ErrPrefixCollision {
				repo.State = daemon.RepoStatePrefixCollision
				repo.ErrorCode, repo.OwnerPath, repo.OwnerState = rec.ErrorCode, rec.OwnerPath, rec.OwnerState
			}
		}
		if c.multiIndexer != nil && repo.State != daemon.RepoStatePrefixCollision && repo.State != daemon.RepoStateMissing {
			repo.RestampState = c.multiIndexer.SlugRestampState(repo.Prefix)
		}
		resp.TrackedRepos = append(resp.TrackedRepos, repo)
	}
	// Project-nested entries are tracked the same as top-level ones. Omitting
	// them would report a tracked path as untracked, which downstream reads as
	// "no repo owns this" — the precise misread this call exists to prevent.
	// The published snapshot is read without the config lock, so repository
	// cleanup editing the lists concurrently neither races nor delays this.
	for _, e := range gc.AllRepoEntries() {
		add(e)
	}
	return resp, nil
}

// StatusExact recounts the per-repo estimates from the stored nodes and
// edges, writes the result back over any counter that had drifted, and then
// reports status the ordinary way — so the numbers it returns are measured,
// and the next cheap poll is measured too.
//
// This is the escape hatch for the routine path's one assumption: that the
// counters the indexer persists still describe the corpus. Answering that
// question costs a full scan (tens of seconds on a large store), which is
// exactly why it is a flag and not the default.
func (c *realController) StatusExact(ctx context.Context) (daemon.StatusResponse, error) {
	g := c.graph // write-once at construction; see the field comment
	scanner, ok := graph.Store(g).(graph.RepoMemoryEstimateScanner)
	if !ok || !c.warmupSettled() {
		// Nothing to reconcile against — an in-memory backend maintains its
		// counters on every mutation, and a graph that has not finished
		// enriching has no counters worth auditing yet. Say so: a user who
		// asked for measured numbers should not have to guess whether the
		// ones they got were measured.
		if c.logger != nil {
			c.logger.Info("daemon: exact status served from maintained counters",
				zap.Bool("backend_can_recount", ok),
				zap.Bool("enriched", c.enriched.Load()))
		}
		return c.status(ctx, true)
	}

	scanned, err := scanner.ScanRepoMemoryEstimates(ctx)
	if err != nil {
		// A scan that ran out of the caller's budget has no numbers to
		// report. Say so rather than quietly serving the counters the user
		// explicitly asked to bypass.
		return daemon.StatusResponse{}, fmt.Errorf("exact repo counts: %w", err)
	}
	if reconciler, ok := graph.Store(g).(interface {
		ReconcileRepoCounters(map[string]graph.RepoMemoryEstimate) error
	}); ok {
		// Writing the recounted per-repo estimates back is a mutation of the
		// corpus, so it names generation zero through the same authority every
		// other write does rather than being the one unattributed write left.
		out, err := c.beginBaseEnrichment(ctx, gortexmcp.EnrichProducerRepoCounters, "", "")
		if err != nil {
			return daemon.StatusResponse{}, fmt.Errorf("reconcile repo counters: %w", err)
		}
		if err := reconciler.ReconcileRepoCounters(scanned); err != nil {
			out.Abandon()
			return daemon.StatusResponse{}, fmt.Errorf("reconcile repo counters: %w", err)
		}
		// A supersession is NOT a failure here, and must not be turned into
		// one: this method does not hold c.mu, so two concurrent
		// `gortex status --exact` calls supersede each other by construction,
		// and the loser's counters are already written (and are the same
		// measured numbers the winner wrote). Naming the output is how the two
		// runs are ordered; failing the later-admitted-then-overtaken one
		// would invent an error the pre-item code could never return.
		//
		// Settle is the SAME settlement the enrich doors and the tool surface
		// use, for the same reason: one spelling of "landed, superseded" across
		// every door that names this corpus.
		superseded, err := out.Settle()
		if err != nil {
			return daemon.StatusResponse{}, fmt.Errorf("reconcile repo counters: %w", err)
		}
		c.logSupersededEnrichment(gortexmcp.EnrichProducerRepoCounters, "", superseded)
	}
	resp, err := c.status(ctx, true)
	if err == nil && resp.Storage != nil {
		if check := checkRowCounters(ctx, graph.Store(g)); check != nil {
			resp.Storage.RowCounters = check
		}
	}
	return resp, err
}

// servingStore returns the pre-derived withdrawal-filtered graph handle hoisted
// at controller construction, avoiding a per-call Store struct copy on Status
// and hook probe hot paths. Test fixtures that build a realController literal
// without setting servingGraph lazily derive it once.
func (c *realController) servingStore() graph.Store {
	if c == nil {
		return nil
	}
	if c.servingGraph != nil {
		return c.servingGraph
	}
	if c.graph == nil {
		return nil
	}
	c.servingGraphOnce.Do(func() {
		c.servingGraphFallback = graph.WithWithdrawnRepoFilter(c.graph)
	})
	return c.servingGraphFallback
}

// Status answers within the caller's budget even while the controller mutex
// is held. See status: the aggregate half may be served from the last
// successful pass, marked as such on the response.
func (c *realController) Status(ctx context.Context) (daemon.StatusResponse, error) {
	return c.status(ctx, false)
}

// status assembles a status response. waitForAggregate distinguishes the two
// contracts: the routine pass (false) gives the controller mutex a slice of
// the budget and falls back to the last aggregate it computed, while the
// exact pass (true) waits for the mutex — a caller that paid for a full
// recount asked for measured numbers, and a cached table is not that.
func (c *realController) status(ctx context.Context, waitForAggregate bool) (daemon.StatusResponse, error) {
	// Bail before doing any work if the caller is already gone. Status sits
	// on the critical path of `daemon stop`, `gortex call`, and the agent
	// hooks, all of which now bound the round trip — once their budget has
	// expired, finishing the aggregate only burns store reads that nobody
	// will read.
	if err := ctx.Err(); err != nil {
		return daemon.StatusResponse{}, err
	}

	// Compute exact per-repo estimates only after enrichment. On SQLite,
	// AllRepoMemoryEstimates plus NodeCount/EdgeCount are four corpus-wide
	// scans; status and health polling must not compete with warmup for the
	// four-reader pool. While warming, RepoMetadata below supplies stable
	// advisory counts and byte estimates intentionally remain zero. Once
	// enriched, snapshot the graph handle under a brief lock and run the
	// exact (store-memoised) estimates without holding the controller mutex.
	g := c.servingStore() // hoisted at construction; see the field comment
	enriched := c.enriched.Load()
	// A warmup that ended incomplete has stopped competing for the store
	// just as an enriched one has, so its exact figures are as cheap to read.
	settled := c.warmupSettled()
	var memEstimates map[string]graph.RepoMemoryEstimate
	var wholeStoreNodes, wholeStoreEdges int
	if g != nil && settled {
		memEstimates = g.AllRepoMemoryEstimates()
		// NodeCount/EdgeCount share that profile: COUNT(*) on the SQLite
		// backend, a walk of every shard in memory. They were computed
		// under c.mu until the same stall showed up on the whole-store
		// path, so they are hoisted out alongside the estimate.
		//
		// They are also only read on the sole-repo path below, where the
		// single row reports whole-store totals so status agrees with
		// `query stats`. A multi-repo daemon was paying for both scans —
		// measured 2.25s and 2.03s on a 9.4 GB store, unbounded and growing
		// with the corpus — to fill in one field of a conditional log line.
		// One counter row per indexed repo is enough to tell the two cases
		// apart, and it is already in hand.
		if len(memEstimates) <= 1 {
			wholeStoreNodes = g.NodeCount()
			wholeStoreEdges = g.EdgeCount()
		}
	}

	// runtime.ReadMemStats stops the world. Under reindex allocation churn
	// that pause is long enough to matter, and holding c.mu across it makes
	// every queued control request wait out the pause as well.
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	// The operating system's and SQLite's figures are read in the same breath,
	// so the runtime block describes one moment. Read after the view census
	// and the aggregate, which can wait seconds for the mutex, they would
	// describe a later process than the Go heap beside them.
	runtimeStats := withProcessGauges(daemon.RuntimeStats{
		Alloc:        mem.Alloc,
		Sys:          mem.Sys,
		HeapInuse:    mem.HeapInuse,
		HeapIdle:     mem.HeapIdle,
		HeapReleased: mem.HeapReleased,
		StackInuse:   mem.StackInuse,
		NumGC:        mem.NumGC,
		NumGoroutine: runtime.NumGoroutine(),
	})

	// Stat every configured repo path before taking c.mu. A stat is cheap
	// on a live path and on a deleted one, but an unresponsive network
	// mount can block for seconds, and no status caller should be able to
	// wedge track / untrack / reload behind a dead NFS handle.
	configRepos, repoMissing := c.trackedRepoLiveness()
	// Sample readiness before the aggregate so warmup cannot finish between
	// its inventory snapshot and this flag, making unloaded rows look final.
	ready := c.ready.Load()

	// The view census is catalog listings bounded by the number of families,
	// graphs and generations, so it belongs in the slow half rather than
	// under the mutex the coordinators contend for.
	views := c.collectViewsStatus(ctx)

	// The per-repo table is built from the indexer registry, which has its
	// own lock and publishes metadata copy-on-write, and from the estimates
	// read above. Neither is guarded by c.mu, so the counts stay live while
	// a re-track or reload holds it (#1057).
	table := c.buildRepoTable(repoTableInput{
		settled:         settled,
		memEstimates:    memEstimates,
		wholeStoreNodes: wholeStoreNodes,
		wholeStoreEdges: wholeStoreEdges,
		repoMissing:     repoMissing,
	})

	// Everything above is the slow half and c.mu below is the contended half.
	// Re-check between them: a caller whose budget expired during the scans
	// must not go on to queue behind a mutex held by a minutes-long track.
	if err := ctx.Err(); err != nil {
		return daemon.StatusResponse{}, err
	}

	agg, cached, err := c.statusAggregateFor(ctx, waitForAggregate)
	if err != nil {
		return daemon.StatusResponse{}, err
	}

	// Reconcile the live indexer registry against the tracked-repo registry
	// in the global config, so `daemon status` and `gortex repos` report one
	// inventory instead of two that can drift apart (#312). A repo whose
	// directory was deleted while the daemon was down fails startup indexing
	// and never reaches AllMetadata — it would silently vanish from this
	// response while `gortex repos`, which reads the config, kept listing it.
	// Synthesised rows carry zero counts and are appended AFTER the workspace
	// rollup, which summarises indexed content only.
	//
	// Both inputs were read without the controller mutex, so a daemon in its
	// first track reports the repos it is about to index rather than none.
	// The table is built fresh on every pass, so appending to it is safe.
	tracked := append(table.tracked, reconcileUnloadedRepos(configRepos, repoMissing, table.tracked, ready)...)
	for i := range tracked {
		rec, ok := c.multiIndexer.RepoLoadFor(tracked[i].Path)
		if !ok {
			continue
		}
		switch {
		case rec.ErrorCode == daemon.ErrPrefixCollision:
			tracked[i].Unloaded, tracked[i].Loading = true, false
			tracked[i].ErrorCode, tracked[i].OwnerPath, tracked[i].OwnerState = rec.ErrorCode, rec.OwnerPath, rec.OwnerState
		case rec.State.Unavailable() && tracked[i].Unloaded:
			tracked[i].Loading = false
			tracked[i].LoadState, tracked[i].LoadReason, tracked[i].RetryStopped = string(rec.State), rec.Reason, rec.RetryStopped
			markFailedRepoLoad(&tracked[i], rec)
		default:
			if stage, done, total, percent, rebuilding := rec.RebuildProgress(); rebuilding {
				tracked[i].Loading, tracked[i].Rebuilding = true, true
				tracked[i].RebuildPhase, tracked[i].RebuildPercent = stage, percent
				tracked[i].RebuildFilesDone, tracked[i].RebuildFilesTotal = done, total
			}
		}
	}

	// mem and the runtime block were sampled before the mutex was taken —
	// see the note at the top of status.

	resp := daemon.StatusResponse{
		TrackedRepos:       tracked,
		MemoryBytes:        mem.Alloc,
		SearchBackend:      table.searchBackend,
		TrigramCache:       trigramCacheForResponse(),
		GraphIntegrity:     daemon.GraphIntegrityStatusFor(g),
		Runtime:            runtimeStats,
		PProfAddr:          daemonPProfAddr(),
		KillAtArmed:        killpoint.Armed(),
		Ready:              ready,
		WarmupSeconds:      c.warmupSeconds.Load(),
		EnrichmentComplete: enriched,
		EnrichSeconds:      c.enrichSeconds.Load(),
		WarmupIncomplete:   c.warmupIncomplete.Load(),
		Workspaces:         table.workspaces,
		ConfiguredServers:  agg.configuredServers,
		LocalServerSlug:    agg.localServerSlug,
		LSPRouter:          agg.lspRouter,
		Enrichment:         agg.enrichment,
		Views:              views,
		PublicationPhases:  publicationPhasesStatus(indexer.DefaultPublicationPhases()),
		Storage:            storageStatusFor(g),
		BuildLane:          buildLaneStatusFor(c.buildGate, time.Now()),
		ToolPreset:         agg.toolPreset,
		ToolPresetMode:     agg.toolPresetMode,
		LearnedTools:       agg.learnedTools,
	}
	if resp.Storage != nil && views != nil {
		resp.Storage.StoredCopies, resp.Storage.LiveCorpus = views.StoredCopies, views.LiveCorpus
	}
	resp.WarmupIncompleteReason = loadString(&c.incompleteReason)
	resp.EnrichmentPartial = loadString(&c.enrichmentPartial)
	resp.WorkOutstanding = daemon.WorkOutstandingFor(g, trackedPrefixFilter(tracked))
	if c.health != nil {
		health := c.health.Snapshot()
		resp.Health = &health
	}
	if mw := c.watcher(); mw != nil {
		applyWatcherStatus(&resp, mw.RepoWatchStatuses())
	}
	removing := c.lifecycle.RepositoriesBeingRemoved()
	for i := range resp.TrackedRepos {
		resp.TrackedRepos[i].Removing = removing[resp.TrackedRepos[i].Prefix]
	}
	if c.multiIndexer != nil {
		resp.RepositoryLanes = c.multiIndexer.RepositoryLanes()
		topology := c.multiIndexer.ReachTopology()
		resp.ReachTopology = &topology
		for i := range resp.TrackedRepos {
			if !resp.TrackedRepos[i].Unloaded && !resp.TrackedRepos[i].Missing {
				resp.TrackedRepos[i].RestampState = c.multiIndexer.SlugRestampState(resp.TrackedRepos[i].Prefix)
			}
		}
	}
	if g != nil {
		applyIndexFailureStatus(&resp, func(prefix string) (int, int, error) {
			failures, err := indexer.LoadFileIndexFailuresWithError(g, prefix)
			if err != nil {
				return 0, 0, err
			}
			unreadable := 0
			for _, failure := range failures {
				if failure.PermissionDenied {
					unreadable++
				}
			}
			return len(failures), unreadable, nil
		})
	}
	if cached {
		// Say which half is a snapshot: the configured servers, LSP router,
		// enrichment progress and tool surface. The repo table above is live
		// either way.
		resp.AggregateBusy = true
		if !agg.takenAt.IsZero() {
			resp.AggregateCachedUnix = agg.takenAt.Unix()
		}
	}
	return resp, nil
	// MCPSessions is populated by the daemon Server (it owns the
	// SessionRegistry — the controller doesn't have a back-pointer).
	// See internal/daemon/server.go around the ControlStatus handler.
}

// statusAggregate is the half of a status response computed under the
// controller mutex. Status caches the last one it managed to compute, so a
// caller arriving while a track holds the mutex gets that instead of a
// timeout. The per-repo table is not part of it: see statusRepoTable.
//
// Treat a stored aggregate as immutable — every busy pass shares the one
// pointer, so a reader that appends to its slices corrupts the next answer.
type statusAggregate struct {
	takenAt           time.Time
	configuredServers []daemon.ConfiguredServerStatus
	localServerSlug   string
	lspRouter         *daemon.LSPRouterStatus
	enrichment        *daemon.EnrichmentProgress
	toolPreset        string
	toolPresetMode    string
	learnedTools      int
}

// statusRepoTable is the per-repo table and its rollups, built on every
// status pass without the controller mutex.
type statusRepoTable struct {
	tracked       []daemon.TrackedRepoStatus
	workspaces    []daemon.WorkspaceSummary
	searchBackend daemon.SearchBackendStats
}

// repoTableInput carries the corpus-wide estimates and the repo-path liveness
// map, gathered before the table is built (see status).
type repoTableInput struct {
	// settled is true once the warmup tail finished, enriched or not.
	settled         bool
	memEstimates    map[string]graph.RepoMemoryEstimate
	wholeStoreNodes int
	wholeStoreEdges int
	repoMissing     map[string]bool
}

// statusLockPoll is how often a status caller retries the controller mutex
// while it waits for it. sync.Mutex has no context-aware acquire, so the wait
// is a poll: fine-grained enough to pick the mutex up as soon as a track
// releases it, coarse enough to cost nothing over a whole budget.
const statusLockPoll = 5 * time.Millisecond

// statusLockWait caps how long the routine status pass waits for the mutex
// before serving its last aggregate. A mutex that has not come free in this
// long is held by something long — a track, a reload, an enrichment — and
// every further second of waiting trades the caller's whole budget for a
// shrinking chance at a fresh repo table.
const statusLockWait = 2 * time.Second

// statusLockReserve is the slice of the caller's remaining budget kept back
// from the wait. The daemon abandons a control handler the instant its budget
// expires (Server.handleControlBounded), so a wait that runs to the deadline
// produces exactly the timeout it was meant to prevent.
const statusLockReserve = 250 * time.Millisecond

// statusAggregateFor produces the mutex-guarded half of a status response,
// reporting whether it had to be served from the last successful pass.
//
// wait is the StatusExact contract: hold out for the mutex until the caller's
// context ends, and report that expiry rather than substituting a snapshot.
func (c *realController) statusAggregateFor(ctx context.Context, wait bool) (*statusAggregate, bool, error) {
	if wait {
		if err := lockContext(ctx, &c.mu, 0); err != nil {
			return nil, false, err
		}
		return c.storeStatusAggregate(), false, nil
	}

	budget := statusLockWait
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline) - statusLockReserve; remaining < budget {
			budget = remaining
		}
	}
	switch {
	case budget <= 0:
		// Not enough budget left to wait in: the answer has to be assembled
		// now. One attempt still catches a free mutex.
		if c.mu.TryLock() {
			return c.storeStatusAggregate(), false, nil
		}
	default:
		if err := lockContext(ctx, &c.mu, budget); err == nil {
			return c.storeStatusAggregate(), false, nil
		}
	}

	// The mutex is held by a long operation. Everything else in the response
	// is live; this half is the last one that was computable. A daemon that
	// has never finished a pass has none, and reports an empty aggregate
	// under the same marker — status must degrade, never fail, or the one
	// call that explains a busy daemon is the one the busy daemon eats.
	if agg := c.lastAggregate.Load(); agg != nil {
		return agg, true, nil
	}
	return &statusAggregate{}, true, nil
}

// storeStatusAggregate computes the aggregate under the already-held mutex,
// publishes it as the new last-good snapshot, and releases the mutex.
func (c *realController) storeStatusAggregate() *statusAggregate {
	agg := c.buildStatusAggregate()
	// Publish before releasing, so mu orders the stores: a pass descheduled
	// between building and publishing cannot overwrite a newer snapshot with
	// its own older one.
	c.lastAggregate.Store(agg)
	c.mu.Unlock()
	return agg
}

// lockContext acquires mu without letting the caller's budget expire in the
// queue. budget caps the wait when positive; the context bounds it either way.
//
// sync.Mutex cannot be acquired against a context, so this polls TryLock. A
// caller with nothing that can end its wait blocks outright instead: waiting
// is what it asked for, and it is cheaper than spinning for the length of a
// track.
func lockContext(ctx context.Context, mu *sync.Mutex, budget time.Duration) error {
	if mu.TryLock() {
		return nil
	}
	if ctx.Done() == nil && budget <= 0 {
		mu.Lock()
		return nil
	}
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	ticker := time.NewTicker(statusLockPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if mu.TryLock() {
				return nil
			}
		}
	}
}

// buildRepoTable assembles the per-repo table and its rollups. It does not
// take c.mu: the indexer registry it reads has its own lock and replaces each
// repo's metadata pointer rather than mutating it, so a status pass during a
// track, re-track or reload reports the live counts of every indexed repo.
// Rows from different repos may come from slightly different moments, which
// is fine for status; nothing may gate on them.
func (c *realController) buildRepoTable(in repoTableInput) statusRepoTable {
	enriched := in.settled
	memEstimates := in.memEstimates
	repoMissing := in.repoMissing
	wholeStoreNodes, wholeStoreEdges := in.wholeStoreNodes, in.wholeStoreEdges

	var (
		tracked                  []daemon.TrackedRepoStatus
		searchBackendForResponse daemon.SearchBackendStats
		totalNodes               int
	)
	if c.multiIndexer != nil {
		// memEstimates (per-repo node/edge counts + byte estimates) was
		// computed above, before the controller mutex was taken — see the
		// note at the top of Status. The SQLite store memoises it so a
		// burst of status polls collapses onto one COUNT … GROUP BY scan;
		// the in-memory store serves maintained shard counters directly.

		// Every tracked repo carries a prefix, so every one of them has a
		// live per-prefix bucket in memEstimates. That is what makes this
		// block a plain lookup.
		//
		// It used to be ~130 lines of compensation. A lone repo indexed
		// WITHOUT a prefix, and both backends make an empty-prefix bucket
		// invisible to a lookup keyed by the repo's real prefix — the
		// in-memory shard counters skip empty-prefix nodes (shard.repoNodeAdd
		// is a deliberate no-op) and the SQLite GROUP BY excludes
		// repo_prefix="" rows. So status fell back to a frozen
		// RepoMetadata.NodeCount, went stale the moment the graph changed
		// under it, and rendered the near-empty row of #261/#270. Two
		// separate reconstructions existed to undo that: whole-store
		// attribution for a sole repo, and an "unaccounted pool" heuristic
		// for a multi-repo workspace holding one empty-bucket repo. The
		// heuristic is gone. A sole repo still reports whole-store totals
		// (see the switch below), so status agrees with `gortex query stats`.
		allMeta := c.multiIndexer.AllMetadata()
		soleRepo := len(allMeta) == 1
		// wholeStoreNodes / wholeStoreEdges were computed above, before the
		// controller mutex was taken — see the note at the top of Status.

		// Diagnostic: a repo the indexer has produced nodes for, with no
		// counter bucket, means some path cleared the per-repo counters
		// without clearing the underlying nodes. The meta fallback below
		// keeps the table usable in the meantime.
		//
		// Comparing bucket count against tracked count — the earlier
		// shape — reads a repo that has simply not finished its first
		// index as a defect, because a repo earns its counter row by
		// completing one. Requiring meta.NodeCount > 0 asks the question
		// that was actually meant: this repo has content, so where did its
		// counter go?
		if enriched && c.logger != nil {
			var missing []string
			for prefix, meta := range allMeta {
				if meta == nil || meta.NodeCount == 0 {
					continue
				}
				if _, ok := memEstimates[prefix]; !ok {
					missing = append(missing, prefix)
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing)
				c.logger.Warn("daemon: indexed repos missing per-repo counters — graph mutation cleared per-repo index?",
					zap.Strings("repos", missing),
					zap.Int("tracked_repos", len(allMeta)),
					zap.Int("counter_buckets", len(memEstimates)))
			}
		}

		// Search and vector backends are process-wide (one shared index
		// across all repos), so we compute the global size once and
		// split it proportionally to each repo's node share. Not exact,
		// but it's the best attribution we can make without indexing
		// per-repo which would double storage for the sake of a status
		// breakdown.
		backendStats := resolveSearchBackend(c.multiIndexer.Search())
		// totalNodes drives the SearchBytes share split below. A sole repo
		// owns the whole store; otherwise sum the per-prefix buckets and, if
		// every counter is empty, fall back to per-repo meta so the share
		// denominator stays nonzero and the search budget gets attributed
		// instead of falling on the floor.
		if soleRepo && enriched && wholeStoreNodes > 0 {
			totalNodes = wholeStoreNodes
		} else {
			for _, est := range memEstimates {
				totalNodes += est.NodeCount
			}
			if totalNodes == 0 {
				for _, meta := range allMeta {
					if meta != nil {
						totalNodes += meta.NodeCount
					}
				}
			}
		}

		for prefix, meta := range allMeta {
			nodes := meta.NodeCount
			edges := meta.EdgeCount
			var mem daemon.MemoryBreakdown
			switch {
			case soleRepo && enriched && wholeStoreNodes > 0:
				// A single tracked repo owns the entire store — including
				// the handful of synthetic global externals that belong to
				// no repo — so reporting whole-store totals keeps `daemon
				// status` in agreement with `gortex query stats`, which is
				// the consistency users reported missing in #261/#270. Byte
				// estimates stay zero: advisory detail, not the bug.
				nodes = wholeStoreNodes
				edges = wholeStoreEdges
			default:
				if est, ok := memEstimates[prefix]; ok {
					nodes = est.NodeCount
					edges = est.EdgeCount
					mem.NodesBytes = est.NodeBytes
					mem.EdgesBytes = est.EdgeBytes
				}
			}
			if totalNodes > 0 && nodes > 0 {
				share := float64(nodes) / float64(totalNodes)
				mem.SearchBytes = uint64(float64(backendStats.Bytes) * share)
				mem.VectorsBytes = uint64(float64(backendStats.vectorBytes) * share)
			}
			mem.TotalBytes = mem.NodesBytes + mem.EdgesBytes + mem.SearchBytes + mem.VectorsBytes

			// Pull the workspace/project slugs straight off the
			// per-repo Indexer — that's the source of truth that
			// stamps every node emitted by this repo. Falls back to
			// the prefix on legacy setups where no .gortex.yaml
			// declares them (the resolveWorkspaceID default).
			var ws, wsProj string
			if idx := c.multiIndexer.GetIndexer(prefix); idx != nil {
				ws = idx.WorkspaceID()
				wsProj = idx.ProjectID()
			}
			if ws == "" {
				ws = prefix
			}
			if wsProj == "" {
				wsProj = prefix
			}

			tracked = append(tracked, daemon.TrackedRepoStatus{
				Prefix:           prefix,
				Path:             meta.RootPath,
				Workspace:        ws,
				WorkspaceProject: wsProj,
				Files:            meta.FileCount,
				Nodes:            nodes,
				Edges:            edges,
				LastIndex:        meta.LastIndexTime.Unix(),
				Memory:           mem,
				Missing:          lookupRepoMissing(repoMissing, meta.RootPath),
			})
		}
		searchBackendForResponse = backendStats.SearchBackendStats
	}

	// Aggregate per-workspace stats so the renderer can emit a
	// "workspaces" block. Hidden when every repo defaults to its own
	// slug (the legacy single-workspace-per-repo case where the
	// summary just duplicates the table).
	wsAgg := make(map[string]*daemon.WorkspaceSummary)
	wsKeys := make([]string, 0)
	for _, r := range tracked {
		s, ok := wsAgg[r.Workspace]
		if !ok {
			s = &daemon.WorkspaceSummary{Slug: r.Workspace}
			wsAgg[r.Workspace] = s
			wsKeys = append(wsKeys, r.Workspace)
		}
		s.Repos = append(s.Repos, r.Prefix)
		seenProj := false
		for _, p := range s.Projects {
			if p == r.WorkspaceProject {
				seenProj = true
				break
			}
		}
		if !seenProj {
			s.Projects = append(s.Projects, r.WorkspaceProject)
		}
		s.Files += r.Files
		s.Nodes += r.Nodes
		s.Edges += r.Edges
	}
	// Always populate the per-workspace rollup — even when every
	// workspace is a default singleton. Hiding it on legacy setups
	// makes the boundary feature invisible, which is the opposite
	// of what users want when they're trying to migrate. Renderer-
	// side compaction (single-line hint vs full table) keeps the
	// output tidy when there's nothing meaningful to summarise.
	sort.Strings(wsKeys)
	workspaces := make([]daemon.WorkspaceSummary, 0, len(wsKeys))
	for _, k := range wsKeys {
		workspaces = append(workspaces, *wsAgg[k])
	}

	return statusRepoTable{
		tracked:       tracked,
		workspaces:    workspaces,
		searchBackend: searchBackendForResponse,
	}
}

// buildStatusAggregate assembles the half of the response that is still
// computed under c.mu. Callers must hold it.
func (c *realController) buildStatusAggregate() *statusAggregate {
	agg := &statusAggregate{
		takenAt:           time.Now(),
		configuredServers: c.collectConfiguredServers(),
		localServerSlug:   c.localServerSlug(),
		lspRouter:         c.collectLSPRouterStatus(),
		enrichment:        c.collectEnrichmentProgress(),
	}
	if c.toolSurface != nil {
		agg.toolPreset, agg.toolPresetMode, agg.learnedTools = c.toolSurface()
	}
	return agg
}

// trackedRepoLiveness snapshots the configured repo registry and stats
// every entry's path, returning the entries alongside a path-keyed
// "directory is gone" map. Called before Status takes c.mu so a wedged
// filesystem can't block the control mutex.
func (c *realController) trackedRepoLiveness() ([]config.RepoEntry, map[string]bool) {
	if c.configManager == nil {
		return nil, nil
	}
	gc := c.configManager.Global()
	if gc == nil {
		return nil, nil
	}
	entries := gc.ReposSnapshot()
	missing := make(map[string]bool, len(entries))
	for _, e := range entries {
		missing[e.Path] = config.RepoPathMissing(e.Path)
	}
	return entries, missing
}

// lookupRepoMissing answers the liveness question for one repo root,
// preferring the pre-stat'd map. A root the map doesn't cover (an
// indexer registration with no matching config entry) is stat'd
// directly rather than assumed live — reporting a deleted repo as
// present is the bug, so the fallback errs toward answering.
func lookupRepoMissing(missing map[string]bool, root string) bool {
	if root == "" {
		return false
	}
	if gone, ok := missing[root]; ok {
		return gone
	}
	for path, gone := range missing {
		if pathkey.EqualPaths(path, root) {
			return gone
		}
	}
	return config.RepoPathMissing(root)
}

// reconcileUnloadedRepos returns a synthetic row for every configured
// repo the daemon holds no index for. Matching is by path first (what
// track resolves and persists). Prefix-only matching is reserved for entries
// without a path: another root under the same prefix is not a loaded entry.
func reconcileUnloadedRepos(entries []config.RepoEntry, missing map[string]bool, loaded []daemon.TrackedRepoStatus, ready bool) []daemon.TrackedRepoStatus {
	if len(entries) == 0 {
		return nil
	}
	var out []daemon.TrackedRepoStatus
	for _, e := range entries {
		prefix := config.ResolvePrefix(e)
		isLoaded := false
		for _, r := range loaded {
			if e.Path != "" && pathkey.EqualPaths(r.Path, e.Path) || e.Path == "" && prefix != "" && r.Prefix == prefix {
				isLoaded = true
				break
			}
		}
		if isLoaded {
			continue
		}
		isMissing := lookupRepoMissing(missing, e.Path)
		out = append(out, daemon.TrackedRepoStatus{
			Prefix:           prefix,
			Path:             e.Path,
			Name:             e.Name,
			Workspace:        prefix,
			WorkspaceProject: prefix,
			Ref:              e.Ref,
			Unloaded:         true,
			Missing:          isMissing,
			Loading:          !ready && !isMissing,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix < out[j].Prefix })
	return out
}

// collectConfiguredServers reads `~/.gortex/servers.toml` (best
// effort — a missing or malformed file just returns nil) and
// projects it onto the status response. Auth tokens are NOT
// included; the HasAuth flag is enough for the human-facing
// "yes/no" decision.
func (c *realController) collectConfiguredServers() []daemon.ConfiguredServerStatus {
	cfg, err := daemon.LoadServersConfig("")
	if err != nil || cfg == nil || len(cfg.Server) == 0 {
		return nil
	}
	local := c.localServerSlug()
	out := make([]daemon.ConfiguredServerStatus, 0, len(cfg.Server))
	for _, s := range cfg.Server {
		out = append(out, daemon.ConfiguredServerStatus{
			Slug:       s.Slug,
			URL:        s.URL,
			Default:    s.Default,
			Local:      s.Slug == local,
			Workspaces: s.Workspaces,
			HasAuth:    s.AuthToken != "" || s.AuthTokenEnv != "",
		})
	}
	return out
}

// localServerSlug returns the reserved sentinel identifying the
// daemon's own in-process graph. It is intentionally NOT derived from
// DefaultServer().Slug: a roster row is always a remote now, so no
// roster entry is ever "local" (the status Local flag is false for
// every row), and a remote marked default=true is still proxied.
func (c *realController) localServerSlug() string {
	return daemon.LocalServerSentinel
}

// collectLSPRouterStatus reflects the daemon's LSP router (when
// wired) into a status payload. Returns nil when no router is wired
// (semantic enrichment disabled in `.gortex.yaml`).
func (c *realController) collectLSPRouterStatus() *daemon.LSPRouterStatus {
	if c.indexer == nil {
		return nil
	}
	semMgr := c.indexer.SemanticManager()
	if semMgr == nil {
		return nil
	}
	router, ok := semMgr.LSPRouter().(*lsp.Router)
	if !ok || router == nil {
		return nil
	}
	out := &daemon.LSPRouterStatus{
		DefaultWorkspace: router.DefaultWorkspace(),
		MaxAlive:         router.MaxAlive(),
		Evictions:        router.EvictionCount(),
	}
	for _, name := range router.EnabledSpecNames() {
		out.EnabledSpecs = append(out.EnabledSpecs, daemon.LSPSpecStatus{
			Name:      name,
			Available: router.SpecAvailable(name),
			Languages: strings.Join(router.SpecLanguages(name), ","),
		})
	}
	for _, s := range router.Stats() {
		out.ActiveProviders = append(out.ActiveProviders, daemon.LSPActiveProvider{
			Spec:      s.Spec,
			Workspace: s.Workspace,
			LastUsed:  s.LastUsed.Format(time.RFC3339),
			InUse:     s.InUse,
		})
	}
	return out
}

// publicationPhasesStatus renders the recorder's per-checkout publication
// records for daemon status, checkouts sorted and records oldest first. It is
// its own block beside the view census, which carries no identities.
func publicationPhasesStatus(recorder *indexer.PublicationPhaseRecorder) []daemon.PublicationPhaseStatus {
	var out []daemon.PublicationPhaseStatus
	for _, checkoutID := range recorder.Checkouts() {
		for _, record := range recorder.Snapshot(checkoutID) {
			status := daemon.PublicationPhaseStatus{
				Key:               record.Key,
				CheckoutID:        record.CheckoutID,
				Source:            record.Source,
				Ticket:            record.Ticket,
				DirtyGenerationID: record.DirtyGenerationID,
				OriginWall:        record.OriginWall,
				Clock:             record.Clock,
				Terminal:          record.Terminal,
				Phases:            make([]daemon.PublicationPhaseOffset, 0, len(record.Phases)),
			}
			for _, phase := range record.Phases {
				status.Phases = append(status.Phases, daemon.PublicationPhaseOffset{
					Phase: string(phase.Phase), OffsetNS: phase.OffsetNS, OffsetMS: phase.OffsetMS,
				})
			}
			out = append(out, status)
		}
	}
	return out
}

// storeWALReporter is the part of the SQLite store the storage block reads.
// Every method is cheap: file stats, a read of the wal-index header, and a
// counter snapshot under a short mutex — nothing that waits on the writer or
// the read pool, so it is safe on the status path of a busy daemon.
type storeWALReporter interface {
	DBStats() (dbBytes, walBytes int64)
	CloseCheckpointEstimate() (time.Duration, int64)
	WALReclaimStats() store_sqlite.WALReclaimStats
}

// storageStatusFor renders the store's write-ahead-log state, nil for a store
// that is not SQLite (or none).
func storageStatusFor(g graph.Store) *daemon.StorageStatus {
	if g == nil {
		return nil
	}
	reporter, ok := g.(storeWALReporter)
	if !ok {
		return nil
	}
	dbBytes, walBytes := reporter.DBStats()
	estimate, pending := reporter.CloseCheckpointEstimate()
	out := &daemon.StorageStatus{
		DBBytes:                   dbBytes,
		WALBytes:                  walBytes,
		WALPendingFrames:          pending,
		CloseCheckpointEstimateMS: estimate.Milliseconds(),
		WALReclaim:                walReclaimStatus(reporter.WALReclaimStats()),
	}
	if sampler, ok := g.(interface {
		CachedFreelist() *store_sqlite.FreelistSample
	}); ok {
		out.Freelist = sampler.CachedFreelist()
	}
	if reporter, ok := g.(interface {
		SymbolSearchErrors() store_sqlite.SymbolSearchErrorCounts
	}); ok {
		counts := reporter.SymbolSearchErrors()
		out.SymbolSearchErrors = &daemon.SymbolSearchErrorStatus{
			Busy: counts.Busy, Fatal: counts.Fatal, Cancelled: counts.Cancelled,
		}
	}
	if reporter, ok := g.(interface{ DenseIndexesMissing() []string }); ok {
		out.DenseIndexesMissing = reporter.DenseIndexesMissing()
	}
	if reporter, ok := g.(interface {
		LastFirstIndexDrains() map[string]graph.FirstIndexDrain
	}); ok {
		out.LastFirstIndexDrain = reporter.LastFirstIndexDrains()
	}
	if passive, ok := g.(interface {
		WALPassiveStats() store_sqlite.WALPassiveStats
	}); ok {
		out.WALCheckpoint = daemon.WALCheckpointStatusFrom(passive.WALPassiveStats())
	}
	if policy, ok := g.(interface{ CloseCheckpointPolicy() string }); ok {
		out.CloseCheckpointPolicy = policy.CloseCheckpointPolicy()
	}
	if counters, ok := g.(storeRowCounterReporter); ok {
		out.RowCounters = &daemon.RowCounterStatus{Ready: counters.RowCountersReady()}
	}
	return out
}

// storeRowCounterReporter is the store's writer-maintained row counters.
type storeRowCounterReporter interface {
	RowCountersReady() bool
	CheckRowCounters(ctx context.Context, repair bool) (store_sqlite.RowCounterCheck, error)
}

// checkRowCounters runs the exact status's drift check of the row counters:
// a recount of every generation in one snapshot, compared with the counters
// of that snapshot, and a repair of any drift. Nil for a store without them.
func checkRowCounters(ctx context.Context, g graph.Store) *daemon.RowCounterStatus {
	counters, ok := g.(storeRowCounterReporter)
	if !ok {
		return nil
	}
	check, err := counters.CheckRowCounters(ctx, true)
	out := &daemon.RowCounterStatus{Ready: check.Ready, Checked: err == nil && check.Ready,
		Generations: check.Generations, Drifted: len(check.Drift), Repaired: check.Repaired,
		CheckMS: durationMS(check.Elapsed)}
	if err != nil {
		out.FirstDrift = "check failed: " + err.Error()
	} else if len(check.Drift) > 0 {
		d := check.Drift[0]
		out.FirstDrift = fmt.Sprintf("generation %d: nodes %d (counted %d), edges %d (counted %d), symbol documents %d (counted %d)",
			d.GenerationID, d.CounterNodes, d.ExactNodes, d.CounterEdges, d.ExactEdges, d.CounterDocs, d.ExactDocs)
	}
	return out
}

func walReclaimStatus(st store_sqlite.WALReclaimStats) *daemon.WALReclaimStatus {
	return daemon.WALReclaimStatusFrom(st)
}

// buildLaneStatusFor renders the view-build lane: its holder (kind, checkout,
// generation, how long it has held the lane) and the queues behind it. nil
// when the daemon has no gate.
func buildLaneStatusFor(gate *indexer.ViewBuildGate, now time.Time) *daemon.BuildLaneStatus {
	if gate == nil {
		return nil
	}
	st := gate.Stats()
	out := &daemon.BuildLaneStatus{
		Open:                 st.Open,
		Active:               st.Active,
		InteractiveQueued:    st.InteractiveQueued,
		BackgroundQueued:     st.BackgroundQueued,
		InteractiveHighWater: st.InteractiveHighWater,
		BackgroundHighWater:  st.BackgroundHighWater,
		AdmittedInteractive:  st.AdmittedInteractive,
		AdmittedBackground:   st.AdmittedBackground,
		WaitSamples:          st.WaitSamples,
		WaitMaxMS:            durationMS(st.MaxWait),
	}
	out.RecentAttempts = gate.RecentBuilds()
	if refused, retry, ok := viewmetrics.CheckoutRefreshWALCounts(); ok {
		out.RefreshWAL = &daemon.RefreshWALStatus{Refused: refused, Retry: retry}
	}
	if st.WaitSamples > 0 {
		out.WaitAvgMS = durationMS(st.TotalWait / time.Duration(st.WaitSamples))
	}
	if st.Active || st.Holder != nil {
		holder := &daemon.BuildLaneHolderStatus{Kind: "undeclared"}
		since := st.ActiveSince
		if h := st.Holder; h != nil {
			holder.Kind = h.Kind
			holder.CheckoutID = h.CheckoutID
			holder.Priority = h.Priority
			holder.Generation = h.Generation
			if !h.Since.IsZero() {
				since = h.Since
			}
		}
		if !since.IsZero() {
			holder.SinceUnixMS = since.UnixMilli()
			if held := now.Sub(since); held > 0 {
				holder.HeldForMS = durationMS(held)
			}
		}
		out.Holder = holder
	}
	return out
}

// durationMS renders a duration as fractional milliseconds, rounded to the
// microsecond so the JSON stays readable.
func durationMS(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

// collectViewsStatus reflects the checkout-view lifecycle census into the
// status payload.
//
// It runs before the controller mutex is taken, like every other listing
// Status assembles, and it is skipped outright once the caller's budget has
// expired — the block is a report, and a status call that is already out of
// time should not spend its last milliseconds on one. A catalog that cannot
// be read yields nil for the same reason: the rest of the answer is still
// true, and an omitted block reads as "not available" while a zeroed one
// would read as "nothing exists".
func (c *realController) collectViewsStatus(ctx context.Context) *daemon.ViewsStatus {
	if c == nil || c.lifecycle == nil || ctx.Err() != nil {
		return nil
	}
	health, err := c.lifecycle.ViewsHealth(ctx)
	if err != nil {
		if c.logger != nil {
			c.logger.Debug("daemon: view lifecycle census unavailable", zap.Error(err))
		}
		return nil
	}
	return viewsStatusFromHealth(health)
}

// viewsStatusFromHealth is the census → payload projection, split out so the
// one thing that can go wrong with it is checkable: a field the census carries
// and the payload silently drops.
func viewsStatusFromHealth(health indexer.ViewsHealth) *daemon.ViewsStatus {
	return &daemon.ViewsStatus{
		Families:     health.Families,
		Checkouts:    health.Checkouts,
		Coordinators: health.Coordinators,
		Generations:  health.Generations,
		Leases:       health.Leases,
		RefViews:     health.RefViews,
		// The counts beside this are unreadable without it: Coordinators says
		// how many build loops run, and the checkouts that have none are
		// explained nowhere else. The census already carried the reasons
		// (indexer.ViewsHealth.CoordinatorStartFailures) and this literal used
		// to drop them on the floor, which left them with no reader at all — a
		// background reconciliation has no caller to fail, so the status
		// payload is the only surface the reason can reach.
		CoordinatorStartFailures: viewsStartFailures(health.CoordinatorStartFailures),
		// The same defect one field down, and the one the census itself names:
		// the lifecycle collects the storage layer's refusals
		// (indexer.ViewsHealth.StorageFailures) and this literal dropped them,
		// so a retirement blocked by a full volume reached no reader at all.
		// Retirement is a background pass with no caller to fail, so — exactly
		// like the start failures above — the status payload is the only
		// surface the reason can come out of.
		StorageFailures:   viewsStorageFailures(health.StorageFailures),
		PublicationStalls: viewsPublicationStalls(health.PublicationStalls),
		RetirementBacklog: viewsRetirementBacklog(health.RetirementBacklog),
		StoredCopies:      storedCopiesStatus(health.StoredCopies),
		LiveCorpus:        storedRowsStatus(health.LiveCorpus),
		Counters:          health.Counters,
	}
}

// viewsRetirementBacklog translates the deferred retirement backlog onto the
// wire; a nil backlog stays nil so an idle status omits the field.
func viewsRetirementBacklog(backlog *indexer.RetirementBacklog) *daemon.RetirementBacklog {
	if backlog == nil {
		return nil
	}
	accounting := &daemon.RetirementBacklogAccounting{
		SourceBytes:           backlog.SourceBytes,
		Accounting:            backlog.Accounting,
		AccountingError:       backlog.AccountingError,
		SplitAccounting:       backlog.SplitAccounting,
		GraphEmptyGenerations: backlog.GraphEmptyGenerations,
		UnknownGenerations:    backlog.UnknownGenerations,
	}
	if backlog.Accounting != "unknown" {
		nodes := backlog.Nodes
		edges := backlog.Edges
		indexed := backlog.IndexedBytesEstimate
		accounting.Nodes = &nodes
		accounting.Edges = &edges
		accounting.IndexedBytesEstimate = &indexed
	}
	if backlog.SplitAccounting != "unknown" {
		eligible := backlog.Eligible
		accounting.Eligible = &eligible
		if backlog.EligibleDebt != nil {
			summary := viewsRetirementDebtSummary(*backlog.EligibleDebt)
			accounting.EligibleDebt = &summary
		}
		if backlog.ParkedDebt != nil {
			summary := viewsRetirementDebtSummary(*backlog.ParkedDebt)
			accounting.ParkedDebt = &summary
		}
	}
	return &daemon.RetirementBacklog{
		Generations:                 backlog.Generations,
		Retiring:                    backlog.Retiring,
		Parked:                      backlog.Parked,
		BytesEstimate:               backlog.BytesEstimate,
		DebtAgeSeconds:              backlog.DebtAgeSeconds,
		LastRemovedAt:               backlog.LastRemovedAt,
		RetirementBacklogAccounting: accounting,
	}
}

func viewsRetirementDebtSummary(summary indexer.RetirementDebtSummary) daemon.RetirementDebtSummary {
	out := daemon.RetirementDebtSummary{
		Generations:           summary.Generations,
		GraphEmptyGenerations: summary.GraphEmptyGenerations,
		UnknownGenerations:    summary.UnknownGenerations,
		SourceBytes:           summary.SourceBytes,
		Accounting:            summary.Accounting,
	}
	if summary.Accounting != "unknown" {
		nodes := summary.Nodes
		edges := summary.Edges
		indexed := summary.IndexedBytesEstimate
		out.Nodes = &nodes
		out.Edges = &edges
		out.IndexedBytesEstimate = &indexed
	}
	return out
}

// viewsPublicationStalls translates the coordinators' non-publishing runs onto
// the wire; a nil list stays nil so a healthy status omits the field.
func viewsPublicationStalls(stalls []indexer.CheckoutPublicationStall) []daemon.PublicationStall {
	if len(stalls) == 0 {
		return nil
	}
	out := make([]daemon.PublicationStall, 0, len(stalls))
	for _, s := range stalls {
		out = append(out, daemon.PublicationStall{
			CheckoutID:                     s.CheckoutID,
			ConsecutiveNonpublishingCycles: s.ConsecutiveNonpublishingCycles,
			Since:                          s.Since,
			LastPublicationAgeSeconds:      s.LastPublicationAgeSeconds,
			StallReason:                    s.StallReason,
			ChangeSetSize:                  s.ChangeSetSize,
		})
	}
	return out
}

// viewsStorageFailures translates the store's maintenance-failure register onto
// the wire. Like viewsStartFailures it is a translation rather than an alias —
// internal/daemon is the protocol package — and a nil register stays nil so the
// field is omitted: "nothing is stuck" must render as absence, not as an empty
// list that reads like a section someone forgot to fill in.
func viewsStorageFailures(failures []store_sqlite.StorageFailure) []daemon.StorageFailure {
	if len(failures) == 0 {
		return nil
	}
	out := make([]daemon.StorageFailure, 0, len(failures))
	for _, f := range failures {
		out = append(out, daemon.StorageFailure{
			GenerationID: f.GenerationID,
			Reason:       f.Reason,
		})
	}
	return out
}

// viewsStartFailures translates the lifecycle's start-failure ledger onto the
// wire. It is a translation rather than an alias because internal/daemon is the
// protocol package: its payloads are plain structs a client decodes without
// linking the indexer.
//
// A nil ledger stays nil so the field is omitted — "every checkout that wanted
// a loop has one" must render as absence, not as an empty list that reads like
// a section someone forgot to fill in.
func viewsStartFailures(failures []indexer.CoordinatorStartFailure) []daemon.CoordinatorStartFailure {
	if len(failures) == 0 {
		return nil
	}
	out := make([]daemon.CoordinatorStartFailure, 0, len(failures))
	for _, f := range failures {
		out = append(out, daemon.CoordinatorStartFailure{
			CheckoutID: f.CheckoutID,
			RootPath:   f.RootPath,
			Reason:     f.Reason,
			At:         f.At,
		})
	}
	return out
}

// collectEnrichmentProgress reflects the semantic manager's per-(repo,
// provider) enrichment statuses into the compact summary the daemon
// status line needs. Returns nil when no semantic manager is wired, or
// it has never recorded a pass — the "enrichment in progress" state
// with nothing behind it is exactly the bug this closes.
func (c *realController) collectEnrichmentProgress() *daemon.EnrichmentProgress {
	if c.indexer == nil {
		return nil
	}
	semMgr := c.indexer.SemanticManager()
	if semMgr == nil {
		return nil
	}
	return enrichmentProgressFromStatuses(semMgr.EnrichmentStatuses())
}

// enrichmentProgressFromStatuses is the pure reduction behind
// collectEnrichmentProgress, split out so it can be unit tested
// against literal semantic.EnrichmentStatus rows without wiring a
// live indexer + semantic manager. A repo counts as done once every
// provider recorded for it has reached a terminal state; the first
// running row (in the manager's stable repo/provider order) becomes
// Current.
func enrichmentProgressFromStatuses(statuses []semantic.EnrichmentStatus) *daemon.EnrichmentProgress {
	if len(statuses) == 0 {
		return nil
	}

	out := &daemon.EnrichmentProgress{}
	repoDone := make(map[string]bool)
	repoSeen := make(map[string]bool)
	for _, st := range statuses {
		repoSeen[st.Repo] = true
		if _, ok := repoDone[st.Repo]; !ok {
			repoDone[st.Repo] = true // assume done until a non-terminal provider says otherwise
		}
		switch st.State {
		case semantic.EnrichStateRunning:
			out.Running = true
			repoDone[st.Repo] = false
			if out.Current == nil {
				cur := &daemon.EnrichmentCurrent{
					Repo:            st.Repo,
					Provider:        st.Provider,
					DeadlineSeconds: st.DeadlineSeconds,
				}
				if !st.StartedAt.IsZero() {
					cur.ElapsedSeconds = time.Since(st.StartedAt).Seconds()
				}
				out.Current = cur
			}
		}
	}
	out.ReposTotal = len(repoSeen)
	for _, done := range repoDone {
		if done {
			out.ReposDone++
		}
	}
	return out
}

// searchSymbolsFetchFactor bounds how many name-index candidates
// SearchSymbols pulls before the File/Import and repo filters run. The name
// index cannot express those filters, so pushing the caller's limit down
// verbatim can return a page saturated with rows the filter then drops.
// Over-fetching absorbs that without giving up the bound; a repo-scoped
// probe over-fetches harder because one repo can be a thin slice of a
// multi-repo workspace.
const (
	searchSymbolsFetchFactor     = 8
	searchSymbolsRepoFetchFactor = 32
	searchSymbolsMaxFetch        = 2000
)

// SearchSymbols runs a substring match over node names and returns the
// matching symbols. It's the cheap probe path for clients (notably the
// Grep-redirect hook) that need a fast yes/no without setting up a full
// MCP session. File and Import nodes are excluded — the hook only cares
// about real symbol matches.
//
// Candidates come from the sharded name index — one shard read-locked at a
// time, with the fetch bound pushed down — not from AllNodes. AllNodes
// read-locks every shard at once and materialises a slice of the entire
// graph, so on a multi-repo daemon this probe queued behind the indexer's
// shard writers and blew past the hook's 200ms budget. The hook then logged
// probed_miss / timed_out and never once produced a hit.
//
// Path scopes the probe to the graph that path reads through. Without one the
// base corpus answers and the response carries no view block at all, which is
// what every client that predates routed views sends and still receives.
func (c *realController) SearchSymbols(ctx context.Context, p daemon.SearchSymbolsParams) (daemon.SearchSymbolsResult, error) {
	if err := ctx.Err(); err != nil {
		return daemon.SearchSymbolsResult{}, err
	}

	// No mu: servingStore is hoisted at construction (see the field comment),
	// and this is the probe path a hook calls on a sub-second budget. Taking mu
	// here is what made it wait out an in-flight reindex.
	var g graph.Reader = c.servingStore()

	if g == nil || p.Query == "" {
		return daemon.SearchSymbolsResult{}, nil
	}

	// The lease is held for exactly as long as the answer is being built: the
	// hits are copied out of the composed reader below, so nothing the caller
	// receives outlives the generations that produced it.
	view := c.resolveProbeView(ctx, p.Path)
	defer view.release()
	if err := ctx.Err(); err != nil {
		return daemon.SearchSymbolsResult{}, err
	}
	if !view.servable {
		// A registered working copy with no composed view. Reporting the
		// primary's symbols would cite another working copy's code as
		// evidence about this one.
		return daemon.SearchSymbolsResult{Hits: []daemon.SymbolHit{}, View: view.answer}, nil
	}
	if view.reader != nil {
		g = view.reader
	}
	if p.Repo == "" {
		p.Repo = view.searchScope
	}
	if p.Repo == "" && p.Path != "" {
		// A path was given, but its view names no repo to clamp the search
		// to. That is the case for a path no tracked repo claims, and also
		// when no view catalog is wired, when the checkout lookup failed, or
		// when a ready dedicated checkout has no graph row yet. Searching the
		// union graph would cite symbols from repos the path does not belong
		// to, and a hook would deny on that evidence. This is the untracked
		// side of the tracked-path clamp (#880). No hits means no deny, so
		// each of these cases fails open.
		return daemon.SearchSymbolsResult{Hits: []daemon.SymbolHit{}, View: view.answer}, nil
	}

	limit := p.Limit
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	hits := make([]daemon.SymbolHit, 0, limit)

	// Fast path. Everything that reaches this probe is a grep pattern the
	// hook already classified as identifier-shaped, and the overwhelmingly
	// common answer is a symbol whose short name matches exactly. byName is
	// a hash bucket per shard, so this is a handful of map lookups rather
	// than a walk over every name in the graph — the difference between
	// microseconds and blowing the hook's probe budget on a large graph.
	candidates, err := graph.FindNodesByNameContext(ctx, g, p.Query)
	if err != nil {
		return daemon.SearchSymbolsResult{}, err
	}
	for _, n := range candidates {
		if !probeSymbolCandidate(n, p.Repo) {
			continue
		}
		hits = append(hits, probeSymbolHit(n))
		if len(hits) >= limit {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return daemon.SearchSymbolsResult{}, err
	}
	if len(hits) > 0 {
		return daemon.SearchSymbolsResult{Hits: hits, View: view.answer}, nil
	}

	// Substring fallback, for patterns that name part of a symbol. The name
	// index cannot express the File/Import or repo filters, so a saturated
	// page can come back with every row filtered away — a query matching
	// many file paths crowds real symbols off it. Widen and retry rather
	// than under-report, but stay bounded: a few rounds capped at
	// searchSymbolsMaxFetch, still orders of magnitude below a full scan.
	//
	// The explicit Contains re-check preserves the pre-index semantics
	// exactly (full Unicode case folding, where SQLite's LIKE folds ASCII
	// only).
	needle := strings.ToLower(p.Query)
	fetch := limit * searchSymbolsFetchFactor
	if p.Repo != "" {
		fetch = limit * searchSymbolsRepoFetchFactor
	}
	for {
		if err := ctx.Err(); err != nil {
			return daemon.SearchSymbolsResult{}, err
		}
		if fetch > searchSymbolsMaxFetch {
			fetch = searchSymbolsMaxFetch
		}
		candidates, err = graph.FindNodesByNameContainingContext(ctx, g, p.Query, fetch)
		if err != nil {
			return daemon.SearchSymbolsResult{}, err
		}
		hits = hits[:0]
		for _, n := range candidates {
			if !probeSymbolCandidate(n, p.Repo) {
				continue
			}
			if !strings.Contains(strings.ToLower(n.Name), needle) {
				continue
			}
			hits = append(hits, probeSymbolHit(n))
			if len(hits) >= limit {
				break
			}
		}
		if err := ctx.Err(); err != nil {
			return daemon.SearchSymbolsResult{}, err
		}
		// Enough hits, the index is exhausted, or the bound is reached.
		if len(hits) >= limit || len(candidates) < fetch || fetch >= searchSymbolsMaxFetch {
			break
		}
		fetch *= 4
	}
	if err := ctx.Err(); err != nil {
		return daemon.SearchSymbolsResult{}, err
	}
	return daemon.SearchSymbolsResult{Hits: hits, View: view.answer}, nil
}

// probeSymbolCandidate reports whether n can answer a symbol probe. File and
// Import nodes are named for paths rather than code, so they must never make
// a grep pattern look like a real symbol; a repo-scoped probe additionally
// keeps only that repo's nodes.
func probeSymbolCandidate(n *graph.Node, repo string) bool {
	if n == nil {
		return false
	}
	if n.Kind == graph.KindFile || n.Kind == graph.KindImport {
		return false
	}
	// A synthetic node (a decorator's shared annotation node, an external
	// call terminal) defines nothing: `@dataclass` must not make a grep for
	// "dataclass" look like a search for indexed source.
	if synthetic, _ := n.Meta["synthetic"].(bool); synthetic {
		return false
	}
	if repo != "" && n.RepoPrefix != repo {
		return false
	}
	return true
}

func probeSymbolHit(n *graph.Node) daemon.SymbolHit {
	return daemon.SymbolHit{
		Name:     n.Name,
		Kind:     string(n.Kind),
		FilePath: n.FilePath,
		Line:     n.StartLine,
	}
}

// AttachWatcher is called by warmup to hand over the MultiWatcher once
// it has been initialized. Until this is called, the lifecycle skips the
// per-repo watcher attach — a newly-tracked repo gets its watcher when the
// warmup-constructed MultiWatcher iterates mi.AllMetadata() at startup.
//
// The lifecycle reads the watcher through this same pointer, so every
// surface's attach and detach hit the one live watcher.
func (c *realController) AttachWatcher(mw *indexer.MultiWatcher) {
	if mw == nil {
		for {
			previous := c.multiWatcher.Load()
			if previous == nil || previous.watcher == nil || c.multiWatcher.CompareAndSwap(previous, nil) {
				return
			}
		}
	}
	slot := &daemonWatcherSlot{watcher: mw}
	if !c.multiWatcher.CompareAndSwap(nil, slot) {
		_ = mw.Stop()
		return
	}
	c.configureWatcher(mw)
	if !c.multiWatcher.CompareAndSwap(slot, &daemonWatcherSlot{watcher: mw, ready: true}) {
		_ = mw.Stop()
	}
}

// startAndAttachWatcher reserves ownership before touching the filesystem.
// Stop either stops that exact watcher or wins before the reservation, in which
// case no Start is admitted. MultiWatcher's own Start/Stop boundary serializes
// an already-admitted physical start. Callbacks run outside any handoff lock.
func (c *realController) startAndAttachWatcher(ctx context.Context, mw *indexer.MultiWatcher) error {
	return c.startAndAttachWatcherWith(ctx, mw, mw.Start)
}

// The explicit start operation gives deterministic tests a scheduling barrier;
// production always supplies this exact watcher's physical Start method.
func (c *realController) startAndAttachWatcherWith(ctx context.Context, mw *indexer.MultiWatcher, start func() error) error {
	if err := ctx.Err(); err != nil {
		_ = mw.Stop()
		return err
	}
	slot := &daemonWatcherSlot{watcher: mw}
	if !c.multiWatcher.CompareAndSwap(nil, slot) {
		_ = mw.Stop()
		return context.Canceled
	}
	reject := func(err error) error {
		c.multiWatcher.CompareAndSwap(slot, nil)
		_ = mw.Stop()
		return err
	}
	if err := ctx.Err(); err != nil {
		return reject(err)
	}
	if err := start(); err != nil {
		return reject(err)
	}
	c.configureWatcher(mw)
	if err := ctx.Err(); err != nil {
		return reject(err)
	}
	if !c.multiWatcher.CompareAndSwap(slot, &daemonWatcherSlot{watcher: mw, ready: true}) {
		return reject(context.Canceled)
	}
	return nil
}

func (c *realController) configureWatcher(mw *indexer.MultiWatcher) {
	if c.health != nil {
		c.health.setWatchStatuses(func() map[string]indexer.RepoWatchStatus {
			if live := c.watcher(); live != nil {
				return live.RepoWatchStatuses()
			}
			return nil
		})
	}
	if c.lifecycle == nil {
		return
	}
	c.lifecycle.SetWatcherSource(func() indexer.RepoWatcher {
		// A typed nil in an interface is not nil; return the untyped one so
		// the lifecycle's "is there a watcher yet" test stays honest.
		if live := c.watcher(); live != nil {
			return live
		}
		return nil
	})
	mw.OnWorktreeChangeContext(func(dispatchCtx context.Context, repoPrefix, _ string) {
		resolveCtx, cancel := context.WithTimeout(dispatchCtx, 10*time.Second)
		familyID, err := c.lifecycle.ResolveFamilyID(resolveCtx, repoPrefix)
		cancel()
		if err != nil {
			c.logger.Debug("worktree topology event could not resolve family",
				zap.String("repo", repoPrefix), zap.Error(err))
			return
		}
		retainedCtx, release := mw.RetainTopologyDispatch(dispatchCtx)
		c.nudgeFamilyTopologyRequest(retainedCtx, familyID, release)
	})
}

// watcher reads the attached MultiWatcher without touching the coarse mutex.
// The teardown path needs it, and taking mu there would put the stop request
// back behind the minutes-long track / reload / enrichment it is trying to end.
func (c *realController) watcher() *indexer.MultiWatcher {
	if slot := c.multiWatcher.Load(); slot != nil && slot.ready {
		return slot.watcher
	}
	return nil
}

// StopWatcher halts filesystem watching. Called first during teardown so no
// late event races the snapshot write — we want the snapshot to reflect a
// quiescent graph, not one being mutated by an in-flight re-index.
//
// Deliberately lock-free: this is the first statement of the daemon's shutdown
// hook, and it used to take the coarse controller mutex just to read the
// watcher pointer, which meant `gortex daemon stop` queued behind whatever
// long operation was holding it.
func (c *realController) StopWatcher() {
	if slot := c.multiWatcher.Swap(&daemonWatcherSlot{}); slot != nil && slot.watcher != nil {
		_ = slot.watcher.Stop()
	}
}

// MarkReady flips the ready flag once references are resolved and the graph
// is queryable, recording how long the parse + resolve stage took. Safe to
// call concurrently with Status (atomic loads on the read side).
func (c *realController) MarkReady(d time.Duration) {
	c.warmupSeconds.Store(int64(d.Seconds()))
	c.ready.Store(true)
}

// IsReady reports whether the graph is resolved and queryable. The socket
// accepts connections before this; callers waiting to issue queries should
// wait for IsReady.
func (c *realController) IsReady() bool {
	return c.ready.Load()
}

// MarkEnriched flips the enrichment-complete flag once semantic enrichment
// and the graph-wide derivation passes finish in the background, recording
// the full warmup duration. It also sets ready, so the degenerate path where
// MarkReady was skipped still reports a usable daemon.
//
// It also clears a warmup-incomplete outcome: a startup catch-up that
// succeeded on retry completes the warmup it left incomplete.
func (c *realController) MarkEnriched(d time.Duration) {
	c.enrichSeconds.Store(int64(d.Seconds()))
	c.enriched.Store(true)
	c.ready.Store(true)
	c.warmupIncomplete.Store(false)
	c.incompleteReason.Store(nil)
}

// MarkWarmupIncomplete records that the warmup tail finished without
// completing its startup resolve, with the client-facing reason. The daemon
// stays usable — ready is set even when compute-ready was skipped, as
// MarkEnriched does — but enrichment is not claimed.
func (c *realController) MarkWarmupIncomplete(reason string) {
	c.incompleteReason.Store(&reason)
	c.warmupIncomplete.Store(true)
	c.ready.Store(true)
}

// SetEnrichmentPartial records why an enriched warmup's semantic enrichment
// did not cover every repository; empty clears it.
func (c *realController) SetEnrichmentPartial(detail string) {
	if detail == "" {
		c.enrichmentPartial.Store(nil)
		return
	}
	c.enrichmentPartial.Store(&detail)
}

func loadString(p *atomic.Pointer[string]) string {
	if v := p.Load(); v != nil {
		return *v
	}
	return ""
}

// WarmupIncomplete reports whether the warmup ended without completing.
func (c *realController) WarmupIncomplete() bool {
	return c.warmupIncomplete.Load()
}

// warmupSettled reports whether the warmup tail has finished, successfully or
// not: the point after which whole-store reads no longer compete with it.
func (c *realController) warmupSettled() bool {
	return c.enriched.Load() || c.warmupIncomplete.Load()
}

// IsEnriched reports whether the background enrichment + derivation passes
// have finished. Background timers (the periodic snapshotter) gate on this
// rather than IsReady so they don't fight the enrichment pipeline for shard
// locks and GC budget.
func (c *realController) IsEnriched() bool {
	return c.enriched.Load()
}

// Shutdown gives the caller (the daemon main) a chance to flush any
// per-instance stores. The actual socket teardown is the Server's job.
//
// Takes shutdownMu, never mu: a stop request must not queue behind the
// long-running work it is trying to end.
func (c *realController) Shutdown(_ context.Context) error {
	c.shutdownMu.Lock()
	hook := c.onShutdown
	c.shutdownMu.Unlock()
	if hook != nil {
		return hook()
	}
	return nil
}

// setShutdownHook installs the flush-and-close hook Shutdown invokes.
func (c *realController) setShutdownHook(hook func() error) {
	c.shutdownMu.Lock()
	c.onShutdown = hook
	c.shutdownMu.Unlock()
}
