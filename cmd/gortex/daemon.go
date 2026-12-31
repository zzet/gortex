package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/codex"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/llm/conversationlog"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/profiles"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/runtimeactivity"
	"github.com/zzet/gortex/internal/server"
	"github.com/zzet/gortex/internal/server/hub"
	"github.com/zzet/gortex/internal/tui"
)

var (
	daemonDetach     bool
	daemonServiceLog bool
	daemonTail       int
	daemonEmbeddings bool
	// daemonEmbeddingsChanged records whether `--embeddings` was given
	// explicitly on `gortex daemon start`. buildDaemonState reads it
	// (the function has no *cobra.Command of its own) to decide whether
	// the flag overrides the `embedding:` config block. Set once in
	// runDaemonStart before buildDaemonState runs.
	daemonEmbeddingsChanged bool
	// daemonEmbeddingsURL / daemonEmbeddingsModel mirror `gortex mcp`'s
	// --embeddings-url / --embeddings-model so the daemon can be started with an
	// explicit OpenAI-compatible (or Ollama) embedding API. A non-empty URL forces
	// the api provider in ResolveEmbedder, overriding the embedding: config block.
	daemonEmbeddingsURL         string
	daemonEmbeddingsModel       string
	daemonStatusWatch           bool
	daemonStatusInterval        time.Duration
	daemonHTTPAddr              string
	daemonHTTPAuthToken         string
	daemonHTTPAllowedOrigins    []string
	daemonHTTPAllowedHosts      []string
	daemonHTTPCORSOrigin        string
	daemonHTTPConversationAllow []string
	daemonBackend               string
	daemonBackendPath           string
	daemonTools                 string
	daemonToolsMode             string
	// daemonBackendBufferPoolMBIgnored is the sink for the retired
	// --backend-buffer-pool-mb flag. Nothing reads it: SQLite sizes its page
	// cache via a pragma, so there is no advisory cap to honour.
	daemonBackendBufferPoolMBIgnored uint64
)

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Manage the long-living Gortex daemon",
	Long: `The daemon holds the graph for all tracked repositories and serves every
MCP client (Claude Code, Cursor, Kiro, ...) plus the CLI from one shared
index.

` + "`gortex mcp`" + ` connects to and may auto-start this daemon. If no compatible
daemon is available, it exits unless ` + "`mcp.allow_embedded`" + ` is enabled
in the user-level config.`,
}

// RunE is wired in init() rather than here: runDaemonStart reaches back for
// daemonStartCmd's flag set (to know what the re-exec'd child accepts), and
// naming runDaemonStart in this initializer would close an initialization
// cycle the compiler rejects.
var daemonStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the daemon",
}

var daemonStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the daemon gracefully (waits for the store to close cleanly)",
	RunE:  runDaemonStop,
}

var daemonRestartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Stop and start the daemon (preserves tracked repos)",
	RunE:  runDaemonRestart,
}

var daemonReloadCmd = &cobra.Command{
	Use:   "reload",
	Short: "Re-read config and pick up new or removed repos without restart",
	RunE:  runDaemonReload,
}

// daemonReloadWait is how long `daemon reload` keeps asking after the reload
// is applied, until the graph for the requested scope is ready. Zero, the
// default, keeps the old behaviour: report and return at once.
var daemonReloadWait time.Duration

// daemonReloadScope limits that wait to one repository. Empty waits for every
// tracked repository.
var daemonReloadScope string

// daemonStatusExact opts `daemon status` out of the maintained per-repo
// counters and into a full recount. See the flag help for the cost.
var daemonStatusExact bool

// daemonStatusFormat selects the one-shot renderer.
//
// The text tables are written for a person and are free to drop, round and
// re-shape what the payload carries. `--format json` is the other contract:
// the StatusResponse exactly as the daemon sent it, which is what a
// measurement harness or a script has to read — the view-lifecycle counters in
// particular are a map of series keys that no table can render without
// choosing which ones matter.
var daemonStatusFormat string

// daemonStatusFormats is the accepted vocabulary, listed once so the flag help
// and the validation cannot drift.
var daemonStatusFormats = []string{"text", "json"}

var daemonStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show daemon PID, uptime, tracked repos, memory, sessions",
	RunE:  runDaemonStatus,
}

var daemonLogsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Tail the daemon log file",
	RunE:  runDaemonLogs,
}

func init() {
	daemonStartCmd.RunE = runDaemonStart
	daemonStatusCmd.Flags().BoolVar(&daemonStatusExact, "exact", false,
		"recount nodes and edges from the store instead of reading the counters "+
			"the indexer maintains, and repair any that have drifted. Proportional "+
			"to the whole corpus — tens of seconds on a large store")

	daemonStartCmd.Flags().BoolVar(&daemonDetach, "detach", false,
		"fork to background after starting (logs to the daemon log file — see `gortex daemon logs`)")
	// Installed scheduled tasks pass --service-log, so it must stay accepted.
	daemonStartCmd.Flags().BoolVar(&daemonServiceLog, "service-log", false,
		"capture Windows scheduled-task output in the daemon log files (no-op on Unix)")
	_ = daemonStartCmd.Flags().MarkHidden("service-log")
	daemonStartCmd.Flags().BoolVar(&daemonEmbeddings, "embeddings", false,
		"load a semantic embedding provider (opt-in — adds ~87 MB model download on first use and ~60 ms/symbol warmup)")
	daemonStartCmd.Flags().StringVar(&daemonEmbeddingsURL, "embeddings-url", "",
		"OpenAI-compatible (or Ollama) embedding API base URL (e.g. https://api.openai.com/v1). A non-empty URL forces the api provider, overriding the embedding: config. Key via $GORTEX_EMBEDDINGS_API_KEY, $OPENAI_API_KEY (https://api.openai.com only) or $REQUESTY_API_KEY (https Requesty router hosts only).")
	daemonStartCmd.Flags().StringVar(&daemonEmbeddingsModel, "embeddings-model", "",
		"embedding model for --embeddings-url (default: auto-detect — text-embedding-3-small for OpenAI, nomic-embed-text for Ollama)")
	daemonStartCmd.Flags().StringVar(&daemonHTTPAddr, "http-addr", "",
		"also expose /mcp and /v1 on this TCP address (e.g. 127.0.0.1:7411); non-empty overrides $GORTEX_DAEMON_HTTP_ADDR and daemon.http_addr config; unset in all three disables HTTP")
	daemonStartCmd.Flags().StringVar(&daemonHTTPAuthToken, "http-auth-token", "",
		"bearer token required for protected /mcp and /v1 requests, including on loopback; GET and HEAD /healthz are public. Prefer $GORTEX_DAEMON_HTTP_TOKEN to keep the token out of the process list. With neither set, a loopback bind uses the http-token file in the config directory, created on first use")
	daemonStartCmd.Flags().StringSliceVar(&daemonHTTPAllowedOrigins, "http-allowed-origin", nil,
		"web origin permitted to call /mcp and /v1 cross-origin (e.g. https://ui.example); repeatable. Empty refuses every browser origin — a loopback bind is reachable from any page the user visits")
	daemonStartCmd.Flags().StringVar(&daemonHTTPCORSOrigin, "cors-origin", "",
		"CORS response origin for /mcp and /v1 (default: disabled); browser access also requires --http-allowed-origin, even with '*'")
	daemonStartCmd.Flags().StringSliceVar(&daemonHTTPAllowedHosts, "http-allowed-host", nil,
		"extra Host name accepted by the HTTP Host check when no token is configured (localhost, 127.0.0.1 and [::1] always work); repeatable")
	daemonStartCmd.Flags().StringSliceVar(&daemonHTTPConversationAllow, "conversation-host", nil,
		"older spelling of --http-allowed-host; repeatable")
	daemonStartCmd.Flags().StringVar(&daemonBackend, "backend", "sqlite",
		"storage backend: sqlite (pure-Go embedded SQL, persists to --backend-path so warm restarts skip re-indexing). It is the only backend; point --backend-path at a throwaway file for a store that does not outlive the run")
	daemonStartCmd.Flags().StringVar(&daemonBackendPath, "backend-path", "",
		"path to the store file (its parent directory is created if absent). Defaults to ~/.gortex/store/store.sqlite")
	daemonStartCmd.Flags().Uint64Var(&daemonBackendBufferPoolMBIgnored, "backend-buffer-pool-mb", 0,
		"deprecated no-op; sqlite sizes its page cache via a pragma, so there is no advisory cap to set")
	// Hidden rather than removed: cobra hard-errors on an unknown flag, so a
	// deletion would break existing daemon-start scripts and the detach
	// re-exec path. Nothing should learn it from --help.
	_ = daemonStartCmd.Flags().MarkHidden("backend-buffer-pool-mb")
	daemonStartCmd.Flags().StringVar(&daemonTools, "tools", "",
		"restrict the published MCP tool surface to a preset: core (default)|full|readonly|edit|nav (optionally with ,+tool / ,-tool deltas). GORTEX_TOOLS overrides this")
	daemonStartCmd.Flags().StringVar(&daemonToolsMode, "tools-mode", "",
		"how a --tools preset hides tools: hide (remove from tools/list + block calls) or defer (keep reachable via tools_search). Default hide")
	daemonLogsCmd.Flags().IntVarP(&daemonTail, "tail", "n", 50,
		"show only the last N log lines (<= 0 shows every line)")
	daemonStatusCmd.Flags().BoolVarP(&daemonStatusWatch, "watch", "w", false,
		"continuously refresh the status until interrupted (alt-screen buffer)")
	daemonStatusCmd.Flags().DurationVar(&daemonStatusInterval, "interval", 2*time.Second,
		"refresh interval in --watch mode (clamped to >=200ms)")
	daemonStatusCmd.Flags().StringVar(&daemonStatusFormat, "format", "text",
		"output format: text (human tables) or json (the raw status payload, including the "+
			"view-lifecycle counters). Not available with --watch")

	daemonReloadCmd.Flags().DurationVar(&daemonReloadWait, "wait", 0,
		"after applying the reload, wait up to this long for the graph to be ready "+
			"(0 returns at once, as before). Exits 0 only once it is; a timeout or an indexing failure exits nonzero")
	daemonReloadCmd.Flags().StringVar(&daemonReloadScope, "repo", "",
		"with --wait, wait only for this repository (a path or a tracked name). Empty waits for every tracked repository")

	daemonCmd.AddCommand(daemonStartCmd)
	daemonCmd.AddCommand(daemonStopCmd)
	daemonCmd.AddCommand(daemonRestartCmd)
	daemonCmd.AddCommand(daemonReloadCmd)
	daemonCmd.AddCommand(daemonStatusCmd)
	daemonCmd.AddCommand(daemonLogsCmd)
	rootCmd.AddCommand(daemonCmd)
}

// resolveDaemonHTTPAddr selects the startup listen address: flag, env, then config.
func resolveDaemonHTTPAddr(flag, env string, gc *config.GlobalConfig) string {
	if flag != "" {
		return flag
	}
	if env != "" {
		return env
	}
	if gc != nil {
		return gc.Daemon.HTTPAddr
	}
	return ""
}

