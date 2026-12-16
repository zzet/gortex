package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/pathkey"
)

// mcpDispatcher routes MCP JSON-RPC frames from daemon sessions to the
// shared *gortexmcp.Server. Every frame returns through
// MCPServer.HandleMessage, which is the public entry point the
// mark3labs/mcp-go library exposes for non-stdio embeddings.
//
// Session isolation is handled by threading the daemon-assigned session
// ID into ctx via gortexmcp.WithSessionID before HandleMessage runs.
// Tool handlers resolve per-client state through Server.sessionFor(ctx).
type mcpDispatcher struct {
	// checkoutCWDProbe preserves discovery errors across the daemon admission
	// boundary. Nil delegates to the server's checked checkout resolver.
	checkoutCWDProbe func(context.Context, string) (bool, error)
	srv              *gortexmcp.Server
	multiIndexer     *indexer.MultiIndexer
	logger           *zap.Logger
	// router is held behind an atomic.Pointer so ControlProxy can
	// publish a freshly-built (or torn-down) router live without
	// racing a concurrent dispatch read.
	router atomic.Pointer[daemon.Router]
	// decision is the shared peek→route→outcome helper; it reads the
	// router through the atomic accessor so a live swap is reflected.
	decision *daemon.ProxyDecision
	// loggedUntracked records session IDs for which the "cwd not covered"
	// diagnostic has already been emitted, so it fires once per session
	// rather than on every frame. Cleared in SessionEnded.
	loggedUntracked sync.Map
	// loadingSessions maps a session ID to the repository its initialize
	// reported as loading, so that session is told once the repository is
	// ready. Instructions cannot be refreshed after initialize; the message is
	// the only in-session signal. Cleared on notify and in SessionEnded.
	loadingSessions sync.Map
}

// cwdAdmissionState is the complete result of the shared MCP/REST cwd gate.
// The response, when non-nil, is a JSON-RPC frame so the MCP path can return it
// directly and the REST adapter can translate its transport envelope.
type cwdAdmissionState struct {
	admissionErr       error
	pending            *repoPendingAdmission
	terminalFamilyLoad []indexer.RepoLoad
	untracked          bool
	response           []byte
}

func newMCPDispatcher(srv *gortexmcp.Server, mi *indexer.MultiIndexer, logger *zap.Logger) *mcpDispatcher {
	if logger == nil {
		logger = zap.NewNop()
	}
	d := &mcpDispatcher{srv: srv, multiIndexer: mi, logger: logger}
	d.decision = daemon.NewProxyDecision(func() *daemon.Router { return d.router.Load() })
	if srv != nil {
		// Calls the daemon ends before a tool handler runs (busy refusals,
		// lifetimes spent in the queue) join the server's per-tool latency
		// rows. The newest dispatcher's server owns the process-wide sink.
		daemon.SetMCPToolOutcomeSink(srv.RecordDaemonToolOutcome)
		logger.Debug("daemon: mcp tool-call budgets",
			zap.Duration("default", daemon.DefaultMCPToolCallTimeout),
			zap.Duration("long", daemon.MCPLongToolCallTimeout()))
	}
	return d
}

// SetRouter wires the hybrid-read router into the daemon's MCP
// dispatch. With a router set, tools/call frames carrying
// a `workspace` arg or a session cwd that resolves to a non-local
// server are proxied; all other frames flow through the local
// MCPServer.HandleMessage path unchanged.
func (d *mcpDispatcher) SetRouter(r *daemon.Router) { d.router.Store(r) }

// Router returns the currently-wired router (or nil). Exposed so the
// HTTP-side Streamable transport can share the same router instance
// without rebuilding it from servers.toml a second time.
func (d *mcpDispatcher) Router() *daemon.Router { return d.router.Load() }

// DispatchClass lowers facade calls through the same immutable registry used
// by execution, before either daemon transport acquires admission capacity.
func (d *mcpDispatcher) DispatchClass(name string, arguments map[string]any) daemon.MCPDispatchClass {
	if d.srv == nil {
		class, _ := daemon.ToolDispatchClass(name)
		return class
	}
	return d.srv.DispatchClass(name, arguments)
}

// ToolBudget lowers facade calls through the same registry as DispatchClass,
// so the daemon socket starts a long call's lifetime with the long budget.
func (d *mcpDispatcher) ToolBudget(name string, arguments map[string]any) daemon.MCPToolBudget {
	if d.srv == nil {
		return daemon.ToolBudget(name, arguments)
	}
	return d.srv.ToolBudget(name, arguments)
}

