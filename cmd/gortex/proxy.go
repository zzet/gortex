package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	semver "github.com/zzet/gortex/internal/version"
)

// proxyColdStartCatalog returns the builder of the catalogue that answers a
// session's metadata requests while no daemon is connected: the session's own
// tool preference from h, over the machine-level operator tool policy. The
// relay builds it only when a metadata request arrives with no daemon.
func proxyColdStartCatalog(h daemon.Handshake) func() *gortexmcp.ColdStartCatalog {
	return func() *gortexmcp.ColdStartCatalog {
		return gortexmcp.NewColdStartCatalog(h.Tools, h.ToolsMode, proxyOperatorToolPolicy())
	}
}

// proxyOperatorToolPolicy is the operator tool policy the cold-start
// catalogue applies: the defaults, the global config's mcp.tools and
// GORTEX_MCP_TOOLS_*. A platform .gortex.yaml or the daemon's --tools flag
// can differ; the daemon's own list replaces the cold one once it connects.
func proxyOperatorToolPolicy() gortexmcp.ToolPolicyConfig {
	tools := config.OperatorToolPolicy()
	return gortexmcp.ToolPolicyConfig{
		Preset:          tools.Preset,
		Mode:            tools.Mode,
		Allow:           tools.Allow,
		Deny:            tools.Deny,
		OperatorPinned:  tools.Explicit,
		ProvenanceKnown: true,
	}
}

// jsonRPCResult marshals a JSON-RPC 2.0 success response echoing the request id.
func jsonRPCResult(id json.RawMessage, result any) []byte {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	return body
}

// proxyStdio returns the MCP host's stdio streams: stdin, stdout and stderr.
// A package var so runMCP tests can drive a session without the process's own
// streams.
var proxyStdio = func() (io.Reader, io.Writer, io.Writer) { return os.Stdin, os.Stdout, os.Stderr }

// newProxyHandshake is the handshake every proxy connection sends: the launch
// directory, the guessed client, this process, a fresh logical session and the
// session's tool preference.
func newProxyHandshake() (daemon.Handshake, error) {
	cwd, err := resolveLaunchCWD()
	if err != nil {
		return daemon.Handshake{}, fmt.Errorf("cwd: %w", err)
	}
	toolSpec, toolMode := clientToolPreference()
	return daemon.Handshake{
		Mode:             daemon.ModeMCP,
		CWD:              cwd,
		ClientName:       detectClientName(),
		PID:              os.Getpid(),
		LogicalSessionID: newProxyLogicalSessionID(),
		Tools:            toolSpec,
		ToolsMode:        toolMode,
	}, nil
}

// watchProxyParent starts the orphan watch for a proxy session and returns the
// channel it signals on, and the func that stops it.
func watchProxyParent(ctx context.Context, stderr io.Writer) (<-chan struct{}, context.CancelFunc) {
	orphanCh := make(chan struct{}, 1)
	watchCtx, cancelWatch := context.WithCancel(ctx)
	go orphanWatch(watchCtx, orphanPollInterval, os.Getppid, func() {
		fmt.Fprintln(stderr, "[gortex mcp] parent process exited; closing proxy")
		select {
		case orphanCh <- struct{}{}:
		default:
		}
	})
	return orphanCh, cancelWatch
}

// runProxy relays MCP JSON-RPC traffic between stdio (the MCP client) and
// the daemon's Unix socket, after dialing the daemon first. It serves the
// embedded-mode path, where a daemon that cannot be dialed falls back to the
// in-process server; every other launch uses runColdProxy.
//
// Returns (true, nil) when the proxy ran and finished cleanly. Returns
// (false, nil) when the daemon isn't reachable — the caller applies its
// configured embedded-mode policy. Any other error is a real problem.
func runProxy(ctx context.Context, surface *gortexmcp.ToolSurface) (ran bool, err error) {
	h, err := newProxyHandshake()
	if err != nil {
		return false, err
	}
	client, recoverable, err := dialDaemonWithRetry(ctx, h)
	if errors.Is(err, daemon.ErrProtocolVersionMismatch) {
		return false, daemonMismatchError(daemonIdentityFromMismatch(err))
	}
	if err != nil && !recoverable {
		return false, fmt.Errorf("dial daemon: %w", err)
	}
	if client == nil {
		fmt.Fprintln(os.Stderr, "[gortex mcp] daemon unreachable after retry window")
		return false, nil
	}

	stdin, stdout, stderr := proxyStdio()
	logProxyConnection(stderr, client, false)
	if warn := daemonSkewWarning(client.Ack.DaemonVersion, canonicalVersion()); warn != "" {
		fmt.Fprintln(stderr, "[gortex mcp] "+warn)
	}
	logProxyToolSurface(stderr, surface)

	orphanCh, cancelWatch := watchProxyParent(ctx, stderr)
	defer cancelWatch()

	cfg := proxyRelayConfigFor(h, client, stdin, stdout, stderr, surface, orphanCh, parentProcessCWD)
	cfg.timings = proxySessionTimings()
	cfg.ensureRetry = mcpAutostartRetry
	cfg.events = newProxyEventLog(defaultProxyEventLogPath())
	if err := relayProxySessionWithConfig(ctx, cfg); err != nil {
		return true, fmt.Errorf("proxy relay: %w", err)
	}
	return true, nil
}

