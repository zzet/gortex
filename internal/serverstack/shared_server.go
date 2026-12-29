package serverstack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/savings"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/goanalysis"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/semantic/scip"
	"github.com/zzet/gortex/internal/semantic/tstypes"
	"github.com/zzet/gortex/internal/telemetry"
)

// Lifecycle selects whether the entry point's warm-restart machinery is
// appropriate and what the store-lock posture is. Every lifecycle runs
// against the sqlite store; they differ only in where that store lives and
// whether it is locked.
type Lifecycle int

const (
	// LifecycleDaemon is the durable, long-lived daemon — including its
	// HTTP surface: a shared store under the cross-process store lock.
	LifecycleDaemon Lifecycle = iota
	// LifecycleOneshot is the ephemeral embedded server: a sqlite store on
	// a private per-process path that the caller supplies and deletes, and
	// no store lock — its graph lives and dies with the process.
	LifecycleOneshot
)

// Writable reports whether the lifecycle owns a *shared* durable store and
// therefore takes the cross-process store lock. One-shot is deliberately
// excluded: it runs against a private temp file no other process can name,
// so an advisory flock would guard nothing while still making two
// concurrent `gortex mcp` fallbacks fight over the lock file.
func (l Lifecycle) Writable() bool { return l == LifecycleDaemon }

// SharedServerConfig carries the knobs that vary between the daemon, the
// HTTP surface, and the one-shot embedded path. The first block is the
// authoritative public surface consumers cite; the rest are
// entry-point-resolved options threaded through with the already-loaded
// config rather than re-derived here.
type SharedServerConfig struct {
	Lifecycle Lifecycle // store-lock posture
	Index     string    // workspace root the indexer/LSP/bind anchor at
	Backend   string    // "" or "sqlite" — the sqlite store is the only backend
	// BackendPath names the store file. Empty means the shared default
	// (~/.gortex/store/store.sqlite) — which only a lifecycle that takes
	// the store lock may use, so LifecycleOneshot must set it to a private
	// per-process path it owns and deletes.
	BackendPath string
	HTTPAddr    string // opts the lifecycle into the /mcp HTTP surface
	Watch       bool   // filesystem watcher / incremental reindex

	// Entry-point-resolved options (not part of the authoritative surface).
	Config            *config.Config       // loaded .gortex.yaml (required)
	Global            *config.GlobalConfig // loaded ~/.gortex/config.yaml
	Logger            *zap.Logger
	Version           string
	MigrationObserver store_sqlite.MigrationObserver
	// UpgradeContext stops a long store upgrade when it ends; the next open
	// continues from the same place. Nil never stops one.
	UpgradeContext context.Context
	// Set only by the acceptance-tagged per-invocation configurator.
	sqliteUpgradeOption store_sqlite.Option
	Embedder            EmbedderRequest
	SideStores          SideStores
	ScopeWorkspace      string
	ScopeProject        string
	// ActiveProject names the project the MCP server should start scoped
	// to (multi-repo mode hint). Empty leaves it unset.
	ActiveProject string
	// SemanticMode selects the goanalysis provider mode: "callgraph"
	// builds the call graph; anything else (default) type-checks.
	SemanticMode string
	// SavingsPath overrides the token-savings ledger database; empty
	// defaults to the machine-global sidecar under the data dir
	// (savings.DefaultDBPath() — the same database the `gortex savings`
	// CLI reads), independent of SideStores: deriving it from a per-mode
	// side-store dir would split the ledger between writer and reader.
	// Tests MUST set it (with SavingsLegacyJSON) to temp paths or the
	// constructor mutates the developer's real ledger. SavingsRepo
	// scopes the accumulated totals (empty = workspace-global).
	// SavingsLegacyJSON names the flat-file era's cumulative
	// savings.json to import once — its sibling .jsonl event log rides
	// along; empty uses the historical default location under the
	// cache dir.
	SavingsPath       string
	SavingsLegacyJSON string
	SavingsRepo       string
}

// SideStores configures where the agent-authored knowledge stores
// persist. Each (dir, repo) pair selects the sidecar DB file (dir, which
// opens <dir>/sidecar.sqlite) and the partition key (repo, hashed via
// persistence.RepoCacheKey); an empty dir OR repo yields an in-memory
// store that never flushes. The zero value therefore makes every store
// ephemeral — entry points opt into persistence explicitly, encoding
// whether the server owns one repo (per-repo keying) or many (a scope such
// as persistence.DaemonScope).
type SideStores struct {
	// NotesDir / NotesRepo back the durable, repo-partitioned notes and
	// development-memory stores.
	NotesDir  string
	NotesRepo string
	// FeedbackDir / FeedbackRepo back feedback, the combo tracker, and the
	// frecency tracker (the implicit-signal stores).
	FeedbackDir  string
	FeedbackRepo string
	// NotebookPath is the repository-local notebook root (committed to
	// git so it travels with the repo); empty leaves the notebook
	// uninitialised.
	NotebookPath string
}

// SharedServer bundles the constructed stack plus the teardown chain.
type SharedServer struct {
	Graph        graph.Store
	Indexer      *indexer.Indexer
	MultiIndexer *indexer.MultiIndexer // nil in single-repo standalone
	Engine       *query.Engine
	MCP          *gortexmcp.Server
	ConfigMgr    *config.ConfigManager
	Overlays     *daemon.OverlayManager
	// CheckoutLifecycle owns every checkout lifecycle side effect — track,
	// forget, reload, the periodic sweep — for every entry point wired to
	// this stack. Nil in single-repo standalone, where there is no
	// multi-repo indexer to own a tracked set.
	CheckoutLifecycle *indexer.CheckoutLifecycle
	// DedicatedBaseRuntime is the process-wide dedicated-base publisher
	// runtime this stack constructed and installed on the lifecycle before
	// any owner could be registered. Every later publication trigger must
	// use this one value. Nil in single-repo standalone and whenever the
	// backend is not the sqlite store (nothing publishes there).
	DedicatedBaseRuntime *indexer.DedicatedBaseRuntime
	// OutputGenerationAuthority is the process-wide authority every repository
	// mutation admits through: the generation-zero lanes (owned and orphan),
	// the multi-repo cold batch, the topology transitions and the checkout
	// source-edit leases. It is installed on the standalone Indexer AND on the
	// MultiIndexer, so the standalone Indexer this stack hands to the MCP
	// server cannot mutate on a lane with no named owner. Never nil.
	OutputGenerationAuthority *indexer.OutputGenerationAuthority
	// StorePath is the graph store file this stack actually opened: the
	// caller's BackendPath expanded to an absolute path, or the platform
	// default when it was empty. Entry points publish it so out-of-band
	// readers can find the same store instead of re-deriving the default.
	StorePath string

	// ResolverLSPRegistry / LSPRouter are the resolve-time LSP wiring the
	// entry point's warmup hooks reference; nil when semantic enrichment
	// is off.
	ResolverLSPRegistry *lsp.ResolverHelperRegistry
	LSPRouter           *lsp.Router

	cleanup        []sharedCleanup // run LIFO by Close (backend close, savings flush).
	closeOnce      sync.Once
	closeErr       error
	logger         *zap.Logger
	semanticOwner  *semantic.Manager     // constructed once, immutable after publication
	telemetryOwner *telemetrySenderOwner // construction-owned, joined before file-store teardown
	// sidecarPaths are the sidecar databases this stack caused to be
	// opened — the side stores and the savings ledger. They are released
	// after the teardown chain, not inside it.
	sidecarPaths []string
	closeSidecar func(string) error // nil selects persistence.CloseSidecar
}

