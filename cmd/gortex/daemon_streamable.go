package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/daemon"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/mcp/streamable"
	"github.com/zzet/gortex/internal/server"
	"go.uber.org/zap"
)

// composeDaemonHTTPHandler combines the daemon's two HTTP surfaces onto a
// single listener: the MCP Streamable transport (streamH, serving /mcp
// and /healthz with its own auth) under the catch-all, and the /v1 REST
// API (v1, the former `gortex server`) under /v1/ behind a bearer-auth
// wrapper. CORS, when an origin is set, wraps the whole mux so browser
// clients (the web UI) can reach either surface cross-origin, and the
// browser Origin guard wraps the whole mux outside CORS, so both surfaces
// and preflight requests enforce the same explicit allowlist. While no
// token is configured the same outer guard answers only to a local Host or
// an --http-allowed-host entry (loopbackHostGuard).
// The /v1 handler is built by the daemon from the same MCP server the
// streamable surface dispatches into, but it is handed only the mcp-go server
// and the store — not the routed-view machinery. Its non-tool endpoints
// (/v1/graph, /v1/subgraph, /v1/stats, /v1/health, /v1/repos,
// /v1/workspaces/{ws}/repos) read the store directly, so without a lease
// manager they scan an unleased whole store and can splice two generations
// into one response. The streamable surface carries the lease manager across
// (daemonHTTPSurface.baseLeases, lifted off the dispatcher's MCP server) so
// the composition step can wire it in without either side reaching for a
// global.
func composeDaemonHTTPHandler(streamH, v1 http.Handler, tokenFn func() string, corsOrigin string) http.Handler {
	if h, ok := v1.(*server.Handler); ok && h != nil {
		if s, ok := streamH.(*daemonHTTPSurface); ok && s != nil && s.baseLeases != nil {
			h.SetBaseCorpusLeases(s.baseLeases)
		}
	}
	top := http.NewServeMux()
	top.Handle("/", streamH)
	top.Handle("/v1/", server.WithAuthFunc(v1, tokenFn))
	var handler http.Handler = top
	if corsOrigin != "" {
		handler = server.WithCORS(handler, server.CORSOptions{AllowOrigins: []string{corsOrigin}})
	}
	return localHTTPGuard(handler, daemonHTTPAllowedOrigins, tokenFn, daemonExtraHosts())
}

// daemonStreamableDispatcher bridges streamable.Transport (which has
// its own session model keyed by `Mcp-Session-Id`) to the daemon's
// existing MCPDispatcher (which wants a *daemon.Session). For every
// streamable session ID it lazily registers a detached daemon
// session, so existing daemon-level features — status visibility,
// per-session MCP state on the in-process server, router proxying —
// see HTTP-arriving traffic exactly the same way they see unix-socket
// traffic.
//
// The bridge is owned by cmd/gortex (not the daemon package) so it
// can reach across to the streamable package without introducing a
// daemon→streamable import edge. Symmetric with the existing
// mcpDispatcher pattern.
type daemonStreamableDispatcher struct {
	inner    daemon.MCPDispatcher
	registry *daemon.SessionRegistry
	logger   *zap.Logger

	mu      sync.Mutex
	bridged map[string]*daemon.Session // streamableSessionID → synthetic daemon.Session
}

func newDaemonStreamableDispatcher(inner daemon.MCPDispatcher, reg *daemon.SessionRegistry, logger *zap.Logger) *daemonStreamableDispatcher {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &daemonStreamableDispatcher{
		inner:    inner,
		registry: reg,
		logger:   logger,
		bridged:  make(map[string]*daemon.Session),
	}
}

