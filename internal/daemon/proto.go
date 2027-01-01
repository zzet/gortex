// Package daemon implements the long-living Gortex daemon plus the tiny
// stdio proxy that relays MCP traffic to it.
package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/reach"
)

// ProtocolVersion is the daemon wire-protocol version. Both ends of a
// connection must agree; the handshake exchange rejects mismatches so an
// older proxy talking to a newer daemon (or vice versa) fails loudly
// instead of corrupting state.
const ProtocolVersion = 1

// ConnectionMode identifies the traffic shape the client wants after the
// handshake completes.
//
// ModeMCP — MCP JSON-RPC 2.0 pass-through (newline-delimited). The proxy
// dumps whatever its MCP client sent on stdin straight to the socket.
// ModeControl — Gortex control RPC (track, untrack, status, reload,
// shutdown). Used by the CLI and other daemon subcommands.
type ConnectionMode string

const (
	ModeMCP     ConnectionMode = "mcp"
	ModeControl ConnectionMode = "control"
)

// Handshake is the first message every client sends after dialing the
// socket. Everything flowing through after the ACK is mode-dependent.
//
// CWD lets the daemon derive a default repo scope when the client is an
// MCP proxy. Empty is acceptable for control clients.
type Handshake struct {
	Version    int            `json:"version"`
	Mode       ConnectionMode `json:"mode"`
	CWD        string         `json:"cwd,omitempty"`
	ClientName string         `json:"client,omitempty"` // e.g. "claude-code", "kiro", "cli"
	PID        int            `json:"pid,omitempty"`
	// LogicalSessionID is a proxy-owned opaque token that survives socket
	// reconnects. The daemon rebinds an existing MCP session with this token
	// when the originating proxy PID is still alive, preserving per-session
	// planning, localization, subscriptions, and client metadata. Empty keeps
	// the traditional connection-scoped lifecycle.
	LogicalSessionID string `json:"logical_session_id,omitempty"`
	// Tools / ToolsMode carry the client-side tool-surface preference
	// (GORTEX_TOOLS / --tools and GORTEX_TOOLS_MODE / --tools-mode of the
	// `gortex mcp` proxy). The daemon serves a shared graph, so a per-client
	// preset can only be honoured if the client hands its choice over at
	// connect time — the proxy's own byte-pump filter can subtract from the
	// daemon's list but never widen it. Forwarding the spec lets the daemon
	// resolve the effective surface for THIS session authoritatively (env
	// override wins), covering both narrower and wider presets. Empty means
	// "no client preference — use the daemon default / client-name default".
	Tools     string `json:"tools,omitempty"`
	ToolsMode string `json:"tools_mode,omitempty"`
	// Role is RoleOperator for the Gortex CLI's own connections; empty for
	// every other client. An operator session may name paths outside the
	// indexed repositories, force-track broad roots and widen past the
	// operator's tool-policy ceiling. The role stops MCP and HTTP clients
	// from claiming that posture; it is not a boundary against code already
	// running as the user, which can open the socket itself.
	Role string `json:"role,omitempty"`
}

// RoleOperator is the Handshake.Role the Gortex CLI declares.
const RoleOperator = "operator"

// RoleHook is the Handshake.Role Gortex's own editor hooks declare. A hook
// session gets a fixed, read-mostly tool allowlist (feedback recording is the
// one durable write), exempt from the operator's surface ceiling but still
// subject to deny entries and to path confinement.
const RoleHook = "hook"

// HandshakeAck is the daemon's reply to a handshake. On failure ErrorCode
// is non-empty and the connection is closed after the ack is written.
type HandshakeAck struct {
	// Protocol / status.
	OK        bool   `json:"ok"`
	ErrorCode string `json:"error_code,omitempty"`
	ErrorMsg  string `json:"error_msg,omitempty"`

	// Populated on success.
	SessionID     string `json:"session_id,omitempty"`
	DefaultRepo   string `json:"default_repo,omitempty"`
	ActiveProject string `json:"active_project,omitempty"`

	// HookBatchEvidence advertises the batch proof format to installed hooks.
	// Older daemons omit it; a hook must not infer support from a build string.
	HookBatchEvidence string `json:"hook_batch_evidence,omitempty"`
	// Separate from the proof format: older servers return _meta only.
	HookBatchReceipt bool `json:"hook_batch_receipt,omitempty"`
	// Both processes must see the same private directory to pair the call.
	HookBatchReceiptRootSHA256 string `json:"hook_batch_receipt_root_sha256,omitempty"`

	// For clients that want to compare before trusting the connection.
	DaemonVersion  string `json:"daemon_version,omitempty"`
	DaemonInstance string `json:"daemon_instance,omitempty"` // changes on every daemon process start
	// Also populated on protocol rejection. A pointer preserves protocol zero
	// while allowing old daemons to omit the field entirely.
	DaemonProtocol *int `json:"daemon_protocol,omitempty"`

	// Warming is true when the handshake completed but the daemon has not
	// finished its warmup pipeline — the graph is still filling, so tool
	// results may be partial. The session is fully usable; this is advisory
	// so a connecting proxy / CLI can wait for full data (or just log it)
	// instead of guessing. WarmupPhase carries the last-published phase name
	// (snapshot_loaded → parallel_parse → … → ready) when known.
	Warming     bool   `json:"warming,omitempty"`
	WarmupPhase string `json:"warmup_phase,omitempty"`
}

// Error codes reported in HandshakeAck.ErrorCode. Kept small and stable so
// client code can branch on them without parsing prose.
const (
	ErrProtocolMismatch = "protocol_mismatch"
	ErrUnsupportedMode  = "unsupported_mode"
	ErrRepoNotTracked   = "repo_not_tracked"
	ErrPrefixCollision  = "prefix_collision"
	ErrRepoLoading      = "repo_loading"
	ErrInternal         = "internal"
	// ErrTimeout means the daemon accepted the control request but did not
	// finish it inside the kind's budget — almost always because a
	// minutes-long track / reload / enrichment is holding the controller
	// mutex. Distinct from ErrInternal so a caller can retry or degrade
	// instead of treating a busy daemon as a broken one.
	ErrTimeout = "timeout"
	// ErrTrackConfigPersistence means the live track could not be saved to disk.
	ErrTrackConfigPersistence = "track_config_persistence"
	// ErrTrackStoreSpace means the database volume was exhausted before indexing.
	ErrTrackStoreSpace = "track_store_space"
)

// ControlRequest is the envelope for every message sent in ModeControl.
// Kind identifies which operation; Params is operation-specific JSON.
type ControlRequest struct {
	Kind   string          `json:"kind"`
	Params json.RawMessage `json:"params,omitempty"`
}