type sharedCleanup struct {
	name  string
	close func() error
}

// addCleanup is construction-only; Close begins after the stack is published.
func (s *SharedServer) addCleanup(name string, close func() error) {
	s.cleanup = append(s.cleanup, sharedCleanup{name: name, close: close})
}

// BeginSemanticClose interrupts semantic passes and legacy provider calls
// before warmup/lifecycle joins can wait on them. Actual completion and errors
// remain the named semantic_manager cleanup step before the backend closes.
func (s *SharedServer) BeginSemanticClose() {
	if s != nil && s.semanticOwner != nil {
		s.semanticOwner.BeginClose()
	}
}

// BeginBackgroundClose cancels the MCP notifier before lifecycle's analysis
// lane is joined. Its actual completion remains the mcp_background step. It
// also announces the close to the store, so that a writer the shutdown joins
// does not sit out one of the store's own index builds first.
func (s *SharedServer) BeginBackgroundClose() {
	if s == nil {
		return
	}
	if store, ok := s.Graph.(interface{ BeginClose() }); ok {
		store.BeginClose()
	}
	if s.MCP != nil {
		s.MCP.BeginBackgroundClose()
	}
	s.telemetryOwner.Cancel()
}

// Close runs the teardown chain LIFO, then releases every sidecar database
// the stack opened.
//
// The sidecar handles go last, outside the chain: every cleanup step that
// might still write a note, a memory or a saving has finished by then.
// Leaving them open pins the sidecar files for the life of the process,
// which the daemon can afford and a one-shot stack cannot — on Windows an
// open file cannot be deleted, so the directory holding it survives
// teardown. persistence.CloseSidecar is a no-op for a path nothing opened,
// so listing a store that stayed in memory costs nothing.
func (s *SharedServer) Close() error {
	s.closeOnce.Do(func() {
		// Standalone entrypoints share the same cancel-before-join contract.
		s.BeginSemanticClose()
		s.BeginBackgroundClose()
		s.CheckoutLifecycle.Cancel()
		var errs []error
		run := func(name string, close func() error) {
			started := time.Now()
			if s.logger != nil {
				s.logger.Info("serverstack: shutdown phase start", zap.String("phase", name))
			}
			err := close()
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			}
			if s.logger != nil {
				s.logger.Info("serverstack: shutdown phase complete", zap.String("phase", name), zap.Duration("elapsed", time.Since(started)), zap.Error(err))
			}
		}
		for i := len(s.cleanup) - 1; i >= 0; i-- {
			step := s.cleanup[i]
			run(step.name, step.close)
		}
		closeSidecar := s.closeSidecar
		if closeSidecar == nil {
			closeSidecar = persistence.CloseSidecar
		}
		for _, path := range s.sidecarPaths {
			run("sidecar "+path, func() error { return closeSidecar(path) })
		}
		s.sidecarPaths = nil
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// joinDaemonRows takes over the notes, memories, suppressions and learned tools
// of earlier versions, which kept them under a key for each folder that the
// daemon was started in.
func joinDaemonRows(dir string, global *config.GlobalConfig, logger *zap.Logger) {
	folders := append(global.ConfiguredRepoRoots(), string(filepath.Separator))
	if home, err := os.UserHomeDir(); err == nil {
		folders = append(folders, home)
	}
	moved, left, err := persistence.JoinDaemonRows(dir, folders)
	if err != nil {
		logger.Warn("could not take over all notes and memories of an earlier version; the next start tries again",
			zap.String("dir", dir), zap.Error(err))
	}
	if len(moved) > 0 {
		logger.Info("took over the notes and memories of an earlier version",
			zap.String("dir", dir), zap.Strings("keys", moved))
	}
	if len(left) > 0 {
		logger.Info("left notes and memories where they are that may belong to a single project",
			zap.String("dir", dir), zap.Strings("keys", left))
	}
}

// telemetrySendInterval bounds how often the daemon flushes the in-memory
// usage recorder and attempts to send completed daily aggregates. Long, since
// only whole UTC days are ever sent and MaybeSend self-limits to once per day.
const telemetrySendInterval = 6 * time.Hour

// telemetryConsentTTL bounds how often the daemon recorder re-reads consent on
// the hot record path — short enough that `gortex telemetry off` stops
// recording promptly, long enough to avoid a consent-file read per tool call.
const telemetryConsentTTL = 5 * time.Second

// startTelemetrySender launches the daemon-only periodic flush-and-send loop
// and returns a stop function for the cleanup chain. It re-resolves consent
// each tick so `gortex telemetry off` stops transmission within one interval,
// and is a complete no-op while GORTEX_TELEMETRY_ENDPOINT is unset.
type telemetrySenderOwner struct {
	cancel context.CancelFunc
	done   <-chan struct{}
}

func (o *telemetrySenderOwner) Cancel() {
	if o != nil {
		o.cancel()
	}
}
func (o *telemetrySenderOwner) Close() {
	if o != nil {
		o.Cancel()
		<-o.done
	}
}

func startTelemetrySender(srv *gortexmcp.Server, store *telemetry.Store, dir, version string) *telemetrySenderOwner {
	return startTelemetrySenderWithInterval(srv, store, dir, version, telemetrySendInterval)
}

func startTelemetrySenderWithInterval(srv *gortexmcp.Server, store *telemetry.Store, dir, version string, interval time.Duration) *telemetrySenderOwner {
	sender := telemetry.NewSender(store, dir, version, os.Getenv)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		flushAndSend := func() {
			if ctx.Err() != nil {
				return
			}
			srv.FlushTelemetry()
			// A contextless file flush is still an actual owner. Cancellation
			// prevents another send, but Close waits for the flush to return.
			if ctx.Err() != nil {
				return
			}
			consent := telemetry.ResolveConsent(telemetry.LoadConsentConfig(dir), os.Getenv)
			sender.MaybeSend(ctx, consent)
		}
		flushAndSend()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				flushAndSend()
			}
		}
	}()
	return &telemetrySenderOwner{cancel: cancel, done: done}
}