// runDaemonStart starts the daemon in foreground (default) or detached
// (when --detach is passed). Detach does a self-exec: re-runs this binary
// with GORTEX_DAEMON_CHILD=1 set, which the inner exec picks up and runs
// the actual serve loop.
func runDaemonStart(cmd *cobra.Command, _ []string) error {
	// Cobra commands may be reused by an in-process caller. An earlier failed
	// invocation must not suppress this invocation's ordinary detach accounting.
	delete(cmd.Annotations, foregroundDaemonRecorded)
	// An explicit start (user or supervisor) supersedes a prior `daemon stop` —
	// clear the stay-down mark so autostart works again. The autostart-spawned
	// child (GORTEX_DAEMON_CHILD=1) must NOT clear it: that would let an
	// in-flight autostart erase a stop-intent the user wrote in the meantime.
	if os.Getenv("GORTEX_DAEMON_CHILD") != "1" {
		daemon.ClearStopIntent()
	}
	if isDaemonRunning() {
		err := fmt.Errorf("daemon already running (socket: %s)", daemon.SocketPath())
		if pid, ok := daemon.RunningPID(); ok {
			err = fmt.Errorf("daemon already running (socket: %s, pid %d) — stop it with `gortex daemon stop`, or use `gortex daemon restart`", daemon.SocketPath(), pid)
		}
		if !daemonDetach {
			logDaemonStartConflict(daemon.LogFilePath(), "socket already held by another daemon", err)
		}
		return err
	}
	// IsRunning only probes the socket. A daemon that is mid-shutdown — or
	// one whose socket wedged — still owns the PID file and, crucially, still
	// holds the store's on-disk lock. Starting over the top of it makes the
	// backend open fail with an opaque "failed to open database" lock
	// conflict, so refuse early with the PID and an actionable next step. The
	// detached child reaches here too, but it hasn't written its own PID file
	// yet (that happens in the serve loop), so this can't false-positive on
	// the daemon we're in the middle of starting.
	if pid, ok := daemon.RunningPID(); ok {
		err := fmt.Errorf("daemon already running (pid %d) — stop it with `gortex daemon stop`, or use `gortex daemon restart`", pid)
		if !daemonDetach {
			logDaemonStartConflict(daemon.LogFilePath(), "pid file held by another daemon", err)
		}
		return err
	}
	if daemonDetach && os.Getenv("GORTEX_DAEMON_CHILD") != "1" {
		return spawnDetachedDaemon(detachedDaemonArgs(cmd.Flags(), daemonStartAcceptedFlags()))
	}
	recordForegroundDaemonInvocation(cmd)
	gc, configErr := config.LoadGlobal()
	var logPolicy config.DaemonConfig
	if gc != nil {
		logPolicy = gc.Daemon
	}
	logger, closeLog := configureDaemonLogger(newLogger(), logPolicy, daemon.LogFilePath(), &os.Stderr, &os.Stdout)
	defer closeLog()
	gitcmd.SetLogger(logger)
	exitGuard, guardErr := installDaemonExitGuard(daemon.LogFilePath(), os.Stderr)
	if guardErr != nil {
		logger.Warn("daemon: shutdown diagnostic log unavailable", zap.Error(guardErr))
	}
	if configErr != nil {
		logger.Warn("daemon: could not read log policy — using defaults", zap.Error(configErr))
	}
	// Test seam for crash-recovery tests: armed only when GORTEX_TEST_KILL_AT
	// was in this process's start environment, logged at Error level when it
	// is, and shown in daemon status as kill_at_armed.
	killpoint.ArmFromEnv(logger)
	refreshInstructionProfilesOnStart(profiles.DefaultDir(), canonicalVersion(), logger, gc != nil && gc.Agents.AutoRefreshEnabled())
	refreshAgentFilesOnStart(logger)
	logPreviousDaemonState(logger)
	startupReporter := newDaemonStartupReporter(logger)
	defer startupReporter.Stop()

	// Raise the per-process file-descriptor cap as early as possible.
	// fsnotify holds one FD per watched directory on Linux and one FD
	// per directory plus every file inside it on macOS, so a multi-repo
	// install easily blows past the inherited soft cap (256 on macOS,
	// 1024 on most Linuxes) and surfaces as "accept: too many open
	// files" once the daemon is hot.
	if fdl, err := daemon.RaiseFDLimit(); err != nil {
		logger.Warn("daemon: could not raise file-descriptor limit", zap.Error(err))
	} else {
		logger.Info("daemon: file-descriptor cap",
			zap.Uint64("soft", fdl.Soft), zap.Uint64("hard", fdl.Hard))
	}

	srv := daemon.New(daemon.SocketPath(), canonicalVersion(), logger)
	srv.OnShutdownComplete = exitGuard.runtimeClosed

	// Record whether `--embeddings` was set explicitly so
	// buildDaemonState can let it override the `embedding:` config
	// block. `--detach` forwards the flag verbatim (including
	// `--embeddings=false`), so the child sees the same explicit-ness
	// the parent did.
	daemonEmbeddingsChanged = cmd.Flags().Changed("embeddings")

	// The existing socket owner serves metadata before Store.Open can
	// migrate. Only lexical configuration and static tool metadata are
	// available until the store-backed runtime is published.
	metadataConfig, err := config.Load(cfgFile)
	if err != nil {
		startupReporter.Fail(err)
		return fmt.Errorf("build daemon state: load config: %w", err)
	}
	applyToolPresetFlags(metadataConfig, daemonTools, daemonToolsMode)
	metadata := newMigrationMetadataDispatcher(metadataConfig, gc.ReposSnapshot(), logger, startupReporter)
	srv.MCPDispatcher = metadata
	srv.Ready = func() (bool, string) { return false, metadata.phase() }
	srv.StartupProgress = func() string {
		text, _, _ := startupReporter.progress()
		return text
	}
	srv.CancelShutdownOwners, srv.JoinRuntimeWriter = startupReporter.Cancel, startupReporter.Stop
	srv.EnableStartupMetadata()
	httpAddr := resolveDaemonHTTPAddr(daemonHTTPAddr, os.Getenv("GORTEX_DAEMON_HTTP_ADDR"), gc)
	var httpHandoff *migrationHTTPHandler
	if httpAddr != "" {
		if err := httpTokenRequirementError(httpAddr, configuredDaemonHTTPToken()); err != nil {
			startupReporter.Fail(err)
			return err
		}
		warnIgnoredBrowserOrigins("--http-allowed-origin", daemonHTTPAllowedOrigins, func(msg string) {
			logger.Warn("daemon: " + msg)
		})
		httpHandoff = &migrationHTTPHandler{available: srv.StartupPublished}
		srv.HTTPAddr, srv.HTTPHandler = httpAddr, httpHandoff
	}
	if err := srv.Listen(); err != nil {
		logger.Error("daemon: failed to bind control socket (another daemon may already hold it)",
			zap.String("socket", daemon.SocketPath()),
			zap.Error(err),
		)
		startupReporter.Fail(err)
		return err
	}
	serveDone := make(chan struct{})
	var serveErr error
	go func() { serveErr = srv.Serve(); close(serveDone) }()
	defer func() { _ = srv.Shutdown(); <-serveDone }()

	daemonUpgradeContext = startupReporter.context
	state, err := buildDaemonStateForStart(logger, startupReporter.ObserveMigration)
	daemonUpgradeContext = nil
	if err != nil && srv.StartupClosed() && errors.Is(err, context.Canceled) {
		logger.Info("daemon: stopped during a schema upgrade; the next start continues it")
		return nil
	}
	if err != nil {
		logger.Error("daemon: startup failed", zap.Error(err))
		startupReporter.Fail(err)
		return fmt.Errorf("build daemon state: %w", err)
	}
	if srv.StartupClosed() {
		if state.shared != nil {
			return state.shared.Close()
		}
		return nil
	}
	startupReporter.StoreOpened()

	// Install the standing soft memory limit now — logging and config are
	// up and no warmup / indexing has allocated yet, so the cold-index
	// window's temporary override restores to this value rather than to
	// "no limit" (see applyStandingMemoryLimit).
	var daemonMemLimit string
	if gc := state.configManager.Global(); gc != nil {
		daemonMemLimit = gc.Daemon.MemoryLimit
	}
	applyStandingMemoryLimit(logger, daemonMemLimit)
	applyDaemonShadowBudget(logger)

	// View builds wait for warmup. A restart finds the graph, the routes and
	// every ref view already stored, and building them again would run through
	// the same store writer and the same topology gate the warmup tail is
	// holding — which is how a restart over a persisted graph ends up costing
	// more than the cold index that produced it. Installed here, before the
	// janitor and before the seeding that brings the first coordinator up, so
	// no build can start ahead of the gate.
	//
	// Nothing else is held: tracking a repository, seeding the catalog,
	// reading a route and serving a published generation never consult it.
	viewBuilds := indexer.NewViewBuildGate()
	state.lifecycle.SetBuildGate(viewBuilds)
	installBuildLaneBusy(state.graph, viewBuilds)

	controller := &realController{
		graph:         state.graph,
		indexer:       state.indexer,
		multiIndexer:  state.multiIndexer,
		configManager: state.configManager,
		lifecycle:     state.lifecycle,
		buildGate:     viewBuilds,
		logger:        logger,
		health:        newHealthMonitor(cmd.Context(), state.graph, state.multiIndexer, logger),
	}
	if state.mcpServer != nil {
		srv := state.mcpServer
		controller.maintenance = srv
		controller.toolSurface = func() (string, string, int) {
			preset, mode := srv.ActivePreset()
			return preset, mode, srv.LearnedToolCount()
		}
		// The stack builds exactly one materializer, over the lifecycle's own
		// lease manager. Taking it from here rather than building a second is
		// what keeps a control-socket probe's lease visible to the retirement
		// sweep the coordinators run.
		controller.viewMaterializer = srv.Materializer()
	}
	contractAnalysis, err := installDaemonContractAnalysis(state, logger)
	if err != nil {
		if state.shared != nil {
			_ = state.shared.Close()
		}
		return fmt.Errorf("install contract analysis: %w", err)
	}
	warmupTask := newDaemonWarmup(cmd.Context())
	defer warmupTask.cancel()
	compactionTask := newDaemonWarmup(cmd.Context())
	defer compactionTask.cancel()
	// catchupTask retries a failed startup resolve. It is separate from the
	// warmup task so the boot compaction, which waits on the warmup, does not
	// wait on the retry backoff; shutdown cancels and joins it.
	catchupTask := newDaemonWarmup(cmd.Context())
	defer catchupTask.cancel()
	unavailableRepoRetryTask := newDaemonWarmup(cmd.Context())
	defer unavailableRepoRetryTask.cancel()
	// compactionGate orders the boot compaction before the incremental
	// reclamation the retirement worker runs after each retirement burst.
	compactionGate := &daemonCompactionGate{}
	// Teardown is wired into every exit path, not just the control-socket
	// one. A SIGINT/SIGTERM is handled inside the daemon server: it calls
	// Server.Shutdown directly, Serve returns, and the controller's hook is
	// never reached — so installing the chain only on the hook meant a
	// signalled daemon skipped watcher shutdown, the savings flush, and the
	// final WAL checkpoint entirely. Both paths now run the same
	// once-guarded func, and the deferred call covers whichever exit
	// actually happens.
	var retirementWorker *deferredRetirementWorker
	if state.lifecycle != nil {
		retirementWorker = startDeferredRetirementWorker(
			state.lifecycle.SweepDeferredRetirements, logger)
		lifecycle := state.lifecycle
		// Stacks the startup correction will change are warmed after it,
		// not before (their caches would be orphaned).
		lifecycle.DeferPrewarmsUntilCorrected(warmupTask.ctx)
		retirementWorker.SetAfterReady(func(ctx context.Context) {
			if _, err := lifecycle.CorrectStaleDerivations(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("daemon: stale derivation correction stopped", zap.Error(err))
			}
			// A corrected generation moved the cache key of every stack over
			// it: warm those stacks again before an edit finds them cold.
			lifecycle.RewarmEditDeltaStacks()
		})
		// Retirement deletes rows; return their pages to the filesystem once a
		// burst drains, advance single bounded slices during a pending backlog,
		// and continue a boot reclamation that hit its cap.
		retirementWorker.SetHasPendingDrain(compactionGate.pendingReclaim.Load)
		retirementWorker.SetHasPendingReclaim(compactionGate.pendingSlices.Load)
		retirementWorker.SetOnDrain(func(ctx context.Context) bool {
			return runDaemonPostDrainReclaim(ctx, compactionGate, state.graph, logger)
		})
		retirementWorker.SetOnPendingReclaim(func(ctx context.Context) bool {
			return runDaemonPendingReclaim(ctx, compactionGate, state.graph, state.lifecycle, viewBuilds, logger)
		})
	}
	defer retirementWorker.Stop()
	// Assigned before Listen/Serve can admit a control shutdown.
	var cancelJanitor, stopJanitor func()
	// stopLaneContention joins the lane contention test seam; a no-op unless
	// GORTEX_TEST_LANE_CONTENTION was set at start.
	stopLaneContention := func() {}
	var joinStartupOnce sync.Once
	joinStartupReporter := func() {
		joinStartupOnce.Do(func() {
			started := time.Now()
			logger.Info("daemon: shutdown phase start", zap.String("phase", "startup_runtime_writer"))
			startupReporter.Stop()
			logger.Info("daemon: shutdown phase complete", zap.String("phase", "startup_runtime_writer"), zap.Duration("elapsed", time.Since(started)))
		})
	}
	cancelBackground := func() {
		// Revoke every independent producer before the first ownership join.
		startupReporter.Cancel()
		warmupTask.cancel()
		compactionTask.cancel()
		catchupTask.cancel()
		unavailableRepoRetryTask.cancel()
		contractAnalysis.Cancel()
		state.shared.BeginSemanticClose()
		state.shared.BeginBackgroundClose()
		state.lifecycle.Cancel()
		retirementWorker.Cancel()
		if cancelJanitor != nil {
			cancelJanitor()
		}
	}
	stopBackground := func() {
		cancelBackground()
		joinStartupReporter()
		// Revoke startup before any join. The completion boundary is also
		// the watcher handoff barrier: startup cannot attach/publish another
		// watcher after StopWatcher has finished.
		// The retry holds the mutation admission gate, so join it before the
		// watcher stop waits for batches parked behind that gate. It is
		// already canceled, and a warmup still running cannot start it.
		joinDaemonTask(catchupTask, "warmup_catchup_retry", logger)
		joinDaemonTask(unavailableRepoRetryTask, "unavailable_repo_retry", logger)
		stopDaemonWarmup(warmupTask, controller, logger)
		joinDaemonCompaction(compactionTask, logger)
		if stopJanitor != nil {
			started := time.Now()
			logger.Info("daemon: shutdown phase start", zap.String("phase", "reconcile_janitor"))
			stopJanitor()
			logger.Info("daemon: shutdown phase complete", zap.String("phase", "reconcile_janitor"), zap.Duration("elapsed", time.Since(started)))
		}
		retirementWorker.Stop()
		stopLaneContention()
	}
	runTeardown := installDaemonTeardown(controller, stopBackground, func() error {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelShutdown()
		return closeDaemonOwners(shutdownCtx, contractAnalysis, func() error {
			// Nothing has to be serialized here: per-file mtimes live in the
			// FileMtime sidecar table, contract records ride on
			// KindContract.Meta, and the vector index is persisted by the
			// backend itself. Warm restart reads everything it needs straight
			// from the on-disk store.
			//
			// The shared stack's teardown chain flushes the savings store and
			// closes the backend handle, checkpointing the sqlite WAL.
			if state.shared != nil {
				err := state.shared.Close()
				// Observe the actual store/sidecar close, separately from
				// diagnostic contract-drain warnings in the outer receipt.
				exitGuard.sharedClosed(err)
				return err
			}
			if state.mcpServer != nil {
				return state.mcpServer.FlushSavings()
			}
			return nil
		}, logger)
	})
	defer runTeardown()
	// Surface warmup state on the handshake ack: a proxy / CLI that connects
	// during the (minutes-long) warmup should know the graph is still filling
	// instead of guessing. controller.IsReady() is authoritative for the bool;
	// the readiness broadcaster carries the fine-grained phase name.
	readyRuntime := func() (bool, string) {
		ready := controller.IsReady()
		phase := "warming"
		if ready {
			phase = "ready"
		}
		if state.mcpServer != nil {
			if p, _ := state.mcpServer.ReadinessPhase(); p != "" {
				phase = p
			}
		}
		return ready, phase
	}
	disp := newMCPDispatcher(state.mcpServer, state.multiIndexer, logger)
	state.multiIndexer.SetRemoteHostsWorkspace(daemon.HostsRemoteWorkspace)
	installRepoLoadTracking(state, disp)
	// The local executor + the dispatcher's SetRouter are handed to the
	// controller so ControlProxy can build/publish/tear-down the router
	// live (gortex proxy on/off/add/remove) without a daemon restart.
	localExec := newLocalToolExecutor(state.mcpServer, logger)
	controller.localExecute = localExec
	controller.publishRouter = disp.SetRouter
	// Wire the multi-server router into the daemon dispatcher when
	// servers.toml exists. Local-only
	// daemons (no servers.toml) leave router=nil and dispatch flows
	// straight to the in-process MCP server unchanged.
	if scfg, scfgErr := daemon.LoadServersConfig(""); scfgErr == nil && scfg != nil && len(scfg.Server) > 0 {
		rosters := daemon.NewWorkspaceRosterCache(60 * time.Second)
		// Local identity is a reserved sentinel, never DefaultServer().Slug:
		// a remote marked default=true must still be proxied to, not
		// treated as the daemon's own graph.
		router := daemon.NewRouter(daemon.RouterConfig{
			Servers:         scfg,
			Rosters:         rosters,
			CwdResolver:     daemon.GrantedWorkspaceResolver(state.multiIndexer),
			OnRosterLearned: state.multiIndexer.RefreshSlugAssignments,
			LocalSlug:       daemon.LocalServerSentinel,
			LocalExecute:    localExec,
			Logger:          logger,
			Federation:      resolveFederationConfig(),
		})
		disp.SetRouter(router)
		controller.liveRouter = router
		logger.Info("daemon: multi-server router wired",
			zap.Int("servers", len(scfg.Server)), zap.String("local_slug", daemon.LocalServerSentinel))
		// Cross-daemon proxy-edge minting: when federation.edges is on,
		// install the evidence prober on the indexer's resolver (so
		// cross-repo resolution mints proxy edges) and keep the hydrator
		// for the read path. No-op when the flag is off.
		if hyd := daemon.WireRemoteStitch(router, state.multiIndexer, state.graph, resolveFederationEdgesConfig(), logger); hyd != nil {
			state.proxyHydrator = hyd
			if state.mcpServer != nil {
				state.mcpServer.SetProxyHydrator(hyd.Hydrate)
			}
			logger.Info("daemon: federation proxy edges enabled (proxy minting + hydration)")
		}
	} else if scfgErr != nil {
		logger.Warn("daemon: servers.toml load error (running single-server)", zap.Error(scfgErr))
	}
	// Bridge the session proxy-toggle MCP tools to the daemon's
	// per-session overrides + the live router roster. The router
	// accessor is dynamic so a ControlProxy swap is reflected.
	if state.mcpServer != nil {
		state.mcpServer.SetRemoteOverrideSink(&sessionRemoteOverrideSink{
			sessions: srv.Sessions(),
			router:   disp.Router,
		})
	}

	// Event hub feeding the /v1 REST surface's graph-change SSE stream
	// (/v1/events). Created lazily when the HTTP surface is enabled below
	// and fed from the MultiWatcher once warmup attaches it — without this
	// the daemon's /v1/events would only ever emit the "watch mode not
	// active" frame even while the daemon is actively re-indexing changed
	// files, leaving the REST surface short of the former `gortex server`.
	var v1EventHub *hub.Hub

	// Optional MCP 2026 Streamable HTTP transport. Off by default
	// (flag, env and config unset) so a fresh `gortex daemon start` keeps
	// the unix-socket-only behaviour every existing client already
	// expects. When set, the daemon mounts /mcp on the supplied
	// TCP address using the in-process streamable.Transport;
	// per-request session state is replayed out of an in-memory
	// store so multiple workers / reverse-proxies could later share
	// it. Protected routes always require a token. A loopback listener
	// without a usable token can still serve the liveness probe.
	if httpAddr != "" {
		if err := httpTokenRequirementError(httpAddr, configuredDaemonHTTPToken()); err != nil {
			return err
		}
		tokenFn, tokenFile, tokenErr := daemonHTTPTokenSource(logger)
		srv.SetHTTPToken(tokenFile, tokenErr)
		// Router was already wired into the dispatcher above; reuse
		// it here so the streamable transport sees the same proxy
		// fan-out for cross-workspace tool calls.
		var router *daemon.Router
		if r := disp.Router(); r != nil {
			router = r
		}
		streamH := buildDaemonStreamableHandler(disp, srv.Sessions(), router, logger, tokenFn)

		// Mount the /v1 REST surface (the former `gortex server`) on the
		// same listener so a single daemon process serves both the MCP
		// Streamable transport and the REST API that gortex-cloud and the
		// web UI consume. The daemon already owns every dependency the
		// handler needs — the MCP server, graph, config manager, overlay
		// manager, and federation router — so this is pure composition.
		v1 := server.NewHandler(state.mcpServer.MCPServer(), state.graph, version, logger)
		v1.SetToolPromoter(state.mcpServer.EnsureToolPromotedForSession)
		v1.SetCWDAdmission(disp.restCWDAdmission)
		// Direct store reads wait out a bare-root owner transfer like tool calls do.
		v1.SetDirectReadAdmission(state.mcpServer.AdmitDirectRead)
		// One health source for /v1/health, /healthz and daemon status.
		v1.SetHealthSource(controller.healthSnapshot)
		streamH.SetHealthSource(controller.healthSnapshot)

		if state.configManager != nil {
			v1.SetConfigManager(state.configManager)
		}
		if id, idErr := resolveServerID(platform.DataDir()); idErr == nil {
			v1.SetServerID(id)
		}
		if state.overlays != nil {
			v1.SetOverlayManager(state.overlays)
		}
		// An X-Gortex-Overlay-Session cohort is accepted only under a
		// live session this daemon minted (socket or /mcp). GetByID
		// neither creates nor refreshes a session.
		sessions := srv.Sessions()
		v1.SetSessionLookup(func(id string) bool { return sessions.GetByID(id) != nil })
		if router != nil {
			v1.SetRouter(router)
		}
		// Wire a graph-change event hub so /v1/events streams real events.
		// The hub is fed from the MultiWatcher once warmup attaches it
		// below; until then it has no source and /v1/events keepalives.
		v1EventHub = hub.NewWithLogger(logger)
		v1.SetEventHub(v1EventHub)
		// Conversation-log inspector. The /v1/conversations* routes read
		// the opt-in sink's JSONL (raw LLM I/O), so they carry a
		// route-scoped DNS-rebind guard that cooperates with the existing
		// auth token: loopback / allowlisted hosts OR a valid token pass.
		// The directory resolves through the same env helper the sink
		// writer uses, so reader and writer always agree.
		v1.SetConversationDir(conversationlog.DirFromEnv())
		v1.SetConversationGuard(tokenlessAllowedHosts(daemonExtraHosts()), tokenFn)

		httpHandoff.publish(composeDaemonHTTPHandler(streamH, v1, tokenFn, daemonHTTPCORSOrigin))
		logger.Info("daemon: HTTP surface configured (/mcp + /v1)",
			zap.String("addr", httpAddr),
			zap.Bool("authenticated", tokenFn() != ""),
			zap.String("cors_origin", daemonHTTPCORSOrigin))
	}

	// Opt-in pprof endpoint. No-op unless GORTEX_DAEMON_PPROF_ADDR is
	// set — keeps profiling off by default so the daemon doesn't hand
	// its heap to anything on localhost.
	startPProfIfEnabled(logger)

	// Wire the daemon-health snapshot fn into the MCP server's
	// healthBroadcaster. Captures the live controller, daemon
	// server (for session count), and multi indexer so every periodic
	// tick reflects current state. Stopped in the deferred shutdown
	// below so the ticker goroutine doesn't outlive the process.
	daemonStart := time.Now()
	if state.mcpServer != nil {
		srvCapture := srv
		stateCapture := state
		controllerCapture := controller
		state.mcpServer.AttachHealthSnapshot(func() map[string]any {
			return buildDaemonHealthSnapshot(daemonStart, controllerCapture, stateCapture, srvCapture)
		})
	}

	// First workspace_readiness phase — the store is open and the daemon
	// state is built, but warmup hasn't started yet. The phase name is
	// part of the published readiness sequence clients order against.
	publishReadinessPhase(state, "snapshot_loaded", false, nil)

	// Periodic reconciliation — the "janitor". Walks each tracked repo
	// and runs IncrementalReindexPaths to evict files deleted offline and
	// re-index files whose mtime changed. Insurance against gaps in
	// fsnotify coverage (inotify watch limits, NFS mounts, kernel
	// event-queue overflow). Default interval 1 h; override via
	// GORTEX_RECONCILE_INTERVAL (a Go duration string, e.g. "15m").
	// Set to "0" to disable.
	cancelJanitor, stopJanitor = startReconcileJanitor(
		state.multiIndexer, state.lifecycle, reconcileInterval(), logger)
	stopLaneContention = indexer.StartLaneContentionSeam(state.multiIndexer, logger)

	// Physical cleanup left by Seed runs only after the ready phase is
	// published. Install and own the worker before enabling deferral so every
	// deferred Seed has a cancellable, joined consumer. runDaemonStart invokes
	// Seed exactly once for this lifecycle; a future additional Seed call must
	// also install/restart a worker before inheriting this permanent opt-in.
	deferredRetirements := retirementWorker
	if state.lifecycle != nil {
		// The hook-owned worker is fully installed before Seed can defer work.
		state.lifecycle.EnableDeferredSeedRetirements()
	}

	declareConfiguredDaemonRepos(state)
	if err := srv.PublishStartupRuntime(controller, metadata.handoff(disp), readyRuntime, cancelBackground, joinStartupReporter, daemon.RuntimeStatePath()); err != nil {
		startupReporter.Fail(err)
		return err
	}
	// The socket remains the authoritative readiness signal. The runtime
	// record now transitions from pre-socket progress to serving only after
	// Listen succeeds, and keeps the resolved backend path for out-of-band
	// readers such as `gortex repos`.
	startupReporter.Serving(state.backendPath)
	fmt.Fprintf(cmd.ErrOrStderr(),
		"[gortex daemon] listening on %s (pid %d)\n",
		daemon.SocketPath(), os.Getpid())

	// Warmup runs in the background: re-index tracked repos, extract
	// contracts, attach file watchers. The daemon is already reachable
	// on the socket at this point, so clients can connect while this work
	// continues. A repository is served once warmup registers it; until
	// then a session whose cwd is in it gets repo_loading (retryable, with
	// progress) for graph calls, and its tools start working in place when
	// the repository registers — see installRepoLoadTracking.
	warmupTask.start(func(ctx context.Context) {
		// A warmup that ends before scheduling the boot compaction (or whose
		// scheduling is refused) must still release runtime reclamation.
		compactionScheduled := false
		defer func() {
			if !compactionScheduled {
				compactionGate.bootDone.Store(true)
			}
		}()
		runtimeactivity.Begin("warmup")
		defer func() {
			runtimeactivity.End("warmup")
			if ctx.Err() == nil {
				// A warmup that never reached markReady still lets the
				// untracks Seed held back finish (a repeat after markReady
				// is a no-op).
				state.lifecycle.ReleaseHeldRepositoryCleanups()
				releaseMemoryToOS(logger, "warmup_complete")
			}
		}()

		start := time.Now()
		logger.Info("daemon: warmup starting")
		announceConfiguredRepos(state)
		// Bring the checkout catalog in line with the configured repos
		// before anything re-indexes them. It is the migration path for an
		// installation that predates the catalog and the restart path for
		// one that does not: identities that already exist keep their rows
		// and their clocks (a repo that was mid-grace when the daemon
		// stopped resumes where it was, it does not restart the wait), and
		// any teardown interrupted by the stop is resumed.
		if state.lifecycle != nil {
			finishSeed := startWarmupStep(logger, "checkout_catalog_seed",
				zap.Int("repos", len(state.configManager.Global().ReposSnapshot())))
			err := state.lifecycle.Seed(ctx)
			finishSeed(zap.Error(err))
			if err != nil {
				logger.Warn("daemon: seeding the checkout catalog was incomplete", zap.Error(err))
			}
		}
		if ctx.Err() != nil {
			return
		}
		// markReady fires once references are resolved and the graph is
		// queryable — ahead of the slow enrichment pass — so clients can
		// start issuing find_usages / get_callers immediately. Enrichment
		// continues in this goroutine afterward and finishes at MarkEnriched.
		// Once-guarded: the warmup fires it from inside the master resolver
		// (at compute-done, the earliest queryable point) AND from its
		// unconditional post-resolve fallback, whichever comes first.
		var queryableElapsed time.Duration
		markReady := sync.OnceFunc(func() {
			if ctx.Err() != nil {
				return
			}
			elapsed := time.Since(start)
			queryableElapsed = elapsed
			controller.MarkReady(elapsed)
			logger.Info("daemon: graph queryable", zap.Duration("warmup", elapsed))
			publishReadinessPhase(state, "ready", true, map[string]any{
				"queryable":      true,
				"warmup_seconds": int64(elapsed.Seconds()),
				"warmup_ms":      elapsed.Milliseconds(),
			})
			if ctx.Err() != nil {
				return
			}
			if deferredRetirements != nil {
				deferredRetirements.MarkReady()
			}
		})
		mw, warmup := warmupDaemonStateContext(ctx, state, logger, markReady, controller.startAndAttachWatcher)
		// Every repository's startup load has ended. Retry the failed or
		// missing ones in the background whether or not warmup can finalize:
		// a session in one of them is told the daemon is retrying it.
		if ctx.Err() == nil && hasUnavailableRepoLoads(state, nil) {
			unavailableRepoRetryTask.start(func(ctx context.Context) {
				retryUnavailableReposLoop(ctx, state, controller, logger, unavailableRepoRetryDelays)
			})
		}
		if !warmup.canFinalize(ctx) {
			if warmup != nil && warmup.err != nil {
				logger.Error("daemon: warmup incomplete; enrichment and view admission remain closed", zap.Error(warmup.err))
			}
			return
		}
		// Drive the /v1/events SSE stream from the MultiWatcher. The hub is
		// the only consumer of mw.Events() (SetWatcher reads History(), not
		// the channel), so this can't starve any other reader. No-op when
		// the HTTP surface is disabled (v1EventHub stays nil).
		if v1EventHub != nil && mw != nil {
			go v1EventHub.Run(mw.Events())
		}
		// Core queries are already ready. Finish only the committed publications
		// accepted during warmup before admitting linked builds or co-change
		// writes that could make their initial copy yield to foreground demand.
		baseStep := startWarmupStep(logger, "known_committed_bases")
		baseReport, baseErr := joinKnownStartupBases(ctx, state.basePublisher, viewBuilds)
		baseStep(zap.String("outcome", baseReport.outcome(baseErr)),
			zap.Int("published", baseReport.published), zap.Int("owner_only", baseReport.ownerOnly),
			zap.Int("uncommitted", baseReport.uncommitted),
			zap.Int("failed", baseReport.failed), zap.Error(baseErr))
		if baseErr != nil {
			logger.Warn("daemon: known committed base preparation incomplete; view builds remain available for recovery", zap.Error(baseErr))
			if ctx.Err() != nil || baseReport.interrupted {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		// Community detection and process discovery are a whole-graph pass
		// costing minutes on a large workspace, and most sessions never ask
		// for them. Running it here delayed readiness and kept the result
		// resident for every daemon whether or not anything read it, so the
		// pass is now started by the first consumer that needs it: those
		// tools answer with a retry hint while it runs in the background
		// instead of the old "run index_repository first", which was
		// misleading against a fully populated graph.
		if state.mcpServer != nil {
			publishReadinessPhase(state, "analysis_deferred", true, map[string]any{
				"reason": "analysis runs on first use",
			})
			// Co-change pre-warm: fire the git-history mine in the
			// background so the first user-visible
			// find_co_changing_symbols / search-rerank call sees a
			// populated cache. On a persistent backend the mine is
			// dominated by the AllNodes + per-pair AddEdge disk-persist
			// step that mineCoChange already defers into its own
			// goroutine — but even the git log itself can take 10–30s
			// on a large history, and we want that off every request
			// path.
			if ctx.Err() != nil {
				return
			}
			state.mcpServer.PrewarmCoChange()
		}
		if ctx.Err() != nil {
			return
		}
		publishWarmupCompletion(ctx, state, controller, logger, viewBuilds, warmup, queryableElapsed, time.Since(start))
		// Audit repo ownership once the graph has settled. Runs here, after
		// every reconcile and derived pass, so it observes the state the
		// daemon will actually serve rather than a mid-warmup transient.
		if ctx.Err() != nil {
			return
		}
		auditStep := startWarmupStep(logger, "repo_ownership_audit")
		logRepoOwnershipAudit(state.graph, logger)
		auditStep()
		// Carry stored note / memory symbol anchors onto prefixed node ids.
		// Also here, and for the same reason: the rewrite decides by asking
		// the graph which ids resolve, so it needs the settled graph. Marked
		// per repo in the sidecar, so this is a no-op on every later start.
		if state.mcpServer != nil {
			if ctx.Err() != nil {
				return
			}
			migrationStep := startWarmupStep(logger, "symbol_anchor_migration")
			state.mcpServer.MigrateSymbolAnchors(logger)
			migrationStep()
		}
		// Seed held back the physical cleanup of any untrack the last stop
		// interrupted; release it now that warmup's own base publications and
		// migrations have settled (the deferred call on warmup exit also
		// releases it if warmup ends early).
		state.lifecycle.ReleaseHeldRepositoryCleanups()
		compactionScheduled = scheduleDaemonCompactionWithGate(compactionTask, warmupTask, compactionGate, state, logger)
		if warmup != nil && warmup.resolveErr != nil {
			catchupTask.start(func(ctx context.Context) {
				retryWarmupCatchup(ctx, state, controller, logger, warmup, start, catchupRetryDelays(warmup))
			})
		}
	})

	// Serve returns directly on the signal path. Register this last so startup
	// is canceled before deferred health/janitor joins, not only when the later
	// once-guarded backend teardown is reached.
	defer warmupTask.cancel()
	defer compactionTask.cancel()
	defer catchupTask.cancel()
	defer unavailableRepoRetryTask.cancel()
	<-serveDone
	// Record a real error before deferred cleanup can complete both receipts.
	// The watchdog must preserve normal error exit codes if an outer finalizer
	// subsequently blocks. The usual execute error path remains unchanged.
	exitGuard.setExitCode(serveErr)
	return serveErr
}

// installDaemonTeardown wires one once-guarded teardown into both of the
// daemon's exit paths and returns the func the caller must defer.
//
// The two paths never meet on their own. A `gortex daemon stop` arrives over
// the control socket and reaches the controller's shutdown hook; a
// SIGINT/SIGTERM is handled inside the daemon server, which shuts the listener
// down directly and lets Serve return without the controller hearing about it.
// Whichever fires, the same func runs — and sync.Once makes the second call a
// no-op, so a signalled daemon whose controller shutdown also lands does not
// close the store twice.
//
// stopWatcher runs first so no late event races the close — the backend should
// be quiescent when it closes, not being mutated by an in-flight re-index. It
// is passed explicitly rather than reached through the controller so the
// ordering contract is visible at the call site. The controller's StopWatcher
// is lock-free by design: this is the first thing a stop does, and reading the
// watcher under the coarse controller mutex would queue it behind the
// long-running track / reload / enrichment the user is trying to end.
//
// closeShared is the stack teardown: the savings flush and the backend close
// that checkpoints the sqlite WAL.
func installDaemonTeardown(controller *realController, stopWatcher func(), closeShared func() error) func() {
	teardown := newDaemonTeardown(stopWatcher, closeShared)
	controller.setShutdownHook(teardown)
	return func() { _ = teardown() }
}

// newDaemonTeardown returns the once-guarded teardown itself. Split from the
// wiring so the exactly-once contract can be exercised on both call paths
// without standing up a daemon.
func newDaemonTeardown(stopWatcher func(), closeShared func() error) func() error {
	var (
		once sync.Once
		err  error
	)
	return func() error {
		once.Do(func() {
			if stopWatcher != nil {
				stopWatcher()
			}
			if closeShared != nil {
				err = closeShared()
			}
		})
		// Later callers see the same outcome the run produced rather than a
		// misleading nil: whoever exits second is often the one reporting.
		return err
	}
}

// reconcileInterval returns the janitor tick interval, defaulting to 1
// hour. GORTEX_RECONCILE_INTERVAL overrides; "0" or "off" disables the
// janitor entirely (returns 0, which startReconcileJanitor treats as
// a no-op). Malformed values fall back to the default with a warning
// handled by the caller via the zero-return sentinel behaviour.
func reconcileInterval() time.Duration {
	raw := os.Getenv("GORTEX_RECONCILE_INTERVAL")
	if raw == "" {
		return time.Hour
	}
	if raw == "0" || raw == "off" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return time.Hour
	}
	return d
}

// startReconcileJanitor launches a background goroutine that, on every
// interval tick, runs the checkout lifecycle sweep and then calls
// MultiIndexer.ReconcileAll. interval=0 is a no-op; the returned stop
// function can be called unconditionally.
//
// The sweep runs *before* ReconcileAll on purpose: a removed checkout's root
// no longer exists, so ReconcileAll's IncrementalReindexPaths would only
// error on the missing path without evicting anything. Sweeping first keeps
// the reconcile pass working on live repos and stops a removed checkout's
// snapshot slot and graph nodes from leaking forever.
//
// The sweep is evidence-and-clock driven: it resumes any teardown interrupted
// by a restart, then reconciles every known family, so an unreachable root
// waits out its availability grace instead of being evicted on one failed
// stat, and a genuinely removed one is forgotten only after its removal grace
// expires. The old check could tell neither apart.
func startReconcileJanitor(
	mi *indexer.MultiIndexer,
	lifecycle *indexer.CheckoutLifecycle,
	interval time.Duration,
	logger *zap.Logger,
) (cancel func(), stop func()) {
	if mi == nil || interval <= 0 {
		logger.Info("daemon: reconcile janitor disabled")
		return func() {}, func() {}
	}
	janitorCtx, janitorDone, cancel, stop := newCancelableReconcileJanitorLifetime()
	go func() {
		defer close(janitorDone)
		t := time.NewTicker(interval)
		defer t.Stop()
		logger.Info("daemon: reconcile janitor running", zap.Duration("interval", interval))
		for {
			select {
			case <-t.C:
				gcedCount, reconciled := func() (int, int) {
					runtimeactivity.Begin("reconcile")
					defer runtimeactivity.End("reconcile")

					swept := 0
					if lifecycle != nil {
						report, err := lifecycle.SweepDeferredRetirement(janitorCtx)
						if err != nil {
							logger.Warn("janitor: checkout sweep incomplete", zap.Error(err))
						}
						swept = report.Removed
						if swept > 0 {
							logger.Info("janitor: pruned vanished checkouts",
								zap.Int("count", swept),
								zap.Int("families", report.Families))
						}
					}
					if janitorCtx.Err() != nil {
						return swept, 0
					}
					results := mi.ReconcileAllCtx(janitorCtx)
					reconciled := 0
					for _, r := range results {
						if r != nil {
							reconciled += r.StaleFileCount + r.DeletedFileCount
						}
					}
					return swept, reconciled
				}()
				// Only a tick that changed the graph schedules reclamation. The
				// process-wide quiet gate postpones it if another subsystem is busy.
				if reconciled > 0 || gcedCount > 0 {
					releaseMemoryToOS(logger, "reconcile_janitor")
				}
			case <-janitorCtx.Done():
				return
			}
		}
	}()
	return cancel, stop
}

// daemonStartAcceptedFlags returns every flag the re-exec'd `daemon start`
// can parse: its own, plus the persistent flags it inherits from the root
// command. cobra only folds the inherited half into Flags() when the command
// actually executes, so callers that reach the spawn from a *different*
// command (`daemon restart`, `install --start`) have to ask for it explicitly
// or --log-level / --config would look unrecognised and be dropped.
func daemonStartAcceptedFlags() *pflag.FlagSet {
	accepted := pflag.NewFlagSet("daemon start", pflag.ContinueOnError)
	accepted.AddFlagSet(daemonStartCmd.Flags())
	accepted.AddFlagSet(daemonStartCmd.InheritedFlags())
	return accepted
}

// detachedDaemonArgs rebuilds the argv the detached child needs so a
// `--detach` start behaves exactly like the same command without it.
// Only flags the user actually set are emitted (pflag's Visit walks the
// changed set), in `--name=value` form — there is no shell between us and
// the child, so values that would need quoting are safe, and defaults stay
// implicit so the child still resolves them from config the same way a
// foreground start does.
//
// `changed` is the flag set of the command being run (cobra merges the
// inherited persistent flags into it, so --log-level / --config ride along);
// `accepted` is the child's `daemon start` flag set. A changed flag the child
// wouldn't recognise is dropped rather than handed to a process that would
// exit on "unknown flag" — that is what lets `daemon restart` and
// `install --start` reuse this without leaking their own flags. --detach is
// dropped too: the child *is* the detached daemon.
func detachedDaemonArgs(changed, accepted *pflag.FlagSet) []string {
	var out []string
	if changed == nil {
		return out
	}
	changed.Visit(func(f *pflag.Flag) {
		if f.Name == "detach" {
			return
		}
		if accepted != nil && accepted.Lookup(f.Name) == nil {
			return
		}
		// Slice flags stringify as "[a,b]", which pflag can't parse back.
		// Repeat the flag instead — the second Set appends.
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			for _, v := range sv.GetSlice() {
				out = append(out, "--"+f.Name+"="+v)
			}
			return
		}
		out = append(out, "--"+f.Name+"="+f.Value.String())
	})
	return out
}