// Dispatch implements daemon.MCPDispatcher. It hands the raw JSON-RPC
// frame to MCPServer.HandleMessage and returns the response bytes.
// Empty return value means the client sent a notification (no response).
//
// The session ID from the daemon connection is attached to ctx via
// gortexmcp.WithSessionID so tool handlers reach per-session state
// through sessionFor(ctx) rather than the shared default. This is what
// keeps client A's recent-activity separate from client B's.
func (d *mcpDispatcher) Dispatch(ctx context.Context, sess *daemon.Session, frame []byte) ([]byte, error) {
	if d.srv == nil || d.srv.MCPServer() == nil {
		return nil, fmt.Errorf("mcp dispatcher: no server attached")
	}

	// Fast-path reject untracked cwds. Returns a structured JSON-RPC
	// error the agent can surface in chat ("run `gortex track .`")
	// rather than a silent wrong-result. Skipped when the session has
	// no cwd (the CLI and test harnesses don't set one), so control-
	// flow paths keep working unchanged. With a multi-server router
	// wired, a cwd that resolves to a remote workspace via the roster
	// also counts as reachable — otherwise the cwd-walk priority
	// chain in RouteForCwd would be dead code from the dispatcher's
	// perspective.
	// Method-aware untracked gate (F4): a tracked cwd is REQUIRED only for
	// tools/call — that's the frame that needs the graph. initialize and
	// tools/list flow through so the MCP handshake SURVIVES an untracked cwd:
	// initialize returns the inactive-instructions variant (run `gortex track`)
	// and tools/list keeps the full list (see rewriteUntrackedResponse),
	// instead of a connection-poisoning errored initialize. Only tools/call is
	// refused (with the structured not-tracked error the agent can act on).
	// A cwd in a configured repository that is not registered yet is not
	// untracked: see pendingRepoRefusal.
	// Discovery needs the calling CWD for its scope authorization, but binding
	// a client session must wait until admission has succeeded.
	// A client that moved directory mid-session (a host entering a linked
	// worktree without restarting its MCP server) reports where it is now in
	// `params._meta.cwd`; record it before anything resolves against the CWD.
	// The frame's own stamp wins over the session's recorded value, so a
	// concurrent frame stamped elsewhere cannot move this one mid-dispatch.
	sess.SetLiveCWD(peekFrameClientCWD(frame))
	cwd := requestCWD(sess, frame)
	ctx = gortexmcp.WithSessionID(ctx, sess.ID)
	ctx = gortexmcp.WithSessionCWD(ctx, cwd)
	// Every frame here comes from an MCP client (socket or Streamable HTTP),
	// so the default tool surface must not hinge on whether its initialize
	// carried a clientInfo.name.
	ctx = gortexmcp.WithClientConnection(ctx)
	switch sess.Role {
	case daemon.RoleOperator:
		ctx = gortexmcp.WithOperatorRole(ctx)
	case daemon.RoleHook:
		ctx = gortexmcp.WithHookRole(ctx)
	}
	admission := d.admitCWD(ctx, sess, cwd, frame)
	if admission.response != nil {
		return admission.response, nil
	}
	admissionErr := admission.admissionErr
	pending := admission.pending
	terminalFamilyLoad := admission.terminalFamilyLoad
	untracked := admission.untracked
	if untracked {
		d.logUncoveredCWDOnce(sess)
	}
	if untracked && peekFrameMethod(frame) == "tools/call" && !untrackedBootstrapCall(frame) {
		return d.notTrackedError(sess, frame), nil
	}

	// Carry the session's cwd so MCP tool handlers can resolve — and
	// enforce — the workspace boundary for this session. Without this
	// every query runs against the whole multi-workspace graph and a
	// session in workspace A can see workspace B's nodes.
	// Run session-aware: attaching the connected client session (wired
	// by SessionStarted) lets mcp-go's initialize handler mark it
	// initialized — the gate SendNotificationToAllClients applies
	// before delivering tools/list_changed and other pushes.
	ctx = d.srv.WithClientSession(ctx, sess.ID)

	// Relay the client-forwarded tool-surface preference (GORTEX_TOOLS /
	// --tools of the proxy) so the MCP server resolves THIS session's
	// effective preset authoritatively — the daemon serves a shared graph,
	// so a per-client preset only applies if the client's choice reaches
	// the server. No-op when the client forwarded no preference.
	d.srv.NoteSessionToolPolicy(sess.ID, sess.ToolSpec, sess.ToolMode)

	// Identify the MCP client. The handshake's ClientName is the
	// proxy's env-var-based guess (often "unknown" when no known env
	// var matched). The MCP `initialize` request carries the
	// authoritative `clientInfo.name` and `clientInfo.version`, so we
	// snoop it here and overwrite the session metadata. Subsequent
	// status calls then show "claude-code 1.0.42" instead of
	// "unknown".
	d.maybeSnoopInitialize(sess, frame)

	// For tools/call frames carrying a workspace scope or a cwd that
	// routes elsewhere, the daemon
	// proxies to the right server instead of running locally. Other
	// frames (initialize, tools/list, notifications) flow through
	// the local MCPServer below; routing them across a federation
	// would change semantics that are intentionally machine-local.
	// A session in a repository that is still loading is local by definition:
	// the router must not hand its admitted calls to whatever server a
	// workspace roster names.
	if d.router.Load() != nil && pending == nil {
		if proxied, ok := d.tryProxyToolCall(ctx, sess, frame); ok {
			return proxied, nil
		}
	}

	if refused := d.bulkQueryRefusal(ctx, sess, frame); refused != nil {
		return refused, nil
	}

	// Promote-on-demand: a tools/call naming a deferred tool (one held out of
	// the eager tools/list under the defer-mode surface) would otherwise return
	// "tool not found" — the underlying MCP server only knows live tools until
	// tools_search promotes them. A direct call by name (the CLI's `gortex call`
	// and the curated `gortex` verbs reach the daemon this way) promotes it
	// first, so a known tool name is reachable without a discovery round-trip.
	// tools_search stays the discovery path. Check the effective session surface
	// before touching the process-global lazy registry: otherwise a facade-v1
	// client hard-calling a hidden legacy name could promote it (and emit
	// list_changed) before the MCP surface filter rejected the call.
	if name := peekFrameToolName(frame); name != "" {
		if d.srv.IsToolEnabledForSession(ctx, name) {
			newly := d.srv.EnsureToolPromotedForSession(ctx, name)
			// Record only permitted calls to deferred/learned tools so a rejected
			// hidden call cannot refresh learned-surface state.
			d.srv.NoteToolUse(name, cwd, newly)
			// Promotion alone is not enough: mcp-go re-applies the tools/list
			// filter to the requested tool at call time and reports a filtered
			// tool as "not found". Mark the call as authorized so the surface
			// filter recognises that probe (see WithAuthorizedToolCall); the
			// per-call gate inside the handler still decides the outcome.
			ctx = gortexmcp.WithAuthorizedToolCall(ctx, name)
		}
	}

	// HandleMessage returns either a JSONRPCResponse, a JSONRPCError, or
	// nil (the message was a notification). It never panics on malformed
	// JSON — it returns a JSON-RPC parse-error frame instead.
	reply := d.srv.MCPServer().HandleMessage(ctx, json.RawMessage(frame))
	if reply == nil {
		return nil, nil
	}

	out, err := json.Marshal(reply)
	if err != nil {
		d.logger.Warn("dispatch: marshal reply failed",
			zap.String("session_id", daemon.StatusSessionID(sess.ID)), zap.Error(err))
		return nil, fmt.Errorf("marshal reply: %w", err)
	}
	// For an untracked cwd, rewrite the surviving initialize response into
	// its inactive variant: the agent gets the actionable "run gortex track"
	// instructions. tools/list is left whole.
	if untracked {
		out = rewriteUntrackedResponse(peekFrameMethod(frame), out, cwd, d.familyRoots(), terminalFamilyLoad...)
	}
	if admissionErr != nil {
		out = rewriteMCPAdmissionInstructions(peekFrameMethod(frame), out, d.srv.CheckoutAdmissionInstructionsFor(ctx, cwd, admissionErr))
	}
	if pending != nil && pending.familyInstructions != "" {
		out = rewriteMCPAdmissionInstructions(peekFrameMethod(frame), out, pending.familyInstructions)
	}
	if pending != nil {
		d.notePendingRepoSession(sess, peekFrameMethod(frame), pending.load)
	}
	return out, nil
}

