package mcp

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/savings"
)

// sessionCtxKey is the private context key under which a caller
// (typically the daemon's MCP dispatcher) stashes the session ID for
// the current request. The value is read by `Server.sessionFor` so
// tool handlers resolve to the correct per-client state.
//
// Unexported so external packages can't inject one accidentally — use
// WithSessionID / SessionIDFromContext.
type sessionCtxKey struct{}

// WithSessionID returns a context carrying id. The daemon's MCP
// dispatcher wraps each inbound frame's context with this before
// calling MCPServer.HandleMessage, giving every tool handler access
// to the per-session state without touching the handler signature.
//
// This is the ONE universal session identity: sessionFor,
// effectiveSessionPolicy (and therefore every tool-policy gate),
// tokenStatsFor, the agent registry, diagnostics/health/readiness/
// stale-refs subscriptions, localization state, query logging, and
// notes/memory scoping all key off SessionIDFromContext. It MUST be
// the caller's real transport/MCP session id (Mcp-Session-Id, or the
// stdio server's implicit single session) — never overridden by an
// unrelated selector. See WithOverlayCohortID for the one narrow
// exception (overlay snapshot binding) that is allowed to diverge.
//
// An empty id is treated as "no session" and returns ctx unchanged —
// that's the path the embedded stdio server takes, where there's only
// one implicit session.
func WithSessionID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionCtxKey{}, id)
}

// SessionIDFromContext returns the session ID attached via
// WithSessionID, or "" when none is present. Callers treat "" as
// "default shared session" — the same state the embedded server uses.
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(sessionCtxKey{}).(string); ok {
		return id
	}
	return ""
}

// embeddedStdioCtxKey marks requests of the embedded stdio server, the one
// transport whose missing session id still names a single client.
type embeddedStdioCtxKey struct{}

func withEmbeddedStdio(ctx context.Context) context.Context {
	return context.WithValue(ctx, embeddedStdioCtxKey{}, true)
}

func isEmbeddedStdio(ctx context.Context) bool {
	marked, _ := ctx.Value(embeddedStdioCtxKey{}).(bool)
	return marked
}

// overlayCohortCtxKey carries the overlay cohort NAME a request asked
// for (the X-Gortex-Overlay-Session header), when it differs from the
// caller's own overlay state (see WithOverlayCohortID). The name is
// never used as a store key by itself: OverlayCohortIDFromContext
// namespaces it under the caller's real session id.
// Unexported: use WithOverlayCohortID / OverlayCohortIDFromContext.
type overlayCohortCtxKey struct{}

// overlayStoreKeyCtxKey carries an already-resolved overlay store key
// that a tool handler threads onto its own sub-request context (see
// withOverlayStoreKey). Unlike overlayCohortCtxKey it is not namespaced
// again; only code inside this package can set it.
type overlayStoreKeyCtxKey struct{}

// OverlayCohortSeparator joins the owning session id and the cohort
// name in an overlay store key: `<session-id>/<cohort>`.
const OverlayCohortSeparator = "/"

// ErrOverlayCohortRequiresSession is returned by OverlayCohortError
// when a request names an overlay cohort but carries no real session
// id to own it.
var ErrOverlayCohortRequiresSession = errors.New("X-Gortex-Overlay-Session requires a real MCP session (Mcp-Session-Id or ?session_id=)")

// ErrOverlayCohortInvalid is returned when a cohort name does not match
// overlayCohortNamePattern.
var ErrOverlayCohortInvalid = errors.New(`X-Gortex-Overlay-Session must be 1-64 characters of letters, digits, ".", "_" or "-", starting with a letter or digit`)

// ErrOverlaySessionIDInvalid is returned when an id used as overlay
// state contains OverlayCohortSeparator, which only ever joins a
// session id to one of its cohorts.
var ErrOverlaySessionIDInvalid = errors.New(`an overlay session id must not contain "/": it separates a session id from its cohort names`)