// detachedDaemonCommand builds the command that starts a detached daemon:
// exe with args and this process's environment, adjusted for the child. The
// child re-parses the forwarded flags itself, so nothing has to travel by env
// except the child marker and SQLite's process-start temp directory, resolved
// with the stack's own store-path rules. Inherited GORTEX_* overrides keep the
// precedence they have on a foreground start rather than being re-injected
// from a flag here — except that an automatic start drops the build trust
// variables, warning on warn when it does (autostartDaemonEnv).
func detachedDaemonCommand(exe string, args []string, automatic bool, warn io.Writer) (*exec.Cmd, error) {
	env, err := detachedDaemonEnv(os.Environ(), daemonBackendPath)
	if err != nil {
		return nil, err
	}
	if automatic {
		env = autostartDaemonEnv(env, warn)
	} else {
		warnKillPointForwarded(env, warn)
	}
	child := exec.Command(exe, args...)
	child.Env = env
	return child, nil
}

// spawnDetachedDaemon re-invokes the binary with GORTEX_DAEMON_CHILD=1
// set, the log redirected to the daemon log file, and the child
// parented to init. Parent exits as soon as the child has the socket up.
// childArgs (from detachedDaemonArgs) carries the caller's flags through
// to the re-exec'd `daemon start`.
//
// On a TTY the parent shows a mesh-spinner banner and a styled "ready" card
// once the socket is live. On a non-TTY (CI scripts, automation) we keep the
// historical one-line "[gortex daemon] detached (pid X, log: Y)" message so
// existing parsers don't break.
func spawnDetachedDaemon(childArgs []string) error {
	return spawnDetachedDaemonFn(childArgs, false)
}