// Construction only: install the actual producer and its named completion
// together before publishing the stack. Shutdown never attaches a replacement.
func (s *SharedServer) installTelemetrySender(srv *gortexmcp.Server, store *telemetry.Store, dir, version string) {
	owner := startTelemetrySender(srv, store, dir, version)
	s.telemetryOwner = owner
	s.addCleanup("telemetry_sender", func() error { owner.Close(); return nil })
}

// NewSharedServer builds the whole server stack — graph.Store ->
// parser.Registry -> indexer -> query.Engine -> mcp.Server plus every
// side-effect init — through one wiring shared by the daemon, the HTTP
// surface, and the one-shot embedded path. Snapshot warm-start and the
// per-repo warmup loop stay with the entry point (they orchestrate around
// the returned graph/indexer); this constructor is the dedup spine for
// the stack wiring itself.
func NewSharedServer(cfg SharedServerConfig) (*SharedServer, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	conf := cfg.Config
	if conf == nil {
		conf = config.Default()
	}
	// Reject an unusable backend name here, before the store lock is taken
	// and before any path is resolved, so the caller gets the naming error
	// rather than a downstream symptom of it.
	if err := checkBackend(cfg.Backend); err != nil {
		return nil, err
	}
	// A one-shot server takes no store lock, so it must not be able to
	// reach the shared default store: resolveBackendPath("") would hand it
	// ~/.gortex/store/store.sqlite, and a second unlocked writer on the
	// daemon's database is how that file gets corrupted. Refuse rather
	// than silently share.
	if cfg.Lifecycle == LifecycleOneshot &&
		strings.TrimSpace(cfg.BackendPath) == "" {
		return nil, errors.New("one-shot server requires an explicit BackendPath: " +
			"it holds no store lock and must not open the shared default store")
	}

	// Load user-defined domain-extractor rules (TOML tree-sitter patterns).
	for _, pattern := range conf.RuleFiles {
		matches, _ := filepath.Glob(pattern)
		if len(matches) == 0 {
			matches = []string{pattern}
		}
		for _, rp := range matches {
			if n, lerr := astquery.LoadUserRulesFile(rp); lerr != nil {
				logger.Warn("serverstack: failed to load domain rule file",
					zap.String("file", rp), zap.Error(lerr))
			} else if n > 0 {
				logger.Info("serverstack: loaded domain-extractor rules",
					zap.String("file", rp), zap.Int("rules", n))
			}
		}
	}

	s := &SharedServer{logger: logger}
	// Each leftover file has to be opened, and nothing waits for the result.
	go resolver.RemoveStaleLSPSpools(os.TempDir(), logger)

	// Resolve the store path once: the lock, the open, and the path published
	// on SharedServer must all name the same file. The backend name was
	// already rejected above, before anything touched the filesystem.
	storePath, err := resolveBackendPath(cfg.BackendPath, "store.sqlite")
	if err != nil {
		return nil, err
	}
	s.StorePath = storePath

	// Cross-process store lock: a writable, on-disk lifecycle
	// acquires an advisory flock on store.sqlite.lock and fails fast if
	// another process owns the store. SQLite's in-process writeMu +
	// busy_timeout serialise in-process writers only; nothing else stops
	// a second OS process opening the same file and corrupting it.
	storeLockHeld := false // set true once the exclusive store flock is owned below
	if cfg.Lifecycle.Writable() {
		lock := flock.New(storePath + ".lock")
		locked, lerr := lock.TryLock()
		if lerr != nil {
			return nil, fmt.Errorf("acquire store lock %q: %w", storePath+".lock", lerr)
		}
		if !locked {
			hint := "the store is already owned by another gortex process"
			fields := []zap.Field{zap.String("lock_path", storePath+".lock")}
			if pid, ok := daemon.RunningPID(); ok {
				hint = fmt.Sprintf("store already owned by daemon pid %d", pid)
				fields = append(fields, zap.Int("owner_pid", pid))
			}
			if logger != nil {
				logger.Error("daemon: failed to acquire store lock because another daemon holds it", fields...)
			}
			return nil, fmt.Errorf("%s — stop it first (`gortex daemon stop`)", hint)
		}
		s.addCleanup("store_lock", lock.Unlock)
		storeLockHeld = true
		// Expired pre-upgrade backups go before the store opens, so the space
		// they free counts toward an upgrade's free-space check. Only under
		// the lock: a partial copy can be in progress only while some process
		// holds it.
		pruneStoreUpgradeBackups(storePath, logger, time.Now())
	}

	// allowRebuild is gated on actually holding the store lock: only then may
	// the sqlite backend rebuild a supported older schema when necessary.
	g, backendCleanup, err := openBackendWithUpgradeOption(cfg.Backend, storePath, logger, storeLockHeld,
		store_sqlite.WithOptions(cfg.sqliteUpgradeOption, store_sqlite.WithUpgradeContext(cfg.UpgradeContext)), cfg.MigrationObserver)
	if err != nil {
		// Backend initialization can fail after the store lock was acquired.
		return nil, errors.Join(err, s.Close())
	}
	s.addCleanup("backend", backendCleanup)
	s.Graph = g
	if cfg.MigrationObserver != nil {
		cfg.MigrationObserver(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationStoreOpened})
	}

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	languages.RegisterCustomGrammars(reg, conf.Index.Grammars, logger)
	languages.RegisterExtractorPlugins(reg, conf.Index.ExtractorPlugins, logger)
	languages.RegisterFallbackChunkers(reg, conf.Index.FallbackChunkers, logger)

	idx := indexer.New(g, reg, conf.Index, logger)
	s.Indexer = idx

	// Semantic enrichment (opt-in). A daemon-managed LSP router owns
	// subprocess lifecycle; SCIP + goanalysis providers register eagerly;
	// Manager.SetLSPRouter installs the bridge so EnrichAll can lazy-spawn
	// LSPs on demand. RegisterAvailable auto-registers every known LSP
	// spec whose binary resolves on PATH (per-spec / GORTEX_LSP_DISABLE
	// opt-out). All lifecycles get this (reconciles the prior mcp-only
	// drift where the embedded path skipped auto-registration).
	var semMgr *semantic.Manager
	if conf.Semantic.Enabled {
		semCfg := semantic.Config{
			Enabled:           conf.Semantic.Enabled,
			TimeoutSeconds:    conf.Semantic.TimeoutSeconds,
			EnrichOnWatch:     conf.Semantic.EnrichOnWatch,
			WatchDebounceMs:   conf.Semantic.WatchDebounceMs,
			RefuteUnconfirmed: conf.Semantic.RefuteUnconfirmed,
			ExcludeGlobs:      conf.Semantic.ExcludeGlobs,
			LSPSweep:          conf.Semantic.LSPSweep,
			LSPOpenDocs:       conf.Semantic.LSPOpenDocs,
			LSPMaxParallel:    conf.Semantic.LSPMaxParallel,
			EagerLSP:          EagerLSPEnabled(conf.Semantic),
		}
		for _, pc := range conf.Semantic.Providers {
			semCfg.Providers = append(semCfg.Providers, semanticProviderConfig(pc))
		}
		semMgr = semantic.NewManager(semCfg, logger)
		// Own it immediately, including constructor-error cleanup. The stack
		// is still unpublished: boot registration below cannot race shutdown.
		s.semanticOwner = semMgr
		s.addCleanup("semantic_manager", semMgr.Close)

		goMode := goanalysis.ModeTypeCheck
		if cfg.SemanticMode == "callgraph" {
			goMode = goanalysis.ModeCallGraph
		}
		goProvider := goanalysis.NewProvider(goMode, goTypesIncludeTests(), logger)
		// The go/packages "go-types" provider owns Go enrichment when the
		// toolchain is present: it type-checks the module once in-process and
		// stamps every symbol's exact type plus resolves stdlib/dep calls to
		// real nodes, in a fraction of the time the per-request gopls LSP pass
		// takes (which additionally leaves external calls as dead stubs). As an
		// eager provider it claims the "go" language slot, so the LSP router's
		// gopls spec is skipped as a gap-filler and never spawns. Registration
		// is gated on Available() (a `go` toolchain on PATH): without it the
		// slot stays open and gopls / the tree-sitter floor serve Go instead.
		if goTypesEnrichEnabled(conf.Semantic) && goProvider.Available() {
			semMgr.RegisterProvider(goProvider)
		}
		contracts.SetBindingResolver(goProvider)

		// In-process tree-sitter type resolvers — always-available
		// (no external binary), supplemental (they coexist with LSP /
		// SCIP providers instead of competing for the language slot).
		// Disable one via a `semantic.providers` entry with
		// `enabled: false` under its name (e.g. "java-types").
		for _, tp := range tstypes.DefaultProviders(logger) {
			semMgr.RegisterProvider(tp)
		}

		// Only the embedded single-repo path (cfg.Index set) has one
		// meaningful default workspace. The daemon tracks many repos and is
		// routinely launched from none of them, so its default stays empty:
		// every caller passes the tracked repo's own root per request, and
		// one that forgets now fails loudly instead of spawning a language
		// server in the daemon's launch directory.
		lspRouter := lsp.NewRouter(cfg.Index, logger).
			WithIdleTimeout(lsp.IdleTimeoutFromEnv(10 * time.Minute)).
			WithReaperInterval(time.Minute).
			WithMaxAlive(6).
			WithAdditionalWorkspaceFolders(conf.Semantic.AdditionalWorkspaceFolders).
			WithEnrichExcludeGlobs(conf.Semantic.ExcludeGlobs).
			WithEnrichSweepMode(semCfg.LSPSweep).
			WithEnrichOpenDocs(semCfg.LSPOpenDocs).
			WithEnrichMaxParallel(semCfg.LSPMaxParallel)
		semMgr.SetLSPRouter(lspRouter)

		for _, pc := range semCfg.Providers {
			if !pc.Enabled {
				continue
			}
			switch {
			case strings.HasPrefix(pc.Name, "scip-") && pc.Command != "":
				scipProv := scip.NewProvider(pc.Command, pc.Args, pc.Languages, semCfg.TimeoutSeconds, logger)
				if pc.Mode == "definitions" {
					scipProv = scipProv.WithDefinitionsOnly()
				}
				semMgr.RegisterProvider(scipProv)
			case lsp.SpecByName(pc.Name) != nil:
				var connect *lsp.ConnectSpec
				if pc.Connect != nil {
					connect = &lsp.ConnectSpec{
						Network:       pc.Connect.Network,
						Address:       pc.Connect.Address,
						FallbackSpawn: pc.Connect.FallbackSpawn,
					}
				}
				lspRouter.RegisterSpec(lsp.SpecWithOverridesConnect(
					lsp.SpecByName(pc.Name), pc.Command, pc.Args, pc.Env, connect))
			case pc.Daemon:
				semMgr.RegisterProvider(lsp.NewProvider(pc.Command, pc.Args, pc.Languages, pc.Daemon, pc.MaxParallel, logger))
			}
		}

		disabled := LspDisabledSet(conf.Semantic.Providers, os.Getenv("GORTEX_LSP_DISABLE"))
		var autoRegistered []string
		if !disabled["__all__"] {
			autoRegistered = lspRouter.RegisterAvailable(disabled)
		}

		idx.SetSemanticManager(semMgr)

		if !IsFalsyEnv("GORTEX_LSP_RESOLVER") {
			s.ResolverLSPRegistry = lsp.NewResolverHelperRegistry()
			// Its registration producers (warmup/lifecycle) join before this
			// snapshot runs. Beginning semantic close must not snapshot it early.
			s.addCleanup("resolver_helpers", s.ResolverLSPRegistry.Close)
			s.LSPRouter = lspRouter
			idx.SetResolverLSPHelper(s.ResolverLSPRegistry)
			// Single-repo standalone mode: anchor a "" prefix helper at
			// the workspace the server points at. Only fires when Index is
			// set (the embedded path); the daemon leaves Index empty and
			// registers per-repo helpers via the OnRepoTracked hook.
			if cfg.Index != "" {
				if abs, aerr := filepath.Abs(cfg.Index); aerr == nil {
					helper, specs := BuildResolverLSPHelperForRepo(lspRouter, abs, lsp.ResolverPoolSizeFromEnv(1), logger)
					if helper != nil {
						s.ResolverLSPRegistry.Register("", helper)
						logger.Info("serverstack: single-repo resolve-time LSP helpers registered",
							zap.Strings("specs", specs))
					}
				}
			}
			logger.Info("serverstack: resolve-time LSP hot path enabled")
		} else {
			logger.Info("serverstack: resolve-time LSP hot path disabled (GORTEX_LSP_RESOLVER=0)")
		}

		logger.Info("serverstack: semantic enrichment enabled",
			zap.Int("providers", len(semCfg.Providers)),
			zap.Strings("lsp_auto_registered", autoRegistered))
	}

	// Layer the global ~/.gortex/config.yaml `embedding:` block under the
	// repo-local one before resolving the embedder, so an `embedding:` block in
	// the global file is honoured while any repo-local non-zero field still
	// wins. Done here (not at the LLM merge below) so it precedes ResolveEmbedder
	// and leaves its flag/env precedence untouched. Warn about any unrecognised
	// top-level keys — most often an `embedding:` block written in the wrong file.
	embGlobal := cfg.Global
	if embGlobal == nil {
		var gerr error
		if embGlobal, gerr = config.LoadGlobal(); gerr != nil {
			// A malformed global file is otherwise silently ignored — exactly
			// when its embedding/llm block would have taken effect.
			logger.Warn("serverstack: global config could not be parsed — its embedding/llm block is ignored",
				zap.Error(gerr))
		}
	}
	conf.Embedding = embGlobal.MergeEmbeddingInto(conf.Embedding)
	// Diagnose unknown keys in the file that was actually loaded (which may be an
	// overridden path from cfg.Global), not always the default location.
	globalPath := ""
	if embGlobal != nil {
		globalPath = embGlobal.ConfigPath()
		if embGlobal.MisplacedSemantic != nil {
			logger.Warn("serverstack: semantic settings in the global roster config do not configure the daemon",
				zap.String("path", globalPath),
				zap.String("hint", "move semantic settings to the daemon's .gortex.yaml or start it with --config"))
		}
	}
	if unknown := config.UnknownGlobalKeys(globalPath); len(unknown) > 0 {
		logger.Warn("serverstack: ~/.gortex/config.yaml contains keys gortex does not recognize",
			zap.Strings("keys", unknown),
			zap.String("hint", "these keys are ignored; daemon settings such as views belong in .gortex.yaml in the same folder, see docs/configuration.md"))
	}

	// Embeddings: explicit flag/env > `embedding:` config > default (off
	// unless a real local/api provider or explicit opt-in is configured).
	embedder, embProvider, embDesc, embReport, embErr := resolveEmbedderWithProvider(cfg.Embedder, conf)
	// Probe API-backed providers up front so Dimensions() is truthful before
	// we log it and before anything gates on the embedder width. An
	// APIProvider reports 0 until its first embed; without this the log reads
	// dim:0 and any width comparison against already-persisted vectors sees a
	// mismatch that isn't there.
	// Static / local providers know their width natively and don't implement
	// the prober, so they skip this. Best-effort: a probe failure (bad key /
	// unreachable URL) only warns — indexing still falls back to BM25.
	if embedder != nil {
		if prober, ok := embedder.(interface {
			ProbeDimensions(context.Context) (int, error)
		}); ok {
			if dim, perr := prober.ProbeDimensions(context.Background()); perr != nil {
				logger.Warn("serverstack: embedding dimension probe failed — width unknown until first embed",
					zap.Error(perr))
			} else {
				logger.Info("serverstack: embedding dimension probed", zap.Int("dim", dim))
			}
		}
	}
	// Surface every backend the local auto-selection tried. Warn per backend
	// only when the outcome was actually degraded (fell to the static fallback,
	// or built nothing) AND the backend could really have worked — a backend
	// that is simply not compiled into this build (the onnx/gomlx stubs) is
	// benign noise and stays at debug even on a degradation.
	outcomeDegraded := (embedder == nil || embReport.Chosen == "static") && len(embReport.Attempts) > 0
	for _, a := range embReport.Attempts {
		if outcomeDegraded && !errors.Is(a.Err, embedding.ErrBackendNotCompiled) {
			logger.Warn("serverstack: embedding backend unavailable — degraded to static fallback",
				zap.String("backend", a.Backend), zap.Error(a.Err))
		} else {
			logger.Debug("serverstack: embedding backend not available",
				zap.String("backend", a.Backend), zap.Error(a.Err))
		}
	}
	switch {
	case embErr != nil:
		logger.Warn("serverstack: embeddings requested but unavailable", zap.Error(embErr))
	case embedder != nil:
		logger.Info("serverstack: embeddings enabled",
			zap.String("provider", embDesc),
			zap.Int("dim", embedder.Dimensions()))
	default:
		logger.Info("serverstack: embeddings disabled")
	}
	// Configure the rerank semantic-cosine channel after ResolveEmbedder so an
	// unset search.rerank_embedder downloads minishlab/potion-code-16M-v2 only
	// when the resolved embeddings provider is `local` (explicit
	// search.rerank_embedder: true opts in independently; explicit false
	// disables the channel even when using the local embeddings provider).
	ConfigureCodeEmbedder(conf.Search, embProvider == "local", logger)
	s.addCleanup("code_embedder_logger", func() error {
		embedding.ClearLogger(logger)
		return nil
	})
	if embedder != nil {
		idx.SetEmbedder(embedder)
		idx.SetEmbeddingChunkOptions(EmbeddingChunkOptions(conf))
		idx.SetEmbeddingMaxSymbols(conf.Embedding.MaxSymbols)
		idx.SetEmbeddingAPIConcurrency(conf.Embedding.APIConcurrency)
	}

	cm, err := config.NewConfigManager("")
	if err != nil {
		logger.Warn("serverstack: could not load global config", zap.Error(err))
	} else {
		cm.SetLogger(logger)
	}
	s.ConfigMgr = cm

	var mi *indexer.MultiIndexer
	if cm != nil {
		mi = indexer.NewMultiIndexer(g, reg, idx.Search(), cm, logger)
		if embedder != nil {
			mi.SetEmbedder(embedder)
			mi.SetEmbeddingChunkOptions(EmbeddingChunkOptions(conf))
			mi.SetEmbeddingMaxSymbols(conf.Embedding.MaxSymbols)
			mi.SetEmbeddingAPIConcurrency(conf.Embedding.APIConcurrency)
		}
		// Propagate the semantic manager so per-repo Indexers
		// created by the MultiIndexer can run LSP enrichment.
		// Without this, daemon-mode enrichment produces zero
		// results (enrich:0 in DEFERRED-TIMING).
		if semMgr != nil {
			mi.SetSemanticManager(semMgr)
		}
		if s.ResolverLSPRegistry != nil {
			mi.SetResolverLSPHelper(s.ResolverLSPRegistry)
			if s.LSPRouter != nil {
				routerRef := s.LSPRouter
				registryRef := s.ResolverLSPRegistry
				poolSize := lsp.ResolverPoolSizeFromEnv(1)
				mi.SetOnRepoTracked(func(prefix, absPath string) {
					helper, _ := BuildResolverLSPHelperForRepo(routerRef, absPath, poolSize, logger)
					if helper != nil {
						registryRef.Register(prefix, helper)
					}
				})
			}
		}
	}
	s.MultiIndexer = mi
	// One reconciler per stack, built here so every entry point — the daemon
	// controller, the MCP tools, the auto-index path, the janitor — drives
	// the same identities, clocks and cleanup hooks. It binds to the store's
	// catalog when the backend has one and degrades to the plain
	// index/watcher/config side effects when it does not.
	if mi != nil {
		if conf.Views.RetainInactive != "" && conf.Views.RetainInactiveDuration() == 0 {
			logger.Warn("serverstack: views.retain_inactive is not a positive duration; using the shipped window",
				zap.String("value", conf.Views.RetainInactive))
		}
		coordinators := coordinatorLimits(conf.Views, logger)
		lifecycle, lerr := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
			MultiIndexer:  mi,
			ConfigManager: cm,
			Graph:         g,
			Logger:        logger,
			LazyWorktrees: conf.Views.LazyWorktreeActivation,
			Coordinators:  coordinators,
			// A linked worktree's plain save wakes its coordinator.
			WatchCheckouts: true,
			RefViews: indexer.RefViewRetention{
				RetainInactive:       conf.Views.RetainInactiveDuration(),
				MaxCachedGenerations: conf.Views.MaxCachedGenerations,
				MaxBytesPerGraph:     conf.Views.MaxBytesPerGraph,
			},
			SupersededChainRetention: conf.Views.SupersededChainRetention,
			// Idle worktrees park their build loop, then release their
			// layers.
			Idle: indexer.IdleCheckoutConfig{
				Enabled:            true,
				CoordinatorMinutes: conf.Views.IdleCoordinatorMinutes,
				CheckoutDays:       conf.Views.IdleCheckoutDays,
			},
		})
		if lerr != nil {
			return nil, fmt.Errorf("build checkout lifecycle: %w", lerr)
		}
		s.CheckoutLifecycle = lifecycle
		// The dedicated-base publisher runtime is installed here — after the
		// lifecycle exists and before anything can register an owner. Both
		// halves of that sentence are load-bearing:
		//
		//   - it belongs to the stack, not to `cmd/gortex/daemon.go`. The build
		//     gate is installed from the daemon alone, so the one-shot embedded
		//     server runs ungated; installing the publisher owner there would
		//     repeat that asymmetry and leave the embedded path without an
		//     authority for the publication it is equally able to reach.
		//   - SetDedicatedBaseCleanupRuntime refuses installation once any owner
		//     is registered, and Seed registers owners (via bindDedicatedGraph)
		//     as soon as the daemon warms up — which is after the lifecycle
		//     reaches the MCP server, the controller and the janitor below. The
		//     one window that always precedes every owner is this one.
		//
		// It is handed the store this stack opened and the lifecycle's OWN lease
		// manager: a private manager would make advancement invisible to the
		// retirement sweep that uses the lifecycle's manager as its in-use
		// predicate. Installing it does not publish anything; it only gives the
		// publisher/drain half a live owner.
		if store, ok := g.(*store_sqlite.Store); ok {
			runtime, rerr := indexer.NewDedicatedBaseRuntime(store, lifecycle.ViewLeases())
			if rerr != nil {
				_ = s.Close()
				return nil, fmt.Errorf("build dedicated base publisher runtime: %w", rerr)
			}
			if rerr := lifecycle.SetDedicatedBaseCleanupRuntime(runtime); rerr != nil {
				_ = s.Close()
				return nil, fmt.Errorf("install dedicated base publisher runtime: %w", rerr)
			}
			s.DedicatedBaseRuntime = runtime
		}
	}
	// The output-generation authority is installed in the same window and for
	// the same reason as the publisher runtime above: it belongs to the stack,
	// so the embedded one-shot path shares it instead of repeating the
	// SetBuildGate asymmetry.
	//
	// It is handed the lifecycle's OWN lease manager when there is a lifecycle,
	// because that is the manager a routed request's BasePin is taken from: a
	// generation-zero mutation witnessed through any other manager would be
	// invisible to the request that needs to hear about it.
	//
	// Both the standalone Indexer and the MultiIndexer are installed on. The
	// standalone Indexer mints an ORPHAN mutation lane (no owner, no prefix),
	// and it is the Indexer this stack hands straight to the MCP server; with
	// one shared authority its mutations still name an output generation and
	// owner rather than running on a lane nothing speaks for.
	{
		var authorityLeases *graphview.LeaseManager
		if s.CheckoutLifecycle != nil {
			authorityLeases = s.CheckoutLifecycle.ViewLeases()
		}
		authority := indexer.NewOutputGenerationAuthority(authorityLeases)
		idx.SetOutputGenerationAuthority(authority)
		if mi != nil {
			mi.SetOutputGenerationAuthority(authority)
		}
		s.OutputGenerationAuthority = authority
		// Admission stops with the stack. Outstanding receipts still settle:
		// closing must refuse new work, not strand work already on a lane.
		s.addCleanup("output_authority", func() error {
			authority.Close()
			return nil
		})
	}
	// Appended after backendCleanup but before MCP background drain. LIFO
	// teardown therefore drains background work first, then closes per-repo
	// parser workers, then the standalone Indexer, and only then the graph and
	// store lock.
	s.addCleanup("indexers", func() error {
		var err error
		if mi != nil {
			err = mi.Close(context.Background())
		}
		idx.Close()
		return err
	})
	// LIFO: MCP detached work -> lifecycle admissions/producers/retry joins ->
	// MI parser workers -> standalone Indexer -> backend and store lock.
	// This must remain after MI cleanup registration and before MCP drain.
	s.addCleanup("checkout_lifecycle", func() error {
		if s.CheckoutLifecycle != nil {
			return s.CheckoutLifecycle.Close()
		}
		return nil
	})

	toolPolicyCfg := gortexmcp.ToolPolicyConfig{
		Preset:          conf.MCP.Tools.Preset,
		Mode:            conf.MCP.Tools.Mode,
		Allow:           conf.MCP.Tools.Allow,
		Deny:            conf.MCP.Tools.Deny,
		OperatorPinned:  conf.MCP.Tools.Explicit,
		ProvenanceKnown: true,
	}
	scopeIntentDefaults := conf.Scope.IntentDefaults
	multiOpts := []gortexmcp.MultiRepoOptions{{
		EditAckMode:         conf.Edit.Ack,
		MultiIndexer:        mi,
		ConfigManager:       cm,
		CheckoutLifecycle:   s.CheckoutLifecycle,
		ActiveProject:       cfg.ActiveProject,
		ScopeWorkspace:      cfg.ScopeWorkspace,
		ScopeProject:        cfg.ScopeProject,
		ToolPolicy:          &toolPolicyCfg,
		ScopeIntentDefaults: &scopeIntentDefaults,
		RedactConfigSecrets: conf.MCP.RedactConfigSecrets,
		ReviewAllowPublic:   conf.Review.Post.AllowPublic || (embGlobal != nil && embGlobal.Review.Post.AllowPublic),
	}}

	eng := query.NewEngine(g)
	eng.SetSearchProvider(idx.Search)
	eng.ApplyRerankWeights(conf.Search.Weights)
	s.Engine = eng

	gortexmcp.Version = cfg.Version
	srv := gortexmcp.NewServer(eng, g, idx, nil, logger, conf.Guards.Rules, multiOpts...)
	// Appended after backendCleanup so LIFO teardown drains the server's
	// detached store-writing goroutines (analysis-generation prune) before
	// the backend store closes underneath them.
	s.addCleanup("mcp_background", func() error {
		srv.DrainBackground()
		return nil
	})
	// The server is the session/analysis fan-out, so it can only be bound
	// after it exists. Every lifecycle side effect — including the ones the
	// daemon controller drives — reaches sessions through it from here on.
	s.CheckoutLifecycle.SetNotifier(srv)
	// One materializer per stack, over the same store and catalog every other
	// collaborator uses, so a routed view and the sweep that retires its
	// generations agree on which leases are live. The lease manager must be
	// the lifecycle's own: retirement runs in the coordinators with that
	// manager as its in-use predicate, so a request leasing through any other
	// manager would be invisible to the sweep and its generations could be
	// deleted mid-read. A backend without a catalog hands the server nothing
	// and every request stays on the base corpus.
	if store, ok := g.(*store_sqlite.Store); ok {
		leases := s.CheckoutLifecycle.ViewLeases()
		if leases == nil {
			leases = graphview.NewLeaseManager()
		}
		srv.SetMaterializer(&graphview.Materializer{
			Store:   store.WithWithdrawnFilter(),
			Catalog: store.Catalog(),
			Leases:  leases,
			Logger:  logger,
		})
	}
	srv.SetArchitecture(conf.Architecture)
	srv.SetEventRules(conf.Events.Rules)
	srv.SetArtifacts(conf.Artifacts)
	srv.SetNamedQueries(conf.Queries)
	srv.SetSearchConfig(conf.Search)
	s.MCP = srv

	overlays := daemon.NewOverlayManager(daemon.OverlayIdleTTLFromEnv(0))
	srv.SetOverlayManager(overlays)
	s.Overlays = overlays
	stopOverlayJanitor := overlays.StartJanitor(0, func(dropped int) {
		logger.Info("overlay janitor: swept idle sessions", zap.Int("dropped", dropped))
	})
	s.addCleanup("overlay_janitor", func() error {
		stopOverlayJanitor()
		return nil
	})

	if semMgr := idx.SemanticManager(); semMgr != nil {
		srv.SetSemanticManager(semMgr)
		srv.SetLSPDiagnosticsBroadcasting()
	}

	// Opt-in usage telemetry. Every entry point records (consent-gated and
	// fail-silent — nothing happens unless the user enabled it); the daemon
	// additionally flushes and sends completed daily aggregates on a long
	// interval, dormant until GORTEX_TELEMETRY_ENDPOINT is configured. Both the
	// record path (via a TTL-cached resolver) and the send path re-resolve
	// consent live, so `gortex telemetry off` stops recording within
	// telemetryConsentTTL and stops transmission within one send interval —
	// rather than freezing the decision at startup.
	teleDir := platform.TelemetryDir()
	teleStore := telemetry.NewStore(teleDir)
	teleRec := telemetry.NewRecorderFunc(
		telemetry.CachedConsentResolver(teleDir, telemetryConsentTTL), teleStore)
	srv.SetTelemetryRecorder(teleRec)
	s.addCleanup("telemetry_flush", func() error {
		srv.FlushTelemetry()
		return nil
	})
	if cfg.Lifecycle == LifecycleDaemon {
		// One daemon-session event per process start, dimensioned by backend
		// — a constant now that sqlite is the only one, kept as a dimension
		// so the event shape survives a future second store.
		// Opt-in + fail-silent: a disabled recorder drops it.
		telemetry.RecordDaemonSession(teleRec, "sqlite")
		s.installTelemetrySender(srv, teleStore, teleDir, cfg.Version)
	}

	// Side-stores. The HTTP path previously wired NONE of these; routing it
	// through the shared constructor adds notes/memories/savings to it.
	sideCfg := cfg.SideStores
	// Every side store resolves its dir to <dir>/sidecar.sqlite and holds
	// that handle open; record the files so Close can release them.
	for _, dir := range []string{sideCfg.NotesDir, sideCfg.FeedbackDir} {
		if dir != "" {
			s.sidecarPaths = append(s.sidecarPaths, persistence.DefaultSidecarPath(dir))
		}
	}
	if sideCfg.NotesDir != "" && sideCfg.NotesRepo == persistence.DaemonScope {
		joinDaemonRows(sideCfg.NotesDir, cfg.Global, logger)
	}
	srv.InitFeedback(sideCfg.FeedbackDir, sideCfg.FeedbackRepo)
	srv.InitNotes(sideCfg.NotesDir, sideCfg.NotesRepo)
	// Learned tool surface: re-promote tools this workspace promoted in
	// prior sessions (demoting the ones that fell out of use). Runs after
	// the NewServer register sweep, so the cold tools are already deferred.
	srv.InitLearnedTools(sideCfg.NotesDir, sideCfg.NotesRepo)
	// InitMemories opens a second store the SideStores dirs do not name: the
	// user-level global memories, always mounted at platform.MemoriesDir()
	// even when this stack configured no side-store dirs at all. Its sidecar
	// handle is as durable as the others, so record it here or a stack whose
	// SideStores are empty still leaves one file open at Close.
	s.sidecarPaths = append(s.sidecarPaths, persistence.DefaultSidecarPath(platform.MemoriesDir()))
	srv.InitMemories(sideCfg.NotesDir, sideCfg.NotesRepo)
	srv.InitSuppressions(sideCfg.NotesDir, sideCfg.NotesRepo)
	// The notebook keeps its sidecar below the repository-local .gortex
	// directory, independently of the other side-store directories above.
	if sideCfg.NotebookPath != "" {
		s.sidecarPaths = append(s.sidecarPaths, persistence.DefaultSidecarPath(filepath.Join(sideCfg.NotebookPath, ".gortex")))
	}
	srv.InitNotebook(sideCfg.NotebookPath)
	srv.InitCombo(sideCfg.FeedbackDir, sideCfg.FeedbackRepo, gortexmcp.ModeAI)
	srv.InitFrecency(sideCfg.FeedbackDir, sideCfg.FeedbackRepo, gortexmcp.ModeAI)

	// The savings ledger is machine-global: every entry point defaults to
	// the same sidecar database the `gortex savings` CLI reads. Deriving
	// it from a per-mode side-store dir would split the ledger between
	// writer and reader — the failure mode the flat files had.
	savingsPath := cfg.SavingsPath
	if savingsPath == "" {
		savingsPath = savings.DefaultDBPath()
	}
	if savingsStore, err := savings.Open(savingsPath); err == nil {
		legacyJSON := cfg.SavingsLegacyJSON
		if legacyJSON == "" {
			legacyJSON = savings.DefaultPath()
		}
		if ierr := savingsStore.ImportLegacy(legacyJSON); ierr != nil {
			logger.Warn("serverstack: legacy savings import failed", zap.Error(ierr))
		}
		srv.InitSavings(savingsStore, cfg.SavingsRepo)
		s.sidecarPaths = append(s.sidecarPaths, savingsPath)
		s.addCleanup("savings_flush", srv.FlushSavings)
	} else {
		logger.Warn("serverstack: savings persistence disabled", zap.Error(err))
	}

	global := cfg.Global
	if global == nil {
		global, _ = config.LoadGlobal()
	}
	if global != nil {
		srv.SetupLLM(global.MergeLLMInto(conf.LLM))
		// SetupLLM constructs the LLM service lazily and attaches it; nothing
		// else frees it, so a graceful shutdown would leave a loaded local
		// model resident (only the idle reaper unloads at runtime). Register
		// its Close in the cleanup chain — the "caller owns Close" contract
		// SetLLMService documents.
		if llmSvc := srv.LLMService(); llmSvc != nil {
			s.addCleanup("llm", llmSvc.Close)
		}
	}

	return s, nil
}