// admitCWD classifies one request before either transport can route or touch a
// store. Both MCP and REST call this method so bootstrap exceptions and the
// loading, checkout-family, admission-error and untracked refusal classes stay
// identical.
func (d *mcpDispatcher) admitCWD(ctx context.Context, sess *daemon.Session, cwd string, frame []byte) cwdAdmissionState {
	reachable, admissionErr := d.cwdReachableChecked(ctx, cwd)
	// A configured repository the registry does not hold yet is neither
	// tracked nor untracked: it is loading, or its load ended without
	// registering it. It gets its own answers below, never the untracked
	// "run gortex track" ones.
	var pending *repoPendingAdmission
	if errors.As(admissionErr, &pending) {
		admissionErr = nil
	}
	var terminalFamilyLoad []indexer.RepoLoad
	if pending != nil && pending.load.State.Unavailable() && agents.PendingAutomaticCheckout(cwd, d.familyRoots()) {
		terminalFamilyLoad = []indexer.RepoLoad{pending.load}
		pending = nil // still unadmitted; only the guidance/refusal classification changes
	}
	untracked := cwd != "" && !reachable && admissionErr == nil && pending == nil
	state := cwdAdmissionState{
		admissionErr:       admissionErr,
		pending:            pending,
		terminalFamilyLoad: terminalFamilyLoad,
		untracked:          untracked,
	}
	if admissionErr != nil && !checkoutAdmissionMetadataMethod(peekFrameMethod(frame)) {
		state.response = checkoutAdmissionError(cwd, frame, admissionErr)
		return state
	}
	if cwd != "" && !reachable && admissionErr == nil && d.bootstrapTracksOwnFamilyRoot(cwd, frame) {
		state.response = d.familyDiscoveryRefusal(cwd, frame, "family_member")
		return state
	}
	if pending != nil {
		if response := d.pendingRepoRefusal(sess, frame, pending); response != nil {
			state.response = response
			return state
		}
	}
	if untracked && peekFrameMethod(frame) == "tools/call" && !untrackedBootstrapCall(frame) {
		state.response = d.notTrackedError(sess, frame)
	}
	return state
}