// runColdProxy relays the MCP session without waiting for a daemon: the relay
// reads stdin at once and answers the host itself until a daemon connects.
// ensure, the daemon check that may start or replace the daemon, runs in the
// background, and the first connect attempt waits for it. The session ends
// only on stdin EOF, orphan detection, context cancellation or a stdout write
// error.
func runColdProxy(ctx context.Context, surface *gortexmcp.ToolSurface, ensure func() proxyEnsureOutcome) error {
	h, err := newProxyHandshake()
	if err != nil {
		return err
	}
	stdin, stdout, stderr := proxyStdio()
	logProxyToolSurface(stderr, surface)
	orphanCh, cancelWatch := watchProxyParent(ctx, stderr)
	defer cancelWatch()
	err = relayProxySessionWithConfig(ctx, proxyRelayConfig{
		handshake:   h,
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		surface:     surface,
		orphan:      orphanCh,
		clientCWD:   parentProcessCWD,
		dial:        dialDaemon,
		timings:     proxySessionTimings(),
		coldStart:   proxyColdStartCatalog(h),
		ensure:      ensure,
		ensureRetry: mcpAutostartRetry,
		events:      newProxyEventLog(defaultProxyEventLogPath()),
	})
	if err != nil {
		return fmt.Errorf("proxy relay: %w", err)
	}
	return nil
}

func logProxyToolSurface(stderr io.Writer, surface *gortexmcp.ToolSurface) {
	if surface != nil && surface.Active() {
		fmt.Fprintf(stderr, "[gortex mcp] tool surface restricted (preset %q)\n", surface.Preset())
	}
}

// daemonSkewWarning returns a one-line stderr warning when the daemon
// reports a different build than this binary, or "" when they match,
// the daemon did not report a version, or either side is a dev build
// (no injected identity — comparing against a dev build would noise
// every dev run, and a dev-built daemon cannot be "upgraded" by a
// restart, so the remedy advice would be wrong for it too).
// The remedy is direction-aware: an older daemon should be restarted
// (a restart respawns it from this newer binary), while a newer daemon
// means this binary is the stale side and upgrading it is the fix —
// restarting would downgrade the daemon to this older build. The
// upgrade remedy is 'gortex upgrade' rather than a package-manager
// specific command: it upgrades the way gortex was installed (brew,
// scoop, go install, or the install script) and restarts the daemon
// around the binary swap. When
// either side does not parse as semver, or only the build metadata
// differs (which SemVer precedence ignores), a generic remedy that
// covers both directions is emitted. Implements the documented intent
// in docs/versioning.md: the daemon exposes DaemonVersion so "clients
// can feature-gate or warn on mismatch"; this warns and continues —
// never gates.
func daemonSkewWarning(daemonVer, localVer string) string {
	if daemonVer == "" || localVer == "" || localVer == "v0.0.0-dev" || daemonVer == "v0.0.0-dev" || daemonVer == localVer {
		return ""
	}
	base := fmt.Sprintf("warning: daemon %s != binary %s", daemonVer, localVer)
	d, dErr := semver.Parse(daemonVer)
	l, lErr := semver.Parse(localVer)
	if dErr != nil || lErr != nil {
		return base + " — run 'gortex daemon restart' or 'gortex upgrade'"
	}
	switch semver.Compare(d, l) {
	case -1: // daemon older — restarting respawns it from this newer binary
		return base + " — run 'gortex daemon restart' to upgrade the daemon"
	case 1: // daemon newer — this binary is the stale side
		return base + " — this binary is older than the running daemon — run 'gortex upgrade'"
	default: // same precedence, different build metadata
		return base + " — run 'gortex daemon restart' or 'gortex upgrade'"
	}
}