// goTypesEnrichEnabled reports whether the in-process go/packages "go-types"
// enrichment provider should be registered for Go. Default ON: it is both
// faster and more complete than driving gopls over LSP (see the registration
// site), and registration is separately gated on the toolchain being present.
// Precedence: GORTEX_GO_TYPES=1/0 wins, then an explicit semantic.go_types
// config value, then the on-by-default.
func goTypesEnrichEnabled(sem config.SemanticConfig) bool {
	if v := os.Getenv("GORTEX_GO_TYPES"); v != "" {
		return v == "1" || strings.EqualFold(v, "true")
	}
	return sem.GoTypesEnabledOrDefault()
}

// goTypesIncludeTests reports whether the go-types provider should load
// _test.go files (and each package's external test variant). Loading them
// roughly doubles the go/packages work per module, so it is OFF by default;
// GORTEX_GO_TYPES_TESTS=1 opts in to stamp test-file symbols too (LSP hover
// covers them, so the opt-in closes that coverage gap when it matters).
func goTypesIncludeTests() bool {
	return os.Getenv("GORTEX_GO_TYPES_TESTS") == "1" ||
		strings.EqualFold(os.Getenv("GORTEX_GO_TYPES_TESTS"), "true")
}

// EagerLSPEnabled reports whether the subprocess LSP servers run during the
// synchronous enrichment pass. Default OFF — LSP is the slowest part of a cold
// index and its net-new value over the in-process tiers (go-types for Go, the
// tree-sitter floor for every language) is narrow, so it is kept off the
// cold/warm-start path and the router lazy-spawns a server on demand instead.
// GORTEX_LSP_EAGER=1 (or semantic.eager_lsp in config) restores the eager
// behaviour.
func EagerLSPEnabled(sem config.SemanticConfig) bool {
	if v := os.Getenv("GORTEX_LSP_EAGER"); v != "" {
		return v == "1" || strings.EqualFold(v, "true")
	}
	return sem.EagerLSP
}