// restCWDAdmission adapts the shared JSON-RPC admission result to the legacy
// REST response shape. A successful loading-only response (currently
// index_health) keeps its normal 200 result; refusals become StructuredError.
func (d *mcpDispatcher) restCWDAdmission(ctx context.Context, cwd, toolName string, arguments map[string]any) (int, []byte, bool) {
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": arguments,
		},
	})
	if err != nil {
		return 0, nil, false
	}
	state := d.admitCWD(ctx, &daemon.Session{CWD: cwd}, cwd, frame)
	if state.response == nil {
		return 0, nil, false
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	if json.Unmarshal(state.response, &envelope) != nil {
		return 0, nil, false
	}
	if envelope.Error == nil {
		return http.StatusOK, envelope.Result, true
	}
	data := envelope.Error.Data
	code := gortexmcp.ErrorCode(fmt.Sprint(data["error_code"]))
	retriable, _ := data["retryable"].(bool)
	delete(data, "error_code")
	delete(data, "retryable")
	body, marshalErr := json.Marshal(gortexmcp.StructuredError{
		ErrorCode: code,
		Message:   envelope.Error.Message,
		Retriable: retriable,
		Data:      data,
	})
	if marshalErr != nil {
		return 0, nil, false
	}
	status := http.StatusServiceUnavailable
	if code == gortexmcp.ErrCodeRepoNotTracked {
		status = http.StatusBadRequest
	}
	return status, body, true
}