func newProxyLogicalSessionID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	// crypto/rand failure should not make MCP unavailable. PID + monotonic
	// wall-clock entropy is sufficient for the user-local daemon namespace.
	return fmt.Sprintf("proxy-%d-%d", os.Getpid(), time.Now().UnixNano())
}

// orphanPollInterval is how often the proxy checks whether its parent
// process is still alive. It is a var so tests can shorten it.
var orphanPollInterval = 5 * time.Second

// dialDaemon is the seam runProxy dials through. A package var so tests can
// substitute a fake without a real socket.
var dialDaemon = daemon.Dial

// proxyDialRetryWindow bounds how long dialDaemonWithRetry keeps retrying a
// recoverable "daemon unavailable" dial error before conceding to the embedded
// server; proxyDialRetryInterval is the gap between attempts. By the time the
// proxy dials, resolveDaemonDecision has already confirmed the socket is up
// (daemonReady) or waited for it (daemonAutostarted) — but under a CPU- and
// GC-saturated warmup the daemon's accept() can briefly exceed the 500ms dial
// timeout, surfacing as ErrDaemonUnavailable. Retrying rides that window out so
// a connecting session lands on the real daemon (and self-heals as warmup
// fills the graph) instead of dead-ending on an empty embedded graph. Vars so
// tests can shorten them.
var (
	proxyDialRetryWindow   = 20 * time.Second
	proxyDialRetryInterval = 250 * time.Millisecond
)

// dialDaemonWithRetry dials the daemon, retrying transient "unavailable"
// errors (socket up but accept() starved by warmup) for a bounded window.
// Returns:
//   - (client, false, nil)  on success.
//   - (nil, false, err)     on a non-recoverable error — the caller surfaces it.
//   - (nil, true, lastErr)  when the window expires with the daemon still
//     unreachable, or on a protocol-version mismatch (which never resolves by
//     waiting) — the caller applies its embedded-mode policy. lastErr lets the
//     caller distinguish the mismatch case for logging.
func dialDaemonWithRetry(ctx context.Context, h daemon.Handshake) (client *daemon.Client, recoverable bool, lastErr error) {
	deadline := time.Now().Add(proxyDialRetryWindow)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		c, err := dialDaemon(h)
		if err == nil {
			return c, false, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		if !daemon.ShouldFallBackToEmbedded(err) {
			return nil, false, err
		}
		if time.Now().After(deadline) {
			return nil, true, err
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(proxyDialRetryInterval):
		}
	}
}

// orphanWatch polls getppid every interval and invokes onOrphan exactly
// once when the proxy's parent process has gone away — detected as a change
// of parent PID (reparented to init=1 on classic Unix, or to the nearest
// subreaper). Watching for a *change* is strictly more robust than testing
// for PID 1 alone, which misses subreaper reparenting (containers, systemd
// user sessions, a wrapping CLI that calls prctl(PR_SET_CHILD_SUBREAPER)).
// It self-disarms when there is no meaningful parent to watch (orig <= 1),
// and is an inert no-op on platforms that never reparent — there the parent
// PID stays equal to orig for the whole process lifetime.
func orphanWatch(ctx context.Context, interval time.Duration, getppid func() int, onOrphan func()) {
	orig := getppid()
	if orig <= 1 || interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if getppid() != orig {
				onOrphan()
				return
			}
		}
	}
}