// spawnDetachedDaemonFn is spawnDetachedDaemonFor; swappable in tests, which
// check which spawns are marked automatic.
var spawnDetachedDaemonFn = spawnDetachedDaemonFor

// spawnDetachedDaemonFor is spawnDetachedDaemon; automatic marks a daemon
// Gortex starts on its own (autostart), whose environment loses the build
// trust variables (autostartDaemonEnv).
func spawnDetachedDaemonFor(childArgs []string, automatic bool) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	if err := daemon.EnsureParentDir(daemon.StderrLogFilePath()); err != nil {
		return err
	}
	logFile, err := os.OpenFile(daemon.StderrLogFilePath(),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	child, err := detachedDaemonCommand(exe, append([]string{"daemon", "start"}, childArgs...), automatic, os.Stderr)
	if err != nil {
		_ = logFile.Close()
		return err
	}
	child.Stdout = logFile
	child.Stderr = logFile
	child.Stdin = nil
	// Detach the child from the parent's controlling terminal /
	// console so Ctrl-C on the parent doesn't kill the daemon.
	child.SysProcAttr = platform.DetachSysProcAttr()
	if err := child.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("spawn daemon: %w", err)
	}
	exited := watchDetachedDaemon(child, logFile, automatic)

	emitDaemonStartBanner(os.Stderr)
	sp := newDaemonSpawnSpinner(os.Stderr)
	if sp != nil {
		sp.Start("Waiting for daemon socket")
	}

	start := time.Now()
	err = waitForDetachedDaemon(detachedDaemonWait{
		pid:        child.Process.Pid,
		exited:     exited,
		running:    daemon.IsRunning,
		socketOnly: automatic,
		progress: func(phase string) {
			if sp != nil {
				sp.Set("", fmt.Sprintf("%s · %s", phase, time.Since(start).Truncate(100*time.Millisecond)))
			}
		},
	})
	if err != nil {
		if sp != nil {
			sp.Fail(err)
		}
		return err
	}
	elapsed := time.Since(start).Truncate(10 * time.Millisecond)
	if sp != nil {
		sp.Set("", fmt.Sprintf("socket up · %s", elapsed))
		sp.Done()
		emitDaemonStartSummary(os.Stderr, child.Process.Pid, elapsed)
	} else {
		fmt.Fprintf(os.Stderr, "[gortex daemon] detached (pid %d, log: %s, stderr: %s)\n",
			child.Process.Pid, daemon.LogFilePath(), daemon.StderrLogFilePath())
	}
	return nil
}

// detachedDaemonWait is what waitForDetachedDaemon watches.
type detachedDaemonWait struct {
	pid     int
	exited  <-chan error
	running func() bool
	// socketOnly accepts the socket alone. Autostart sets it: its caller is a
	// client the daemon can already answer while the store opens.
	socketOnly bool
	progress   func(phase string)
}