// ControlResponse is the paired envelope from the daemon. One response per
// request, in order. Non-empty ErrorCode means the operation failed.
type ControlResponse struct {
	OK        bool            `json:"ok"`
	ErrorCode string          `json:"error_code,omitempty"`
	ErrorMsg  string          `json:"error_msg,omitempty"`
	Retryable bool            `json:"retryable,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	// Warnings report cleanup errors after shutdown was accepted. OK does not
	// certify store-close success or process exit; callers still wait for exit.
	Warnings []string `json:"warnings,omitempty"`
}

// Control operation kinds. One constant per kind so callers can't typo.
const (
	ControlTrack = "track"
	// ControlTrackPreflight observes ownership without registering or saving.
	ControlTrackPreflight = "track_preflight"
	ControlUntrack        = "untrack"
	ControlReload         = "reload"
	// ControlProxy reloads servers.toml and rebuilds + atomically swaps
	// the daemon's multi-server Router, then invalidates the roster
	// cache — so `gortex proxy on/off/add/remove` apply to a running
	// daemon without a restart. Distinct from ControlReload, which runs
	// a full repo track/untrack reconcile and never touches the router.
	ControlProxy  = "proxy"
	ControlStatus = "status"
	// ControlProbe is the liveness/scope answer a short-lived caller needs
	// — is the daemon up, is it ready, and which repos does it track — with
	// none of the aggregation ControlStatus performs.
	//
	// It exists because ControlStatus cannot serve that question reliably.
	// Status computes per-repo memory estimates, whole-store node/edge
	// counts, a stop-the-world runtime.ReadMemStats, and a stat of every
	// configured repo path, then takes the controller mutex — which is held
	// for the entire duration of a track / reload / enrichment. Measured on
	// a 44-repo workspace, serial calls with no concurrent load returned the
	// identical payload in anywhere from 156 ms to 11.5 s depending only on
	// what the indexer happened to be doing.
	//
	// Callers that budget in hundreds of milliseconds — the agent hooks —
	// therefore timed out against a perfectly healthy daemon and rendered
	// their "daemon unreachable" fallback. Probe touches no store, no
	// MemStats, no filesystem, no controller mutex and no config mutex: it
	// reads atomics, the config's published repository snapshot and the
	// indexer registry under its short read lock, so neither an in-flight
	// reindex nor a durable config write can delay it.
	ControlShutdown      = "shutdown"
	ControlProbe         = "probe"
	ControlSearchSymbols = "search_symbols"
	// ControlEnrichChurn dispatches to Controller.EnrichChurn — the daemon
	// runs the churn enricher against its in-process graph so the CLI
	// (and the post-commit / post-merge git hooks) don't have to fight
	// the on-disk store's write lock the daemon holds.
	ControlEnrichChurn = "enrich_churn"
	// ControlEnrichReleases dispatches to Controller.EnrichReleases.
	// Same routing rationale as ControlEnrichChurn — the CLI hands the
	// enrichment to the daemon when one is up so the write lock stays
	// uncontested.
	ControlEnrichReleases = "enrich_releases"
	// ControlEnrichBlame dispatches to Controller.EnrichBlame — git-blame
	// authorship stamping against the daemon's in-process graph. Same
	// routing rationale as ControlEnrichChurn.
	ControlEnrichBlame = "enrich_blame"
	// ControlEnrichCoverage dispatches to Controller.EnrichCoverage —
	// Go cover-profile projection onto the daemon's in-process graph.
	// The CLI parses the profile and hands the raw segments to the
	// daemon so the daemon never has to read the caller's filesystem.
	ControlEnrichCoverage = "enrich_coverage"
	// ControlEnrichCochange dispatches to Controller.EnrichCochange —
	// co-change edge mining against the daemon's in-process graph.
	ControlEnrichCochange = "enrich_cochange"
	// ControlFileCoverage answers whether one file on disk is covered by the
	// graph the caller's path actually reads through, and how many definition
	// symbols that graph holds for it. It is the coverage half of the hook
	// front door — the deny decision — where ControlSearchSymbols is the
	// evidence half.
	//
	// It exists on the control surface rather than on the tool surface
	// because the caller is a PreToolUse hook on a sub-second budget that
	// must not set up an MCP session, and because only the daemon can turn a
	// worktree path into the composed view that serves it.
	ControlFileCoverage = "file_coverage"
	// ControlDirCoverage answers whether the graph serving a directory holds
	// indexed source under it, and when it does not, whether the index walk
	// would ever claim anything there. It is the scope half of the hook front
	// door. It lives here because a client can only sample the directory, and
	// any sample small enough for a hook's budget is decided by what it
	// happened to pick.
	ControlDirCoverage = "dir_coverage"
	// ControlSymbolCallers answers which files call the named functions of one
	// file. The PostToolUse hook asks it after an edit changed how many
	// arguments a function takes, then counts the arguments at each call
	// itself. It lives here for the reasons ControlFileCoverage does, and it
	// reads only the graph, never the caller files.
	ControlSymbolCallers = "symbol_callers"
)

// DefaultControlTimeout bounds the control kinds that are supposed to answer
// promptly. It is deliberately generous: a busy daemon can take seconds to
// aggregate status over a 20-repo workspace, and a bound that fires during
// normal load would be worse than none. What it rules out is the unbounded
// case — a controller wedged behind a minutes-long track / reload / enrichment
// leaving `gortex daemon stop`, `gortex daemon status` and every `gortex call`
// blocked forever with no output and no error.
const DefaultControlTimeout = 30 * time.Second

// ControlHandshakeTimeout bounds the handshake exchange. The daemon stamps
// warmup state onto the ack, so the ack read is a real round trip that a
// wedged daemon can stall; without a bound every caller — including the
// liveness probes that are supposed to degrade gracefully — blocks forever.
const ControlHandshakeTimeout = 10 * time.Second

// ControlTimeoutFor reports the round-trip budget for one control kind, or 0
// for kinds with no bound. Client and daemon both consult it so the two ends
// agree on which requests are allowed to run long.
//
// Track / untrack / reload / enrich_* legitimately run for many minutes on a
// large workspace — bounding them would break the operations users start on
// purpose. Everything else is a status/lifecycle call on the critical path of
// ordinary commands and must never be able to hang.
//
// Shutdown is unbounded too, for a different reason: the daemon flushes and
// closes its store *before* acking, and abandoning that flush half-done is
// worse than a slow stop. The stop command bounds its own wait instead and
// falls through to waiting for the process to exit, so the user is never left
// blocked either way.
func ControlTimeoutFor(kind string) time.Duration {
	switch kind {
	case ControlTrack, ControlUntrack, ControlReload, ControlShutdown,
		ControlEnrichChurn, ControlEnrichReleases, ControlEnrichBlame,
		ControlEnrichCoverage, ControlEnrichCochange:
		return 0
	default:
		return DefaultControlTimeout
	}
}

// StatusParams is the optional payload for ControlStatus. The zero value is
// the routine poll: per-repo numbers come from the counters the indexer
// maintains, and nothing scans the corpus.
type StatusParams struct {
	// Exact recomputes the per-repo counts from the stored nodes and edges
	// and writes the result back over any drifted counter before reporting.
	// It is proportional to the whole corpus — tens of seconds on a large
	// store — so it is a deliberate user request, never a poll.
	Exact bool `json:"exact,omitempty"`
}

// TrackParams is the payload for ControlTrack.
type TrackParams struct {
	Path    string `json:"path"`
	Name    string `json:"name,omitempty"`
	Project string `json:"project,omitempty"`
	Ref     string `json:"ref,omitempty"`
	// AsWorktree forces a linked git worktree of an already-tracked repo
	// to be registered as an independent instance (the `--as-worktree`
	// flag) rather than coalescing into the canonical checkout.
	AsWorktree bool `json:"as_worktree,omitempty"`
	// Force tracks a root the safety guard refuses (the filesystem or a
	// drive root, the home directory, a non-repository ancestor of it) and
	// records allow_broad_root on the persisted entry — the `--force` flag.
	// The control socket is an operator channel; agent sessions never reach it.
	Force bool `json:"force,omitempty"`
}

// UntrackParams is the payload for ControlUntrack.
type UntrackParams struct {
	PathOrPrefix string `json:"path_or_prefix"`
	// Confirm runs a plan that removes rows. Without it such a plan is
	// previewed and nothing is written, which is what keeps a client that
	// predates the plan-shaped untrack — every older CLI binary — from
	// escalating a request to drop one checkout into a family teardown.
	Confirm bool `json:"confirm,omitempty"`
}

// ProbeResponse is the payload returned under Result on a successful
// ControlProbe call: enough to decide whether the daemon can answer and
// which repos it owns, and nothing that costs a store read.
//
// Deliberately not a subset-typed StatusResponse. Sharing the type would
// leave every aggregate field present but zero, and a caller cannot tell a
// real zero from an unpopulated one — which is the same ambiguity that made
// a timed-out status read as "nothing is tracked".
type ProbeResponse struct {
	Version       string `json:"version"`
	PID           int    `json:"pid"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	// CloseCheckpointPolicy is the daemon's query-free skip/full policy. An
	// absent value retains the older Status-based close-estimate path.
	CloseCheckpointPolicy string `json:"close_checkpoint_policy,omitempty"`
	// Ready reports resolved references and a queryable graph; Enriched
	// reports the slow semantic passes finished on top of that. A caller
	// deciding whether to trust a graph answer wants Ready.
	Ready    bool `json:"ready"`
	Enriched bool `json:"enriched"`
	// RelationsPending reports that cross-repository relationship publication
	// is still in flight (either startup warmup resolution or a background
	// failed-repository recovery awaiting ResolveRecoveredRepo). Current-file
	// reads remain served, while relationship reads are not yet exact.
	RelationsPending bool `json:"relations_pending,omitempty"`
	// WarmupIncomplete reports a warmup whose startup resolve failed: Ready,
	// but references may be incomplete until a retry of the failed catch-up
	// succeeds (Enriched then follows). WarmupIncompleteReason is the short
	// client-facing reason, retry state included.
	WarmupIncomplete       bool   `json:"warmup_incomplete,omitempty"`
	WarmupIncompleteReason string `json:"warmup_incomplete_reason,omitempty"`
	// EnrichmentPartial, when set, says why an enriched warmup's semantic
	// enrichment did not cover every repository (for example a provider that
	// hit its time budget). References are complete; the pass reruns later.
	EnrichmentPartial string `json:"enrichment_partial,omitempty"`
	// TrackedRepos carries identity only — path, prefix, and the workspace
	// grouping. No counts, no byte estimates, and no on-disk liveness stat:
	// each of those is a scan, and identity is what a scope decision needs.
	TrackedRepos []ProbeRepo `json:"tracked_repos"`
	// LoadedRoots distinguishes loaded corpora from configured-but-skipped
	// entries. Nil means the daemon cannot prove this distinction.
	LoadedRoots *[]string `json:"loaded_roots,omitempty"`
	Sessions    int       `json:"sessions"`
}

// ProbeRepo is one tracked repo as ControlProbe reports it.
type ProbeRepo struct {
	Path      string `json:"path"`
	Prefix    string `json:"prefix"`
	Name      string `json:"name,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Project   string `json:"project,omitempty"`
	// State is where the repo stands since the daemon started: one of
	// RepoStateLoading, RepoStateReady, RepoStateFailed or RepoStateMissing.
	// Empty for an entry warmup never loads (a repo listed only under a
	// project) and from a daemon that predates the field.
	State string `json:"state,omitempty"`
	// StateReason explains a failed or missing repo.
	StateReason  string `json:"state_reason,omitempty"`
	RetryStopped bool   `json:"retry_stopped,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	OwnerPath    string `json:"owner_path,omitempty"`
	OwnerState   string `json:"owner_state,omitempty"`
	// RestampState reports an outstanding workspace/project re-stamp for this
	// repository: "restamping" while a background re-stamp/re-index is running
	// or queued for retry, "failed" when re-stamping failed without recovery,
	// or empty when the repository's workspace/project stamps are current.
	// Carried on ProbeRepo so `gortex repos` can read it via the cheap
	// ControlProbe path without blocking behind an active re-index.
	RestampState string `json:"restamp_state,omitempty"`
}

// Per-repo states a probe or coverage reply reports.
const (
	// RepoStateLoading: configured, and the daemon has not registered it
	// since it started. Graph calls answer repo_loading until it is ready.
	RepoStateLoading = "loading"
	// RepoStateIdentityPending means configured identities are unresolved; it
	// does not claim that the requested path belongs to a repository.
	RepoStateIdentityPending = "identity_pending"
	// RepoStateReady: registered; graph calls answer.
	RepoStateReady = "ready"
	// RepoStateFailed: its load ended without registering it.
	RepoStateFailed = "failed"
	// RepoStateMissing: the configured path does not exist.
	RepoStateMissing = "missing"
	// RepoStatePrefixCollision is a configured root whose prefix belongs to
	// another root. It cannot gain admission by waiting for warmup.
	RepoStatePrefixCollision = "prefix_collision"
)