// Dispatch implements streamable.Dispatcher. It pulls the streamable
// session ID out of the context (set by the transport's
// localDispatch), pairs it with a synthetic daemon.Session, and hands
// the frame down to the wrapped dispatcher. The synthetic session is
// created on first use; subsequent calls in the same streamable
// session reuse it so per-session in-process state (savings counters,
// recent activity, frecency feedback) accumulates across requests.
func (d *daemonStreamableDispatcher) Dispatch(ctx context.Context, frame []byte) ([]byte, error) {
	if d.inner == nil {
		return nil, nil
	}
	sid := gortexmcp.SessionIDFromContext(ctx)
	cwd := gortexmcp.SessionCWDFromContext(ctx)
	sess := d.acquire(sid, cwd)
	if sess == nil {
		// Stateless mode (no Mcp-Session-Id header). Run the
		// frame through a one-shot session so the dispatcher sees
		// a valid pointer; tear it down after the call so memory
		// doesn't grow unbounded.
		sess = d.registry.RegisterDetached("", daemon.Handshake{
			Mode: daemon.ModeMCP,
			CWD:  cwd,
		})
		defer d.unbridge(sess.ID)
		defer d.registry.RemoveByID(sess.ID)
	}
	inner := d.inner
	if route := streamable.ToolRouteFromContext(ctx); route != nil {
		inner = transportRoutedDispatcher{MCPDispatcher: d.inner, route: route}
	}
	reply, err := daemon.DispatchMCPFrame(ctx, sess, frame, inner)
	if busy := daemon.MCPDispatchBusyResponse(frame, err); len(busy) > 0 {
		return busy, nil
	}
	return reply, err
}

// transportRoutedDispatcher runs the streamable transport's own tools/call
// routing attempt once shared admission has granted the frame a slot, then
// falls through to the wrapped dispatcher for a call that stays local. The
// order is the one the transport used when it routed before dispatch, so a
// remote hop is admitted like a local call without changing what it routes on
// (session workspace pin, the call's cwd) or how its failure is framed.
type transportRoutedDispatcher struct {
	daemon.MCPDispatcher
	route streamable.ToolRoute
}

func (d transportRoutedDispatcher) Dispatch(ctx context.Context, sess *daemon.Session, frame []byte) ([]byte, error) {
	if out, ok := d.route(ctx); ok {
		return out, nil
	}
	return d.MCPDispatcher.Dispatch(ctx, sess, frame)
}

// DispatchClass keeps the wrapped dispatcher's admission class: a routed call
// is classified by its local name, exactly like the unwrapped dispatch.
func (d transportRoutedDispatcher) DispatchClass(name string, arguments map[string]any) daemon.MCPDispatchClass {
	if classifier, ok := d.MCPDispatcher.(daemon.MCPDispatchClassifier); ok {
		return classifier.DispatchClass(name, arguments)
	}
	class, _ := daemon.ToolDispatchClass(name)
	return class
}

// ToolBudget keeps the wrapped dispatcher's budget lowering, like DispatchClass.
func (d transportRoutedDispatcher) ToolBudget(name string, arguments map[string]any) daemon.MCPToolBudget {
	if classifier, ok := d.MCPDispatcher.(daemon.MCPToolBudgetClassifier); ok {
		return classifier.ToolBudget(name, arguments)
	}
	return daemon.ToolBudget(name, arguments)
}

// acquire returns the synthetic daemon.Session for a streamable
// session ID, creating it on demand. Returns nil when sid == "" so
// the caller can fall back to one-shot semantics.
func (d *daemonStreamableDispatcher) acquire(sid, cwd string) *daemon.Session {
	if sid == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if sess, ok := d.bridged[sid]; ok {
		// Refresh the cwd if the client moved between requests. Recorded as
		// the live CWD under the session lock: dispatch reads EffectiveCWD
		// concurrently, and a `_meta.cwd` report shares the same slot.
		sess.SetLiveCWD(cwd)
		return sess
	}
	// Use the streamable session id verbatim — that way the daemon
	// status command's MCP-sessions block shows the same id the
	// client saw on its first response header.
	sess := d.registry.RegisterDetached(sid, daemon.Handshake{
		Mode:       daemon.ModeMCP,
		CWD:        cwd,
		ClientName: "http",
	})
	d.bridged[sid] = sess
	return sess
}

func (d *daemonStreamableDispatcher) unbridge(sid string) {
	if sid == "" {
		return
	}
	d.mu.Lock()
	delete(d.bridged, sid)
	d.mu.Unlock()
}

// sessionStarted mirrors the unix-socket transport's on-connect hook for
// a streamable session: the inner dispatcher registers write as the
// session's notification sink. SessionEnded (onSessionEnded) undoes it.
func (d *daemonStreamableDispatcher) sessionStarted(sess *daemon.Session, write func([]byte) error) {
	if sess == nil {
		return
	}
	if hook, ok := d.inner.(daemon.SessionStartedHook); ok && hook != nil {
		hook.SessionStarted(sess, write)
	}
}