// overlayCohortNamePattern bounds cohort names, like the daemon's
// branchNamePattern (plus "."). Above all it keeps the separator out,
// so `<session-id>/<cohort>` splits only one way: without it, ("a",
// "b/x") and ("a/b", "x") would share a key. It also caps the length,
// since the header itself may be up to the HTTP header limit.
var overlayCohortNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateOverlayCohortName reports ErrOverlayCohortInvalid when name is
// not a valid cohort name (see overlayCohortNamePattern).
func ValidateOverlayCohortName(name string) error {
	if !overlayCohortNamePattern.MatchString(name) {
		return ErrOverlayCohortInvalid
	}
	return nil
}

// ValidateOverlaySessionID reports ErrOverlaySessionIDInvalid when id
// contains OverlayCohortSeparator. Every path that takes an overlay
// session id verbatim (the /v1/overlay/sessions routes, an explicit
// `session_id` argument) checks it, so a raw id can never name another
// session's cohort, and a session named `a/b` cannot be mistaken for a
// cohort of session `a` (or dropped with it).
func ValidateOverlaySessionID(id string) error {
	if strings.Contains(id, OverlayCohortSeparator) {
		return ErrOverlaySessionIDInvalid
	}
	return nil
}

// OverlayCohortErrorCode maps an error from OverlayCohortError to the
// structured error code a caller reports.
func OverlayCohortErrorCode(err error) ErrorCode {
	switch {
	case errors.Is(err, ErrOverlayCohortInvalid):
		return ErrCodeOverlayCohortInvalid
	case errors.Is(err, ErrOverlaySessionIDInvalid):
		return ErrCodeInvalidArgument
	default:
		return ErrCodeOverlayCohortRequiresSession
	}
}

// WithOverlayCohortID returns a context carrying an overlay cohort
// name. A cohort is a name WITHIN the caller's own session: overlay
// state for it is stored under `<session-id>/<cohort>`, where
// session-id is the request's real session (SessionIDFromContext). A
// caller therefore only ever reaches its own cohorts — naming the same
// cohort from another session addresses a different, empty bucket —
// and the session id stays the capability that guards them. A request
// that names a cohort without a real session id is refused
// (OverlayCohortError) rather than given a shared, un-namespaced
// bucket. Cohorts are dropped with their session (Server.ReleaseSession).
// A request that passed the session check just before the session ended
// can recreate one after the drop; it then lives until the overlay idle
// TTL, as a bare session's overlay would.
//
// Only the overlay subsystem's own accessors (overlaySessionID,
// snapshotOverlayRequestForCtx, prepareOverlayRequest,
// buildOverlayViewForCtx, and the simulate / explore-literal-overlay
// call sites) consult this — every other SessionIDFromContext caller
// (policy, token stats, notes, agent registry, diagnostics
// subscriptions, ...) is intentionally unaffected by it.
//
// This exists for callers that want several overlay scopes from one
// connection (e.g. a CI harness) WITHOUT that selection also
// redirecting every other per-session subsystem to the wrong identity
// — which is exactly what happened when a single header-precedence
// value fed both purposes: a session's own tool-policy gate could be
// bypassed by pairing a restricted Mcp-Session-Id with a permissive
// X-Gortex-Overlay-Session.
//
// An empty id returns ctx unchanged; OverlayCohortIDFromContext then
// returns the bare session id, so a caller that never sets this
// behaves byte-identically to before cohorts existed.
func WithOverlayCohortID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, overlayCohortCtxKey{}, id)
}

// withOverlayStoreKey returns a context whose overlay store key is key
// verbatim, for a handler that already resolved one (from
// OverlayCohortIDFromContext or an explicit overlay-session argument)
// and runs a sub-request against it.
func withOverlayStoreKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, overlayStoreKeyCtxKey{}, key)
}