// StatusResponse is the payload returned under Result on a successful
// ControlStatus call.
type StatusResponse struct {
	MCPDispatch   *MCPDispatchStatus  `json:"mcp_dispatch,omitempty"`
	Version       string              `json:"version"`
	PID           int                 `json:"pid"`
	UptimeSeconds int64               `json:"uptime_seconds"`
	SocketPath    string              `json:"socket_path"`
	TrackedRepos  []TrackedRepoStatus `json:"tracked_repos"`
	// HTTPAddr is the TCP listen address of /mcp and /v1, empty when HTTP is
	// off. HTTPTokenFile is where a client finds the bearer token, empty when
	// the operator set one by flag or environment. HTTPTokenError says why the
	// token file was refused; both routes then answer 401 to every request.
	HTTPAddr       string `json:"http_addr,omitempty"`
	HTTPTokenFile  string `json:"http_token_file,omitempty"`
	HTTPTokenError string `json:"http_token_error,omitempty"`
	// File indexing health is independent of query readiness. A health read
	// error means completeness is unknown, not that indexing succeeded.
	IndexHealthError string `json:"index_health_error,omitempty"`
	IndexDegraded    bool   `json:"index_degraded,omitempty"`
	FailedFiles      int    `json:"failed_files,omitempty"`
	UnreadableFiles  int    `json:"unreadable_files,omitempty"`
	// WatcherFallbackRepos is the count of tracked repositories currently
	// running on the adaptive poller fallback instead of a live native file
	// watcher. Zero (omitted) when every attached watcher is live.
	WatcherFallbackRepos int `json:"watcher_fallback_repos,omitempty"`
	Sessions             int `json:"sessions"`
	// MemoryBytes is runtime.MemStats.Alloc — live allocated heap.
	// Retained for backwards compatibility with older clients; new
	// clients should read from Runtime.
	MemoryBytes   uint64             `json:"memory_bytes"`
	Runtime       RuntimeStats       `json:"runtime"`
	SearchBackend SearchBackendStats `json:"search_backend"`
	// TrigramCache reports the in-memory literal-search index, which is
	// per repo, lazily built, and can be the largest single structure in
	// the daemon — while SearchBackend above may simultaneously report
	// the symbol index as disk-resident. Nil when no indexer is wired.
	TrigramCache *TrigramCacheStats `json:"trigram_cache,omitempty"`
	// GraphIntegrity is present only after the store has contained at least
	// one structural edge violation. It is warning telemetry and does not
	// change Ready because the invalid edge was rejected or suppressed.
	GraphIntegrity *GraphIntegrityStatus `json:"graph_integrity,omitempty"`
	// CountsUnknown marks a response assembled without the aggregate pass —
	// the per-repo and whole-store counters are zero because they were never
	// computed, not because the graph is empty. Set when a caller fell back
	// to ControlProbe after ControlStatus exceeded its budget.
	//
	// Without this a consumer cannot tell "no nodes" from "did not ask", and
	// rendering an unasked zero as a real one is the same class of mistake as
	// reading a timed-out status as "nothing is tracked".
	CountsUnknown bool `json:"counts_unknown,omitempty"`
	// Health is the daemon's health as /v1/health and /healthz report it:
	// ok or degraded, with the reasons. Nil from a daemon that predates it.
	Health *HealthSnapshot `json:"health,omitempty"`
	// AggregateBusy marks a response whose configured servers, LSP router,
	// enrichment progress and tool surface did not come from this pass: the
	// controller mutex was held by a long-running track / reload / enrichment
	// for the whole slice of the budget the aggregate was allowed, so what is
	// reported is the last pass that did hold it. Everything else — the repo
	// table and workspace rollup, readiness, runtime, the view census — is
	// live.
	//
	// A late-but-marked answer beats a timeout: `daemon status` is how a
	// user finds out that a track is what the daemon is busy with, so it is
	// the one call that must survive one. Old clients ignore the field and
	// see the response they always saw.
	AggregateBusy bool `json:"aggregate_busy,omitempty"`
	// AggregateCachedUnix is when the served aggregate was computed. Zero
	// alongside AggregateBusy means no pass has ever completed one, so those
	// fields are empty because they are unknown.
	AggregateCachedUnix int64 `json:"aggregate_cached_unix,omitempty"`
	// PProfAddr is set when the daemon has opened an HTTP pprof
	// listener (via the GORTEX_DAEMON_PPROF_ADDR env var). Empty
	// string means pprof is not enabled on this daemon.
	PProfAddr string `json:"pprof_addr,omitempty"`
	// KillAtArmed is the phase the crash-recovery test seam is armed for
	// (GORTEX_TEST_KILL_AT in the daemon's start environment). A daemon
	// armed by accident stops work when it reaches that phase, so status
	// shows it. Empty on every normal daemon. Display only: nothing arms
	// the seam through the control protocol.
	KillAtArmed string `json:"kill_at_armed,omitempty"`
	// Ready is false while the daemon is still loading the snapshot and
	// resolving references in the background. It flips true once references
	// are resolved and the graph is queryable — which can be well before
	// EnrichmentComplete. The socket is reachable even when Ready=false.
	Ready         bool  `json:"ready"`
	WarmupSeconds int64 `json:"warmup_seconds"`

	// EnrichmentComplete is false while semantic enrichment and the
	// graph-wide derivation passes are still running in the background.
	// Ready can be true (references resolved and queryable) while this is
	// still false. EnrichSeconds records the full warmup duration.
	EnrichmentComplete bool  `json:"enrichment_complete"`
	EnrichSeconds      int64 `json:"enrich_seconds,omitempty"`
	// WarmupIncomplete is true when a startup resolve pass failed. The daemon
	// stays Ready, but references may be incomplete; the failed catch-up is
	// retried with backoff, and EnrichmentComplete flips when a retry
	// succeeds. WarmupIncompleteReason is the short client-facing reason,
	// retry state included; the daemon log names the failure.
	WarmupIncomplete       bool   `json:"warmup_incomplete,omitempty"`
	WarmupIncompleteReason string `json:"warmup_incomplete_reason,omitempty"`
	// EnrichmentPartial, when set, says why an enriched warmup's semantic
	// enrichment did not cover every repository (for example a provider that
	// hit its time budget). References are complete; the pass reruns later.
	EnrichmentPartial string `json:"enrichment_partial,omitempty"`

	// Enrichment reports live semantic-enrichment progress (repos
	// finished vs total, and the in-flight pass) so a client sees a
	// number instead of a mute "enrichment in progress". Nil when no
	// semantic manager is wired or it has never run a pass.
	Enrichment *EnrichmentProgress `json:"enrichment,omitempty"`

	// Workspaces aggregates TrackedRepos by workspace slug. Empty
	// when no repo declares one (every repo defaults to its own
	// workspace; the table form is more compact in that case).
	Workspaces []WorkspaceSummary `json:"workspaces,omitempty"`

	// MCPSessions lists every connected proxy client (Claude Code,
	// Cursor, Codex, etc.). Empty when the daemon hasn't yet been
	// asked to track sessions.
	MCPSessions []MCPSessionStatus `json:"mcp_sessions,omitempty"`

	// ConfiguredServers reflects `~/.gortex/servers.toml` when
	// present. Empty when running single-server (the file is missing
	// or empty); in that case the daemon serves locally and the
	// multi-server router is disabled.
	ConfiguredServers []ConfiguredServerStatus `json:"configured_servers,omitempty"`
	// LocalServerSlug is the slug this daemon recognises as itself
	// when matching against ConfiguredServers — set from servers.toml
	// `default` or the first entry. Empty when no servers.toml.
	LocalServerSlug string `json:"local_server_slug,omitempty"`

	// ToolPreset / ToolPresetMode report the active MCP tool-surface preset
	// and mode; LearnedTools is the per-workspace learned-promotion count
	// (deferred tools promoted through use, persisted across restarts). Empty
	// / zero on a control-only daemon.
	ToolPreset     string `json:"tool_preset,omitempty"`
	ToolPresetMode string `json:"tool_preset_mode,omitempty"`
	LearnedTools   int    `json:"learned_tools,omitempty"`

	// LSPRouter reports the daemon's LSP-router state — every
	// registered spec, whether its binary resolves on PATH, and
	// every alive (spec, workspace) subprocess. Empty when no LSP
	// router is wired (`semantic.enabled: false` in `.gortex.yaml`).
	LSPRouter *LSPRouterStatus `json:"lsp_router,omitempty"`

	// Views is the checkout-view lifecycle census: how many families,
	// checkouts, generations, leases and ref views exist and what state
	// they are in. Nil on a daemon with no view catalog, and on one whose
	// catalog could not be read — a status answer is never failed over a
	// block that is a report rather than a fact the caller asked for.
	Views *ViewsStatus `json:"views,omitempty"`

	// PublicationPhases is the recent per-checkout record of how edits and
	// require_fresh requests reached publication: each phase as a monotonic
	// offset from the record's origin. It is a separate block from Views on
	// purpose — the census carries no checkout or generation identities,
	// and these records are keyed by both. Nil when nothing was recorded.
	PublicationPhases []PublicationPhaseStatus `json:"publication_phases,omitempty"`

	// Storage reports the SQLite store's write-ahead log: file sizes, the
	// backlog Close's final checkpoint would have to drain right now and how
	// long the stop path should give it, and the bounded reclaim's counters.
	// Nil on a daemon whose store is not SQLite.
	Storage *StorageStatus `json:"storage,omitempty"`

	// BuildLane reports the daemon-wide view-build lane: who holds it (the
	// holder's kind, checkout and generation), since when, and the queues
	// behind it, so a slow edit's lane wait can be attributed. A separate
	// block from Views for the same reason as PublicationPhases: it names a
	// checkout. Nil on a daemon with no build gate.
	BuildLane *BuildLaneStatus `json:"build_lane,omitempty"`

	// RepositoryLanes reports every repository's mutation lane, which each
	// mutation of the repository's graph rows runs on: what holds it and for
	// how long, the callers queued for it, its last tenure, and totals per
	// holder kind, so a repository whose publication stalls while the others
	// publish can be attributed. Empty before any repository has a lane.
	RepositoryLanes []indexer.RepositoryLaneStatus `json:"repository_lanes,omitempty"`
	// ReachTopology reports the topology gates a repository mutation takes
	// after its lane, and what is known of the store's repository coupling:
	// while it is not ready, each repository mutation holds the whole graph.
	ReachTopology *reach.TopologyStatus `json:"reach_topology,omitempty"`
	// WorkOutstanding lists durable work-outstanding records: a tracked
	// repository whose re-track or first index was cut short, or whose
	// deferred passes have not run, and the workspace passes a startup still
	// owes. Read from the store's in-memory mirror on every call. Empty when
	// nothing is outstanding.
	WorkOutstanding []WorkOutstandingStatus `json:"work_outstanding,omitempty"`

	// BinaryStale is true when the file at the daemon's os.Executable()
	// path no longer matches the image the daemon is running (size or
	// mtime differ) — the signature of a package-manager upgrade that
	// replaced the binary under a running daemon. Stat failures leave
	// this false and BinaryChecked false (unknown, not fresh).
	BinaryStale bool `json:"binary_stale,omitempty"`
	// BinaryChecked reports whether the binary-drift probe actually ran:
	// false means the daemon could not establish the on-disk state (no
	// captured start identity, or the status-time stat failed) and the
	// binary is unknown — not fresh.
	BinaryChecked bool `json:"binary_checked,omitempty"`
	// BinaryReplacedAtUnix is the on-disk file's mtime when stale.
	BinaryReplacedAtUnix int64 `json:"binary_replaced_at_unix,omitempty"`
}

// PublicationPhaseStatus is one recorded path to publication: an MCP edit
// (keyed by its graph-refresh receipt) or a require_fresh wait that needed a
// refresh ticket. Offsets are nanoseconds on the daemon's monotonic clock from
// the record's origin; OriginWall is the origin's wall time, for correlating
// with logs only.
type PublicationPhaseStatus struct {
	Key               string                   `json:"key"`
	CheckoutID        string                   `json:"checkout_id"`
	Source            string                   `json:"source"`
	Ticket            uint64                   `json:"ticket,omitempty"`
	DirtyGenerationID int64                    `json:"dirty_generation_id,omitempty"`
	OriginWall        string                   `json:"origin_wall"`
	Clock             string                   `json:"clock"`
	Terminal          bool                     `json:"terminal"`
	Phases            []PublicationPhaseOffset `json:"phases"`
}

// PublicationPhaseOffset is one phase of a PublicationPhaseStatus.
type PublicationPhaseOffset struct {
	Phase    string  `json:"phase"`
	OffsetNS int64   `json:"offset_ns"`
	OffsetMS float64 `json:"offset_ms"`
}