// onSessionEnded mirrors the unix-socket transport's defer cleanup:
// when a streamable session is dropped (DELETE /mcp or store
// eviction) the daemon-side bookkeeping must let go too. Wired into
// the streamable transport via the on-delete cleanup path defined
// below.
func (d *daemonStreamableDispatcher) onSessionEnded(sid string) {
	sess := d.registry.RemoveByID(sid)
	d.unbridge(sid)
	if sess != nil {
		if hook, ok := d.inner.(daemon.SessionEndedHook); ok {
			hook.SessionEnded(sess)
		}
	}
}

// observeStoreCleanup wraps a streamable.SessionStore so the daemon
// gets a callback every time a session is dropped (explicit DELETE or
// TTL eviction). The wrapper preserves the interface contract while
// letting the daemon-side dispatcher purge its bridged map.
type observingStore struct {
	inner streamable.SessionStore
	on    func(string)
}

func wrapStreamableStoreWithCleanup(inner streamable.SessionStore, on func(string)) streamable.SessionStore {
	if inner == nil || on == nil {
		return inner
	}
	return &observingStore{inner: inner, on: on}
}

func (s *observingStore) Create(state streamable.SessionState) (string, error) {
	return s.inner.Create(state)
}

func (s *observingStore) Get(id string) (streamable.SessionState, bool) {
	return s.inner.Get(id)
}

func (s *observingStore) Update(state streamable.SessionState) error {
	return s.inner.Update(state)
}

func (s *observingStore) Delete(id string) {
	s.inner.Delete(id)
	if id != "" {
		s.on(id)
	}
}

func (s *observingStore) Len() int { return s.inner.Len() }

// buildDaemonStreamableHandler stitches the transport, store, and
// session bridge into a single http.Handler the daemon can mount on
// /mcp. Pulled out so cmd/gortex/daemon.go stays terse: one call
// returns the handler ready to assign to daemon.Server.HTTPHandler.
func buildDaemonStreamableHandler(disp daemon.MCPDispatcher, reg *daemon.SessionRegistry, router *daemon.Router, logger *zap.Logger, tokenFn func() string) *daemonHTTPSurface {
	bridge := newDaemonStreamableDispatcher(disp, reg, logger)
	// The MCP session TTL is its own policy knob (default 30m,
	// GORTEX_MCP_SESSION_IDLE_TTL to tune) — it used to borrow the
	// overlay subsystem's constant, which dodged even that knob's env
	// override. The resolved value rides Config.SessionTTL so the
	// transport can advertise it to clients.
	sessionTTL := streamable.SessionIdleTTLFromEnv(0)
	store := streamable.NewMemoryStore(sessionTTL)
	// An idle session the store expires on its own skips the wrapper's
	// Delete, so release its daemon session and notification sink here.
	store.SetOnEvict(bridge.onSessionEnded)
	wrapped := wrapStreamableStoreWithCleanup(store, bridge.onSessionEnded)
	var transport *streamable.Transport
	transport = streamable.New(streamable.Config{
		Dispatcher:            bridge,
		Store:                 wrapped,
		Logger:                logger,
		Router:                router,
		DispatcherRoutesTools: true,
		SessionTTL:            sessionTTL,
		InitializeHook: func(_ context.Context, state *streamable.SessionState) {
			// Bridge the new streamable session into the daemon's
			// session registry up-front so the daemon-status block
			// shows it before the first tool call lands.
			sess := bridge.acquire(state.ID, state.CWD)
			// Register it for server-initiated notifications too, the
			// way the unix socket does on connect, so pushes reach the
			// session's GET stream. The hook runs before initialize is
			// dispatched, so mcp-go marks the session initialized.
			bridge.sessionStarted(sess, func(frame []byte) error {
				// Push drops the frame when no GET stream is open or
				// its buffer is full; that is the stream's contract,
				// not a dead session, so it is never reported as an
				// error that would unbind the session's writer.
				transport.Push(sess.ID, json.RawMessage(frame))
				return nil
			})
		},
	})
	mux := http.NewServeMux()
	mux.Handle("POST /mcp", transport)
	mux.Handle("GET /mcp", transport)
	mux.Handle("DELETE /mcp", transport)
	mux.Handle("OPTIONS /mcp", transport)
	// Health probe so operators (and `gortex daemon http-status`
	// scripts) can verify the listener is up without dispatching an
	// MCP frame.
	// It answers 503 once a terminal health reason has held for the dwell
	// (see healthzState); until the daemon wires its health source, and
	// whenever it is healthy, it answers 200 with the same body as always.
	healthz := &healthzState{}
	mux.HandleFunc("GET /healthz", healthz.serve)
	// Always wrap: the middleware resolves the token per request, so a
	// request with no configured token is served unauthenticated and the
	// token can be rotated (added/changed/removed) without a restart.
	// The origin and Host guards sit outside it, because the request they
	// refuse is one a browser makes with the user's own credentials — an
	// unauthenticated loopback bind is reachable from any page the user
	// visits, and from a DNS-rebound one.
	//
	// proxyIdentityMiddleware sits INSIDE both, on the request path only:
	// it costs nothing for a refused request and everything downstream —
	// including the transport's own tryRouteToolCall, which builds its ctx
	// from r.Context() — then sees the caller's view identity. Being inside
	// auth is also what makes the session-store probe below safe: an
	// unauthenticated request never reaches it.
	//
	// The session lookup is THIS transport's store (the same one the
	// transport itself reads a moment later), so the cwd the middleware
	// forwards to a remote is byte-for-byte the cwd the local bind would
	// have used for the same request.
	handler := localHTTPGuard(
		bearerAuthMiddleware(proxyIdentityMiddleware(mux, sessionCWDLookup(wrapped)), tokenFn),
		daemonHTTPAllowedOrigins, tokenFn, daemonExtraHosts())
	return &daemonHTTPSurface{
		Handler:    handler,
		baseLeases: baseCorpusLeasesFor(disp),
		healthz:    healthz,
	}
}