// peekFrameClientCWD returns the client's current working directory from a
// frame's `params._meta.cwd`, or "" when the frame carries none. The stdio
// proxy stamps it on every tools/call so a host that changes directory
// mid-session keeps its session routed to the checkout it is working in.
func peekFrameClientCWD(frame []byte) string {
	var peek struct {
		Params struct {
			Meta struct {
				CWD string `json:"cwd"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &peek) != nil {
		return ""
	}
	return strings.TrimSpace(peek.Params.Meta.CWD)
}

// requestCWD is the directory one frame resolves against: its own
// `_meta.cwd` stamp when valid, else the session's effective CWD. Every
// helper serving that frame reads it here, so admission, routing and
// refusal text agree even while other frames on the session move it.
func requestCWD(sess *daemon.Session, frame []byte) string {
	if cwd := daemon.NormalizeClientCWD(peekFrameClientCWD(frame)); cwd != "" {
		return cwd
	}
	return sess.EffectiveCWD()
}

// peekFrameMethod extracts the JSON-RPC method from a raw frame, or "" when it
// can't be parsed (a malformed frame the server below will reject anyway).
func peekFrameMethod(frame []byte) string {
	var peek struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(frame, &peek)
	return peek.Method
}

// peekFrameToolName returns the tool name of a tools/call frame, or "" when the
// frame is not a tools/call or can't be parsed. Used to promote a deferred tool
// on demand before local dispatch (see Dispatch).
func peekFrameToolName(frame []byte) string {
	var peek struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &peek) != nil || peek.Method != "tools/call" {
		return ""
	}
	return peek.Params.Name
}

// untrackedBootstrapCall permits only the two facade calls that can explain or
// repair an uncovered cwd. Every graph-backed call remains fail-closed.
func untrackedBootstrapCall(frame []byte) bool {
	var peek struct {
		Method string `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &peek) != nil || peek.Method != "tools/call" {
		return false
	}
	switch peek.Params.Name {
	case "capabilities":
		return true
	case "track_repository", "index_repository":
		// The legacy-surface equivalents of workspace_admin(track). A
		// client on the legacy surface could otherwise see the repair
		// advice in the initialize instructions and have no tool able
		// to carry it out.
		return true
	case "workspace_admin":
		return strings.EqualFold(strings.TrimSpace(fmt.Sprint(peek.Params.Arguments["operation"])), "track")
	}
	return false
}

// rewriteUntrackedResponse swaps a successful initialize response for its
// untracked-cwd variant. tools/list is deliberately preserved so facade clients
// can discover capabilities and workspace_admin.track without reconnecting;
// every other tools/call remains blocked by Dispatch until tracking succeeds.
func rewriteUntrackedResponse(method string, out []byte, cwd string, roots []string, terminalLoad ...indexer.RepoLoad) []byte {
	if len(out) == 0 {
		return out
	}
	var resp map[string]any
	if json.Unmarshal(out, &resp) != nil {
		return out
	}
	result, ok := resp["result"].(map[string]any)
	if !ok {
		return out // an error response or non-object result — leave it
	}
	if method != "initialize" && method != "server/discover" {
		return out
	}
	if agents.PendingAutomaticCheckout(cwd, roots) {
		if len(terminalLoad) > 0 {
			result["instructions"] = gortexmcp.ServerInstructionsPendingFamilyLoad(cwd, terminalLoad[0], roots...)
		} else {
			result["instructions"] = gortexmcp.ServerInstructionsPendingAutomaticCheckout(cwd, roots...)
		}
	} else {
		result["instructions"] = gortexmcp.ServerInstructionsUntracked(cwd, roots...)
	}
	resp["result"] = result
	if rewritten, mErr := json.Marshal(resp); mErr == nil {
		return rewritten
	}
	return out
}

// SessionStarted implements daemon.SessionStartedHook: register the
// connection as a live mcp-go client session so server-initiated
// notifications (tools/list_changed after a tools_search promotion,
// graph_invalidated, diagnostics pushes, ...) reach this client over
// the socket. Best-effort — on failure the session still works
// request/response, it just misses pushes.
func (d *mcpDispatcher) SessionStarted(sess *daemon.Session, write func([]byte) error) {
	if d.srv == nil || sess == nil {
		return
	}
	if err := d.srv.ConnectSession(sess.ID, write); err != nil {
		d.logger.Warn("daemon: notification session unavailable",
			zap.String("session_id", daemon.StatusSessionID(sess.ID)), zap.Error(err))
	}
}

// SessionEnded implements daemon.SessionEndedHook. When a proxy
// disconnects, unregister its notification session and drop its entry
// from the MCP server's session map so idle per-session state doesn't
// accumulate for the daemon's lifetime.
func (d *mcpDispatcher) SessionEnded(sess *daemon.Session) {
	if sess == nil {
		return
	}
	if d.srv != nil {
		d.srv.DisconnectSession(sess.ID)
		d.srv.ReleaseSession(sess.ID)
	}
	d.loggedUntracked.Delete(sess.ID)
	d.loadingSessions.Delete(sess.ID)
}

// cwdReachable reports whether a session cwd has any chance of
// being served by this daemon — locally or remotely. The local arm
// is isCWDTracked. The remote arm consults the router so a cwd
// whose .gortex.yaml::workspace is hosted by a server in
// servers.toml is treated as reachable; the call will be proxied by
// tryProxyToolCall later in Dispatch. Without this, the cwd-walk
// priority chain in RouteForCwd would never trigger from the MCP
// path because the cwd-tracked guard rejects first.
//
// Reachable when:
//   - cwd is empty (no opinion — control-style sessions),
//   - cwd is inside a locally tracked repo,
//   - cwd is a registered checkout of a tracked family,
//   - or the router resolves cwd to a known workspace via an
//     explicit signal: scope-override, .gortex.yaml::workspace, or a
//     server's declared workspaces / cached roster.
//
// The "default-server fall-through" case is intentionally NOT
// treated as reachable: a cwd that nobody claims would otherwise
// silently route to whatever server happens to be marked default
// in servers.toml, which is the same wrong-result class
// repo_not_tracked is meant to prevent.
func (d *mcpDispatcher) cwdReachable(ctx context.Context, cwd string) bool {
	reachable, err := d.cwdReachableChecked(ctx, cwd)
	return err == nil && reachable
}

// A failed discovery must not expose graph data or accept source/configuration
// mutations. Keep only the connection and stable capability metadata available.
func checkoutAdmissionMetadataMethod(method string) bool {
	switch method {
	case "initialize", "server/discover", "subscriptions/listen", "tools/list", "ping":
		return true
	default:
		return strings.HasPrefix(method, "notifications/")
	}
}

func checkoutAdmissionFailure(err error) (code string, retryable bool) {
	return gortexmcp.CheckoutAdmissionFailure(err)
}

func checkoutAdmissionError(cwd string, inbound []byte, err error) []byte {
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(inbound, &req)
	code, retryable := checkoutAdmissionFailure(err)
	data := map[string]any{"error_code": code, "path": cwd, "retryable": retryable}
	// A pending discovery names the checkout root it applies to, so a caller
	// can tell one pending worktree from an unavailable daemon.
	var pending *indexer.CheckoutDiscoveryPendingError
	if errors.As(err, &pending) {
		data["family"], data["reason"], data["state"] = pending.Family, pending.Reason, "discovery_pending"
		if pending.Root != "" {
			data["path"] = pending.Root
		}
	}
	var unsafeCWD *gortexmcp.UnsafeCWDAdmissionError
	if errors.As(err, &unsafeCWD) {
		data["reason"] = unsafeCWD.Reason
		data["remedy"] = "start the session in a repository or a workspace folder"
	}
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"error": map[string]any{
			"code":    -32000,
			"message": "checkout discovery unavailable: " + err.Error(),
			"data":    data,
		},
	})
	return out
}