// StorageStatus is the store's write-ahead-log state for daemon status.
type StorageStatus struct {
	Freelist            *store_sqlite.FreelistSample     `json:"freelist,omitempty"`
	DenseIndexesMissing []string                         `json:"dense_indexes_missing,omitempty"`
	LastFirstIndexDrain map[string]graph.FirstIndexDrain `json:"last_first_index_drain,omitempty"`
	DBBytes             int64                            `json:"db_bytes"`
	WALBytes            int64                            `json:"wal_bytes"`
	// WALPendingFrames is the backlog not yet copied into the database
	// (mxFrame - nBackfill), -1 when the wal-index could not be read.
	WALPendingFrames int64 `json:"wal_pending_frames"`
	// CloseCheckpointEstimateMS sizes a scheduled full final checkpoint. It
	// is zero when policy skips the final checkpoint; WALPendingFrames still
	// reports the real backlog. An interrupted full copy can lose its progress.
	CloseCheckpointEstimateMS int64 `json:"close_checkpoint_estimate_ms"`
	// CloseCheckpointPolicy is skip/full for stores reporting their effective
	// policy. Empty means an older or unknown backend; callers must not infer
	// the daemon's choice from their own environment.
	CloseCheckpointPolicy string               `json:"close_checkpoint_policy,omitempty"`
	WALReclaim            *WALReclaimStatus    `json:"wal_reclaim,omitempty"`
	WALCheckpoint         *WALCheckpointStatus `json:"wal_checkpoint,omitempty"`
	// RowCounters is the writer-maintained per-generation node/edge counts:
	// whether NodeCount/EdgeCount read them, and — on an exact status only —
	// the drift check against a recount.
	RowCounters *RowCounterStatus `json:"row_counters,omitempty"`
	// StoredCopies is, per repository, the full copies the store holds and why
	// each is kept. Absent when it could not be read.
	StoredCopies []RepoStoredCopies `json:"stored_copies,omitempty"`
	// LiveCorpus is all of generation 0. It exceeds the sum of the
	// repositories' shares by the rows added after they were indexed.
	LiveCorpus *StoredRows `json:"live_corpus,omitempty"`

	// SymbolSearchErrors reports cumulative failures for the shared search store.
	SymbolSearchErrors *SymbolSearchErrorStatus `json:"symbol_search_errors,omitempty"`
}

// RepoStoredCopies is what the store holds for one repository. Row counts come
// from maintained counters and sizes are estimated from them, never measured.
type RepoStoredCopies struct {
	// Repo is empty for a removed repository whose copies await cleanup, and
	// for the workspace's contract analysis results (graph_id
	// "contract_analysis").
	Repo    string `json:"repo"`
	GraphID string `json:"graph_id"`
	// FullCopies counts the live corpus, when present, and every entry of
	// Generations.
	FullCopies int `json:"full_copies"`
	// LiveCorpus is the repository's share of generation 0, by the counts
	// recorded when it was last indexed; rows added since are not in it.
	LiveCorpus  *StoredRows  `json:"live_corpus,omitempty"`
	Generations []StoredCopy `json:"generations,omitempty"`
	// Layers counts the repository's other generations, which hold changes or
	// analysis results rather than a full copy. LayerRows leaves out the
	// LayersUnknown whose counts were unavailable.
	Layers        int         `json:"layers"`
	LayerRows     *StoredRows `json:"layer_rows,omitempty"`
	LayersUnknown int         `json:"layers_unknown,omitempty"`
}

// StoredRows is a row count and the size estimated from it.
type StoredRows struct {
	Nodes                int64 `json:"nodes"`
	Edges                int64 `json:"edges"`
	IndexedBytesEstimate int64 `json:"indexed_bytes_estimate"`
}

// StoredCopy is one full copy beside the live corpus.
type StoredCopy struct {
	GenerationID int64  `json:"generation_id"`
	State        string `json:"state"`
	// Reason is active, retention_window, worktree, ref_view, building or
	// retired (waiting for cleanup).
	Reason string `json:"reason"`
	// Worktrees and RefViews stand on a replaced copy.
	Worktrees []StoredCopyWorktree `json:"worktrees,omitempty"`
	RefViews  []string             `json:"ref_views,omitempty"`
	// Rows is absent when the counters could not answer.
	Rows *StoredRows `json:"rows,omitempty"`
}

// StoredCopyWorktree is a worktree whose view stands on a replaced copy.
type StoredCopyWorktree struct {
	CheckoutID string `json:"checkout_id"`
	RootPath   string `json:"root_path,omitempty"`
	// Dormant reports a worktree with no running build loop.
	Dormant bool `json:"dormant,omitempty"`
}

// SymbolSearchErrorStatus separates request cancellation from storage faults.
type SymbolSearchErrorStatus struct {
	Busy      uint64 `json:"busy"`
	Fatal     uint64 `json:"fatal"`
	Cancelled uint64 `json:"cancelled"`
}

// RowCounterStatus reports the per-generation row counters. Checked is set
// only by an exact status, which recounts every generation in one snapshot,
// reports the generations whose counter disagreed and repairs them.
type RowCounterStatus struct {
	Ready       bool    `json:"ready"`
	Checked     bool    `json:"checked,omitempty"`
	Generations int     `json:"generations,omitempty"`
	Drifted     int     `json:"drifted,omitempty"`
	Repaired    bool    `json:"repaired,omitempty"`
	CheckMS     float64 `json:"check_ms,omitempty"`
	// FirstDrift describes the first drifted generation, when one did.
	FirstDrift string `json:"first_drift,omitempty"`
}

// WALCheckpointStatus reports the periodic producer separately from reclaim.
// Missing capability omits this block; unobserved frame work remains explicit.
type WALCheckpointStatus struct {
	Attempts                   int64   `json:"attempts"`
	Complete                   int64   `json:"complete"`
	Incomplete                 int64   `json:"incomplete"`
	ZeroProgress               int64   `json:"zero_progress"`
	DeferredBuildLane          int64   `json:"deferred_build_lane"`
	LongestBuildLaneDeferralMS float64 `json:"longest_build_lane_deferral_ms"`
	RefusedLease               int64   `json:"refused_lease"`
	RefusedInflight            int64   `json:"refused_inflight"`
	StoodAsideReclaim          int64   `json:"stood_aside_reclaim"`
	YieldCancelled             int64   `json:"yield_cancelled"`
	Failed                     int64   `json:"failed"`
	FramesBackfilledTotal      int64   `json:"frames_backfilled_total"`
	FramesUnobserved           int64   `json:"frames_unobserved"`
	LastOKAt                   string  `json:"last_ok_at,omitempty"`
	LastOutcome                string  `json:"last_outcome"`
}

// WALReclaimStatus mirrors the store's bounded WAL-reclaim counters. Pause is
// the time the read gate was closed for a reset; ReaderWait is the time new
// reads spent waiting at it.
// WALDurationHistogramStatus is a since-store-open distribution. Bucket counts
// are disjoint so callers can subtract snapshots for a measured window.
type WALDurationHistogramStatus struct {
	Count        int64     `json:"count"`
	TotalMS      float64   `json:"total_ms"`
	MaxMS        float64   `json:"max_ms"`
	P50MS        float64   `json:"p50_ms"`
	P95MS        float64   `json:"p95_ms"`
	BucketLeMS   []float64 `json:"bucket_le_ms"`
	BucketCounts []int64   `json:"bucket_counts"`
}

type WALReclaimStatus struct {
	EditBurstWriterHold     *WALDurationHistogramStatus `json:"edit_burst_writer_hold"`
	EditBurstGateClosures   int64                       `json:"edit_burst_gate_closures"`
	DeferredEditBurst       int64                       `json:"deferred_edit_burst"`
	DeferredInteractiveRead int64                       `json:"deferred_interactive_read"`
	BulkExceptionHolds      int64                       `json:"bulk_exception_holds"`
	HardCapExceptionHolds   int64                       `json:"hard_cap_exception_holds"`

	WriterHold    WALDurationHistogramStatus `json:"writer_hold"`
	WriterWait    WALDurationHistogramStatus `json:"writer_wait"`
	PauseDrain    WALDurationHistogramStatus `json:"pause_drain"`
	PauseTruncate WALDurationHistogramStatus `json:"pause_truncate"`

	// Same since-store-open observations exposed by graph_stats. The peak is
	// a sampled lower bound and remains null until actually observed; reads
	// and WAL resets never clear it or the cancellation counters.
	CancelledWriterParked int64  `json:"cancelled_writer_parked"`
	CancelledWriteIntent  int64  `json:"cancelled_write_intent"`
	CancelledOther        int64  `json:"cancelled_other"`
	ObservedPeakWALBytes  *int64 `json:"observed_peak_wal_bytes"`
	WALPeakObserved       bool   `json:"wal_peak_observed"`
	// Background write bound: writers that waited at the write gate for a
	// reset, bound attempts that reset the log, episodes that missed, how
	// long each writer waited, and the bound itself (0: off).
	BoundParks    int64                      `json:"bound_parks"`
	BoundResets   int64                      `json:"bound_resets"`
	BoundMisses   int64                      `json:"bound_misses"`
	BoundPaced    int64                      `json:"bound_paced"`
	BoundParkWait WALDurationHistogramStatus `json:"bound_park_wait"`
	BoundBytes    int64                      `json:"bound_bytes"`

	ThresholdBytes int64 `json:"threshold_bytes"`
	Attempts       int64 `json:"attempts"`
	UrgentAttempts int64 `json:"urgent_attempts"`
	Resets         int64 `json:"resets"`
	// OpenGateResets counts resets reached without closing the read gate;
	// WriterHold* is how long the reclaim held the application writer.
	OpenGateResets   int64   `json:"open_gate_resets"`
	WriterHoldMaxMS  float64 `json:"writer_hold_max_ms"`
	WriterHoldLastMS float64 `json:"writer_hold_last_ms"`
	Deferrals        int64   `json:"deferrals"`
	Skips            int64   `json:"skips"`
	Failures         int64   `json:"failures"`
	FramesReclaimed  int64   `json:"frames_reclaimed"`
	BytesReclaimed   int64   `json:"bytes_reclaimed"`
	PauseCount       int64   `json:"pause_count"`
	PauseMaxMS       float64 `json:"pause_max_ms"`
	PauseAvgMS       float64 `json:"pause_avg_ms"`
	PauseLastMS      float64 `json:"pause_last_ms"`
	ReaderWaits      int64   `json:"reader_waits"`
	ReaderWaitMaxMS  float64 `json:"reader_wait_max_ms"`
	ReaderWaitAvgMS  float64 `json:"reader_wait_avg_ms"`
	BackoffMS        int64   `json:"backoff_ms"`
	LastOutcome      string  `json:"last_outcome,omitempty"`
	LastReason       string  `json:"last_reason,omitempty"`
	// Build-lane yield of the background checkpoints: PASSIVE attempts
	// deferred while an edit cycle held the lane, reclaim attempts refused
	// for the same reason, attempts of either kind a cycle cut short, PASSIVE
	// attempts run past the deferral bound, and reclaim attempts run despite
	// the lane because the WAL was over CeilingBytes.
	CycleDeferrals   int64 `json:"cycle_deferrals"`
	CycleRefusals    int64 `json:"cycle_refusals"`
	CycleYields      int64 `json:"cycle_yields"`
	CycleForced      int64 `json:"cycle_forced"`
	CycleCeilingRuns int64 `json:"cycle_ceiling_runs"`
	CeilingBytes     int64 `json:"ceiling_bytes,omitempty"`
	// Retirement chunks that waited for an edit-path writer to finish, and
	// the waits that ran out and proceeded.
	RetirementEditYields        int64 `json:"retirement_edit_yields"`
	RetirementEditYieldTimeouts int64 `json:"retirement_edit_yield_timeouts"`
	// Retirement chunks that waited for the reclaim with the WAL over its
	// ceiling, and the waits that ran out and proceeded; reclaim attempts
	// run inside a generation bulk window because the WAL was over the
	// ceiling.
	RetirementWaits        int64 `json:"retirement_waits"`
	RetirementWaitTimeouts int64 `json:"retirement_wait_timeouts"`
	LeaseOverrides         int64 `json:"lease_overrides"`
	// The incremental shrink: big logs reset in place, the slices that
	// shrank their file, the bytes returned, the longest slice's writer hold.
	ShrinkInPlaceResets  int64   `json:"shrink_in_place_resets"`
	ShrinkSlices         int64   `json:"shrink_slices"`
	ShrinkBytes          int64   `json:"shrink_bytes"`
	ShrinkSliceHoldMaxMS float64 `json:"shrink_slice_hold_max_ms"`
}