// overlayStoreKey is the one place an overlay store key is derived.
// No cohort: the bare session id, exactly as before cohorts existed.
// A cohort: `<session-id>/<cohort>`, or ErrOverlayCohortRequiresSession
// when there is no session to own it. A session id containing the
// separator (ErrOverlaySessionIDInvalid) or an invalid cohort name
// (ErrOverlayCohortInvalid) binds no overlay state, so every key splits
// back into exactly one (session, cohort) pair.
func overlayStoreKey(sessionID, cohort string) (string, error) {
	if err := ValidateOverlaySessionID(sessionID); err != nil {
		return "", err
	}
	if cohort == "" {
		return sessionID, nil
	}
	if sessionID == "" {
		return "", ErrOverlayCohortRequiresSession
	}
	if err := ValidateOverlayCohortName(cohort); err != nil {
		return "", err
	}
	return sessionID + OverlayCohortSeparator + cohort, nil
}

func overlayCohortKeyFromContext(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", nil
	}
	if key, ok := ctx.Value(overlayStoreKeyCtxKey{}).(string); ok && key != "" {
		return key, nil
	}
	cohort, _ := ctx.Value(overlayCohortCtxKey{}).(string)
	return overlayStoreKey(SessionIDFromContext(ctx), cohort)
}

// OverlayCohortIDFromContext returns the overlay store key for the
// request: the bare session id when no cohort was named (the common
// case), or `<session-id>/<cohort>` when one was (see
// WithOverlayCohortID). A cohort without a session yields "" so no
// overlay state binds; OverlayCohortError reports why.
func OverlayCohortIDFromContext(ctx context.Context) string {
	key, err := overlayCohortKeyFromContext(ctx)
	if err != nil {
		return ""
	}
	return key
}

// OverlayCohortError reports whether the request's overlay cohort can
// be owned: ErrOverlayCohortRequiresSession when a cohort was named
// without a real session id, ErrOverlayCohortInvalid for a bad cohort
// name, ErrOverlaySessionIDInvalid for a session id containing the
// separator, nil otherwise. OverlayCohortErrorCode maps it to a code.
func OverlayCohortError(ctx context.Context) error {
	_, err := overlayCohortKeyFromContext(ctx)
	return err
}

// overlaySessionPrefix returns the store-key prefix every cohort owned
// by sessionID carries.
func overlaySessionPrefix(sessionID string) string {
	return sessionID + OverlayCohortSeparator
}

// sessionCWDCtxKey carries the session's working directory. The
// daemon's MCP dispatcher stashes it alongside the session ID so tool
// handlers can resolve — and enforce — the workspace boundary for the
// session (Server.sessionScope). Unexported: external packages must
// use WithSessionCWD / SessionCWDFromContext.
type sessionCWDCtxKey struct{}

// WithSessionCWD returns a context carrying the session's working
// directory. The daemon dispatcher wraps each inbound frame with this
// before calling MCPServer.HandleMessage, giving every tool handler
// the cwd needed to resolve the session's workspace scope.
//
// An empty cwd returns ctx unchanged — that's the embedded stdio path
// (one implicit session, no cwd) and control clients; both fall back
// to the server-default scope.
func WithSessionCWD(ctx context.Context, cwd string) context.Context {
	if cwd == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionCWDCtxKey{}, cwd)
}

// SessionCWDFromContext returns the session cwd attached via
// WithSessionCWD, or "" when none is present.
func SessionCWDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if cwd, ok := ctx.Value(sessionCWDCtxKey{}).(string); ok {
		return cwd
	}
	return ""
}

// authorizedCallCtxKey carries the tool name of an inbound tools/call that
// the session's own authorization already permitted (see
// Server.IsToolEnabledForSession). It exists because mcp-go re-runs every
// registered tool filter at CALL time (server.passesToolFilters, added in
// mcp-go v0.55.1) with the single requested tool: a filter that only shapes
// tools/list VISIBILITY would otherwise turn a legitimate by-name call into
// "tool '<name>' not found". Unexported key: set it via
// WithAuthorizedToolCall.
type authorizedCallCtxKey struct{}