func rewriteMCPAdmissionInstructions(method string, out []byte, instructions string) []byte {
	if method != "initialize" && method != "server/discover" {
		return out
	}
	var reply map[string]any
	if json.Unmarshal(out, &reply) != nil {
		return out
	}
	result, ok := reply["result"].(map[string]any)
	if !ok {
		return out
	}
	result["instructions"] = instructions
	updated, marshalErr := json.Marshal(reply)
	if marshalErr != nil {
		return out
	}
	return updated
}

func (d *mcpDispatcher) cwdReachableChecked(ctx context.Context, cwd string) (bool, error) {
	if cwd == "" {
		return true, nil
	}
	if d.registeredCWDReachable(cwd) {
		return true, nil
	}
	// Workspace-root fallback: a cwd that CONTAINS tracked repos — an
	// agent opened at the root above its repos — is reachable when
	// either resolution binds it, and it MUST be the same pair
	// sessionScope applies later, or the gate admits sessions the scope
	// blanks out (silent zeros) and refuses ones it could serve.
	//
	// ScopeForCWD binds only when the contained repos agree on one
	// workspace slug, because a session scope is a single slug.
	// ContainedReposScope needs no agreement: it binds to the contained
	// repo SET, which is a filesystem fact and strictly narrower than
	// any slug. Two unrelated repos under one parent are the common
	// shape — each is its own workspace by default — and refusing them
	// left the session with no working call and a remedy (`gortex track
	// <parent>`) that would have indexed every child a second time.
	if d.multiIndexer != nil {
		// Configured but not registered yet: warmup has not reached the
		// repository, or its load ended without registering it. Decided
		// before the checkout and router arms, so a worktree of a loading
		// primary is not told to reconcile and a loading cwd never takes the
		// router's path. Lock-free; reads no store.
		if rec, pending := d.multiIndexer.PendingRepoForPath(cwd); pending {
			return false, &repoPendingAdmission{load: rec}
		}
	}
	// Checkout fallback: a git worktree of a tracked family is a directory
	// the repository registry never covers, so neither arm above sees it —
	// yet the view catalog binds it to the family's primary and sessionScope
	// resolves it through the same lookup. Refusing it here made that arm
	// unreachable and left every worktree session with repo_not_tracked and a
	// remedy that would have indexed the worktree as a second repository.
	probe := d.checkoutCWDProbe
	if probe == nil && d.srv != nil {
		probe = d.srv.CheckoutServesCWDChecked
	}
	if probe != nil {
		reachable, err := probe(ctx, cwd)
		if err != nil || reachable {
			return err == nil && reachable, err
		}
	}
	if rtr := d.router.Load(); rtr != nil {
		lookup := rtr.LookupForCwd(cwd, "")
		switch lookup.Source {
		case "scope-override", "config-yaml", "roster":
			return true, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if d.multiIndexer != nil {
		if rec, classified := d.multiIndexer.RepoLoadAdmissionForPath(cwd); classified {
			if rec.State.Ready() {
				// Registration can publish during the probes above. The load table is
				// identity evidence, not graph authority: recheck ordinary scope once.
				if d.registeredCWDReachable(cwd) {
					return true, nil
				}
				if probe != nil {
					reachable, err := probe(ctx, cwd)
					if err != nil || reachable {
						return err == nil && reachable, err
					}
				}
				if reason := indexer.UnsafeIndexRootReason(cwd); reason != "" {
					return false, &gortexmcp.UnsafeCWDAdmissionError{
						Path:   cwd,
						Reason: reason,
					}
				}
				if instructions, known := gortexmcp.PendingAutomaticCheckoutInstructions(cwd, d.familyRoots()...); known {
					return false, &repoPendingAdmission{load: rec, familyInstructions: instructions}
				}
				rec = indexer.RepoLoad{State: indexer.RepoLoadIdentityPending, Reason: "scope_binding_pending"}
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return false, &repoPendingAdmission{load: rec}
		}
	}
	return false, nil
}

// registeredCWDReachable is the existing registry/scope positive authority,
// also rechecked when registration races a negative checkout probe.
func (d *mcpDispatcher) registeredCWDReachable(cwd string) bool {
	if d.isCWDTracked(cwd) {
		return true
	}
	if d.multiIndexer != nil {
		if _, _, _, ok := d.multiIndexer.ScopeForCWD(cwd); ok {
			return true
		}
		if _, _, ok := d.multiIndexer.ContainedReposScope(cwd); ok {
			return true
		}
	}
	return false
}

// isCWDTracked reports whether the proxy's cwd lies inside any tracked
// repo. Equal paths or any subdirectory of a tracked root qualify —
// e.g. a proxy in ~/projects/myapp/internal counts as tracked when
// ~/projects/myapp is in the tracked set.
//
// Returns true when the daemon has no multi-indexer (single-repo mode,
// anything-goes) so we don't accidentally reject valid embedded-style
// sessions during the rollout.
func (d *mcpDispatcher) isCWDTracked(cwd string) bool {
	if d.multiIndexer == nil {
		return true
	}
	// Fold-aware containment: on a case-insensitive filesystem (macOS,
	// Windows) the cwd the editor hands us can differ from the stored
	// root only in letter case or drive-letter case (e.g. VS Code's
	// `c:\repo` vs the config's `C:\repo`). A byte compare would reject
	// it and publish zero tools; HasPathPrefix folds both first (#277).
	for _, meta := range d.multiIndexer.AllMetadata() {
		if pathkey.CanonicalHasPathPrefix(cwd, meta.RootPath) {
			return true
		}
	}
	return false
}

// logUncoveredCWDOnce emits, at most once per session, a diagnostic that
// names the session cwd and every tracked repo root — so an operator
// looking at an INACTIVE session (zero tools published) can immediately
// see the cwd the daemon was handed and the roots it was compared
// against. The mismatch is most often a path-case or drive-letter
// difference (#277).
func (d *mcpDispatcher) logUncoveredCWDOnce(sess *daemon.Session) {
	if sess == nil || sess.ID == "" {
		return
	}
	if _, loaded := d.loggedUntracked.LoadOrStore(sess.ID, struct{}{}); loaded {
		return
	}
	d.logger.Info("mcp session cwd is not covered by any tracked repo",
		zap.String("session_id", daemon.StatusSessionID(sess.ID)),
		zap.String("cwd", sess.EffectiveCWD()),
		zap.Strings("tracked_roots", d.trackedRoots()))
}

// trackedRoots returns the sorted absolute root of every locally tracked
// repo, for the INACTIVE diagnostics.
func (d *mcpDispatcher) trackedRoots() []string {
	if d.multiIndexer == nil {
		return nil
	}
	var roots []string
	for _, meta := range d.multiIndexer.AllMetadata() {
		if meta != nil && meta.RootPath != "" {
			roots = append(roots, meta.RootPath)
		}
	}
	sort.Strings(roots)
	return roots
}

func (d *mcpDispatcher) familyRoots() []string {
	return agents.FamilyRepoRoots(d.trackedRoots(), d.multiIndexer.ConfiguredRepoRoots())
}

func (d *mcpDispatcher) bootstrapTracksOwnFamilyRoot(cwd string, frame []byte) bool {
	target, track := gortexmcp.BootstrapTrackPath(frame)
	if !track {
		return false
	}
	root, family := agents.AutomaticCheckoutFamily(cwd, d.familyRoots())
	if family == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(cwd, target)
	}
	return pathkey.SamePathIdentity(pathkey.CanonicalExistingRoot(target), pathkey.CanonicalExistingRoot(root))
}

func (d *mcpDispatcher) familyDiscoveryRefusal(cwd string, inbound []byte, reason string) []byte {
	if load, pending := d.multiIndexer.PendingRepoForPath(cwd); pending && !load.State.Loading() {
		return familyDiscoveryError(cwd, inbound, reason, load)
	}
	return familyDiscoveryError(cwd, inbound, reason)
}

func familyDiscoveryError(cwd string, inbound []byte, reason string, terminalLoad ...indexer.RepoLoad) []byte {
	var request struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(inbound, &request)
	data := map[string]any{
		"error_code": "view_building", "retryable": true, "path": cwd,
		"state": "discovery_pending", "reason": reason,
		"suggestion": fmt.Sprintf("Retry graph calls; no reconnect is needed. Inspect `gortex repos explain-view %s` for discovery details.", cwd),
	}
	if len(terminalLoad) > 0 {
		data["load_state"], data["load_reason"], data["repo_path"] = terminalLoad[0].State, terminalLoad[0].Reason, terminalLoad[0].Root
	}
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": request.ID,
		"error": map[string]any{
			"code":    -32000,
			"message": "Git family checkout discovery is pending; retry graph calls without changing tracking configuration.",
			"data":    data,
		},
	})
	return out
}