// sessionCWDLookup adapts a streamable session store to the one question the
// proxy-identity middleware asks of it: "what cwd did this session declare?".
// Returns nil for a nil store so the middleware simply skips that source.
func sessionCWDLookup(store streamable.SessionStore) func(string) string {
	if store == nil {
		return nil
	}
	return func(sid string) string {
		state, ok := store.Get(sid)
		if !ok {
			return ""
		}
		return state.CWD
	}
}

// daemonHTTPSurface is the daemon's /mcp handler plus the one collaborator the
// /v1 surface cannot reach on its own: the lease manager materialized views
// and the retirement sweep share. Carrying it here keeps the wiring explicit —
// composeDaemonHTTPHandler hands it to the REST handler — instead of making
// internal/server reach for a process-global.
type daemonHTTPSurface struct {
	http.Handler
	baseLeases server.BaseCorpusLeases
	// healthz is the health source /healthz reads; SetHealthSource sets it.
	healthz *healthzState
}

// SetHealthSource wires the daemon's health into /healthz.
func (s *daemonHTTPSurface) SetHealthSource(source func() daemon.HealthSnapshot) {
	if s != nil {
		s.healthz.set(source)
	}
}

// baseCorpusLeasesFor lifts the lease manager off the dispatcher's in-process
// MCP server. It is deliberately THAT manager and no other: retirement runs in
// the checkout coordinators with it as the in-use predicate (see
// internal/serverstack/shared_server.go, "the lease manager must be the
// lifecycle's own"), so a reader pinning through a freshly-made manager would
// be invisible to the sweep and its generation could be deleted mid-read.
// Returns nil when the backend carries no view catalog — the /v1 reads then
// report pinned:false rather than claiming a hold they do not have.
func baseCorpusLeasesFor(disp daemon.MCPDispatcher) server.BaseCorpusLeases {
	d, ok := disp.(*mcpDispatcher)
	if !ok || d == nil || d.srv == nil {
		return nil
	}
	mat := d.srv.Materializer()
	if mat == nil || mat.Leases == nil {
		return nil
	}
	return mat.Leases
}