// WithAuthorizedToolCall returns a context marking name as an authorized
// by-name tools/call for this session. The daemon's MCP dispatcher sets it
// after IsToolEnabledForSession accepts the call and before HandleMessage, so
// toolSurfaceFilter knows the follow-up single-tool filter invocation is
// mcp-go's call-time access check and not a tools/list render.
//
// This never widens what a session may call: the marker is only set for names
// the session's effective surface already permits, and checkToolGate still
// runs the authoritative per-call gate inside the handler wrapper.
func WithAuthorizedToolCall(ctx context.Context, name string) context.Context {
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, authorizedCallCtxKey{}, name)
}

// withoutAuthorizedToolCall returns ctx without WithAuthorizedToolCall's mark.
func withoutAuthorizedToolCall(ctx context.Context) context.Context {
	if authorizedToolCallFromContext(ctx) == "" {
		return ctx
	}
	return context.WithValue(ctx, authorizedCallCtxKey{}, "")
}

// authorizedToolCallFromContext returns the tool name attached via
// WithAuthorizedToolCall, or "" when none is present.
func authorizedToolCallFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if name, ok := ctx.Value(authorizedCallCtxKey{}).(string); ok {
		return name
	}
	return ""
}

// repoAllowCtxKey carries the per-request repo allow-set resolved by
// handleAnalyze (resolveScope → ResolvedScope.RepoAllow). The scoped-
// node accessors (scopedNodes / scopedNodesByKinds / scopedNodeSlice)
// read it to narrow within the workspace ceiling without threading a
// param through their ~40 call sites. Unexported: only handleAnalyze
// ever sets it, on the per-request ctx — use withRepoAllow /
// repoAllowFromContext.
type repoAllowCtxKey struct{}

// withRepoAllow returns a context carrying the per-request repo
// allow-set resolved by handleAnalyze. An empty/nil allow-set returns
// ctx unchanged (the common no-narrowing case), so non-analyze callers
// and unnarrowed analyze calls are byte-for-byte unaffected.
func withRepoAllow(ctx context.Context, allow map[string]bool) context.Context {
	if len(allow) == 0 {
		return ctx
	}
	return context.WithValue(ctx, repoAllowCtxKey{}, allow)
}

// repoAllowFromContext returns the repo allow-set attached via
// withRepoAllow, or nil when none is present.
func repoAllowFromContext(ctx context.Context) map[string]bool {
	if ctx == nil {
		return nil
	}
	if a, ok := ctx.Value(repoAllowCtxKey{}).(map[string]bool); ok {
		return a
	}
	return nil
}

// sessionLocal bundles the per-client state that should not aggregate
// across sessions: recent agent activity (viewed/modified files and
// symbols), and session-scoped token-savings counters. Shared pieces —
// the graph, feedback store, the cumulative savings store on disk —
// stay on *Server directly or are referenced via pointers that all
// sessions share.
type sessionLocal struct {
	session      *sessionState
	tokenStats   *tokenStats
	localization *localizationTerminalState
}

// newSessionLocal constructs a fresh per-session state container. The
// persistent savings store pointer is threaded in so per-session
// record() calls still contribute to cumulative totals on disk — each
// session's in-memory counters are isolated but the file they flush to
// is shared. parent, when non-nil, is the process-wide tokenStats
// aggregate; every per-session record() call also bumps it so the
// shared default reflects daemon-wide live activity.
func newSessionLocal(id string, persistent *savings.Store, repoPath string, parent *tokenStats) *sessionLocal {
	return &sessionLocal{
		session:      newSessionState(),
		localization: newLocalizationTerminalState(),
		tokenStats: &tokenStats{
			persistent: persistent,
			repoPath:   repoPath,
			parent:     parent,
			sessionID:  id,
		},
	}
}