// detectClientName makes a best-effort guess at which MCP client spawned
// us. Purely for the initial handshake telemetry — the authoritative
// answer comes from the MCP `initialize` request's clientInfo, which
// the daemon dispatcher (cmd/gortex/daemon_mcp.go::maybeSnoopInitialize)
// applies once the first frame arrives. The handshake-time guess
// only matters for the few hundred milliseconds before initialize
// reaches us.
//
// Env-var sniffing here favours the actual variables current MCP
// hosts set. Claude Code: CLAUDECODE=1 (current builds set this) plus
// CLAUDE_CODE_ENTRYPOINT=cli|sdk|... Other hosts kept best-effort.
func detectClientName() string {
	switch {
	case os.Getenv("CLAUDECODE") != "" || os.Getenv("CLAUDE_CODE_ENTRYPOINT") != "" || os.Getenv("CLAUDE_CODE_WORKSPACE") != "":
		return "claude-code"
	case os.Getenv("CURSOR_TRACE_ID") != "" || os.Getenv("CURSOR_WORKSPACE") != "":
		return "cursor"
	case os.Getenv("KIRO_WORKSPACE") != "":
		return "kiro"
	case os.Getenv("WINDSURF_WORKSPACE") != "":
		return "windsurf"
	case os.Getenv("CODEX_WORKSPACE") != "":
		return "codex"
	case os.Getenv("ANTIGRAVITY_AGENT") != "":
		return "antigravity"
	case os.Getenv("VSCODE_PID") != "" || os.Getenv("VSCODE_IPC_HOOK") != "":
		// VS Code with the MCP extension. Coarse — Continue / Cline
		// embedders run inside VS Code too, so this is just a hint
		// until the MCP initialize frame lands and overrides it.
		return "vscode"
	case os.Getenv("ZED_TERM") != "" || os.Getenv("ZED_TERMINAL") != "":
		return "zed"
	}
	return "unknown"
}

// resolveLaunchCWD picks the most plausible project cwd for an MCP
// launch, defending against editors that spawn the MCP server with
// cwd unset or set to a non-project directory:
//
//   - Antigravity sometimes spawns with cwd=`/`.
//   - Cursor launches user-level `~/.cursor/mcp.json` entries with
//     cwd=$HOME (see gortexhq/gortex#19).
//
// Resolution order:
//  1. os.Getwd() when it looks like a project root (not `/` or $HOME).
//  2. $PWD when it differs and isn't `/` or $HOME.
//  3. The first non-empty editor workspace env var (CURSOR_WORKSPACE,
//     CLAUDE_CODE_WORKSPACE, WINDSURF_WORKSPACE, KIRO_WORKSPACE,
//     CODEX_WORKSPACE, ANTIGRAVITY_WORKSPACE, VSCODE_WORKSPACE).
//  4. Fall through to whatever Getwd() returned — the daemon resolves
//     it per session (ScopeForCWD) and surfaces a clear repo_not_tracked
//     error when the cwd maps to no tracked repo, isolating the session
//     to nothing rather than the whole graph.
func resolveLaunchCWD() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if !isAmbiguousLaunchCWD(cwd) {
		return cwd, nil
	}
	if pwd := os.Getenv("PWD"); pwd != cwd && !isAmbiguousLaunchCWD(pwd) {
		return pwd, nil
	}
	for _, key := range []string{
		"CURSOR_WORKSPACE",
		"CLAUDE_CODE_WORKSPACE",
		"WINDSURF_WORKSPACE",
		"KIRO_WORKSPACE",
		"CODEX_WORKSPACE",
		"ANTIGRAVITY_WORKSPACE",
		"VSCODE_WORKSPACE",
	} {
		if v := os.Getenv(key); !isAmbiguousLaunchCWD(v) {
			return v, nil
		}
	}
	return cwd, nil
}

// isAmbiguousLaunchCWD returns true when `p` is an editor-launch cwd
// we can't trust to point at the active project — empty, a filesystem
// root, or the user's home directory.
//
// The home comparison goes through filepath.EvalSymlinks so the
// macOS `/var → /private/var` redirect (and similar symlinks) don't
// cause a false negative when an editor sets cwd via os.Chdir and
// then Getwd reports the resolved form.
func isAmbiguousLaunchCWD(p string) bool {
	if p == "" || p == "/" {
		return true
	}
	// A root directory is as uninformative as `/`, and on Windows a root
	// is spelled with a volume — `D:\`, or a UNC share root — so the `/`
	// literal above never matches what os.Getwd reports there. Every root
	// is its own filepath.Dir; no other absolute path is.
	if clean := filepath.Clean(p); filepath.IsAbs(clean) && clean == filepath.Dir(clean) {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	if p == home {
		return true
	}
	resP, errP := filepath.EvalSymlinks(p)
	resH, errH := filepath.EvalSymlinks(home)
	return errP == nil && errH == nil && resP == resH
}

// The former shouldTryProxy stdin-TTY heuristic was removed: `gortex mcp`
// is now daemon-first via resolveDaemonDecision (ensure-daemon → relay,
// with an embedded fallback) regardless of whether stdin is a terminal
// or a pipe.