// RefreshWALStatus counts interactive attempts, not generations or writes.
type RefreshWALStatus struct {
	Refused int64 `json:"refused"`
	Retry   int64 `json:"retry"`
}

// BuildLaneStatus is the view-build lane's state for daemon status.
type BuildLaneStatus struct {
	RecentAttempts []indexer.BuildAttemptStatus `json:"recent_attempts,omitempty"`
	RefreshWAL     *RefreshWALStatus            `json:"refresh_wal,omitempty"`

	Open   bool `json:"open"`
	Active bool `json:"active"`
	// Holder is what holds the lane; an active lane whose builder declared
	// nothing reports Kind "undeclared". While Active is false it is the build
	// that the lane is kept for, or nil when the lane is idle.
	Holder               *BuildLaneHolderStatus `json:"holder,omitempty"`
	InteractiveQueued    int                    `json:"interactive_queued"`
	BackgroundQueued     int                    `json:"background_queued"`
	InteractiveHighWater int                    `json:"interactive_high_water"`
	BackgroundHighWater  int                    `json:"background_high_water"`
	AdmittedInteractive  uint64                 `json:"admitted_interactive"`
	AdmittedBackground   uint64                 `json:"admitted_background"`
	WaitSamples          uint64                 `json:"wait_samples"`
	WaitMaxMS            float64                `json:"wait_max_ms"`
	WaitAvgMS            float64                `json:"wait_avg_ms"`
}

// BuildLaneHolderStatus names the build holding the lane: its kind
// (checkout_cycle, dirty_chain_compaction, checkout_mutation, ...), the
// checkout it builds for, and the generation it builds over, when it has one.
type BuildLaneHolderStatus struct {
	Kind        string  `json:"kind"`
	CheckoutID  string  `json:"checkout_id,omitempty"`
	Priority    string  `json:"priority,omitempty"`
	Generation  int64   `json:"generation,omitempty"`
	SinceUnixMS int64   `json:"since_unix_ms,omitempty"`
	HeldForMS   float64 `json:"held_for_ms"`
}

// LSPRouterStatus reflects one daemon's LSP-router state for the
// daemon-status TUI / `gortex daemon status` JSON.
type LSPRouterStatus struct {
	// DefaultWorkspace is the rootURI used when callers don't supply
	// a workspace (single-repo daemons).
	DefaultWorkspace string `json:"default_workspace,omitempty"`
	// EnabledSpecs lists every spec the user opted into via
	// `.gortex.yaml`, with a flag indicating whether its command
	// resolved on PATH at boot. Pure metadata — no spawn implied.
	EnabledSpecs []LSPSpecStatus `json:"enabled_specs"`
	// ActiveProviders lists every (spec, workspace) pair currently
	// owning an alive LSP subprocess. May be empty even when several
	// specs are enabled — the router lazy-spawns on first request.
	ActiveProviders []LSPActiveProvider `json:"active_providers,omitempty"`
	// MaxAlive is the router's concurrent-provider cap; zero means
	// unbounded. Read alongside len(ActiveProviders) it says how close
	// the daemon is to LRU-evicting warm language servers.
	MaxAlive int `json:"max_alive,omitempty"`
	// Evictions counts LRU evictions since daemon start. A number that
	// climbs while the workspace set is stable means the cap is too
	// low for the repos actually being touched — every eviction is a
	// language server that will be re-spawned cold on next demand.
	Evictions uint64 `json:"evictions,omitempty"`
}

// LSPSpecStatus is one row in LSPRouterStatus.EnabledSpecs.
type LSPSpecStatus struct {
	Name      string `json:"name"`
	Available bool   `json:"available"` // command on PATH right now
	Languages string `json:"languages"` // comma-separated for readability
}

// LSPActiveProvider is one alive subprocess.
type LSPActiveProvider struct {
	Spec      string `json:"spec"`
	Workspace string `json:"workspace"`
	LastUsed  string `json:"last_used"` // RFC3339
	// InUse is the router's pin count for this provider — callers
	// currently holding it for a long operation. Nonzero means neither
	// the reaper nor the LRU evictor can reclaim it; a count stuck
	// above zero on an otherwise-idle daemon is a leaked pin.
	InUse int `json:"in_use,omitempty"`
}

// EnrichmentProgress summarizes the semantic-enrichment manager's
// per-(repo, provider) status list into the counts a status line
// needs: how many repos have finished, and which pass (if any) is
// running right now.
type EnrichmentProgress struct {
	// Running is true while at least one (repo, provider) pass is in
	// the "running" state.
	Running bool `json:"running"`
	// ReposTotal is the number of distinct repos the manager has ever
	// recorded a pass for. ReposDone is the subset of those where
	// every recorded provider has reached a terminal state (completed,
	// partial, abandoned, or failed).
	ReposTotal int `json:"repos_total"`
	ReposDone  int `json:"repos_done"`
	// Current is the in-flight pass, when Running is true.
	Current *EnrichmentCurrent `json:"current,omitempty"`
}

// EnrichmentCurrent is the one (repo, provider) enrichment pass
// currently running, with how long it has been running and (when
// known) its deadline.
type EnrichmentCurrent struct {
	Repo            string  `json:"repo"`
	Provider        string  `json:"provider"`
	ElapsedSeconds  float64 `json:"elapsed_seconds"`
	DeadlineSeconds float64 `json:"deadline_seconds,omitempty"`
}

// RuntimeStats captures Go runtime.MemStats fields users care about
// when diagnosing daemon memory: live vs reserve, GC pressure, and
// goroutine count. All byte fields are raw (not human-formatted).
type RuntimeStats struct {
	Alloc        uint64 `json:"alloc"`         // live heap allocations
	Sys          uint64 `json:"sys"`           // total bytes from OS
	HeapInuse    uint64 `json:"heap_inuse"`    // bytes in in-use spans
	HeapIdle     uint64 `json:"heap_idle"`     // bytes in idle spans (released or reserve)
	HeapReleased uint64 `json:"heap_released"` // bytes returned to OS
	StackInuse   uint64 `json:"stack_inuse"`   // goroutine stacks
	NumGC        uint32 `json:"num_gc"`        // completed GC cycles
	NumGoroutine int    `json:"num_goroutine"` // live goroutines

	// What the Go runtime cannot see. Most of a daemon's footprint can be
	// outside the Go heap: SQLite's page caches and parser allocations come
	// from C allocators, and memory-mapped store files are file pages. The
	// operating-system figures are omitted where the platform has no reader.
	RSS                 uint64 `json:"rss,omitempty"`                    // resident set now
	RSSPeak             uint64 `json:"rss_peak,omitempty"`               // lifetime maximum resident set
	PSS                 uint64 `json:"pss,omitempty"`                    // Linux proportional set: shared pages divided among sharers
	PSSFile             uint64 `json:"pss_file,omitempty"`               // file-backed part of PSS: mapped store files, executable
	Footprint           uint64 `json:"footprint,omitempty"`              // macOS physical footprint now
	FootprintPeak       uint64 `json:"footprint_peak,omitempty"`         // macOS lifetime maximum physical footprint
	SQLitePageCache     uint64 `json:"sqlite_page_cache,omitempty"`      // every SQLite connection's page cache, process-wide
	SQLitePageCachePeak uint64 `json:"sqlite_page_cache_peak,omitempty"` // lifetime maximum of the above
}

// TrigramCacheStats reports the process-wide trigram searcher cache: how
// many repos hold a built index, its estimated heap, and the ceilings it
// is held under.
type TrigramCacheStats struct {
	Live      int   `json:"live"`
	MaxLive   int   `json:"max_live"`
	Bytes     int64 `json:"bytes"`
	MaxBytes  int64 `json:"max_bytes"`
	IdleTTLMs int64 `json:"idle_ttl_ms"`
	BuildsOff bool  `json:"builds_off,omitempty"`
	Evictions int64 `json:"evictions,omitempty"`
}