// proxyIdentityMiddleware attaches the caller's view identity to the request
// context so a tools/call the router proxies to a remote carries the same
// `X-Gortex-Cwd` / `Mcp-Session-Id` the caller sent here.
//
// The streamable transport decides local-vs-remote inside tryRouteToolCall,
// which builds its context from r.Context(); a remote hop from there reaches
// daemon.ServerClient.ProxyToolCtx, which forwards whatever identity the
// context carries. Attaching it at the mount means the /mcp surface and the
// /v1 surface agree on what a proxied call tells the remote about the caller's
// view — before this, a proxied call arrived with neither header and the
// remote answered from its own base corpus.
//
// The identity must be derived from the SAME three sources, in the SAME order,
// that the transport's own local bind uses (internal/mcp/streamable/
// transport.go, tryRouteToolCall): the tools/call `cwd` argument, then the
// session's cwd, then the `X-Gortex-Cwd` header. A header-only read covers
// exactly one client shape — the canonical Streamable-HTTP client supplies its
// cwd once, in `initialize._meta.cwd`, and sends no cwd header on any later
// request — so for that (majority) shape the local route bound the session's
// checkout while the proxied route forwarded nothing at all. sessionCWD is the
// transport's own session store, read here because the middleware runs before
// the transport has parsed the frame; nil disables that one source and leaves
// the other two intact.
func proxyIdentityMiddleware(next http.Handler, sessionCWD func(sessionID string) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
		var cwd string
		// 1. The call's own `cwd` argument. Peeked off the frame without
		//    consuming it — the transport re-reads r.Body below.
		cwd, r = peekProxyIdentityCWD(r)
		// 2. The session's cwd, which is where a canonical client's
		//    `initialize._meta.cwd` landed.
		if cwd == "" && sid != "" && sessionCWD != nil {
			cwd = strings.TrimSpace(sessionCWD(sid))
		}
		// 3. The header, for a client that sets one per request.
		if cwd == "" {
			cwd = strings.TrimSpace(r.Header.Get("X-Gortex-Cwd"))
		}
		id := daemon.ProxyIdentity{SessionID: sid, CWD: cwd}
		if !id.Empty() {
			r = r.WithContext(daemon.WithProxyIdentity(r.Context(), id))
		}
		next.ServeHTTP(w, r)
	})
}

// maxProxyIdentityPeek bounds how much of a request body the identity peek
// buffers. A JSON-RPC tools/call frame is kilobytes; anything past the bound
// is streamed through untouched (and simply yields no peeked cwd), so a large
// body can never be pulled into memory by this middleware.
const maxProxyIdentityPeek = 1 << 20

// peekProxyIdentityCWD reads the `params.arguments.cwd` of a POST /mcp
// tools/call frame and hands the request back with its body intact.
//
// Non-POST requests (the SSE GET stream, DELETE, OPTIONS) are returned
// untouched: they carry no frame, and buffering a long-lived GET body would be
// actively wrong.
func peekProxyIdentityCWD(r *http.Request) (string, *http.Request) {
	if r == nil || r.Method != http.MethodPost || r.Body == nil || r.Body == http.NoBody {
		return "", r
	}
	orig := r.Body
	head, err := io.ReadAll(io.LimitReader(orig, maxProxyIdentityPeek))
	// Whatever was consumed must go back in front of the remainder, error or
	// not: the transport is the one that gets to report a broken body.
	r.Body = &rewoundBody{Reader: io.MultiReader(bytes.NewReader(head), orig), closer: orig}
	if err != nil {
		return "", r
	}
	return toolCallFrameCWD(head), r
}

// rewoundBody re-serves already-read bytes ahead of the untouched remainder of
// the original stream, and closes that original on Close.
type rewoundBody struct {
	io.Reader
	closer io.Closer
}

func (b *rewoundBody) Close() error { return b.closer.Close() }

// toolCallFrameCWD extracts the `cwd` argument from a JSON-RPC tools/call
// frame. Only tools/call is peeked — it is the one method the transport routes
// — and `arguments` is decoded through json.RawMessage because a missing key
// and an explicit `null` both mean "no arguments" at the MCP layer.
func toolCallFrameCWD(frame []byte) string {
	if len(frame) == 0 {
		return ""
	}
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil || envelope.Method != "tools/call" {
		return ""
	}
	if len(envelope.Params.Arguments) == 0 {
		return ""
	}
	var args struct {
		Cwd string `json:"cwd"`
	}
	if err := json.Unmarshal(envelope.Params.Arguments, &args); err != nil {
		return ""
	}
	return strings.TrimSpace(args.Cwd)
}