// tryProxyToolCall inspects a JSON-RPC frame and, if it's a
// tools/call that the router resolves to a remote server, proxies it
// and returns the wrapped JSON-RPC response. Returns ok=false when
// the frame is not a tools/call, the router returns ErrRouteUnresolved
// (local-fast path), or the proxy itself errors (we let the local
// path handle it as a fallback so transient network blips don't
// break the user's session).
func (d *mcpDispatcher) tryProxyToolCall(ctx context.Context, sess *daemon.Session, frame []byte) ([]byte, bool) {
	var peek struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &peek); err != nil {
		return nil, false
	}
	if peek.Method != "tools/call" || peek.Params.Name == "" {
		return nil, false
	}
	scope, _ := peek.Params.Arguments["workspace"].(string)
	// A no-arguments call (MCP allows omitting params.arguments) leaves
	// peek.Params.Arguments nil, which json.Marshal renders as literal
	// `"arguments":null` — indistinguishable, to a body-shape validator,
	// from a malformed caller-sent null. Normalize to an empty object so
	// the executor's "arguments must be an object when present" check
	// (added for reviewer concern #2) never rejects a legitimate no-arg
	// call.
	args := peek.Params.Arguments
	if args == nil {
		args = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"arguments": args})
	if err != nil {
		return nil, false
	}
	outcome := d.decision.Decide(ctx, daemon.RouteInputs{
		ToolName: peek.Params.Name,
		Body:     body,
		Cwd:      requestCWD(sess, frame),
		Scope:    scope,
	}, sess)
	if !outcome.Proxied {
		// ErrRouteUnresolved or some other failure — let the local
		// HandleMessage path take over (the same body works there).
		return nil, false
	}
	out, status := outcome.Out, outcome.Status
	if status >= 400 {
		// Surface the upstream error as a JSON-RPC error so the
		// client sees a structured failure instead of a 4xx that
		// gets swallowed.
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      peek.ID,
			"error": map[string]any{
				"code":    -32000,
				"message": fmt.Sprintf("proxy %s/%s: status %d", "remote", peek.Params.Name, status),
				"data": map[string]any{
					"upstream_status": status,
					"upstream_body":   string(out),
				},
			},
		}
		buf, _ := json.Marshal(resp)
		return buf, true
	}
	// Success — wrap the proxied bytes as a JSON-RPC result.
	var result any
	if err := json.Unmarshal(out, &result); err != nil {
		// Non-JSON upstream — surface as text content for visibility.
		result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(out)}},
		}
	}
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      peek.ID,
		"result":  result,
	}
	buf, _ := json.Marshal(resp)
	return buf, true
}