// ViewsStatus is the checkout-view lifecycle census in `daemon status`.
//
// It carries counts and states, never identities: the per-worktree picture —
// which checkout, which route, which generation — is what `gortex checkouts`
// renders, and duplicating it here would make a status poll grow with the
// number of worktrees a user keeps. Read the levels here, then go there for
// the one that looks wrong.
type ViewsStatus struct {
	// Families is how many checkout families the catalog holds.
	Families int `json:"families"`
	// Checkouts counts working copies by lifecycle state, so a checkout in
	// an availability or removal grace window is visible as a level rather
	// than only as a log line.
	Checkouts map[string]int `json:"checkouts,omitempty"`
	// Coordinators is how many checkout build loops this daemon runs.
	Coordinators int `json:"coordinators"`
	// Generations counts payload generations by state.
	Generations map[string]int `json:"generations,omitempty"`
	// Leases is how many generations live views currently pin. A generation
	// cannot retire while it is leased, so this is the level to read when
	// retiring generations are not going away.
	Leases int `json:"leases"`
	// RefViews counts named views of committed state by state.
	RefViews map[string]int `json:"ref_views,omitempty"`
	// CoordinatorStartFailures is the one entry here that is not a count, and
	// it is the exception the rule above exists for: Coordinators says how many
	// build loops this daemon runs, and a census reading "three checkouts, one
	// loop" states a problem it cannot explain. Every path that starts a
	// coordinator is a background reconciliation with no caller to fail, so
	// without this the checkout that has no view has its reason stated nowhere
	// a person can read.
	//
	// It stays bounded and it stays honest about cardinality: entries exist
	// only for checkouts that have no loop AND have been tried, each is
	// retracted the moment a loop is installed, and the ordinary answer is the
	// empty one — omitted, not rendered as an empty list. A daemon whose views
	// are healthy carries exactly the payload it carried before.
	CoordinatorStartFailures []CoordinatorStartFailure `json:"coordinator_start_failures,omitempty"`
	// StorageFailures is the second exception, and it is here for the reason
	// the first one is: Generations says how much derived payload the store is
	// holding and in what state, and a generation stuck in retiring because
	// the volume is full states a problem no count beside it can explain.
	//
	// Retirement is a background pass with no caller to fail, so a store that
	// cannot delete anything looks, from every count here, exactly like a
	// store with nothing to delete. The list is bounded (one entry per
	// generation whose last maintenance attempt failed), path-free, and each
	// entry is retracted at the start of the next attempt on that generation —
	// so the ordinary answer is the absent one.
	StorageFailures []StorageFailure `json:"storage_failures,omitempty"`
	// PublicationStalls is the third exception: a checkout whose latest
	// cycles published nothing — every build torn by an editor saving faster
	// than it builds, rescheduled by a moving base, HEAD or route, or
	// failing — serves an older route, and no count here
	// says so. Bounded by checkouts, present only while a run lasts.
	PublicationStalls []PublicationStall `json:"publication_stalls,omitempty"`
	// RetirementBacklog is the deferred retirement sweep's outstanding work:
	// owed generations, how many are fenced and part-swept, how many wait
	// parked on a reference, their recorded size, the age of the eligible
	// debt and when a generation was last removed. Absent when nothing is
	// owed, parked, retiring, failed or abandoned-building.
	RetirementBacklog *RetirementBacklog `json:"retirement_backlog,omitempty"`
	// StoredCopies comes from the same listings but names generations and
	// worktrees, so the controller moves it to StorageStatus, where it is sent.
	StoredCopies []RepoStoredCopies `json:"-"`
	LiveCorpus   *StoredRows        `json:"-"`
	// Counters is the view-lifecycle metric registry flattened to series key
	// and value, zero-valued series omitted. Every label in a key comes from
	// a fixed vocabulary, so the map's size is a property of the build rather
	// than of the workload.
	Counters map[string]int64 `json:"counters,omitempty"`
}

// StorageFailure is one payload generation's last storage-maintenance failure.
//
// Like CoordinatorStartFailure it mirrors the producing type
// (store_sqlite.StorageFailure) on the wire rather than aliasing it: this
// package is the daemon PROTOCOL, and a client must be able to decode it
// without linking the graph store. The controller translates.
//
// It carries no error, no path and no SQL. The full cause stays on the
// *StorageError the failing call returned and in the daemon log; what rides on
// a status poll is the bounded sentence a person can act on.
type StorageFailure struct {
	// GenerationID names the generation whose maintenance failed. It is an
	// identity, which the counts above otherwise refuse — carried for the same
	// reason CoordinatorStartFailure carries a checkout id: a reason that does
	// not say which generation it is about cannot be acted on, and the list is
	// bounded by failures rather than by how much payload a store holds.
	GenerationID int64 `json:"generation_id"`
	// Reason is the bounded, path-free sentence the storage layer rendered.
	Reason string `json:"reason"`
}

// RetirementDebtSummary mirrors indexer.RetirementDebtSummary on the wire.
// Nodes, Edges, and IndexedBytesEstimate are omitted when Accounting is
// "unknown" and explicitly encoded as 0 when Accounting is "known" and empty.
type RetirementDebtSummary struct {
	Generations           int    `json:"generations"`
	GraphEmptyGenerations int    `json:"graph_empty_generations"`
	UnknownGenerations    int    `json:"unknown_generations"`
	SourceBytes           int64  `json:"source_bytes"`
	Nodes                 *int64 `json:"nodes,omitempty"`
	Edges                 *int64 `json:"edges,omitempty"`
	IndexedBytesEstimate  *int64 `json:"indexed_bytes_estimate,omitempty"`
	Accounting            string `json:"accounting"`
}

// RetirementBacklogAccounting holds the indexed-payload accounting fields
// embedded on RetirementBacklog. Kept behind an optional pointer so decoding a
// legacy 6-field payload from an older daemon leaves it nil rather than
// fabricating zero accounting on JSON re-encode or text rendering.
// Nodes, Edges, and IndexedBytesEstimate are omitted when Accounting is
// "unknown"; Eligible, EligibleDebt, and ParkedDebt are omitted when
// SplitAccounting is "unknown" (pre-sweep durable debt right after restart).
type RetirementBacklogAccounting struct {
	Eligible              *int                   `json:"eligible,omitempty"`
	SourceBytes           int64                  `json:"source_bytes"`
	Nodes                 *int64                 `json:"nodes,omitempty"`
	Edges                 *int64                 `json:"edges,omitempty"`
	IndexedBytesEstimate  *int64                 `json:"indexed_bytes_estimate,omitempty"`
	Accounting            string                 `json:"accounting"`
	AccountingError       string                 `json:"accounting_error,omitempty"`
	SplitAccounting       string                 `json:"split_accounting,omitempty"`
	GraphEmptyGenerations int                    `json:"graph_empty_generations"`
	UnknownGenerations    int                    `json:"unknown_generations"`
	EligibleDebt          *RetirementDebtSummary `json:"eligible_debt,omitempty"`
	ParkedDebt            *RetirementDebtSummary `json:"parked_debt,omitempty"`
}

// RetirementBacklog mirrors indexer.RetirementBacklog on the wire; the
// controller translates.
type RetirementBacklog struct {
	Generations    int     `json:"generations"`
	Retiring       int     `json:"retiring"`
	Parked         int     `json:"parked"`
	BytesEstimate  int64   `json:"bytes_estimate"`
	DebtAgeSeconds float64 `json:"debt_age_s"`
	LastRemovedAt  int64   `json:"last_removed_at"`
	*RetirementBacklogAccounting
}

// PublicationStall is one checkout's run of cycles that published nothing. It
// mirrors indexer.CheckoutPublicationStall on the wire; the controller
// translates.
type PublicationStall struct {
	CheckoutID string `json:"checkout_id"`
	// ConsecutiveNonpublishingCycles counts the cycles in a row that failed
	// or were rescheduled without routing anything since the last cycle that
	// published.
	ConsecutiveNonpublishingCycles int `json:"consecutive_nonpublishing_cycles"`
	// Since is when the run's first cycle ended (Unix seconds).
	Since int64 `json:"since"`
	// LastPublicationAgeSeconds is how long ago a cycle last published (the
	// route described the working tree, or one batch of a large working tree
	// was routed), -1 when none has since the coordinator started.
	LastPublicationAgeSeconds int64 `json:"last_publication_age_s"`
	// StallReason is torn_by_motion, route_moved, base_moved, head_moved,
	// wal_pressure, writer_turn:<phase> or failed:<class>.
	StallReason string `json:"stall_reason"`
	// ChangeSetSize is how many paths the latest build planned over the
	// parent it stood on.
	ChangeSetSize int `json:"change_set_size"`
}

// CoordinatorStartFailure is one checkout whose build loop could not be
// started, and why.
//
// It mirrors indexer.CoordinatorStartFailure on the wire rather than aliasing
// it: this package is the daemon PROTOCOL, and every other payload here is a
// plain struct that an older or newer client can decode without linking the
// indexer. The controller translates.
type CoordinatorStartFailure struct {
	// CheckoutID and RootPath name the working copy that has no view. They are
	// identities, which the block above otherwise refuses — carried here
	// because a reason that does not say WHICH checkout it is about cannot be
	// acted on, and because the list is bounded by failures rather than by the
	// number of worktrees a user keeps.
	CheckoutID string `json:"checkout_id"`
	RootPath   string `json:"root_path,omitempty"`
	// Reason is what stopped it, as the failing step stated it.
	Reason string `json:"reason"`
	// At is when the attempt failed, as a Unix timestamp on the daemon's clock.
	At int64 `json:"at"`
}

// SearchBackendStats identifies which search backend is currently
// serving queries, so users can read the `search_b` column in the
// repo breakdown with the right mental model. The store-native FTS
// index lives inside the graph store's own file and costs no heap of
// its own. "none" means the store exposes no native symbol search, so
// no text index is serving queries at all and the engine answers from
// its substring fallback.
type SearchBackendStats struct {
	Name     string `json:"name"`      // "sqlite-fts5" | "none" | "unknown"
	DocCount int    `json:"doc_count"` // indexed documents across all repos
	// DocCountKnown distinguishes "the index holds zero documents" from
	// "this backend cannot report a document count". Backends whose only
	// available figure is a since-construction Add/Remove delta leave it
	// false so renderers omit the number instead of presenting the delta
	// as a corpus size.
	DocCountKnown bool   `json:"doc_count_known,omitempty"`
	Bytes         uint64 `json:"bytes"` // approximate heap footprint
	// DiskResident marks a backend (e.g. "sqlite-fts5") that has no
	// meaningful heap footprint of its own — its index lives inside the
	// graph store's own file — and no cheap byte count is available
	// either. Rendering must not print a fabricated "heap=0 B" for it.
	DiskResident bool `json:"disk_resident,omitempty"`
	// Hybrid marks a backend whose live query path carries a vector
	// (semantic) channel alongside the text one — a restored or freshly
	// built HybridBackend. Its absence means text-only ranking; the two
	// states were indistinguishable from status before #790, which made
	// hybrid outages untriageable.
	Hybrid bool `json:"hybrid,omitempty"`
	// VectorCount is how many vectors the hybrid's vector channel can
	// serve (durable corpus or in-process index).
	VectorCount int `json:"vector_count,omitempty"`
}

// SearchSymbolsParams is the payload for ControlSearchSymbols.
// Repo (optional) limits results to one repo prefix; Limit caps the result
// count (zero defaults to a small built-in cap so unbounded calls can't
// stall the hook).
type SearchSymbolsParams struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"`
	Repo  string `json:"repo,omitempty"`
	// Path is the file or directory the probe is about. It is what lets the
	// daemon answer out of the graph that path actually reads through — a
	// worktree served by the family's automatic lane reads a composed view,
	// not the primary's corpus. Empty means "answer from the base corpus",
	// which is what every client that predates routed views sends and what
	// it still gets, field for field.
	Path string `json:"path,omitempty"`
}

// SymbolHit is one entry in SearchSymbolsResult.Hits.
type SymbolHit struct {
	Name     string `json:"name"`
	Kind     string `json:"kind,omitempty"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line,omitempty"`
}