// browserOriginGuard refuses a request a browser sent on behalf of another
// site.
//
// A loopback HTTP bind is not private: every page in the user's browser can
// reach 127.0.0.1, and the Streamable transport has no Origin check of its
// own (its allowlist was never wired, and has been removed). With the
// surface's default of no
// auth token on a localhost bind, that made the full MCP tool catalogue —
// file reads and writes included — reachable from any site the user happened
// to open.
//
// A request whose Origin is not on the allowlist is refused. A request with
// NO Origin header is refused too when its Sec-Fetch-Site metadata says a
// browser sent it from another site ("cross-site" or "same-site"): that is a
// no-cors GET from an <img> or <script>, or an iframe load, which carries no
// Origin but still runs the handler. A top-level navigation (the user
// following a link) is the exception; see isTopLevelNavigation. Requests without either header — ordinary MCP and
// CLI clients, which are not browsers — and same-origin or user-initiated
// ("none") browser requests pass, so the guard costs nothing for real
// clients. Operators serving a genuine web front end name its origin
// explicitly. "*" and "null" are never allowlist entries: neither names one
// site (startup warns about them; see warnIgnoredBrowserOrigins).
//
// Every response carries X-Content-Type-Options: nosniff and
// Cross-Origin-Resource-Policy: same-origin, so a page that does get a
// response cannot load it as a script, stylesheet or image.
func browserOriginGuard(next http.Handler, allowed []string) http.Handler {
	return originGuard(next, allowed, true)
}

// originGuard is browserOriginGuard with the top-level-navigation exception
// optional: the pprof listener turns it off, so a link from another site
// cannot start a CPU profile or trace.
func originGuard(next http.Handler, allowed []string, allowNavigation bool) http.Handler {
	allowSet := make(map[string]struct{}, len(allowed))
	for _, o := range allowed {
		if o = strings.ToLower(strings.TrimSpace(o)); o != "" && o != "*" && o != "null" {
			allowSet[o] = struct{}{}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		origin := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
		if origin != "" {
			if _, ok := allowSet[origin]; ok {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "forbidden: cross-origin requests are not accepted; "+
				"configure an explicit trusted web origin to permit browser access", http.StatusForbidden)
			return
		}
		switch strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))) {
		case "cross-site", "same-site":
			if !allowNavigation || !isTopLevelNavigation(r) {
				http.Error(w, "forbidden: cross-site browser requests are not accepted", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// isTopLevelNavigation reports whether r is a top-level navigation to the
// listener — for example the user following a link, or a script-driven
// redirect — a GET loaded as the whole document. The page that started it
// cannot read the response, and no GET route on the tool listeners changes
// state, so a navigation is let through where an <img>, <script> or iframe
// load from another site is not.
func isTopLevelNavigation(r *http.Request) bool {
	return r.Method == http.MethodGet &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")), "navigate") &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")), "document")
}