// maybeSnoopInitialize parses one inbound JSON-RPC frame and, if
// it's an MCP `initialize` request carrying `params.clientInfo` OR
// an MCP 2026-07-28 (SEP-2575) request (`server/discover` or first
// request) carrying `params._meta["io.modelcontextprotocol/clientInfo"]`,
// updates the session's ClientName/ClientVersion. Errors swallowed —
// this is best-effort metadata enrichment, not a correctness path.
func (d *mcpDispatcher) maybeSnoopInitialize(sess *daemon.Session, frame []byte) {
	if sess == nil || len(frame) == 0 {
		return
	}
	var peek struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
			Meta struct {
				ClientInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"io.modelcontextprotocol/clientInfo"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &peek); err != nil {
		return
	}
	name, version := peek.Params.ClientInfo.Name, peek.Params.ClientInfo.Version
	switch peek.Method {
	case "initialize":
		if name == "" && version == "" {
			name, version = peek.Params.Meta.ClientInfo.Name, peek.Params.Meta.ClientInfo.Version
		}
	case "server/discover":
		if name == "" && version == "" {
			name, version = peek.Params.Meta.ClientInfo.Name, peek.Params.Meta.ClientInfo.Version
		}
	default:
		if sess.HasInitializeClientInfo() {
			return
		}
		name, version = peek.Params.Meta.ClientInfo.Name, peek.Params.Meta.ClientInfo.Version
	}
	if name == "" && version == "" {
		return
	}
	sess.SetClientInfo(name, version)
	if d.srv != nil {
		// Propagate the client name into the per-session MCP state so
		// tool handlers can resolve a default wire format (e.g.
		// claude-code → gcx) when a request omits the explicit
		// `format` arg, and so clientDefaultPolicy resolves facade-v1.
		d.srv.NoteSessionClient(sess.ID, name, version)
	}
	d.logger.Info("daemon: identified MCP client",
		zap.String("session_id", daemon.StatusSessionID(sess.ID)),
		zap.String("client", name),
		zap.String("version", version))
}

// notTrackedError builds a JSON-RPC error frame the agent surfaces to
// the user. The id is echoed from the inbound frame when it's a request;
// a zero id for notifications is fine (clients ignore responses to
// notifications anyway).
//
// Kept structured — error.code uses the MCP-convention -32000 range for
// server-defined errors; error.data carries machine-readable fields
// (error_code, path, suggestion) so a tool UI can offer a one-click
// "track this repo" button without regex-parsing the message string.
func (d *mcpDispatcher) notTrackedError(sess *daemon.Session, inbound []byte) []byte {
	cwd := requestCWD(sess, inbound)
	if agents.PendingAutomaticCheckout(cwd, d.familyRoots()) {
		return d.familyDiscoveryRefusal(cwd, inbound, "family_pending")
	}
	// Pull the request id out of the inbound frame so the response
	// pairs correctly. If parsing fails (malformed frame), send a
	// null id — JSON-RPC clients treat that as "error with no
	// matching request" which is still more informative than
	// silence.
	var peek struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(inbound, &peek)

	refusal := gortexmcp.RepoNotTrackedError(cwd)
	data := map[string]any{"error_code": string(refusal.ErrorCode)}
	for key, value := range refusal.Data {
		data[key] = value
	}
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      peek.ID,
		"error": map[string]any{
			"code":    -32000,
			"message": refusal.Message,
			"data":    data,
		},
	}
	out, _ := json.Marshal(resp)
	return out
}