// SearchSymbolsResult is the payload returned under Result for a
// successful ControlSearchSymbols call.
type SearchSymbolsResult struct {
	Hits []SymbolHit `json:"hits"`
	// View names the graph that answered. It is present only when the
	// request carried a Path, so an older client's response keeps the shape
	// it has always had.
	View *ProbeView `json:"view,omitempty"`
}

// Probe view kinds. They name where a path-scoped answer came from, not what
// the caller asked for — a probe never names a view.
const (
	// ProbeViewBase is the indexed corpus: the answer for a dedicated
	// checkout, for the family primary, and for any path no checkout owns.
	// A dedicated checkout is indexed into its own corpus under its own
	// repo prefix, so an exact base answer for it reads that checkout's
	// tree (see ProbeView.Exact).
	ProbeViewBase = "base"
	// ProbeViewWorktree is an automatic checkout's composed view — the
	// primary's corpus with that working copy's routed generations on top.
	ProbeViewWorktree = "worktree"
	// ProbeViewUnrouted is a registered automatic checkout with no composed
	// view yet. Nothing can answer for it truthfully, so nothing does.
	ProbeViewUnrouted = "unrouted"
)

// Probe fallback reasons. Kept to a short stable vocabulary so a caller can
// log or branch on them without parsing prose.
const (
	// FallbackViewBuilding means the checkout's route does not name both
	// generations yet.
	FallbackViewBuilding = "view_building"
	// FallbackCheckoutInaccessible means the catalog could not be read, so
	// which view serves the path is unknown.
	FallbackCheckoutInaccessible = "checkout_inaccessible"
)