// loopbackHostGuard refuses a request whose Host is not a loopback name or
// address, a default local alias, or one of extraHosts while the surface has
// no auth token.
//
// The Origin guard cannot see DNS rebinding: a page whose name has been
// re-pointed at 127.0.0.1 is same-origin with the listener, so its GETs carry
// no Origin and no cross-site fetch metadata. Its Host header still names the
// attacker's domain. A token-less listener only ever binds loopback, and
// local clients address it as localhost, 127.0.0.1 or [::1], so the Host check
// costs them nothing. Also accepted by default: "localhost." with its
// trailing dot, an absent Host (an HTTP/1.0 health check; browsers always
// send one), and Docker's host.docker.internal and gateway.docker.internal
// (a container reaching the host). The Docker names are a residual: where
// they are not pinned in the hosts file, an attacker who controls DNS on the
// user's network could resolve one of them to the attacker's page and then
// rebind it to 127.0.0.1. Such a page reaches only GET routes — tool calls
// and other POSTs carry its Origin and are refused. Configure a token, or
// reach the listener by loopback name only, to close it. With a
// token configured the check is skipped: a rebound page cannot present the
// token, and a non-loopback bind (which requires one) is legitimately reached
// by its own name. tokenFn is resolved per request, matching the daemon's
// rotatable token; nil means no token.
func loopbackHostGuard(next http.Handler, tokenFn func() string, extraHosts []string) http.Handler {
	allowed := tokenlessAllowedHosts(extraHosts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tokenFn != nil && tokenFn() != "" {
			next.ServeHTTP(w, r)
			return
		}
		if host := strings.TrimSpace(r.Host); host != "" && !server.HostAllowed(host, allowed) {
			http.Error(w, "forbidden: this listener has no auth token and answers only to local Host names; "+
				"address it as localhost or 127.0.0.1, pass --http-allowed-host <name> to accept this name, "+
				"or configure an auth token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// defaultTokenlessHosts are the Host names, beyond loopback literals and
// "localhost", that a token-less listener answers to without configuration.
var defaultTokenlessHosts = []string{
	"localhost.",
	"host.docker.internal", "host.docker.internal.",
	"gateway.docker.internal", "gateway.docker.internal.",
}

// daemonExtraHosts is the daemon's --http-allowed-host list together with its
// older spelling, --conversation-host.
func daemonExtraHosts() []string {
	return append(append([]string(nil), daemonHTTPAllowedHosts...), daemonHTTPConversationAllow...)
}

// tokenlessAllowedHosts is the extra-Host list a token-less listener (and the
// conversation routes behind it) accepts: the defaults plus the operator's
// --http-allowed-host entries.
func tokenlessAllowedHosts(extra []string) []string {
	return append(append([]string(nil), defaultTokenlessHosts...), extra...)
}

// loopbackOnlyHostGuard refuses any Host but a loopback name or address
// ("localhost", "localhost.", 127.0.0.0/8, [::1]) or an absent Host. Unlike
// loopbackHostGuard it takes no aliases: it guards the pprof listener, which
// is loopback-only and never has a token.
func loopbackOnlyHostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host := strings.TrimSpace(r.Host); host != "" && !server.HostAllowed(host, []string{"localhost."}) {
			http.Error(w, "forbidden: this listener answers only to localhost or 127.0.0.1", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// localHTTPGuard is the outermost wrapper of every loopback tool surface
// (daemon /mcp and /v1, mcp --server, eval-server): the browser
// Origin / fetch-metadata guard around the token-less Host check.
func localHTTPGuard(next http.Handler, allowedOrigins []string, tokenFn func() string, extraHosts []string) http.Handler {
	return browserOriginGuard(loopbackHostGuard(next, tokenFn, extraHosts), allowedOrigins)
}

// staticToken adapts a fixed token to localHTTPGuard's per-request source.
func staticToken(token string) func() string {
	return func() string { return token }
}

// warnIgnoredBrowserOrigins reports, through warn, each allowlist entry that
// names no single site: "*" would mean every page, and "null" is the opaque
// origin any sandboxed iframe or file:// page sends. The guard ignores both;
// the warning tells the operator the entry grants nothing, without refusing to
// start a configuration that used to start.
func warnIgnoredBrowserOrigins(flag string, origins []string, warn func(string)) {
	for _, o := range origins {
		o = strings.TrimSpace(o)
		switch strings.ToLower(o) {
		case "*", "null":
			warn(fmt.Sprintf("%s %q is ignored: it does not name one site, so it grants no browser access; name the exact trusted web origin (scheme://host[:port])", flag, o))
		}
	}
}

// bearerAuthMiddleware gates every request behind a bearer token resolved
// per request via tokenFn (so the token can rotate without a restart).
// When tokenFn returns "", the request is served unauthenticated.
// /healthz is exempt so liveness probes don't need a token.
func bearerAuthMiddleware(next http.Handler, tokenFn func() string) http.Handler {
	if tokenFn == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		token := tokenFn()
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		// Constant-time compare (matching internal/server/auth.go) so the
		// per-byte comparison does not leak the token to a timing oracle on a
		// network-bound listener.
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gortex"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Compile-time check: the dispatcher satisfies streamable.Dispatcher.
var _ streamable.Dispatcher = (*daemonStreamableDispatcher)(nil)

// Compile-time check: the observing store satisfies SessionStore.
var _ streamable.SessionStore = (*observingStore)(nil)