// coordinatorLimits parses the views block's coordinator keys once, at the
// stack boundary. Parking is on unless views.coordinator_parking says off;
// an unrecognised switch value or a negative bound is logged and treated as
// unset.
func coordinatorLimits(views config.ViewsConfig, logger *zap.Logger) indexer.CoordinatorLimits {
	parking, recognized := views.CoordinatorParkingSetting()
	if !recognized {
		logger.Warn("serverstack: views.coordinator_parking is neither on nor off; parking stays on",
			zap.String("value", views.CoordinatorParking))
	}
	limits := indexer.CoordinatorLimits{Parking: parking, MaxLive: views.MaxLiveCoordinators, MemoryBudget: views.CoordinatorMemoryBudget}
	if limits.MaxLive < 0 {
		logger.Warn("serverstack: views.max_live_coordinators is negative; deriving the cap",
			zap.Int("value", views.MaxLiveCoordinators))
		limits.MaxLive = 0
	}
	if limits.MemoryBudget < 0 {
		logger.Warn("serverstack: views.coordinator_memory_budget is negative; deriving the budget",
			zap.Int64("value", views.CoordinatorMemoryBudget))
		limits.MemoryBudget = 0
	}
	return limits
}

// semanticProviderConfig copies one configured semantic provider into the
// semantic layer's ProviderConfig, field for field, including max_parallel,
// which the daemon-mode LSP registration reads from the copy.
func semanticProviderConfig(pc config.SemanticProviderConfig) semantic.ProviderConfig {
	out := semantic.ProviderConfig{
		Name:        pc.Name,
		Languages:   pc.Languages,
		Command:     pc.Command,
		Args:        pc.Args,
		Env:         pc.Env,
		Mode:        pc.Mode,
		Daemon:      pc.Daemon,
		MaxParallel: pc.MaxParallel,
		Priority:    pc.Priority,
		Enabled:     pc.Enabled,
	}
	if pc.Connect != nil {
		out.Connect = &semantic.ConnectConfig{
			Network:       pc.Connect.Network,
			Address:       pc.Connect.Address,
			FallbackSpawn: pc.Connect.FallbackSpawn,
		}
	}
	return out
}