// ProbeView is what a path-scoped probe answered from.
//
// Exact is the honesty bit: false says the answer came from somewhere other
// than the path's own view, and FallbackReason says why. A consumer must
// never present a fallback answer as if the path's own graph produced it.
//
// Exact=true says the answer came from the corpus that is the path's own.
// For a dedicated checkout that is the checkout's own corpus, which holds
// its uncommitted edits once its watcher has indexed them. Exact does not
// promise freshness: edits that are not indexed yet are not in the answer.
//
// An exact base answer with an empty RepoPrefix names no corpus. It is the
// answer for a path no tracked repo claims, and for a ready dedicated
// checkout whose graph has no row yet. No other view is more the path's own,
// so the answer is exact, but there is no repo to clamp a search to, and a
// path-scoped symbol probe returns no hits for it.
type ProbeView struct {
	Kind       string `json:"kind"`
	CheckoutID string `json:"checkout_id,omitempty"`
	RepoPrefix string `json:"repo_prefix,omitempty"`
	Exact      bool   `json:"exact"`
	// FallbackReason is set exactly when Exact is false.
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// FileCoverageParams is the payload for ControlFileCoverage. Path is the file
// being probed; a relative path is resolved against the daemon's own working
// directory, so callers send an absolute one.
type FileCoverageParams struct {
	Path string `json:"path"`
}

// FileCoverageResult is the payload returned under Result for a successful
// ControlFileCoverage call.
//
// Answered qualifies the negative fields only. Covered stands on its own: a
// daemon predating Answered omits the field while still reporting coverage
// truthfully, and gating the deny on it would switch enforcement off for that
// daemon's whole life.
type FileCoverageResult struct {
	Covered bool       `json:"covered"`
	Symbols int        `json:"symbols"`
	View    *ProbeView `json:"view,omitempty"`
	// Answered reports that the daemon established which graph serves Path
	// and read it. False means the rest of this struct is unknown, not
	// negative.
	Answered bool `json:"answered,omitempty"`
	// Tracked reports that a registered checkout owns Path. Answered without
	// Tracked is the verdict "this path is outside every indexed corpus".
	Tracked bool `json:"tracked,omitempty"`
	// Held reports that the serving graph holds Path at all. Held without
	// Covered is an indexed file that defines no symbols.
	Held bool `json:"held,omitempty"`
	// Excluded and Unindexable report what the walk would do with Path — how
	// a caller tells "not indexed yet" from "never will be". Unindexable is
	// any rejection, Excluded narrows it to a rule. Both stay false when no
	// indexer could answer.
	Excluded    bool `json:"excluded,omitempty"`
	Unindexable bool `json:"unindexable,omitempty"`
	// RepoState is RepoStateLoading when Path belongs to a configured repo
	// the daemon has not registered since it started, and empty otherwise.
	// Graph calls for such a repo answer repo_loading, so a coverage verdict
	// read from its persisted rows must not turn into a deny of the native
	// tool: the agent would have no read path at all. Repo names it.
	// RepoStateIdentityPending instead reports unresolved configured identities
	// without asserting ownership of Path; Repo is empty and no graph is read.
	RepoState    string `json:"repo_state,omitempty"`
	Repo         string `json:"repo,omitempty"`
	RetryStopped bool   `json:"retry_stopped,omitempty"`
	// MutationState is read_only while the current checkout's exact route has
	// refused a stale source mutation, ready when the current active route is
	// positively known without such a mark, and empty for unknown/older
	// daemons. Ready prevents a
	// legacy hook TTL from overriding a newer healthy route. Read coverage is
	// independent: indexed reads may remain available while writes refuse.
	MutationState  string `json:"mutation_state,omitempty"`
	MutationReason string `json:"mutation_reason,omitempty"`
}

// DirCoverageParams is the payload for ControlDirCoverage. Path is the
// directory being probed; callers send an absolute one.
type DirCoverageParams struct {
	Path string `json:"path"`
}

// DirCoverageResult is the payload returned under Result for a successful
// ControlDirCoverage call. HasSource settles the scope; the rest only
// qualifies a false one.
type DirCoverageResult struct {
	View *ProbeView `json:"view,omitempty"`
	// Answered reports that the daemon resolved Path to a graph and read it.
	// False means the rest of this struct is unknown, not negative.
	Answered bool `json:"answered,omitempty"`
	// Tracked reports that a registered checkout owns Path.
	Tracked bool `json:"tracked,omitempty"`
	// HasSource reports that the serving graph holds an indexed file under
	// Path.
	HasSource bool `json:"has_source,omitempty"`
	// Walked reports that the admission walk ran to completion. False makes
	// Indexable a lower bound rather than a verdict.
	Walked bool `json:"walked,omitempty"`
	// Indexable reports that the walk found a file it would claim. Without
	// HasSource that is mid-walk, not excluded — never "no source here".
	Indexable bool `json:"indexable,omitempty"`
	// RepoState, Repo, and RetryStopped mean what they mean on FileCoverageResult.
	RepoState    string `json:"repo_state,omitempty"`
	Repo         string `json:"repo,omitempty"`
	RetryStopped bool   `json:"retry_stopped,omitempty"`
}

// SymbolCallersParams is the payload for ControlSymbolCallers. Path is the
// absolute path of the file that declares Symbols.
type SymbolCallersParams struct {
	Path    string         `json:"path"`
	Symbols []CalledSymbol `json:"symbols"`
}

// CalledSymbol names a function, or a method by its bare receiver type.
type CalledSymbol struct {
	Receiver string `json:"receiver,omitempty"`
	Name     string `json:"name"`
}

// SymbolCallersResult is the payload returned under Result for a successful
// ControlSymbolCallers call.
type SymbolCallersResult struct {
	// Answered reports that the graph describing Path's own working copy was
	// read. False means Files is unknown, not empty.
	Answered bool `json:"answered,omitempty"`
	// Files holds one row per symbol and calling file, ordered by symbol and
	// then by path. Only files of Path's own repository are listed.
	Files []CallingFile `json:"files,omitempty"`
}

// CallingFile is one file that calls Symbol. Verified lists the call lines a
// language server resolved, as last indexed, so they lag a file edited since.
type CallingFile struct {
	Symbol   CalledSymbol `json:"symbol"`
	Path     string       `json:"path"`
	Verified []int        `json:"verified,omitempty"`
}

// EnrichChurnParams is the payload for ControlEnrichChurn.
//
// Path scopes the enrichment to a single tracked repo (matched by
// prefix, abs path, or "" for "every tracked repo"). Branch overrides
// the default-branch resolution — pass "origin/main" / "main" / a tag
// / a SHA. Empty Branch means the daemon picks the default branch
// from each repo's working tree.
type EnrichChurnParams struct {
	Path   string `json:"path,omitempty"`
	Branch string `json:"branch,omitempty"`
}

// EnrichChurnResult is the payload returned under Result for a
// successful ControlEnrichChurn call. Counts are summed across every
// repo that participated (typically one).
type EnrichChurnResult struct {
	Files      int    `json:"files"`
	Symbols    int    `json:"symbols"`
	Branch     string `json:"branch"`
	HeadSHA    string `json:"head_sha"`
	DurationMS int64  `json:"duration_ms"`
	// Superseded reports that a newer run of the same enricher over the same
	// corpus took the output-generation authority while this one ran. It is an
	// ORDERING statement, not a skip: the enricher stamps as it goes and had
	// written everything above before it settled, so the counts are real and
	// the call succeeded. Omitted in the ordinary case.
	Superseded bool `json:"superseded,omitempty"`
}

// EnrichReleasesParams is the payload for ControlEnrichReleases.
//
// Path scopes the enrichment to a single tracked repo (prefix or
// absolute root, "" for "every tracked repo"). Branch restricts the
// considered tags to those reachable from that branch; empty Branch
// means "every tag in the repo" — matches the legacy `analyze
// kind=releases` behaviour.
type EnrichReleasesParams struct {
	Path   string `json:"path,omitempty"`
	Branch string `json:"branch,omitempty"`
}

// EnrichReleasesResult is the payload returned under Result for a
// successful ControlEnrichReleases call. Files is the count of file
// nodes stamped with meta.added_in across every repo that
// participated.
type EnrichReleasesResult struct {
	Files      int    `json:"files"`
	Branch     string `json:"branch,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	// Superseded reports that a newer run of the same enricher over the same
	// corpus took the output-generation authority while this one ran. It is an
	// ORDERING statement, not a skip: the enricher stamps as it goes and had
	// written everything above before it settled, so the counts are real and
	// the call succeeded. Omitted in the ordinary case.
	Superseded bool `json:"superseded,omitempty"`
}

// EnrichBlameParams is the payload for ControlEnrichBlame.
//
// Path scopes the enrichment to a single tracked repo (matched by
// prefix, abs path, or "" for "every tracked repo").
type EnrichBlameParams struct {
	Path string `json:"path,omitempty"`
}

// EnrichBlameResult is the payload returned under Result for a
// successful ControlEnrichBlame call. Nodes is the count of symbol /
// file nodes stamped with meta.last_authored across every repo that
// participated.
type EnrichBlameResult struct {
	Nodes      int   `json:"nodes"`
	DurationMS int64 `json:"duration_ms"`
	// Superseded reports that a newer run of the same enricher over the same
	// corpus took the output-generation authority while this one ran. It is an
	// ORDERING statement, not a skip: the enricher stamps as it goes and had
	// written everything above before it settled, so the counts are real and
	// the call succeeded. Omitted in the ordinary case.
	Superseded bool `json:"superseded,omitempty"`
}

// EnrichCoverageSegment mirrors coverage.Segment on the wire so the
// CLI can parse the cover profile against its own filesystem (the
// profile path is relative to the caller, not the daemon) and hand the
// parsed segments to the daemon. Field shape matches coverage.Segment
// exactly.
type EnrichCoverageSegment struct {
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	NumStmt   int    `json:"num_stmt"`
	Count     int    `json:"count"`
}

// EnrichCoverageParams is the payload for ControlEnrichCoverage.
//
// Path scopes the enrichment to a single tracked repo (matched by
// prefix, abs path, or "" for "every tracked repo"). Segments are the
// pre-parsed cover-profile entries; the CLI parses the profile so the
// daemon never has to read the caller's filesystem.
type EnrichCoverageParams struct {
	Path     string                  `json:"path,omitempty"`
	Segments []EnrichCoverageSegment `json:"segments"`
}

// EnrichCoverageResult is the payload returned under Result for a
// successful ControlEnrichCoverage call. Symbols is the count of nodes
// stamped with meta.coverage_pct across every repo that participated;
// Segments echoes how many profile segments were supplied.
type EnrichCoverageResult struct {
	Symbols    int   `json:"symbols"`
	Segments   int   `json:"segments"`
	DurationMS int64 `json:"duration_ms"`
	// Superseded reports that a newer run of the same enricher over the same
	// corpus took the output-generation authority while this one ran. It is an
	// ORDERING statement, not a skip: the enricher stamps as it goes and had
	// written everything above before it settled, so the counts are real and
	// the call succeeded. Omitted in the ordinary case.
	Superseded bool `json:"superseded,omitempty"`
}

// EnrichCochangeParams is the payload for ControlEnrichCochange.
//
// Path scopes the enrichment to a single tracked repo (matched by
// prefix, abs path, or "" for "every tracked repo").
type EnrichCochangeParams struct {
	Path string `json:"path,omitempty"`
}

// EnrichCochangeResult is the payload returned under Result for a
// successful ControlEnrichCochange call. Edges is the count of
// co_change edges added across every repo that participated.
type EnrichCochangeResult struct {
	Edges      int   `json:"edges"`
	DurationMS int64 `json:"duration_ms"`
	// Superseded reports that a newer run of the same enricher over the same
	// corpus took the output-generation authority while this one ran. It is an
	// ORDERING statement, not a skip: the enricher stamps as it goes and had
	// written everything above before it settled, so the counts are real and
	// the call succeeded. Omitted in the ordinary case.
	Superseded bool `json:"superseded,omitempty"`
}

// TrackedRepoStatus is one row in StatusResponse.TrackedRepos.
type TrackedRepoStatus struct {
	Prefix string `json:"prefix"`
	Path   string `json:"path"`
	Name   string `json:"name,omitempty"`
	// Project is the GlobalConfig active-project slug — a named
	// grouping of repos in `~/.gortex/config.yaml::projects`.
	// Distinct from `WorkspaceProject` below, which is the project
	// slug from `.gortex.yaml::project`. Kept here for backwards
	// compatibility with older daemon clients that read the field.
	Project string `json:"project,omitempty"`
	// Workspace is the workspace slug stamped onto every node emitted
	// from this repo. Falls back to Prefix when no
	// `.gortex.yaml::workspace` is declared. Two repos that share a
	// Workspace pair their contracts as one logical service.
	Workspace string `json:"workspace,omitempty"`
	// WorkspaceProject is the project slug — the soft sub-boundary
	// inside Workspace. Falls back to Prefix when no
	// `.gortex.yaml::project` is declared.
	WorkspaceProject string          `json:"workspace_project,omitempty"`
	Ref              string          `json:"ref,omitempty"`
	Files            int             `json:"files"`
	Nodes            int             `json:"nodes"`
	Edges            int             `json:"edges"`
	LastIndex        int64           `json:"last_index_unix"`
	Memory           MemoryBreakdown `json:"memory"`
	// Missing is true when Path no longer names a directory on disk —
	// the checkout was deleted, renamed, or unmounted while the entry
	// stayed in `~/.gortex/config.yaml`. Such a repo can never be
	// re-indexed, so it is reported rather than silently carried.
	Missing bool `json:"missing,omitempty"`
	// Removing is true from the accepted untrack until the last row of the
	// index is gone.
	Removing bool `json:"removing,omitempty"`
	// Unloaded is true for a repo that is registered in the tracked-repo
	// config but that the daemon holds no index for — typically because
	// startup could not index it (its path had already been deleted).
	// The row is synthesised from the config registry so `daemon status`
	// and `gortex repos` report the same inventory instead of one view
	// dropping a repo the other still lists. Counts are zero.
	Unloaded bool `json:"unloaded,omitempty"`
	// Loading is true when the repo is configured and its path exists, but
	// the daemon has not finished warmup, so its index is not loaded yet.
	// Unloaded remains true so older clients keep their existing behaviour.
	Loading bool `json:"loading,omitempty"`
	// LoadState is RepoStateFailed or RepoStateMissing when the repo's load
	// ended without registering it, with LoadReason saying why. Unless
	// RetryStopped is true, the daemon retries such a load in the background.
	// Empty otherwise.
	LoadState    string `json:"load_state,omitempty"`
	LoadReason   string `json:"load_reason,omitempty"`
	RetryStopped bool   `json:"retry_stopped,omitempty"`
	// Rebuilding is true while warmup runs a whole-repo re-track of a loading
	// repo; the Rebuild fields are that rebuild's own progress. Loading stays
	// true so older clients keep their existing behaviour.
	Rebuilding        bool   `json:"rebuilding,omitempty"`
	RebuildPhase      string `json:"rebuild_phase,omitempty"`
	RebuildPercent    int    `json:"rebuild_percent,omitempty"`
	RebuildFilesDone  int    `json:"rebuild_files_done,omitempty"`
	RebuildFilesTotal int    `json:"rebuild_files_total,omitempty"`
	ErrorCode         string `json:"error_code,omitempty"`
	OwnerPath         string `json:"owner_path,omitempty"`
	OwnerState        string `json:"owner_state,omitempty"`
	// State is RepoStateFailed for an unloaded repository whose load ended
	// without registering it, with StateReason saying why. Empty otherwise.
	State       string `json:"state,omitempty"`
	StateReason string `json:"state_reason,omitempty"`
	// File indexing health includes unresolved failures and ledger read errors.
	IndexHealthError string `json:"index_health_error,omitempty"`
	FailedFiles      int    `json:"failed_files,omitempty"`
	UnreadableFiles  int    `json:"unreadable_files,omitempty"`
	IndexDegraded    bool   `json:"index_degraded,omitempty"`
	// File watcher liveness for this repository. WatchMode is "live", "poller",
	// "poller_permanent", or "failed" when a watcher is attached.
	// WatcherFallback is true while the adaptive poller is covering for a
	// temporarily unavailable native watcher and clears once background retry
	// promotes the repository back to live watching. Permanent slow-mount
	// pollers ("poller_permanent") leave WatcherFallback false.
	WatchMode                string `json:"watch_mode,omitempty"`
	WatcherFallback          bool   `json:"watcher_fallback,omitempty"`
	WatcherFallbackReason    string `json:"watcher_fallback_reason,omitempty"`
	WatcherFallbackSinceUnix int64  `json:"watcher_fallback_since_unix,omitempty"`
	WatcherRetryCount        int    `json:"watcher_retry_count,omitempty"`
	WatcherNextRetryUnix     int64  `json:"watcher_next_retry_unix,omitempty"`
	// StrictRelationFallbackReason explains why strict relation reads need
	// full checks even when the file watcher is live.
	StrictRelationFallbackReason string `json:"strict_relation_fallback_reason,omitempty"`
	// RestampState reports an outstanding workspace/project re-stamp for this
	// repository: "restamping" while a background re-stamp/re-index is running
	// or queued for retry, "failed" when re-stamping failed without recovery,
	// or empty when the repository's workspace/project stamps are current.
	// Read by `gortex repos` to annotate the FRESHNESS column.
	RestampState string `json:"restamp_state,omitempty"`
}

// WorkspaceSummary aggregates per-workspace stats so `gortex daemon
// status` can render a "workspaces" block above the per-repo table.
// Reflects the workspace hard boundary: counts roll up across every
// repo declaring the same workspace slug.
type WorkspaceSummary struct {
	Slug     string   `json:"slug"`
	Repos    []string `json:"repos"`
	Projects []string `json:"projects"`
	Files    int      `json:"files"`
	Nodes    int      `json:"nodes"`
	Edges    int      `json:"edges"`
}

// MCPSessionStatus is one row in the sessions list. Reports the
// per-client state the daemon tracks: connection time, current cwd
// (used by the router for cwd-based workspace resolution), and the
// remote agent identifier when the client supplied one in MCP's
// `clientInfo`.
type MCPSessionStatus struct {
	// ID is StatusSessionID of the session id, never the id itself.
	ID            string `json:"id"`
	Cwd           string `json:"cwd,omitempty"`
	ClientName    string `json:"client_name,omitempty"`
	ClientVersion string `json:"client_version,omitempty"`
	ConnectedSecs int64  `json:"connected_secs"`
}

// ConfiguredServerStatus is one row in the servers list, mirroring a
// `~/.gortex/servers.toml::[[server]]` entry plus a "this is us"
// flag set when Slug equals the daemon's local slug.
type ConfiguredServerStatus struct {
	Slug       string   `json:"slug"`
	URL        string   `json:"url"`
	Default    bool     `json:"default,omitempty"`
	Local      bool     `json:"local,omitempty"`
	Workspaces []string `json:"workspaces,omitempty"`
	HasAuth    bool     `json:"has_auth,omitempty"`
}

// MemoryBreakdown is a per-repo memory estimate split across the
// data structures that dominate the daemon's footprint. All values
// are approximate — exact accounting would require walking Go's
// heap, which is too expensive for a status call. See the individual
// estimators (graph.RepoMemoryEstimate, search.BackendSize,
// search.VectorBackend.SizeBytes) for methodology.
type MemoryBreakdown struct {
	NodesBytes   uint64 `json:"nodes_bytes"`
	EdgesBytes   uint64 `json:"edges_bytes"`
	SearchBytes  uint64 `json:"search_bytes"`
	VectorsBytes uint64 `json:"vectors_bytes"`
	TotalBytes   uint64 `json:"total_bytes"`
}

// WriteJSONLine writes v as one JSON object followed by a newline. The
// daemon protocol is newline-delimited JSON (NDJSON) so we can scan it
// cheaply with bufio.Scanner.
func WriteJSONLine(w io.Writer, v any) error {
	buf, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	buf = append(buf, '\n')
	_, err = w.Write(buf)
	return err
}