// sessionMap is a thread-safe string→*sessionLocal registry. Used by
// *Server to multiplex session-scoped state when running inside the
// daemon. The embedded / stdio server path doesn't consult this map;
// it reads *Server.session directly.
//
// The map also holds a pointer to the shared persistent savings store,
// so per-session tokenStats created by lazy get() calls inherit it
// automatically. Updating it via setPersistent propagates to every
// existing entry as well.
type sessionMap struct {
	mu                 sync.Mutex
	symbolPagesClosed  bool
	retiredSymbolPages []*symbolPageCache
	sessions           map[string]*sessionLocal
	persistent         *savings.Store
	repoPath           string
	// parent is the process-wide tokenStats aggregate. Each per-session
	// counter created by get() inherits it as its parent so record()
	// calls fan out to the daemon-wide totals.
	parent *tokenStats
}

func newSessionMap() *sessionMap {
	return &sessionMap{sessions: make(map[string]*sessionLocal)}
}

// setParentTokenStats installs the process-wide tokenStats so every
// session created here aggregates into it. Called once at server
// construction (Server.attachSessionMap) before any client connects.
func (m *sessionMap) setParentTokenStats(parent *tokenStats) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.parent = parent
	for _, sl := range m.sessions {
		if sl.tokenStats == nil {
			continue
		}
		sl.tokenStats.mu.Lock()
		sl.tokenStats.parent = parent
		sl.tokenStats.mu.Unlock()
	}
}

// get returns the session state for id, creating it if absent. Never
// returns nil — a missing entry is created lazily. Thread-safe.
func (m *sessionMap) get(id string) *sessionLocal {
	m.mu.Lock()
	defer m.mu.Unlock()
	sl, ok := m.sessions[id]
	if !ok {
		sl = newSessionLocal(id, m.persistent, m.repoPath, m.parent)
		if m.symbolPagesClosed {
			sl.session.symbolPages = &symbolPageCache{closed: true, entries: make(map[string]*symbolPageSequence)}
		}
		m.sessions[id] = sl
	}
	return sl
}

// peek returns id's entry, or nil. It creates none, so a call that ends after
// its client left cannot bring the session back.
func (m *sessionMap) peek(id string) *sessionLocal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// release drops the session entry for id. Called when the daemon's
// accept loop sees a proxy disconnect.
func (m *sessionMap) release(id string) {
	m.mu.Lock()
	// Finished removed owners are pruned without retaining session IDs or
	// changing the live-session inventory. Active closed caches are joined by
	// terminal teardown, including HTTP session expiry while a call is active.
	kept := m.retiredSymbolPages[:0]
	for _, cache := range m.retiredSymbolPages {
		if cache.hasCalls() {
			kept = append(kept, cache)
		}
	}
	clear(m.retiredSymbolPages[len(kept):])
	m.retiredSymbolPages = kept
	finish := func() {}
	if local := m.sessions[id]; local != nil {
		cache := symbolSessionPages(local.session)
		finish = cache.beginClose()
		if cache.hasCalls() {
			m.retiredSymbolPages = append(m.retiredSymbolPages, cache)
		}
	}
	delete(m.sessions, id)
	m.mu.Unlock()
	finish()
}

// snapshotSessions returns every live session's state. The map lock is
// held only while copying the slice, so a caller may take per-session
// locks afterwards without inverting the lock order.
func (m *sessionMap) snapshotSessions() []*sessionState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*sessionState, 0, len(m.sessions))
	for _, sl := range m.sessions {
		if sl != nil && sl.session != nil {
			out = append(out, sl.session)
		}
	}
	return out
}

// setPersistent updates the shared savings store pointer and
// propagates it into every live session so no existing client flushes
// savings to a stale (or nil) store.
func (m *sessionMap) setPersistent(store *savings.Store, repoPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.persistent = store
	m.repoPath = repoPath
	for _, sl := range m.sessions {
		if sl.tokenStats == nil {
			continue
		}
		sl.tokenStats.mu.Lock()
		sl.tokenStats.persistent = store
		sl.tokenStats.repoPath = repoPath
		sl.tokenStats.mu.Unlock()
	}
}