// waitForDetachedDaemon waits until the spawned daemon is up, has exited, or
// stops making progress. The socket answers before the store is opened, and
// opening can still refuse the store and end the daemon, so up also needs the
// child's record that its store was admitted. A running upgrade counts as
// admitted: it can take longer than a minute, and nobody has to wait for it.
//
// The child publishes a PID-bound heartbeat while opening/migrating, so fresh
// progress extends the inactivity deadline; missing or stale progress still
// fails in 60 seconds.
func waitForDetachedDaemon(w detachedDaemonWait) error {
	const startupInactivityTimeout = 60 * time.Second
	const startupProgressFreshness = 10 * time.Second
	const maxFailedReads = 20 // about a second
	deadline := time.Now().Add(startupInactivityTimeout)
	recorded, failedReads := false, 0
	for time.Now().Before(deadline) {
		// The child writes its first record before it listens, so the file has
		// to be read after the socket was asked.
		running := w.running()
		st, stateOK, readErr := daemon.LoadRuntimeStateOf(w.pid)
		recorded = recorded || stateOK
		if readErr != nil {
			failedReads++
		} else {
			failedReads = 0
		}
		if running {
			// Without a record the child could not write the file, and the
			// socket is all there is. A failed read does not show that yet: on
			// Windows it can meet the child replacing the file.
			noRecord := !recorded && (readErr == nil || failedReads >= maxFailedReads)
			if w.socketOnly || noRecord || daemonStoreAdmitted(st) {
				return nil
			}
		}
		if phase, active := daemonStartupProgress(st, stateOK, w.pid, time.Now(), startupProgressFreshness); active {
			deadline = time.Now().Add(startupInactivityTimeout)
			w.progress(phase)
		}
		// Bail out early if the child has already exited — no point
		// waiting for an exited process's heartbeat to expire.
		select {
		case werr := <-w.exited:
			st, stateOK := daemon.ReadRuntimeStateOf(w.pid)
			if reason, recorded := daemonStartupFailure(st, stateOK, w.pid); recorded {
				return fmt.Errorf("daemon exited during startup: %s (%v); check %s and %s",
					reason, werr, daemon.LogFilePath(), daemon.StderrLogFilePath())
			}
			return fmt.Errorf("daemon exited during startup (%v); check %s and %s",
				werr, daemon.LogFilePath(), daemon.StderrLogFilePath())
		default:
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("daemon startup made no progress for 60s; check %s and %s", daemon.LogFilePath(), daemon.StderrLogFilePath())
}

// daemonStoreAdmitted reports whether st says the store can no longer be
// refused. A start that failed after that is still a failed start.
func daemonStoreAdmitted(st daemon.RuntimeState) bool {
	return st.StoreAdmitted && st.StartupPhase != daemon.StartupFailed
}

// daemonStartupFailure returns the reason a startup child recorded before it
// exited, when that reason says more than the generic pointer to the log.
func daemonStartupFailure(st daemon.RuntimeState, ok bool, childPID int) (string, bool) {
	if !ok || st.PID != childPID || st.StartupPhase != daemon.StartupFailed {
		return "", false
	}
	if st.StartupError == "" || st.StartupError == startupFailedMessage {
		return "", false
	}
	return st.StartupError, true
}

func daemonStartupProgress(st daemon.RuntimeState, ok bool, childPID int, now time.Time, freshness time.Duration) (string, bool) {
	if !ok || st.PID != childPID || !st.StartupProgressFresh(now, freshness) {
		return "", false
	}
	if text, _, upgrading := upgradeProgress(st); upgrading {
		return text, true
	}
	return "opening store", true
}

// newDaemonSpawnSpinner returns a spinner bound to w when it's a TTY (and the
// global --no-progress flag isn't set). Returns nil otherwise, so callers can
// branch on the spinner's presence to choose between the framed-card vs.
// one-line output paths.
func newDaemonSpawnSpinner(w io.Writer) *progress.Spinner {
	if noProgress || !progress.IsTTY(w) {
		return nil
	}
	return progress.NewSpinner(w)
}

// emitDaemonStartBanner prints the gortex mesh banner + subtitle for the
// detach flow. Only fires on a TTY — non-TTY callers stay quiet so script
// stderr remains parseable.
func emitDaemonStartBanner(w io.Writer) {
	if !progress.IsTTY(w) || noProgress || daemonRestartActive {
		return
	}
	banner := tui.Banner{
		Title:    "gortex daemon start",
		Subtitle: "Spawning daemon in the background.",
	}.Render()
	fmt.Fprintln(w)
	fmt.Fprintln(w, banner)
	fmt.Fprintln(w)
}

// emitDaemonStartSummary prints the post-spawn card showing pid, socket, log
// path, elapsed time, and useful next-step hints. Only fires on a TTY.
func emitDaemonStartSummary(w io.Writer, pid int, elapsed time.Duration) {
	if !progress.IsTTY(w) || noProgress {
		return
	}
	stats := []string{
		progress.Stat(fmt.Sprintf("%d", pid), "pid", progress.StatGood),
		progress.Stat(elapsed.String(), "boot", progress.StatGood),
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  "+progress.StyleOK.Render("✓")+"  "+progress.StyleStrong.Render("daemon ready"))
	fmt.Fprintln(w, "     "+progress.StatStrip(stats...))
	fmt.Fprintln(w, "     "+progress.Row("socket", daemon.SocketPath(), 8))
	fmt.Fprintln(w, "     "+progress.Row("log", daemon.LogFilePath(), 8))
	fmt.Fprintln(w, "     "+progress.Row("stderr", daemon.StderrLogFilePath(), 8))
	fmt.Fprintln(w)
	fmt.Fprintln(w, "     "+progress.Heading("next"))
	fmt.Fprintln(w, "     "+progress.NumberedStep(1, "track a repo:    gortex track <path>"))
	fmt.Fprintln(w, "     "+progress.NumberedStep(2, "watch status:    gortex daemon status --watch"))
	fmt.Fprintln(w, "     "+progress.NumberedStep(3, "shut down:       gortex daemon stop"))
	fmt.Fprintln(w)
}

func runDaemonStop(cmd *cobra.Command, _ []string) error {
	w := cmd.ErrOrStderr()
	// Record the user's "stay down" intent so the autostart path (a live
	// `gortex mcp` proxy relaunched by an editor) doesn't immediately respawn
	// the daemon we're about to stop. A `daemon restart` re-clears it via the
	// following start, so only a standalone stop is sticky.
	if !daemonRestartActive {
		if err := daemon.MarkStopIntent(); err != nil {
			fmt.Fprintf(w, "[gortex daemon] warning: could not record stop intent (%v); daemon may auto-respawn\n", err)
		}
		// If an OS supervisor (systemd --user / launchd) owns the daemon, stop
		// it THROUGH the supervisor — a socket-level stop just kills the worker
		// and the supervisor restarts it. `daemon restart` skips this and
		// bounces via the supervisor instead.
		if serviceActive() {
			return serviceStop(w)
		}
	}
	return stopRunningDaemon(w)
}

// stopRunningDaemon is the unsupervised stop: shut the daemon down over its
// control socket (or by PID when the socket is gone or won't answer) and
// block until its captured store is free and its runtime files are gone. A
// process still exiting (or awaiting parent reaping) need not be killed. It records
// no stop intent, so callers that start a replacement right after — `daemon
// restart`, and autostart replacing a daemon older than this binary — leave
// autostart enabled.
func stopRunningDaemon(w io.Writer) error {
	if w == nil {
		w = os.Stderr
	}
	pidBytes, err := readDaemonStopRecord(daemon.PIDFilePath())
	if errors.Is(err, os.ErrNotExist) {
		if daemon.IsRunning() {
			return errors.New("daemon socket is reachable but its PID ownership record is missing")
		}
		emitDaemonStopAlreadyDown(w)
		return nil
	}
	if err != nil {
		return fmt.Errorf("capture daemon PID before stop: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		return errors.New("daemon PID ownership record is invalid")
	}
	target, err := captureDaemonStopTarget(pid)
	if err != nil {
		return fmt.Errorf("capture daemon stop ownership: %w", err)
	}
	// Everything required to prove completion is captured before advisory or
	// mutating RPCs. ReadRuntimeState deliberately stops exposing exited PIDs.
	if complete, err := target.completeStop(w); complete {
		emitDaemonStopSummary(w, daemon.SocketPath(), 0)
		return nil
	} else if err != nil {
		return err
	}
	if target.absentPID != 0 {
		return errors.New("recorded daemon has exited but its captured store or runtime release could not be verified; no signal sent")
	}
	if !daemon.IsRunning() {
		result, err := terminateCapturedDaemon(w, target)
		return reportCapturedDaemonStop(w, result, err, daemon.SocketPath(), 0)
	}
	pre := daemonStatusBeforeStop()
	if pre.probePID != 0 {
		if err := target.acceptProbeOwner(pre.probePID); err != nil {
			return err
		}
	}
	if pre.closePolicy != "skip" {
		stopCloseProgress := installDaemonCloseProgressForTarget(target)
		defer stopCloseProgress()
	}

	ackDeadline := time.Now().Add(daemonShutdownAckWait)
	c, err := daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"}, ackDeadline)
	if err != nil {
		result, err := terminateCapturedDaemon(w, target)
		return reportCapturedDaemonStop(w, result, err, daemon.SocketPath(), pre.uptime)
	}
	if err := target.verifyBeforeControl(); err != nil {
		_ = c.Close()
		return err
	}
	var resp daemon.ControlResponse
	if remaining := time.Until(ackDeadline); remaining > 0 {
		resp, err = c.ControlWithTimeout(daemon.ControlShutdown, nil, remaining)
	} else {
		err = daemon.ErrDaemonUnresponsive
	}
	_ = c.Close()
	acked := true
	switch {
	case errors.Is(err, daemon.ErrDaemonUnresponsive),
		err == nil && !resp.OK && resp.ErrorCode == daemon.ErrTimeout:
		fmt.Fprintln(w, "[gortex daemon] no shutdown ack yet — the daemon is busy; waiting for it to exit")
		acked = false
	case err != nil:
		return err
	case !resp.OK:
		return fmt.Errorf("shutdown rejected: %s %s", resp.ErrorCode, resp.ErrorMsg)
	}
	for _, warning := range resp.Warnings {
		fmt.Fprintf(w, "[gortex daemon] shutdown warning: %s\n", warning)
	}
	grace := daemonStopExitGrace(acked, pre)
	if !acked && pre.estimateKnown {
		fmt.Fprintf(w, "[gortex daemon] draining %s WAL frames, up to %s before force-killing\n",
			formatPendingFrames(pre.pendingFrames), grace.Truncate(time.Second))
	}
	result, err := waitForDaemonTarget(w, target, grace, !acked && pre.estimateKnown)
	return reportCapturedDaemonStop(w, result, err, daemon.SocketPath(), pre.uptime)
}

func reportCapturedDaemonStop(w io.Writer, result daemonStopResult, err error, socket string, uptime time.Duration) error {
	if err != nil {
		return err
	}
	if result.diagnostic {
		if result.forced {
			fmt.Fprintln(w, "[gortex daemon] stopped (SIGQUIT diagnostic termination attempted, then force-killed; store free and runtime removed)")
		} else {
			fmt.Fprintln(w, "[gortex daemon] stopped (SIGQUIT diagnostic termination requested; store free and runtime removed)")
		}
		return nil
	}
	if result.forced {
		fmt.Fprintln(w, "[gortex daemon] stopped (force-killed; store free and runtime removed)")
		return nil
	}
	emitDaemonStopSummary(w, socket, uptime)
	return nil
}

const (
	// daemonExitGrace is how long a normal stop waits for the process to go
	// away after a successful ack — the flush has already happened by then.
	daemonExitGrace = 15 * time.Second
	// daemonBusyExitGrace applies when the daemon never acked. The flush is
	// presumed still running, so force-killing on the normal schedule would
	// interrupt exactly the store write we want to complete.
	daemonBusyExitGrace = 2 * time.Minute
	// daemonStatusCardTimeout bounds the advisory Status lookups that only
	// decorate output. They must never be the reason a command hangs.
	daemonStatusCardTimeout = 3 * time.Second
	// daemonShutdownAckTimeout is how long the stop command waits for the
	// shutdown ack before switching to watching the process itself. Generous,
	// because the ack trails a real store flush.
	daemonShutdownAckTimeout = 30 * time.Second
	// daemonMaxExitGrace is the hard cap on the exit wait, however large the
	// WAL backlog the daemon reported. Past it the stop force-kills as before:
	// a daemon that has not exited in five minutes is wedged, not draining.
	daemonMaxExitGrace = 5 * time.Minute
	// daemonDrainProgressEvery is how often a long drain wait says it is
	// still waiting.
	daemonDrainProgressEvery = 15 * time.Second
)

// Seams over the stop path's clocks and process control, so the wait can be
// driven by a fake daemon in tests without a real process to kill.
var (
	daemonShutdownAckWait     = daemonShutdownAckTimeout
	daemonNoAckExitGrace      = daemonBusyExitGrace
	daemonAckedExitGrace      = daemonExitGrace
	daemonExitGraceCap        = daemonMaxExitGrace
	daemonDrainProgressPeriod = daemonDrainProgressEvery
)

// daemonStopPreflight is what the stop path learned from the daemon before
// asking it to shut down: its uptime (for the summary card) and the store's
// close-checkpoint estimate — the backlog Close's final checkpoint has to
// drain and how long it should be given.
type daemonStopPreflight struct {
	uptime        time.Duration
	closePolicy   string
	probePID      int
	closeEstimate time.Duration
	pendingFrames int64
	// estimateKnown is false when the status call failed, timed out, or came
	// from a daemon that does not report its store (older, or not SQLite).
	estimateKnown bool
}

// daemonStopExitGrace is how long the stop path waits for the process to exit
// before force-killing it.
//
// After an ack the store is already closed — the daemon checkpoints and closes
// it before answering — so the short grace covers only the process exit.
// Without one the close is presumed still running: the wait is the no-ack
// grace, raised to the store's close-checkpoint estimate plus the normal exit
// grace when the daemon reported a larger backlog, and capped at
// daemonExitGraceCap. Killing the checkpoint early is the worst outcome
// available: an interrupted pass records no progress, so the next open
// recovers the whole log with nothing backfilled, and a large WAL survives the
// restart it was supposed to be truncated by.
func daemonStopExitGrace(acked bool, pre daemonStopPreflight) time.Duration {
	if acked {
		return daemonAckedExitGrace
	}
	grace := daemonNoAckExitGrace
	if pre.estimateKnown && pre.closeEstimate > 0 {
		if need := pre.closeEstimate + daemonAckedExitGrace; need > grace {
			grace = need
		}
	}
	if daemonExitGraceCap > 0 && grace > daemonExitGraceCap {
		grace = daemonExitGraceCap
	}
	return grace
}

// formatPendingFrames renders the backlog for the drain line; -1 is the
// store's "wal-index unreadable".
func formatPendingFrames(n int64) string {
	if n < 0 {
		return "an unknown number of"
	}
	return fmt.Sprintf("%d", n)
}

// waitForDaemonExitWithin blocks until the daemon process pid has exited — and
// thus released the store's on-disk lock — force-killing it if a graceful
// shutdown stalls. This is what makes `daemon stop` honest: when it returns,
// the store is free for the next process, which is the foundation `daemon
// restart` stands on. Polls cheaply; the common case (a clean flush) clears in
// well under a second.
//
// grace is the caller's, not a constant, because how long to wait depends on
// what the ack told us: daemonExitGrace after a successful ack (the flush has
// already happened), daemonBusyExitGrace when none arrived (it probably has
// not, and force-killing on the normal schedule would interrupt the store
// write we want to complete).
//
// draining marks a wait that is covering the store's final checkpoint; it
// prints a progress line every daemonDrainProgressPeriod so a long stop is
// visibly waiting on the WAL rather than hung.
func waitForDaemonExitWithin(w io.Writer, pid int, grace time.Duration, draining bool) error {
	target, err := captureDaemonStopTarget(pid)
	if err != nil {
		return err
	}
	_, err = waitForDaemonTarget(w, target, grace, draining)
	return err
}

// Protocol handoff supplies its captured socket/process birth guards. Ordinary
// stop uses the captured target and store/runtime release proof above.
func waitForDaemonExitChecked(w io.Writer, pid int, grace time.Duration, draining bool, alive func(int) bool, kill func(int) error) (bool, error) {
	if w == nil {
		w = os.Stderr
	}
	start := time.Now()
	deadline := start.Add(grace)
	nextProgress := start.Add(daemonDrainProgressPeriod)
	extended := false
	for {
		if !alive(pid) {
			return false, nil
		}
		now := time.Now()
		progress, reporting := daemonCloseProgressFor(pid)
		if now.Before(deadline) {
			if (draining || reporting) && daemonDrainProgressPeriod > 0 && !now.Before(nextProgress) {
				fmt.Fprintf(w, "[gortex daemon] still draining the WAL: %s of up to %s%s\n",
					now.Sub(start).Truncate(time.Second), grace.Truncate(time.Second), describeCloseProgress(progress, reporting, now))
				nextProgress = now.Add(daemonDrainProgressPeriod)
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		// Past the grace. A close that is still copying loses its whole copy
		// if killed (a checkpoint publishes its progress only when the pass
		// ends), so the wait is bounded on the interval without progress, not
		// on a fixed total.
		if reporting {
			since := progress.Since(now)
			if since < daemonCloseNoProgressBound {
				if !extended || !now.Before(nextProgress) {
					fmt.Fprintf(w, "[gortex daemon] close still making progress after %s — waiting (last progress %s ago, giving up after %s without progress)%s\n",
						now.Sub(start).Truncate(time.Second), since.Truncate(time.Second), daemonCloseNoProgressBound, describeCloseProgress(progress, reporting, now))
					extended = true
					nextProgress = now.Add(daemonDrainProgressPeriod)
				}
				time.Sleep(50 * time.Millisecond)
				continue
			}
			fmt.Fprintf(w, "[gortex daemon] close made no progress for %s (bound %s) after %s — force-killing%s\n",
				since.Truncate(time.Second), daemonCloseNoProgressBound, now.Sub(start).Truncate(time.Second), describeCloseProgress(progress, reporting, now))
		}
		break
	}
	// Graceful shutdown stalled (e.g. a wedged cgo call). Don't leave a
	// half-exited daemon clutching the lock — force it, then clean up the
	// socket/PID so the next start isn't tripped by stale files.
	fmt.Fprintln(w, "[gortex daemon] graceful shutdown timed out — force-killing")
	if err := kill(pid); err != nil {
		return true, err
	}
	for i := 0; i < 60 && alive(pid); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(pid) {
		return true, fmt.Errorf("daemon process %d did not exit after force-kill", pid)
	}
	return true, nil
}

// daemonStatusBeforeStop best-effort-fetches the daemon's reported uptime via
// a Status control before shutdown so the summary card can show how long the
// process ran. Returns 0 on any error — we'd rather degrade the card than
// fail the stop.
//
// Bounded hard: Status aggregates the whole store and serialises behind the
// controller mutex, so on a busy daemon this decorative lookup was the first
// thing `daemon stop` blocked on — the stop request had not even been sent
// yet. A card without an uptime is a fine outcome; a stop that never returns
// is not.
//
// The same answer carries the store's close-checkpoint estimate, which sizes
// the exit wait when the shutdown ack does not arrive (daemonStopExitGrace). A
// status that times out leaves it unknown and the wait on its old schedule.
func daemonStatusBeforeStop() daemonStopPreflight {
	pre, validProbe := daemonProbeBeforeStop()
	if !validProbe || pre.closePolicy == "skip" {
		return pre
	}
	deadline := time.Now().Add(daemonStatusCardTimeout)
	c, err := daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"}, deadline)
	if err != nil {
		return pre
	}
	defer c.Close()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return pre
	}
	resp, err := c.ControlWithTimeout(daemon.ControlStatus, nil, remaining)
	if err != nil || !resp.OK {
		return pre
	}
	var st daemon.StatusResponse
	if jerr := json.Unmarshal(resp.Result, &st); jerr != nil {
		return pre
	}
	pre.uptime = time.Duration(st.UptimeSeconds) * time.Second
	if st.Storage != nil {
		pre.closePolicy = st.Storage.CloseCheckpointPolicy
		pre.closeEstimate = time.Duration(st.Storage.CloseCheckpointEstimateMS) * time.Millisecond
		pre.pendingFrames = st.Storage.WALPendingFrames
		pre.estimateKnown = pre.closePolicy != "skip"
	}
	return pre
}

// A query-free daemon probe avoids putting decorative Status aggregation on
// the default stop path. The policy comes from the daemon, never the CLI's
// inherited environment. Older/full-policy daemons retain their Status-based
// estimate. A timed-out probe connection is discarded before that fallback.
func daemonProbeBeforeStop() (daemonStopPreflight, bool) {
	var pre daemonStopPreflight
	deadline := time.Now().Add(200 * time.Millisecond)
	c, err := daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"}, deadline)
	if err != nil {
		return pre, false
	}
	defer func() { _ = c.Close() }()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return pre, false
	}
	resp, err := c.ControlWithTimeout(daemon.ControlProbe, nil, remaining)
	if err != nil || !resp.OK {
		return pre, false
	}
	var probe daemon.ProbeResponse
	if err := json.Unmarshal(resp.Result, &probe); err != nil {
		return pre, false
	}
	if probe.PID <= 0 || probe.Version == "" {
		return pre, false
	}
	pre.uptime = time.Duration(probe.UptimeSeconds) * time.Second
	pre.probePID = probe.PID
	if probe.CloseCheckpointPolicy == "skip" || probe.CloseCheckpointPolicy == "full" {
		pre.closePolicy = probe.CloseCheckpointPolicy
	}
	return pre, true
}

// emitDaemonStopAlreadyDown prints the "not running" message: a one-liner on
// non-TTY for script compat, a styled hint card on TTY.
func emitDaemonStopAlreadyDown(w io.Writer) {
	if !progress.IsTTY(w) || noProgress {
		fmt.Fprintln(w, "[gortex daemon] not running")
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  "+progress.StyleHint.Render("◌  daemon was not running — nothing to stop"))
	fmt.Fprintln(w, "     "+progress.Caption("start with `gortex daemon start --detach`"))
	fmt.Fprintln(w)
}

// emitDaemonStopSummary prints the post-shutdown banner + result card mirroring
// daemon start's surface: uptime + socket path so the user can confirm the
// right daemon went down.
func emitDaemonStopSummary(w io.Writer, socket string, uptime time.Duration) {
	if !progress.IsTTY(w) || noProgress {
		fmt.Fprintln(w, "[gortex daemon] stopped")
		return
	}
	if !daemonRestartActive {
		banner := tui.Banner{
			Title:    "gortex daemon stop",
			Subtitle: "Daemon stop completed.",
		}.Render()
		fmt.Fprintln(w)
		fmt.Fprintln(w, banner)
	}
	stats := []string{progress.Stat("store released", "", progress.StatGood)}
	if uptime > 0 {
		stats = append(stats, progress.Stat(uptime.Truncate(time.Second).String(), "uptime", progress.StatNeutral))
	}
	fmt.Fprintln(w, "  "+progress.StyleOK.Render("✓")+"  "+progress.StyleStrong.Render("stopped"))
	fmt.Fprintln(w, "     "+progress.StatStrip(stats...))
	if socket != "" {
		fmt.Fprintln(w, "     "+progress.Row("socket", socket+" (removed)", 8))
	}
	fmt.Fprintln(w)
}

// daemonRestartActive flips on for the duration of runDaemonRestart so the
// inner stop / start emit functions skip their own banners — restart shows the
// logo once at the top and then lists the stop + start cards underneath.
var daemonRestartActive bool

func runDaemonRestart(cmd *cobra.Command, args []string) error {
	daemonRestartActive = true
	defer func() { daemonRestartActive = false }()

	emitDaemonRestartBanner(cmd.ErrOrStderr())

	// When an OS supervisor owns the daemon, bounce it THROUGH the supervisor so
	// the supervisor keeps ownership; a manual stop+start would orphan the new
	// daemon from the unit (the unit reads inactive while a hand-started process
	// holds the socket).
	if serviceActive() {
		return serviceRestart(cmd.ErrOrStderr())
	}

	// Stop is idempotent when not running and now blocks until the old
	// process has fully exited — releasing the store's on-disk lock — before
	// returning. That's what lets the start below reuse the store without
	// racing the lock. The old code polled `daemon.IsRunning()` here, which
	// watched the wrong resource: the socket is torn down ~100ms after the
	// shutdown ack, long before the process exits and the lock clears, so the
	// poll fell through early and the restart died on "failed to open
	// database with status 1".
	if err := runDaemonStop(cmd, args); err != nil {
		return err
	}
	daemonDetach = true
	return runDaemonStart(cmd, args)
}

// emitDaemonRestartBanner prints the unified header for `gortex daemon
// restart` so the user sees the mesh logo once instead of twice.
func emitDaemonRestartBanner(w io.Writer) {
	if !progress.IsTTY(w) || noProgress {
		return
	}
	banner := tui.Banner{
		Title:    "gortex daemon restart",
		Subtitle: "Cycling daemon: stop then start.",
	}.Render()
	fmt.Fprintln(w)
	fmt.Fprintln(w, banner)
	fmt.Fprintln(w)
}

func runDaemonReload(cmd *cobra.Command, _ []string) error {
	c, err := daemonControlClient()
	if err != nil {
		return err
	}
	defer c.Close()
	resp, err := c.Control(daemon.ControlReload, nil)
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("reload rejected: %s %s", resp.ErrorCode, resp.ErrorMsg)
	}
	result, err := decodeReloadResult(resp.Result)
	if err != nil {
		return err
	}
	writeReloadSummary(cmd.ErrOrStderr(), result)
	if daemonReloadWait <= 0 {
		return nil
	}
	if daemonReloadScope == "" && len(result.Errors) > 0 {
		return fmt.Errorf("reload applied, but repository errors occurred: %s", strings.Join(result.Errors, "; "))
	}
	if matched := matchingStructuredReloadErrors(result.ErrorDetails, daemonReloadScope, nil); len(matched) > 0 {
		return fmt.Errorf("reload applied, but repository errors occurred for %s: %s", daemonReloadScope, strings.Join(matched, "; "))
	}
	return waitForReloadReady(cmd.ErrOrStderr(), daemonReloadWait, daemonReloadScope, result)
}

type daemonReloadError struct {
	Repo    string `json:"repo,omitempty"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

type daemonReloadResult struct {
	Added        int                 `json:"added"`
	Removed      int                 `json:"removed"`
	Pending      int                 `json:"pending"`
	Refreshed    int                 `json:"refreshed"`
	Errors       []string            `json:"errors"`
	ErrorDetails []daemonReloadError `json:"error_details,omitempty"`
}

func decodeReloadResult(raw json.RawMessage) (daemonReloadResult, error) {
	var result daemonReloadResult
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &result); err != nil {
			return result, fmt.Errorf("decode reload result: %w", err)
		}
	}
	return result, nil
}

func writeReloadResult(out io.Writer, raw json.RawMessage) error {
	result, err := decodeReloadResult(raw)
	if err != nil {
		return err
	}
	writeReloadSummary(out, result)
	return nil
}

func writeReloadSummary(out io.Writer, result daemonReloadResult) {
	if result.Pending == 0 && len(result.Errors) == 0 {
		fmt.Fprintln(out, "[gortex daemon] reloaded")
		return
	}
	fmt.Fprintf(out, "[gortex daemon] reload applied but needs attention (pending: %d, repository errors: %d). Check `gortex status`.\n", result.Pending, len(result.Errors))
	for _, message := range result.Errors {
		fmt.Fprintln(out, "[gortex daemon]", message)
	}
}

func runDaemonStatus(cmd *cobra.Command, _ []string) error {
	format, err := daemonStatusFormatChoice(daemonStatusFormat)
	if err != nil {
		return err
	}
	if daemonStatusWatch {
		if format != "text" {
			// The watch mode is an alt-screen TUI; there is no honest way to
			// also be a machine-readable stream. Refuse rather than silently
			// ignoring one of the two flags.
			return fmt.Errorf("--format %s cannot be combined with --watch", format)
		}
		return runDaemonStatusWatch(cmd)
	}
	st, err := fetchDaemonStatusWithOptions(daemon.StatusParams{Exact: daemonStatusExact})
	if err != nil {
		return err
	}
	return renderDaemonStatusTo(cmd.OutOrStdout(), st, format)
}

// renderDaemonStatusTo is the whole of the one-shot status output minus the
// socket dial, so the section order — and the fact that the views block is in
// it at all — is checkable without a live daemon.
//
// json REPLACES the tables rather than being appended to them: a payload with
// a table header in front of it is not JSON.
func renderDaemonStatusTo(w io.Writer, st daemon.StatusResponse, format string) error {
	if format == "json" {
		return renderDaemonStatusJSON(w, st)
	}
	renderDaemonHeader(w, st)
	renderDaemonHealth(w, st)
	renderDaemonWorkspaces(w, st)
	renderDaemonRepos(w, st)
	renderDaemonViews(w, st)
	renderDaemonStorage(w, st)
	renderDaemonBuildLane(w, st)
	renderDaemonSessions(w, st)
	renderDaemonServers(w, st)
	return nil
}

// daemonStatusFormatChoice normalises and validates --format. An unknown value
// is refused by name with the accepted set, rather than falling back to text:
// a script that asked for json and silently got tables would parse garbage.
func daemonStatusFormatChoice(raw string) (string, error) {
	choice := strings.ToLower(strings.TrimSpace(raw))
	if choice == "" {
		return "text", nil
	}
	for _, allowed := range daemonStatusFormats {
		if choice == allowed {
			return choice, nil
		}
	}
	return "", fmt.Errorf("unknown --format %q (want one of: %s)",
		raw, strings.Join(daemonStatusFormats, ", "))
}

// renderDaemonStatusJSON writes the status payload verbatim.
//
// It marshals the decoded StatusResponse rather than echoing the raw control
// frame so the output is this binary's declared schema — a field an older
// daemon did not send is absent, not silently passed through — and it is
// indented because the one thing a person does with it is read one field out
// of it.
func renderDaemonStatusJSON(w io.Writer, st daemon.StatusResponse) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(st)
}

// fetchDaemonStatusForCLI dials the control socket once and returns a parsed
// StatusResponse. Shared by the one-shot and watch paths.
func fetchDaemonStatusForCLI() (daemon.StatusResponse, error) {
	return fetchDaemonStatusWithOptions(daemon.StatusParams{})
}

// fetchDaemonStatusWithOptions is fetchDaemonStatusForCLI with the control
// payload spelled out. An exact recount can outrun the default control budget
// by a wide margin on a large store, so that request waits without a bound —
// the user asked for the scan and is watching it happen.
func fetchDaemonStatusWithOptions(params daemon.StatusParams) (daemon.StatusResponse, error) {
	timeout := daemon.ControlTimeoutFor(daemon.ControlStatus)
	if params.Exact {
		timeout = 0
	}
	return fetchDaemonStatusCall(params, timeout)
}

func fetchDaemonStatusWithTimeout(timeout time.Duration) (daemon.StatusResponse, error) {
	return fetchDaemonStatusCall(daemon.StatusParams{}, timeout)
}

func fetchDaemonStatusCall(params daemon.StatusParams, timeout time.Duration) (daemon.StatusResponse, error) {
	var st daemon.StatusResponse
	var (
		c   *daemon.Client
		err error
	)
	if timeout > 0 {
		deadline := time.Now().Add(timeout)
		c, err = daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"}, deadline)
		if err != nil {
			return st, fmt.Errorf("daemon not reachable (%v) — is it running? Try `gortex daemon start`", err)
		}
		timeout = time.Until(deadline)
		if timeout <= 0 {
			c.Close()
			return st, fmt.Errorf("status deadline exceeded during connect")
		}
	} else {
		c, err = daemonControlClient()
		if err != nil {
			return st, err
		}
	}
	defer c.Close()
	resp, err := c.ControlWithTimeout(daemon.ControlStatus, params, timeout)
	if err != nil {
		return st, err
	}
	if !resp.OK {
		return st, fmt.Errorf("status rejected: %s %s", resp.ErrorCode, resp.ErrorMsg)
	}
	if err := json.Unmarshal(resp.Result, &st); err != nil {
		return st, fmt.Errorf("parse status: %w", err)
	}
	return st, nil
}

// renderDaemonHeader writes the fixed-schema key/value facts about the
// daemon process as a borderless two-column table.
func renderDaemonHeader(w io.Writer, st daemon.StatusResponse) {
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.SetStyle(table.StyleLight)
	t.Style().Options.DrawBorder = false
	t.Style().Options.SeparateColumns = false
	t.Style().Options.SeparateHeader = false
	t.Style().Options.SeparateRows = false
	t.SetColumnConfigs([]table.ColumnConfig{
		{Number: 1, Align: text.AlignLeft, WidthMax: 12},
		{Number: 2, Align: text.AlignLeft},
	})
	t.AppendRow(table.Row{"daemon", st.Version})
	t.AppendRow(table.Row{"pid", st.PID})
	// Upgrade-skew facts belong next to the daemon version they qualify.
	// The cli row appears only when this binary's build differs from the
	// daemon's — the same compare runProxy warns on at connect time — so
	// a matching pair keeps the table exactly as terse as before. The
	// binary row surfaces the daemon's own on-disk drift probe and only
	// when it actually ran: an unchecked binary is unknown, not fresh,
	// and must not be reported as either.
	local := canonicalVersion()
	if warn := daemonSkewWarning(st.Version, local); warn != "" {
		t.AppendRow(table.Row{"cli", local + " (differs from daemon)"})
	}
	if st.BinaryChecked && st.BinaryStale {
		t.AppendRow(table.Row{"binary", "stale — on-disk image newer than running image; run 'gortex daemon restart'"})
	}
	// An armed crash-recovery test seam stops the daemon's work at that
	// phase; outside a test that is an accident worth a loud row.
	if st.KillAtArmed != "" {
		t.AppendRow(table.Row{"kill_at", fmt.Sprintf(
			"armed at phase %q — test seam for crash-recovery tests; unset %s and run 'gortex daemon restart'",
			st.KillAtArmed, killpoint.EnvVar)})
	}
	t.AppendRow(table.Row{"socket", st.SocketPath})
	if st.HTTPAddr != "" {
		listen := st.HTTPAddr
		if st.HTTPTokenError != "" {
			listen += " (/mcp and /v1 refuse every request: " + st.HTTPTokenError + ")"
		} else if st.HTTPTokenFile != "" {
			listen += " (token in " + st.HTTPTokenFile + ")"
		}
		t.AppendRow(table.Row{"http", listen})
	}
	t.AppendRow(table.Row{"uptime", formatDuration(time.Duration(st.UptimeSeconds) * time.Second)})
	switch {
	case st.Ready && st.IndexHealthError != "":
		t.AppendRow(table.Row{"state", "degraded — index health unavailable; queryable"})
	case st.Ready && st.IndexDegraded:
		t.AppendRow(table.Row{"state", fmt.Sprintf("degraded — %d failed files (%d unreadable); queryable", st.FailedFiles, st.UnreadableFiles)})
	case st.Ready && st.EnrichmentComplete:
		state := fmt.Sprintf("ready (warmup %s)", formatDuration(time.Duration(st.EnrichSeconds)*time.Second))
		if st.EnrichmentPartial != "" {
			state += "; " + st.EnrichmentPartial
		}
		t.AppendRow(table.Row{"state", state})
	case st.Ready && st.WarmupIncomplete:
		t.AppendRow(table.Row{
			"state",
			fmt.Sprintf("ready — queryable (warmup %s); warmup incomplete: %s (see the daemon log)",
				formatDuration(time.Duration(st.WarmupSeconds)*time.Second), warmupIncompleteText(st.WarmupIncompleteReason)),
		})
	case st.Ready:
		t.AppendRow(table.Row{
			"state",
			fmt.Sprintf("ready — queryable (warmup %s);%s",
				formatDuration(time.Duration(st.WarmupSeconds)*time.Second),
				formatEnrichmentProgress(st.Enrichment)),
		})
	default:
		t.AppendRow(table.Row{"state", "warming up (socket reachable, resolving references)"})
	}
	for _, line := range workOutstandingLines(st.WorkOutstanding) {
		t.AppendRow(table.Row{"recovery", line})
	}
	if !st.Ready && st.IndexHealthError != "" {
		t.AppendRow(table.Row{"index", "degraded — index health unavailable"})
	} else if !st.Ready && st.IndexDegraded {
		t.AppendRow(table.Row{"index", fmt.Sprintf("degraded — %d failed files (%d unreadable)", st.FailedFiles, st.UnreadableFiles)})
	}
	if st.WatcherFallbackRepos > 0 {
		noun := "repo"
		if st.WatcherFallbackRepos > 1 {
			noun = "repos"
		}
		t.AppendRow(table.Row{"watcher", fmt.Sprintf("degraded — %d %s on adaptive poller fallback (retrying live watcher)", st.WatcherFallbackRepos, noun)})
	}
	t.AppendRow(table.Row{"sessions", st.Sessions})
	if st.MemoryBytes > 0 {
		t.AppendRow(table.Row{"memory", formatBytes(st.MemoryBytes)})
	}
	if sb := st.SearchBackend; sb.Name != "" {
		// formatSearchDocs renders the trailing-space "docs=N  " fragment,
		// or nothing when the backend cannot report a real count. Backends
		// whose only figure is a since-construction Add/Remove delta must
		// print nothing rather than pass the delta off as a corpus size.
		formatSearchDocs := func(sb daemon.SearchBackendStats) string {
			if !sb.DocCountKnown {
				return ""
			}
			return fmt.Sprintf("docs=%d  ", sb.DocCount)
		}
		// A live vector channel is a first-class fact about the backend:
		// text-only and hybrid ranking were indistinguishable here before
		// #790, which made hybrid outages untriageable from status.
		formatSearchHybrid := func(sb daemon.SearchBackendStats) string {
			if !sb.Hybrid {
				return ""
			}
			return fmt.Sprintf("  hybrid vectors=%d", sb.VectorCount)
		}
		switch {
		case sb.DiskResident:
			// No heap footprint to report — the index lives inside the
			// graph store's own file, not a separate in-memory
			// structure. Printing "heap=0 B" here would read as "this
			// backend costs nothing", which is false.
			t.AppendRow(table.Row{"search", fmt.Sprintf(
				"%s  %sdisk-resident (indexed in the graph store)%s",
				sb.Name, formatSearchDocs(sb), formatSearchHybrid(sb))})
		default:
			t.AppendRow(table.Row{"search", fmt.Sprintf(
				"%s  %sheap=%s%s", sb.Name, formatSearchDocs(sb), formatBytes(sb.Bytes), formatSearchHybrid(sb))})
		}
	}
	if tc := st.TrigramCache; tc != nil {
		// The literal-search index is per repo, lazily built and can be the
		// largest single structure in the daemon, so it gets its own line
		// rather than hiding behind a "disk-resident" search backend.
		switch {
		case tc.BuildsOff:
			t.AppendRow(table.Row{"trigram", "off (GORTEX_TRIGRAM_MAX_LIVE=0) — text search streams"})
		default:
			budget := "unbounded"
			if tc.MaxBytes > 0 {
				budget = formatBytes(uint64(tc.MaxBytes))
			}
			row := fmt.Sprintf("live=%d/%d  heap=%s/%s  idle_ttl=%s",
				tc.Live, tc.MaxLive,
				formatBytes(uint64(tc.Bytes)), budget,
				(time.Duration(tc.IdleTTLMs) * time.Millisecond).String())
			if tc.Evictions > 0 {
				row += fmt.Sprintf("  evictions=%d", tc.Evictions)
			}
			t.AppendRow(table.Row{"trigram", row})
		}
	}
	// Alive language servers are subprocesses the daemon is holding
	// open — the one class of daemon-owned resource that survives
	// outside the Go heap, and the one whose leak is invisible in every
	// other row here. The section is omitted entirely when no router is
	// wired or nothing is alive, so the common case stays as terse as
	// it was.
	if summary, providers := formatLSPRouterRows(st.LSPRouter, time.Now()); summary != "" {
		t.AppendRow(table.Row{"lsp", summary})
		for _, line := range providers {
			t.AppendRow(table.Row{"", line})
		}
	}
	rt := st.Runtime
	if rt.Sys > 0 {
		t.AppendRow(table.Row{"runtime", fmt.Sprintf(
			"alloc=%s  sys=%s  heap_inuse=%s  heap_idle=%s  heap_released=%s  stacks=%s  gc=%d  goroutines=%d",
			formatBytes(rt.Alloc),
			formatBytes(rt.Sys),
			formatBytes(rt.HeapInuse),
			formatBytes(rt.HeapIdle),
			formatBytes(rt.HeapReleased),
			formatBytes(rt.StackInuse),
			rt.NumGC,
			rt.NumGoroutine,
		)})
	}
	if st.PProfAddr != "" {
		t.AppendRow(table.Row{"pprof", fmt.Sprintf(
			"http://%s/debug/pprof/  (example: go tool pprof -http=: http://%s/debug/pprof/heap)",
			st.PProfAddr, st.PProfAddr)})
	}
	t.Render()
}

// formatLSPRouterRows renders the daemon's LSP-router state into the
// `lsp` summary cell plus one indented line per alive language-server
// subprocess. Returns an empty summary when there is nothing to show
// — no router wired (nil status) or no provider alive — so the header
// table keeps its previous shape on daemons that never spawn one.
//
// The per-provider line reports last_used as an age rather than a
// timestamp because the question it answers is "is the 10-minute idle
// reaper about to take this one?", and in_use because a pin count
// that never falls back to zero is precisely what keeps a provider
// out of the reaper's and the LRU evictor's reach.
//
// now is passed in rather than read here so the rendering is
// deterministic under test.
func formatLSPRouterRows(r *daemon.LSPRouterStatus, now time.Time) (string, []string) {
	if r == nil || len(r.ActiveProviders) == 0 {
		return "", nil
	}
	summary := fmt.Sprintf("alive=%d", len(r.ActiveProviders))
	if r.MaxAlive > 0 {
		summary = fmt.Sprintf("alive=%d/%d", len(r.ActiveProviders), r.MaxAlive)
	}
	if r.Evictions > 0 {
		summary += fmt.Sprintf("  evictions=%d", r.Evictions)
	}

	lines := make([]string, 0, len(r.ActiveProviders))
	for _, p := range r.ActiveProviders {
		lines = append(lines, fmt.Sprintf("  %s@%s  last_used=%s  in_use=%d",
			p.Spec, p.Workspace, formatLSPLastUsed(p.LastUsed, now), p.InUse))
	}
	return summary, lines
}

// formatLSPLastUsed turns the RFC3339 timestamp the daemon sends into
// a "3m12s ago" age. An unparseable value is passed through verbatim
// rather than dropped — a malformed timestamp from an older daemon
// build should still be visible, not silently rendered as "now".
func formatLSPLastUsed(raw string, now time.Time) string {
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return raw
	}
	age := now.Sub(ts)
	if age < 0 {
		// Clock skew between the status read and the daemon's own
		// clock; "0s ago" beats a negative duration.
		age = 0
	}
	return formatDuration(age.Truncate(time.Second)) + " ago"
}

// formatEnrichmentProgress renders the semantic-enrichment progress
// suffix appended to the "state" row while Ready but not yet
// EnrichmentComplete. Falls back to the old mute message when no
// progress summary is available (no semantic manager wired, or an
// older daemon build reporting a nil Enrichment) — the row still says
// something instead of going blank.
func formatEnrichmentProgress(e *daemon.EnrichmentProgress) string {
	if e == nil {
		return " enrichment in progress"
	}
	if e.Current == nil {
		return fmt.Sprintf(" enriching %d/%d repos", e.ReposDone, e.ReposTotal)
	}
	elapsed := formatDuration(time.Duration(e.Current.ElapsedSeconds * float64(time.Second)))
	if e.Current.DeadlineSeconds > 0 {
		deadline := formatDuration(time.Duration(e.Current.DeadlineSeconds * float64(time.Second)))
		return fmt.Sprintf(" enriching %d/%d (%s, %s/%s)",
			e.ReposDone, e.ReposTotal, e.Current.Repo, elapsed, deadline)
	}
	return fmt.Sprintf(" enriching %d/%d (%s, %s)",
		e.ReposDone, e.ReposTotal, e.Current.Repo, elapsed)
}

// renderDaemonRepos writes the per-repo breakdown as a single table.
// Rows sort by attributed memory descending so the largest consumers
// appear first. An "other" row at the bottom covers the delta between
// process-total memory and the sum of attributed per-repo memory —
// embedder model weights, runtime heap headroom, semantic caches, etc.
func renderDaemonRepos(w io.Writer, st daemon.StatusResponse) {
	// The daemon builds the repo table on every pass without its controller
	// mutex, so the table is current even while a track or reload runs.
	if len(st.TrackedRepos) == 0 {
		fmt.Fprintln(w, "\ntracked repos: (none)")
		return
	}

	rows := make([]daemon.TrackedRepoStatus, len(st.TrackedRepos))
	copy(rows, st.TrackedRepos)
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].Memory.TotalBytes > rows[j].Memory.TotalBytes
	})

	fmt.Fprintln(w, "\ntracked repos:")
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.SetStyle(table.StyleLight)
	t.Style().Format.Header = text.FormatDefault
	t.Style().Format.Footer = text.FormatDefault

	// The workspace column only adds signal when at least one repo
	// declares an explicit workspace (i.e. one that doesn't equal the
	// repo prefix). Pure-default setups already see the prefix in
	// column 1; printing the same string twice is just noise.
	showWS := false
	for _, r := range rows {
		if r.Workspace != "" && r.Workspace != r.Prefix {
			showWS = true
			break
		}
	}

	// The state column appears only once a repo is in trouble or loading — its
	// directory is gone, the daemon holds no index for it, or it indexed
	// nothing at all. On a healthy workspace every row would read "ok",
	// so it stays hidden.
	showState := false
	for _, r := range rows {
		if r.Missing || r.Loading || r.Unloaded || r.FailedFiles > 0 || r.IndexHealthError != "" || repoIndexIsEmpty(r) || r.WatcherFallback || r.WatchMode == string(indexer.WatchModeFailed) {
			showState = true
			break
		}
	}

	header := table.Row{"repo"}
	colConfigs := []table.ColumnConfig{{Number: 1, Align: text.AlignLeft}}
	if showWS {
		header = append(header, "workspace")
		colConfigs = append(colConfigs, table.ColumnConfig{Number: len(colConfigs) + 1, Align: text.AlignLeft})
	}
	if showState {
		header = append(header, "state")
		colConfigs = append(colConfigs, table.ColumnConfig{Number: len(colConfigs) + 1, Align: text.AlignLeft})
	}
	header = append(header, "total", "files", "nodes", "edges",
		"nodes_b", "edges_b", "search_b", "vectors_b")
	for i := 0; i < 8; i++ {
		colConfigs = append(colConfigs, table.ColumnConfig{Number: len(colConfigs) + 1, Align: text.AlignRight})
	}
	header = append(header, "path")
	colConfigs = append(colConfigs, table.ColumnConfig{Number: len(colConfigs) + 1, Align: text.AlignLeft})
	t.AppendHeader(header)
	t.SetColumnConfigs(colConfigs)

	var attributed uint64
	for _, r := range rows {
		attributed += r.Memory.TotalBytes
		row := table.Row{r.Prefix}
		if showWS {
			ws := r.Workspace
			if r.WorkspaceProject != "" && r.WorkspaceProject != ws {
				ws = ws + "/" + r.WorkspaceProject
			}
			row = append(row, ws)
		}
		if showState {
			row = append(row, repoStateLabel(r))
		}
		row = append(row,
			formatBytes(r.Memory.TotalBytes),
			r.Files,
			r.Nodes,
			r.Edges,
			formatBytes(r.Memory.NodesBytes),
			formatBytes(r.Memory.EdgesBytes),
			formatBytes(r.Memory.SearchBytes),
			formatBytes(r.Memory.VectorsBytes),
		)
		row = append(row, r.Path)
		t.AppendRow(row)
	}

	if st.MemoryBytes > attributed {
		other := st.MemoryBytes - attributed
		footer := table.Row{"other"}
		if showWS {
			footer = append(footer, "")
		}
		if showState {
			footer = append(footer, "")
		}
		footer = append(footer, formatBytes(other), "", "", "", "", "", "", "")
		footer = append(footer, "embedder + runtime + caches (not attributed)")
		t.AppendFooter(footer)
	}

	t.Render()
	renderMissingRepoWarning(w, rows)
	renderEmptyIndexWarning(w, rows)
	renderIndexFailureWarning(w, rows)
	renderRepoLoadFailureWarning(w, rows)
	renderWatcherFallbackWarning(w, rows)
}

// repoStateLabel names a tracked repo's inventory state for the status
// table. MISSING is deliberately shouted: it is the only state a user
// has to act on, and the eight-day-old ghost of #312 went unnoticed
// precisely because nothing in any view said it out loud.
func repoStateLabel(r daemon.TrackedRepoStatus) string {
	switch {
	case r.Removing:
		return "removing"
	case r.Missing:
		return "MISSING"
	case r.Rebuilding:
		return fmt.Sprintf("rebuilding %d%%", r.RebuildPercent)
	case r.State == daemon.RepoStateFailed:
		return "FAILED"
	case r.Loading:
		return "loading"
	case r.Unloaded:
		return "not indexed"
	case r.FailedFiles > 0 || r.IndexHealthError != "":
		return "DEGRADED"
	case repoIndexIsEmpty(r):
		return "EMPTY"
	case r.WatcherFallback:
		return "POLLER"
	case r.WatchMode == string(indexer.WatchModeFailed):
		return "UNWATCHED"
	default:
		return "ok"
	}
}

// repoIndexIsEmpty reports whether a repo finished indexing and came back
// with no files at all. That state used to render as an ordinary
// zero-count row, which is how a repo of 1,519 Python files could report
// as healthy while holding nothing (#624) — and why every query against
// it answered "no callers" with full confidence. A repo still waiting for
// its first index (LastIndex unset) is not yet empty, only pending.
func repoIndexIsEmpty(r daemon.TrackedRepoStatus) bool {
	return !r.Missing && !r.Loading && !r.Unloaded && r.Files == 0 && r.LastIndex > 0
}

// renderEmptyIndexWarning prints the remediation block for every tracked
// repo that indexed zero files. The daemon log names the exact ignore
// pattern responsible; this points the operator at it.
func renderEmptyIndexWarning(w io.Writer, rows []daemon.TrackedRepoStatus) {
	var empty []daemon.TrackedRepoStatus
	for _, r := range rows {
		if repoIndexIsEmpty(r) {
			empty = append(empty, r)
		}
	}
	if len(empty) == 0 {
		return
	}
	subject := "repo indexed no files"
	if len(empty) > 1 {
		subject = "repos indexed no files"
	}
	fmt.Fprintf(w, "\n!! %d tracked %s — queries against them return empty answers, not missing ones:\n",
		len(empty), subject)
	for _, r := range empty {
		fmt.Fprintf(w, "     %-24s %s\n", r.Prefix, r.Path)
	}
	fmt.Fprintln(w, "   Either the path holds no source Gortex can parse, or an ignore rule excluded all of it.")
	fmt.Fprintln(w, "   The daemon log names the pattern:")
	fmt.Fprintln(w, "     gortex daemon logs | grep 'no source files were indexed'")
}

// renderMissingRepoWarning prints the remediation block below the repos
// table for every tracked repo whose directory is gone. Nothing else in
// the daemon ever says so: the repo simply stops indexing, and each view
// shows a different symptom (an empty git HEAD, a zero-count row, or no
// row at all). Naming the exact `gortex untrack` command turns a
// confusing inventory into a one-line fix.
func renderMissingRepoWarning(w io.Writer, rows []daemon.TrackedRepoStatus) {
	var gone []daemon.TrackedRepoStatus
	for _, r := range rows {
		if r.Missing {
			gone = append(gone, r)
		}
	}
	if len(gone) == 0 {
		return
	}
	subject := "repo no longer exists"
	if len(gone) > 1 {
		subject = "repos no longer exist"
	}
	fmt.Fprintf(w, "\n!! %d tracked %s on disk — the path was deleted, renamed, or unmounted:\n",
		len(gone), subject)
	for _, r := range gone {
		fmt.Fprintf(w, "     %-24s %s\n", r.Prefix, r.Path)
	}
	fmt.Fprintln(w, "   They can never be re-indexed. Drop each from the inventory with:")
	for _, r := range gone {
		fmt.Fprintf(w, "     gortex untrack %s\n", r.Path)
	}
}

// renderDaemonWorkspaces prints the per-workspace rollup above the
// repos table. When every workspace is a default singleton (each
// repo in its own auto-named workspace), it emits a one-line hint
// pointing at `gortex workspace set` instead of a wall-of-text
// table that just duplicates the per-repo view.
func renderDaemonWorkspaces(w io.Writer, st daemon.StatusResponse) {
	if len(st.Workspaces) == 0 {
		return
	}
	multiRepo := false
	for _, ws := range st.Workspaces {
		if len(ws.Repos) > 1 {
			multiRepo = true
			break
		}
	}

	if !multiRepo {
		// Compact form: tell the user the workspace boundary is in
		// default mode and how to opt repos into a shared workspace.
		// Avoids
		// printing a 33-row table where every row says "1 repo".
		fmt.Fprintf(w,
			"\nworkspaces: %d (one per repo, default — every repo is its own workspace)\n",
			len(st.Workspaces))
		fmt.Fprintln(w,
			"  Group repos into a shared workspace with `gortex workspace set <repo> <slug> --global`")
		fmt.Fprintln(w,
			"  or `gortex workspace set-all <slug> --root <path> --global`. See `gortex workspace --help`.")
		return
	}

	fmt.Fprintln(w, "\nworkspaces:")
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.SetStyle(table.StyleLight)
	t.Style().Format.Header = text.FormatDefault
	t.AppendHeader(table.Row{"workspace", "repos", "projects", "files", "nodes", "edges"})
	t.SetColumnConfigs([]table.ColumnConfig{
		{Number: 1, Align: text.AlignLeft},
		{Number: 2, Align: text.AlignRight},
		{Number: 3, Align: text.AlignLeft},
		{Number: 4, Align: text.AlignRight},
		{Number: 5, Align: text.AlignRight},
		{Number: 6, Align: text.AlignRight},
	})
	for _, ws := range st.Workspaces {
		projects := strings.Join(ws.Projects, ", ")
		if len(projects) > 50 {
			projects = projects[:47] + "..."
		}
		t.AppendRow(table.Row{ws.Slug, len(ws.Repos), projects, ws.Files, ws.Nodes, ws.Edges})
	}
	t.Render()
}

// renderDaemonViews writes the checkout-view lifecycle census: the levels, the
// metric series behind them, and the two reason lists that explain a level no
// count can.
//
// Before this the whole block was shipped over the socket and rendered by
// nobody — `daemon status` had no reader for StatusResponse.Views at all, so
// the counters that say whether committed advancement is reusing payload or
// rebuilding it existed only inside the daemon's heap.
//
// It is omitted entirely when the daemon holds no view lifecycle (no families,
// no coordinators, no series, nothing stuck), so a single-repo daemon's status
// keeps exactly the shape it had.
func renderDaemonViews(w io.Writer, st daemon.StatusResponse) {
	v := st.Views
	if v == nil {
		return
	}
	if v.Families == 0 && v.Coordinators == 0 && v.Leases == 0 &&
		len(v.Counters) == 0 && len(v.CoordinatorStartFailures) == 0 && len(v.StorageFailures) == 0 &&
		v.RetirementBacklog == nil {
		return
	}
	fmt.Fprintln(w, "\nviews:")
	fmt.Fprintf(w, "  families=%d  coordinators=%d  leases=%d\n",
		v.Families, v.Coordinators, v.Leases)
	for _, section := range []struct {
		label  string
		counts map[string]int
	}{
		{"checkouts", v.Checkouts},
		{"generations", v.Generations},
		{"ref views", v.RefViews},
	} {
		if line := formatViewCounts(section.counts); line != "" {
			fmt.Fprintf(w, "  %s: %s\n", section.label, line)
		}
	}
	if rb := v.RetirementBacklog; rb != nil {
		renderDaemonRetirementBacklog(w, rb)
	}
	if len(v.Counters) > 0 {
		fmt.Fprintln(w, "  counters:")
		for _, key := range sortedCounterKeys(v.Counters) {
			fmt.Fprintf(w, "    %-58s %d\n", key, v.Counters[key])
		}
	}
	if len(v.CoordinatorStartFailures) > 0 {
		fmt.Fprintln(w, "  checkouts with no build loop:")
		for _, f := range v.CoordinatorStartFailures {
			root := f.RootPath
			if root == "" {
				root = "(unknown path)"
			}
			fmt.Fprintf(w, "    %s  %s: %s\n", f.CheckoutID, root, f.Reason)
		}
	}
	if len(v.StorageFailures) > 0 {
		fmt.Fprintln(w, "  generations whose storage maintenance failed:")
		for _, f := range v.StorageFailures {
			fmt.Fprintf(w, "    generation %d: %s\n", f.GenerationID, f.Reason)
		}
	}
}

func renderDaemonRetirementBacklog(w io.Writer, rb *daemon.RetirementBacklog) {
	if rb.RetirementBacklogAccounting == nil || rb.Accounting == "" {
		fmt.Fprintf(w, "  retirement backlog: generations=%d  parked=%d  retiring=%d  source=%s  indexed_est=unavailable\n",
			rb.Generations, rb.Parked, rb.Retiring, formatBytes(nonNegative(rb.BytesEstimate)))
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  retirement backlog: generations=%d", rb.Generations)
	if rb.SplitAccounting == "unknown" || rb.Eligible == nil {
		fmt.Fprintf(&b, "  split=unknown (pre-sweep)  retiring=%d  source=%s",
			rb.Retiring, formatBytes(nonNegative(rb.SourceBytes)))
	} else {
		fmt.Fprintf(&b, "  eligible=%d  parked=%d  retiring=%d  source=%s",
			*rb.Eligible, rb.Parked, rb.Retiring, formatBytes(nonNegative(rb.SourceBytes)))
	}
	switch rb.Accounting {
	case "unknown":
		if rb.AccountingError != "" {
			fmt.Fprintf(&b, "  indexed_est=unknown (%s)  unknown=%d", rb.AccountingError, rb.UnknownGenerations)
		} else {
			fmt.Fprintf(&b, "  indexed_est=unknown  unknown=%d", rb.UnknownGenerations)
		}
	case "partial":
		fmt.Fprintf(&b, "  indexed_est=%s (partial, unknown=%d)  nodes=%d  edges=%d",
			formatBytes(nonNegative(derefInt64(rb.IndexedBytesEstimate))), rb.UnknownGenerations, derefInt64(rb.Nodes), derefInt64(rb.Edges))
		if rb.GraphEmptyGenerations > 0 {
			fmt.Fprintf(&b, "  graph_empty=%d", rb.GraphEmptyGenerations)
		}
	default:
		fmt.Fprintf(&b, "  indexed_est=%s  nodes=%d  edges=%d",
			formatBytes(nonNegative(derefInt64(rb.IndexedBytesEstimate))), derefInt64(rb.Nodes), derefInt64(rb.Edges))
		if rb.GraphEmptyGenerations > 0 {
			fmt.Fprintf(&b, "  graph_empty=%d", rb.GraphEmptyGenerations)
		}
	}
	if rb.SplitAccounting != "unknown" && rb.Parked > 0 && rb.EligibleDebt != nil && rb.ParkedDebt != nil {
		fmt.Fprintf(&b, "  eligible_indexed_est=%s  parked_indexed_est=%s",
			formatDebtIndexedEstimate(*rb.EligibleDebt), formatDebtIndexedEstimate(*rb.ParkedDebt))
	}
	b.WriteByte('\n')
	_, _ = io.WriteString(w, b.String())
}

func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func formatDebtIndexedEstimate(summary daemon.RetirementDebtSummary) string {
	switch summary.Accounting {
	case "unknown":
		return "unknown"
	case "partial":
		return fmt.Sprintf("%s (partial, unknown=%d)",
			formatBytes(nonNegative(derefInt64(summary.IndexedBytesEstimate))), summary.UnknownGenerations)
	default:
		return formatBytes(nonNegative(derefInt64(summary.IndexedBytesEstimate)))
	}
}

// renderDaemonStorage writes the store's write-ahead-log block: sizes, the
// backlog a stop would have to drain, and the bounded reclaim's counters.
// Absent when the daemon sent none (not SQLite, or an older daemon).
func renderDaemonStorage(w io.Writer, st daemon.StatusResponse) {
	s := st.Storage
	if s == nil {
		return
	}
	fmt.Fprintln(w, "\nstorage:")
	pending := "unknown"
	if s.WALPendingFrames >= 0 {
		pending = fmt.Sprintf("%d", s.WALPendingFrames)
	}
	fmt.Fprintf(w, "  db=%s  wal=%s  wal pending frames=%s  close checkpoint estimate=%s\n",
		formatBytes(nonNegative(s.DBBytes)), formatBytes(nonNegative(s.WALBytes)), pending,
		(time.Duration(s.CloseCheckpointEstimateMS) * time.Millisecond).String())
	if sample := s.Freelist; sample != nil {
		fmt.Fprintf(w, "  db freelist: %s sampled at %s\n", formatBytes(nonNegative(sample.Bytes)), time.UnixMilli(sample.SampledAtUnixMS).UTC().Format(time.RFC3339))
	} else {
		fmt.Fprintln(w, "  db freelist: unknown")
	}
	if rc := s.RowCounters; rc != nil {
		if rc.Checked {
			fmt.Fprintf(w, "  row counters: ready=%t  checked generations=%d  drifted=%d  repaired=%t  check=%.0fms\n",
				rc.Ready, rc.Generations, rc.Drifted, rc.Repaired, rc.CheckMS)
		} else {
			fmt.Fprintf(w, "  row counters: ready=%t\n", rc.Ready)
		}
		if rc.FirstDrift != "" {
			fmt.Fprintf(w, "    first drift: %s\n", rc.FirstDrift)
		}
	}
	renderStoredCopies(w, s)
	if p := s.WALCheckpoint; p != nil {
		fmt.Fprintf(w, "  wal checkpoint: attempts=%d complete=%d incomplete=%d zero-progress=%d failures=%d last=%s\n", p.Attempts, p.Complete, p.Incomplete, p.ZeroProgress, p.Failed, orDash(p.LastOutcome))
		fmt.Fprintf(w, "    deferred build lane=%d longest=%.1fms lease refusals=%d in-flight refusals=%d reclaim stand-asides=%d yields=%d frames=%d unobserved=%d\n", p.DeferredBuildLane, p.LongestBuildLaneDeferralMS, p.RefusedLease, p.RefusedInflight, p.StoodAsideReclaim, p.YieldCancelled, p.FramesBackfilledTotal, p.FramesUnobserved)
	}
	r := s.WALReclaim
	if r == nil {
		return
	}
	fmt.Fprintf(w, "  wal reclaim: threshold=%s  attempts=%d  resets=%d  deferrals=%d  skips=%d  failures=%d\n",
		formatBytes(nonNegative(r.ThresholdBytes)), r.Attempts, r.Resets, r.Deferrals, r.Skips, r.Failures)
	fmt.Fprintf(w, "    urgent attempts=%d writer hold p95=%.1fms writer wait p95=%.1fms closed-admission drain=%.1fms final-reset=%.1fms\n", r.UrgentAttempts, r.WriterHold.P95MS, r.WriterWait.P95MS, r.PauseDrain.TotalMS, r.PauseTruncate.TotalMS)
	fmt.Fprintf(w, "    logical frames reclaimed=%d  physical WAL reduction=%s\n", r.FramesReclaimed, formatBytes(nonNegative(r.BytesReclaimed)))
	fmt.Fprintf(w, "    open-gate resets=%d  writer hold max=%.1fms  last=%.1fms\n",
		r.OpenGateResets, r.WriterHoldMaxMS, r.WriterHoldLastMS)
	fmt.Fprintf(w, "    gate pause n=%d  max=%.1fms  avg=%.1fms  last=%.1fms  reader waits n=%d  max=%.1fms  avg=%.1fms\n",
		r.PauseCount, r.PauseMaxMS, r.PauseAvgMS, r.PauseLastMS, r.ReaderWaits, r.ReaderWaitMaxMS, r.ReaderWaitAvgMS)
	fmt.Fprintf(w, "    edit-cycle yield: passive deferrals=%d  forced=%d  reclaim refusals=%d  cut short=%d  ceiling runs=%d  ceiling=%s\n",
		r.CycleDeferrals, r.CycleForced, r.CycleRefusals, r.CycleYields, r.CycleCeilingRuns, formatBytes(nonNegative(r.CeilingBytes)))
	fmt.Fprintf(w, "    retirement edit yield: waits=%d  timeouts=%d\n",
		r.RetirementEditYields, r.RetirementEditYieldTimeouts)
	fmt.Fprintf(w, "    retirement reclaim wait: waits=%d  timeouts=%d  bulk-window overrides=%d\n",
		r.RetirementWaits, r.RetirementWaitTimeouts, r.LeaseOverrides)
	if r.ShrinkInPlaceResets > 0 || r.ShrinkSlices > 0 {
		fmt.Fprintf(w, "    incremental shrink: in-place resets=%d  slices=%d  bytes=%s  slice hold max=%.1fms\n",
			r.ShrinkInPlaceResets, r.ShrinkSlices, formatBytes(nonNegative(r.ShrinkBytes)), r.ShrinkSliceHoldMaxMS)
	}
	if r.BackoffMS > 0 || r.LastOutcome != "" || r.LastReason != "" {
		fmt.Fprintf(w, "    backoff=%s  last=%s", (time.Duration(r.BackoffMS) * time.Millisecond).String(), orDash(r.LastOutcome))
		if r.LastReason != "" {
			fmt.Fprintf(w, " (%s)", r.LastReason)
		}
		fmt.Fprintln(w)
	}
}

// renderDaemonBuildLane writes the view-build lane: who holds it and for how
// long, and what is queued behind it. Absent when the daemon sent none.
func renderDaemonBuildLane(w io.Writer, st daemon.StatusResponse) {
	l := st.BuildLane
	if l == nil {
		return
	}
	fmt.Fprintln(w, "\nbuild lane:")
	switch h := l.Holder; {
	case !l.Open:
		fmt.Fprintln(w, "  closed (warmup)")
	case h == nil:
		fmt.Fprintln(w, "  idle")
	default:
		fmt.Fprintf(w, "  held by %s", h.Kind)
		if h.CheckoutID != "" {
			fmt.Fprintf(w, "  checkout=%s", h.CheckoutID)
		}
		if h.Generation != 0 {
			fmt.Fprintf(w, "  generation=%d", h.Generation)
		}
		if h.Priority != "" {
			fmt.Fprintf(w, "  priority=%s", h.Priority)
		}
		fmt.Fprintf(w, "  for %.0fms\n", h.HeldForMS)
	}
	fmt.Fprintf(w, "  queued interactive=%d  background=%d  (high water %d/%d)  admitted %d/%d  waits n=%d  max=%.1fms  avg=%.1fms\n",
		l.InteractiveQueued, l.BackgroundQueued, l.InteractiveHighWater, l.BackgroundHighWater,
		l.AdmittedInteractive, l.AdmittedBackground, l.WaitSamples, l.WaitMaxMS, l.WaitAvgMS)
	if counts := l.RefreshWAL; counts != nil {
		fmt.Fprintf(w, "  interactive WAL: refused=%d retry=%d\n", counts.Refused, counts.Retry)
	} else {
		fmt.Fprintln(w, "  interactive WAL: counts unavailable")
	}
	for _, a := range l.RecentAttempts {
		fmt.Fprintf(w, "  attempt %s granted=%s outcome=%s", buildRequestLabel(a.BuildLaneRequest), time.UnixMilli(a.GrantedAtUnixMS).UTC().Format(time.RFC3339Nano), a.Outcome)
		if a.Cause != "" {
			fmt.Fprintf(w, " cause=%s", a.Cause)
		}
		if a.RouteCommit != 0 {
			fmt.Fprintf(w, " route commit=%d", a.RouteCommit)
			if a.RouteDirty != 0 {
				fmt.Fprintf(w, " dirty=%d", a.RouteDirty)
			}
		}
		fmt.Fprintln(w)
		if r := a.YieldRequestedBy; r != nil {
			fmt.Fprintf(w, "    requested yield: %s at %s\n", buildRequestLabel(*r), time.UnixMilli(a.YieldRequestedAtUnixMS).UTC().Format(time.RFC3339Nano))
		}
		renderBuildPayload(w, "commit", a.Commit)
		renderBuildPayload(w, "dirty", a.Dirty)
	}
}

func buildRequestLabel(r indexer.BuildLaneRequest) string {
	label := fmt.Sprintf("#%d %s target=%s original=%s", r.AttemptID, r.Kind, r.TargetID, r.OriginalPriority)
	if r.PromotedBy != "" {
		label += fmt.Sprintf(" promoted_by=%s at %s", r.PromotedBy, time.UnixMilli(r.PromotedAtUnixMS).UTC().Format(time.RFC3339Nano))
	}
	return label
}

func renderBuildPayload(w io.Writer, slot string, p *indexer.BuildPayloadStatus) {
	if p == nil {
		return
	}
	fmt.Fprintf(w, "    %s input=%s base=%d", slot, p.InputID, p.BaseGeneration)
	if p.Tree != "" {
		fmt.Fprintf(w, " tree=%s", p.Tree)
	}
	if p.GenerationID > 0 {
		fmt.Fprintf(w, " generation=%d", p.GenerationID)
	}
	fmt.Fprintf(w, " phase=%s at %s committed=%s", p.Phase, time.UnixMilli(p.PhaseAtUnixMS).UTC().Format(time.RFC3339Nano), orDash(p.CommittedStage))
	if p.Failure != "" {
		fmt.Fprintf(w, " failure=%s", p.Failure)
	}
	if p.RestartOf != 0 {
		fmt.Fprintf(w, " restart_of=#%d", p.RestartOf)
	}
	fmt.Fprintln(w)
}

func nonNegative(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// formatViewCounts renders one state→count map as "ready=3  retiring=1", in a
// stable key order. An empty map renders as nothing so the caller can drop the
// whole line: a census section with no instances is absent, not "{}".
func formatViewCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return ""
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, counts[key]))
	}
	return strings.Join(parts, "  ")
}

// sortedCounterKeys orders the metric series by name. Map iteration order
// would make two consecutive `daemon status` runs on an unchanged daemon
// produce different output, which is the one property a diff-and-watch
// workflow needs this block not to have.
func sortedCounterKeys(counters map[string]int64) []string {
	keys := make([]string, 0, len(counters))
	for key := range counters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// renderDaemonSessions lists every connected MCP client. Skipped
// when no sessions are registered — single-process stdio embeds
// don't go through the daemon socket so they never show up here.
func renderDaemonSessions(w io.Writer, st daemon.StatusResponse) {
	if len(st.MCPSessions) == 0 {
		return
	}
	fmt.Fprintln(w, "\nMCP sessions:")
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.SetStyle(table.StyleLight)
	t.Style().Format.Header = text.FormatDefault
	t.AppendHeader(table.Row{"id", "client", "version", "connected", "cwd"})
	t.SetColumnConfigs([]table.ColumnConfig{
		{Number: 1, Align: text.AlignLeft},
		{Number: 2, Align: text.AlignLeft},
		{Number: 3, Align: text.AlignLeft},
		{Number: 4, Align: text.AlignRight},
		{Number: 5, Align: text.AlignLeft},
	})
	for _, s := range st.MCPSessions {
		client := s.ClientName
		if client == "" {
			client = "unknown"
		}
		t.AppendRow(table.Row{
			s.ID,
			client,
			s.ClientVersion,
			formatDuration(time.Duration(s.ConnectedSecs) * time.Second),
			s.Cwd,
		})
	}
	t.Render()
}

// renderDaemonServers shows the `~/.gortex/servers.toml` roster.
// Skipped when no file is present — the daemon is in single-server
// mode and there's nothing to list. The "local" column flags the
// entry the multi-server router treats as this daemon itself; auth
// is reported as "yes/no" (token values stay private to the
// daemon).
func renderDaemonServers(w io.Writer, st daemon.StatusResponse) {
	if len(st.ConfiguredServers) == 0 {
		return
	}
	fmt.Fprintln(w, "\nconfigured servers (~/.gortex/servers.toml):")
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.SetStyle(table.StyleLight)
	t.Style().Format.Header = text.FormatDefault
	t.AppendHeader(table.Row{"slug", "url", "local", "default", "auth", "workspaces"})
	t.SetColumnConfigs([]table.ColumnConfig{
		{Number: 1, Align: text.AlignLeft},
		{Number: 2, Align: text.AlignLeft},
		{Number: 3, Align: text.AlignCenter},
		{Number: 4, Align: text.AlignCenter},
		{Number: 5, Align: text.AlignCenter},
		{Number: 6, Align: text.AlignLeft},
	})
	yesno := func(b bool) string {
		if b {
			return "yes"
		}
		return ""
	}
	for _, s := range st.ConfiguredServers {
		t.AppendRow(table.Row{
			s.Slug,
			s.URL,
			yesno(s.Local),
			yesno(s.Default),
			yesno(s.HasAuth),
			strings.Join(s.Workspaces, ", "),
		})
	}
	t.Render()
}

func runDaemonLogs(cmd *cobra.Command, _ []string) error {
	stderrPath := daemon.StderrLogFilePath()
	if info, err := os.Stat(stderrPath); err == nil && info.Size() > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Crash output and raw stderr: %s\n", stderrPath)
	}
	path := daemon.LogFilePath()
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open log %s: %w", path, err)
	}
	defer f.Close()
	lines, err := tailLines(f, daemonTail)
	if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Fprintln(cmd.OutOrStdout(), l)
	}
	return nil
}

// daemonControlClient is the shared "dial + expect running" helper for
// the read-only control subcommands. Returns a clear error instead of
// a misleading ErrDaemonUnavailable.
func daemonControlClient() (*daemon.Client, error) {
	c, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"})
	if err != nil {
		return nil, fmt.Errorf("daemon not reachable (%v) — is it running? Try `gortex daemon start`", err)
	}
	return c, nil
}

// tailLines returns the last n lines of f. Used by `daemon logs`. Small
// implementation — log files are capped at a few MB so we can afford a
// full read and slice rather than seeking from the end.
//
// n <= 0 means "every line": a negative --tail made the trim slice past the
// end of the buffer (out[len(out)-n:]) and panic with a slice out of range.
func tailLines(f io.Reader, n int) ([]string, error) {
	buf, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	// Split on newline without pulling in bufio.Scanner buffer-size gotchas.
	var out []string
	start := 0
	for i, b := range buf {
		if b == '\n' {
			out = append(out, string(buf[start:i]))
			start = i + 1
		}
	}
	if start < len(buf) {
		out = append(out, string(buf[start:]))
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
}

func formatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// stubController is a placeholder Controller so `gortex daemon start`
// works end-to-end before the real MultiIndexer integration lands. It

// refreshAgentFilesOnStart brings generated agent files up to date after a
// binary swap. Like the profile refresh, a failure is logged and the daemon
// serves anyway.
func refreshAgentFilesOnStart(logger *zap.Logger) {
	refreshAgentFilesIfVersionChanged(agentRefreshReport{
		entry: func(e agents.RefreshEntry) {
			switch e.Status {
			case agents.RefreshRewritten:
				logger.Info("daemon: refreshed generated agent file", zap.String("path", e.Path),
					zap.String("from_version", displayVersion(e.FromVersion)), zap.String("to_version", e.ToVersion))
			case agents.RefreshModified, agents.RefreshUnrecognized:
				fields := []zap.Field{zap.String("path", e.Path), zap.String("status", string(e.Status)),
					zap.String("refresh", agentRefreshRefreshCommand(e.Agent))}
				if e.Note != "" {
					fields = append(fields, zap.String("note", e.Note))
				}
				logger.Warn("daemon: kept a generated agent file that differs from what Gortex wrote", fields...)
			case agents.RefreshStale:
				if e.Note != "" { // a merged config, reported and never rewritten
					logger.Warn("daemon: agent config is outdated and was not rewritten",
						zap.String("path", e.Path), zap.String("from_version", displayVersion(e.FromVersion)),
						zap.String("to_version", e.ToVersion), zap.String("refresh", agentRefreshRefreshCommand(e.Agent)),
						zap.String("note", e.Note))
					return
				}
				logger.Info("daemon: generated agent file is outdated; agents.auto_refresh is off",
					zap.String("path", e.Path), zap.String("refresh", agentRefreshRefreshCommand(e.Agent)))
			}
		},
		fail: func(err error) {
			logger.Warn("daemon: could not refresh generated agent files", zap.Error(err))
		},
	})
}

// A profile conflict must not prevent the daemon serving the user's task.
func refreshInstructionProfilesOnStart(dir, binaryVersion string, logger *zap.Logger, autoRefreshInline bool) {
	updated, err := profiles.RegenerateIfNeeded(dir, binaryVersion)
	if err != nil {
		logger.Warn("daemon: could not refresh instruction profiles; custom files preserved", zap.String("directory", dir), zap.Error(err))
		return
	}
	if updated {
		logger.Info("daemon: regenerated instruction profiles", zap.String("directory", dir), zap.String("version", binaryVersion))
	}
	if !autoRefreshInline {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	// Avoid creating the writer lock for a machine with no Codex surface.
	if _, err := os.Lstat(codex.GlobalInstructionsPath(home)); errors.Is(err, os.ErrNotExist) {
		return
	}
	unlock, ok := lockAgentFiles(agentRefreshManifestPath(), false)
	if !ok {
		return
	}
	defer unlock()
	refreshed, err := codex.RefreshLegacyGlobalInstructions(home)
	if err != nil {
		logger.Warn("daemon: could not refresh managed Codex instructions", zap.Error(err))
	} else if refreshed {
		logger.Info("daemon: refreshed managed Codex instructions for new sessions")
	}
}
