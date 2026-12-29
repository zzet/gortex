// Package server exposes Gortex MCP tools over HTTP/JSON.
// It provides the general-purpose HTTP handler used by both the standalone
// server command and the eval server.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/mcp/streamable"
	"github.com/zzet/gortex/internal/server/hub"
	"go.uber.org/zap"
)

// Handler wraps an MCP server's tool dispatch as an HTTP handler.
// All routes live under /v1/*:
//
//	GET  /v1/health       status + node/edge counts + uptime
//	GET  /v1/tools        list of available MCP tools
//	POST /v1/tools/{name} invoke a tool with JSON arguments
//	GET  /v1/stats        graph stats by kind/language
//	GET  /v1/graph        full brief-graph dump (nodes+edges+stats)
//	GET  /v1/events       SSE stream of graph-change events
//	GET  /v1/activity     ring buffer of recent graph-change events
//	GET  /v1/caveats      aggregated hotspots/dead-code/cycles/guards
//	GET  /v1/dashboard    bundled snapshot for the dashboard hero
//	GET  /v1/repos        per-repository node/edge/kind breakdown
//	GET  /v1/processes    discovered execution flows
//	GET  /v1/contracts    detected API/event/URL contracts
//	GET  /v1/communities  community detection result
//	GET  /v1/guards       guard rule evaluation status
//
// /v1/graph scoping (?project/?repo) and /v1/events streaming require
// a ConfigManager and an event hub respectively, wired via
// SetConfigManager / SetEventHub after construction.
type Handler struct {
	mcpServer     *mcpserver.MCPServer
	graph         graph.Store
	repoSnapshot  repoSnapshotCache
	statsSnapshot statsSnapshotCache
	graphDumpSlot chan struct{}
	graphPreview  graphPreviewCache
	version       string
	logger        *zap.Logger
	mux           *http.ServeMux
	startTime     time.Time
	eventHub      *hub.Hub               // nil when watch mode is off
	configManager *config.ConfigManager  // nil in single-repo mode
	serverID      string                 // UUID; empty until SetServerID wires it
	activity      *activityBuffer        // ring buffer of recent graph events
	overlays      *daemon.OverlayManager // nil when overlay support is off
	router        *daemon.Router         // nil when single-server (no servers.toml)
	decision      *daemon.ProxyDecision  // shared peek→route→outcome helper; nil until SetRouter
	streamable    *streamable.Transport  // nil when the MCP 2026 Streamable HTTP path is off
	readOnly      bool                   // self-advertised /v1/health write posture
	capabilities  []string               // self-advertised federation caps; nil => baseline

	// Conversation-log inspection. convDir enables the /v1/conversations*
	// routes (empty => the sink is off and the routes report no sessions).
	// convAllow extends the loopback allowlist the route-scoped
	// DNS-rebind guard honors; convTokenFn supplies the configured auth
	// token so the guard can let a valid token-authed non-loopback
	// request pass (cooperating with --http-auth-token, not duplicating it).
	convDir     string
	convAllow   []string
	convTokenFn func() string

	// baseLeases is how a non-tool read holds the base corpus for the
	// lifetime of its response. Nil leaves those endpoints reading the
	// store the way they always did, and makes them say so on the rider
	// (pinned:false) instead of implying a hold they do not have.
	baseLeases BaseCorpusLeases

	// readAdmission admits a direct store read the way a tool call is
	// admitted (see SetDirectReadAdmission). Nil admits every read.
	readAdmission DirectReadAdmission

	// cwdAdmission applies the daemon's complete tracked-repository admission to
	// an explicit cwd on /v1/tools calls. It may return either a structured
	// refusal or a synthetic readiness response. Nil preserves standalone-server
	// behavior.
	cwdAdmission func(context.Context, string, string, map[string]any) (int, []byte, bool)

	// promoteTool promotes a deferred tool on demand before a by-name
	// dispatch (see SetToolPromoter). Nil leaves deferred tools unreachable
	// until something else promotes them.
	promoteTool func(ctx context.Context, name string) bool

	// healthSource reports why the daemon is not fully healthy (see
	// SetHealthSource). Nil reports "ok", as before.
	healthSource func() daemon.HealthSnapshot

	// sessionKnown reports whether a session id names a live,
	// server-minted MCP session (see SetSessionLookup). An overlay
	// cohort is accepted only under such a session. Nil knows no
	// session, so every cohort request is refused.
	sessionKnown func(id string) bool
}

// SetSessionLookup wires the check that an `Mcp-Session-Id` /
// `?session_id=` names a live MCP session the server minted. It gates
// only X-Gortex-Overlay-Session: a cohort lives under its session
// (`<session-id>/<cohort>`), so it must belong to a session that
// exists. The lookup must not create or refresh a session. Requests
// without the cohort header are unaffected.
func (h *Handler) SetSessionLookup(fn func(id string) bool) { h.sessionKnown = fn }

// attachOverlayCohort attaches the request's X-Gortex-Overlay-Session
// cohort to ctx, or refuses the request when the cohort has no session
// to own it: no session id at all (overlay_cohort_requires_session), or
// one the server does not know — never minted, expired, or ended
// (overlay_cohort_session_unknown). A cohort name that is not 1-64
// letters, digits, ".", "_" or "-" (in particular one containing "/")
// is refused with overlay_cohort_invalid. A refused request never reaches
// tool dispatch, so it neither creates a session nor touches overlay
// state. Without the header ctx is returned unchanged.
func (h *Handler) attachOverlayCohort(ctx context.Context, w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	cohort := r.Header.Get("X-Gortex-Overlay-Session")
	if cohort == "" {
		return ctx, true
	}
	sid := requestSessionID(r)
	if sid == "" {
		WriteJSON(w, http.StatusBadRequest, gortexmcp.StructuredError{
			ErrorCode: gortexmcp.ErrCodeOverlayCohortRequiresSession,
			Message:   gortexmcp.ErrOverlayCohortRequiresSession.Error(),
		})
		return ctx, false
	}
	if err := gortexmcp.ValidateOverlayCohortName(cohort); err != nil {
		WriteJSON(w, http.StatusBadRequest, gortexmcp.StructuredError{
			ErrorCode: gortexmcp.ErrCodeOverlayCohortInvalid,
			Message:   err.Error(),
		})
		return ctx, false
	}
	if h.sessionKnown == nil || !h.sessionKnown(sid) {
		WriteJSON(w, http.StatusNotFound, gortexmcp.StructuredError{
			ErrorCode: gortexmcp.ErrCodeOverlayCohortSessionUnknown,
			Message:   "X-Gortex-Overlay-Session names a cohort under an unknown or expired MCP session; open a new session and retry with its id",
		})
		return ctx, false
	}
	return gortexmcp.WithOverlayCohortID(ctx, cohort), true
}

// NewHandler creates an HTTP handler that dispatches to MCP tools.
func NewHandler(mcpServer *mcpserver.MCPServer, g graph.Store, version string, logger *zap.Logger) *Handler {
	h := &Handler{
		mcpServer: mcpServer,
		graph:     graph.WithWithdrawnRepoFilter(g),
		version:   version,
		logger:    logger,
		mux:       http.NewServeMux(),
		startTime: time.Now(),
		activity:  newActivityBuffer(100),

		graphDumpSlot: make(chan struct{}, 1),
	}
	h.registerRoutes()
	return h
}

// Mux returns the underlying ServeMux so sub-handlers can register
// additional routes (e.g. eval-specific /augment endpoint).
func (h *Handler) Mux() *http.ServeMux { return h.mux }

// Graph returns the graph instance for sub-handlers that need direct access.
func (h *Handler) Graph() graph.Store { return h.graph }

// SetEventHub wires the watch-mode event hub so /v1/events can stream
// graph-change events to subscribers, and starts the activity-buffer
// collector so /v1/activity can backfill the dashboard feed. When nil,
// /v1/events responds with a single keepalive frame and closes.
func (h *Handler) SetEventHub(h2 *hub.Hub) {
	h.eventHub = h2
	h.startActivityCollector(h2)
}

// SetConfigManager wires the multi-repo config so /v1/graph can scope
// its dump by ?project=<name>. Without it, only ?repo=<name> filtering
// is available.
func (h *Handler) SetConfigManager(cm *config.ConfigManager) { h.configManager = cm }

// SetServerID attaches a stable UUID to /v1/stats responses so daemon
// clients can detect server restarts (and therefore index-restart
// races) by watching for id changes.
func (h *Handler) SetServerID(id string) { h.serverID = id }

// ServeHTTP implements http.Handler with panic recovery middleware.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			stack := debug.Stack()
			h.logger.Error("panic recovered in HTTP handler",
				zap.Any("panic", rec),
				zap.String("stack", string(stack)),
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
			)
			WriteJSONError(w, http.StatusInternalServerError, "internal server error")
		}
	}()
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) registerRoutes() {
	// Endpoints that read the shared store directly take the same read
	// admission a tool call takes. Health only holds it: liveness must
	// answer while a repository is pending.
	h.mux.HandleFunc("GET /v1/health", h.admitDirectRead(h.handleHealth, nil, false))
	h.mux.HandleFunc("GET /v1/tools", h.handleListTools)
	h.mux.HandleFunc("POST /v1/tools/", h.handleToolCall)
	h.mux.HandleFunc("GET /v1/stats", h.admitDirectRead(h.handleStats, nil, true))
	h.mux.HandleFunc("GET /v1/graph", h.admitDirectRead(h.handleGetGraph, h.graphReadScope, true))
	h.mux.HandleFunc("GET /v1/graph/constellation", h.admitDirectRead(h.handleConstellation, nil, true))
	h.mux.HandleFunc("GET /v1/graph/3d", h.admitDirectRead(h.handleGraph3D, nil, true))
	h.mux.HandleFunc("GET /v1/subgraph", h.admitDirectRead(h.handleSubGraph, nil, true))
	h.mux.HandleFunc("GET /v1/events", h.handleEvents)
	h.mux.HandleFunc("GET /v1/activity", h.handleActivity)
	h.mux.HandleFunc("GET /v1/caveats", h.admitDirectRead(h.handleCaveats, nil, true))
	h.mux.HandleFunc("GET /v1/dashboard", h.admitDirectRead(h.handleDashboard, nil, true))
	h.mux.HandleFunc("GET /v1/repos", h.admitDirectRead(h.handleRepos, nil, true))
	h.mux.HandleFunc("GET /v1/processes", h.handleProcesses)
	h.mux.HandleFunc("GET /v1/contracts", h.handleContracts)
	h.mux.HandleFunc("GET /v1/contracts/validate", h.handleContractsValidate)
	h.mux.HandleFunc("GET /v1/communities", h.handleCommunities)
	h.mux.HandleFunc("GET /v1/guards", h.handleGuards)
	// Agent-conversation session inspection. These routes egress raw LLM
	// I/O, so each one applies the route-scoped DNS-rebind guard
	// (guardConversationRoute) internally — the guard is NOT in
	// ServeHTTP, so other routes are unaffected.
	h.mux.HandleFunc("GET /v1/conversations", h.handleConversations)
	h.mux.HandleFunc("GET /v1/conversations/ui", h.handleConversationsUI)
	h.mux.HandleFunc("GET /v1/conversations/{session}", h.handleConversationSession)
	// Workspace roster discovery. The daemon side calls this when it
	// doesn't yet know which server owns a given workspace; the
	// response lets the daemon's lookup path skip a roundtrip on every
	// subsequent query against the workspace.
	h.mux.HandleFunc("GET /v1/workspaces/{ws}/repos", h.admitDirectRead(h.handleWorkspaceRoster, nil, true))
	// Editor overlay sessions. Clients register a session, push file
	// overlays for in-flight edits, and the server merges them on top
	// of the indexed graph for the duration of the session. The actual
	// merge is the daemon's responsibility (router); these endpoints
	// just expose the OverlayManager to MCP clients.
	h.mux.HandleFunc("POST /v1/overlay/sessions", h.handleOverlayRegister)
	h.mux.HandleFunc("DELETE /v1/overlay/sessions/{id}", h.handleOverlayDrop)
	h.mux.HandleFunc("PUT /v1/overlay/sessions/{id}/files", h.handleOverlayPush)
	h.mux.HandleFunc("DELETE /v1/overlay/sessions/{id}/files", h.handleOverlayDelete)
	h.mux.HandleFunc("GET /v1/overlay/sessions/{id}/files", h.handleOverlayList)
}

// SetOverlayManager wires an OverlayManager into the handler so the
// /v1/overlay/* endpoints become live. Called by the server / daemon
// during construction; nil disables those endpoints (they return 503).
func (h *Handler) SetOverlayManager(m *daemon.OverlayManager) { h.overlays = m }

// SetRouter wires the hybrid-read query router. When set,
// /v1/tools/<name> calls flow through the router;
// remote workspaces proxy via daemon.ServerClient.ProxyTool, local
// ones fall through to the in-process MCP tool dispatch. Nil
// disables routing (the legacy single-server behaviour).
func (h *Handler) SetRouter(r *daemon.Router) {
	h.router = r
	h.decision = daemon.NewProxyDecision(func() *daemon.Router { return h.router })
}

// SetCWDAdmission wires the MCP dispatcher's tracked-repository admission into
// the REST tool entrypoint. Requests that do not name a cwd bypass this check.
// A handled result supplies its HTTP status and already-encoded JSON body.
func (h *Handler) SetCWDAdmission(fn func(context.Context, string, string, map[string]any) (int, []byte, bool)) {
	h.cwdAdmission = fn
}

// SetToolPromoter wires the promote-on-demand hook for deferred tools.
// Under the defer-mode tool surface (the `core` default) most tools live
// in a lazy catalog and are unknown to the MCP server until promoted, so
// a by-name dispatch on /v1/tools/{name} or CallToolStrict would 404
// without it. The router path promotes on its own; this covers the
// direct-dispatch path used when no router is wired. Pass
// gortexmcp.Server.EnsureToolPromotedForSession so promotion stays gated
// on the session surface carried by ctx. Nil disables promotion.
func (h *Handler) SetToolPromoter(fn func(ctx context.Context, name string) bool) {
	h.promoteTool = fn
}

// lookupTool returns the live tool registered under name, promoting it
// from the deferred catalog first when a promoter is wired.
func (h *Handler) lookupTool(ctx context.Context, name string) *mcpserver.ServerTool {
	tool := h.mcpServer.GetTool(name)
	if tool == nil && h.promoteTool != nil && h.promoteTool(ctx, name) {
		tool = h.mcpServer.GetTool(name)
	}
	return tool
}

// Router returns the currently-wired router (or nil). Exposed so
// composite wire-ups can share a single router instance across the
// /v1/tools/* surface and the new /mcp Streamable HTTP transport.
func (h *Handler) Router() *daemon.Router { return h.router }

// SetStreamableTransport wires the MCP 2026 Streamable HTTP transport
// onto /mcp (POST/GET/DELETE). The same Handler still serves the
// legacy /v1/tools/<name> shape so existing clients keep working;
// new clients negotiate the stateless transport on the canonical
// endpoint. Passing nil hides the route (returns 404).
func (h *Handler) SetStreamableTransport(t *streamable.Transport) {
	h.streamable = t
	if t == nil {
		return
	}
	h.mux.Handle("POST /mcp", t)
	h.mux.Handle("GET /mcp", t)
	h.mux.Handle("DELETE /mcp", t)
	h.mux.Handle("OPTIONS /mcp", t)
}

// StreamableTransport returns the wired transport, or nil. Exposed so
// callers can register diagnostics push notifications onto the SSE
// stream via Transport.Push.
func (h *Handler) StreamableTransport() *streamable.Transport { return h.streamable }

// peekRouteContext sniffs the `workspace` / `cwd` arg overrides out
// of an MCP tool-call body without disturbing it. The body is left
// available for the local executor to re-parse; we only read enough
// to make a routing decision. Both nested-args (`{"arguments":
// {"workspace": "..."}}`) and flat-args (`{"workspace": "..."}`)
// shapes are handled — the local handler tolerates both, so the
// router does too.
func (h *Handler) peekRouteContext(body []byte, r *http.Request) (scope, cwd string) {
	if len(body) > 0 {
		var nested struct {
			Arguments struct {
				Workspace string `json:"workspace"`
				Cwd       string `json:"cwd"`
			} `json:"arguments"`
			Workspace string `json:"workspace"`
			Cwd       string `json:"cwd"`
		}
		if err := json.Unmarshal(body, &nested); err == nil {
			if nested.Arguments.Workspace != "" {
				scope = nested.Arguments.Workspace
			} else if nested.Workspace != "" {
				scope = nested.Workspace
			}
			if nested.Arguments.Cwd != "" {
				cwd = nested.Arguments.Cwd
			} else if nested.Cwd != "" {
				cwd = nested.Cwd
			}
		}
	}
	if cwd == "" {
		cwd = requestViewCWD(r)
	}
	return scope, cwd
}

// peekToolArguments returns the argument object accepted by the REST tool
// endpoint. Nested MCP-style arguments take precedence over the legacy flat
// body, matching the routing context parser above.
func peekToolArguments(body []byte) map[string]any {
	var nested struct {
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal(body, &nested) != nil {
		return nil
	}
	if nested.Arguments != nil {
		return nested.Arguments
	}
	var flat map[string]any
	if json.Unmarshal(body, &flat) != nil {
		return nil
	}
	return flat
}

// requestViewCWD returns the workspace boundary this request names: the
// `X-Gortex-Cwd` header, or the `?cwd=` query fallback for a browser / curl
// client that cannot set headers. Trimmed at every read site, exactly as
// peekRouteContext and the Streamable transport trim it, so a padded value
// never silently becomes a different workspace boundary.
func requestViewCWD(r *http.Request) string {
	if r == nil {
		return ""
	}
	if cwd := strings.TrimSpace(r.Header.Get("X-Gortex-Cwd")); cwd != "" {
		return cwd
	}
	// A browser loading the URL from another site (an <img>, a link) can set
	// the query but not the header; it must not name a path to discover.
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))) {
	case "cross-site", "same-site":
		return ""
	}
	return strings.TrimSpace(r.URL.Query().Get("cwd"))
}

// requestSessionID returns the caller's real MCP session id for this request:
// `Mcp-Session-Id` (what an MCP Streamable HTTP client sends) or the
// `?session_id=` query fallback used by curl / integration tests.
func requestSessionID(r *http.Request) string {
	if r == nil {
		return ""
	}
	return firstNonEmpty(r.Header.Get("Mcp-Session-Id"), r.URL.Query().Get("session_id"))
}

// requestToolContext attaches the caller's identity to a context that is about
// to run an MCP tool in-process.
//
// This is the same attachment handleToolCall makes, factored out so the
// tool-backed /v1 endpoints (/v1/processes, /v1/contracts, /v1/communities,
// /v1/caveats, /v1/dashboard) reach the tool middleware with the caller's
// session id and workspace boundary instead of a bare r.Context(). Without it
// those endpoints run the full view seam with nothing to resolve from, so
// SelectorAuto has no binding and every answer comes from the base corpus no
// matter which checkout the caller is in.
//
// It returns false after writing the refusal when the request names an
// overlay cohort it cannot own (see attachOverlayCohort).
func (h *Handler) requestToolContext(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	if r == nil {
		return context.Background(), true
	}
	ctx := r.Context()
	if sid := requestSessionID(r); sid != "" {
		ctx = gortexmcp.WithSessionID(ctx, sid)
	}
	ctx, ok := h.attachOverlayCohort(ctx, w, r)
	if !ok {
		return ctx, false
	}
	if cwd := requestViewCWD(r); cwd != "" {
		ctx = gortexmcp.WithSessionCWD(ctx, cwd)
	}
	return ctx, true
}

// --- base-corpus binding for the non-tool /v1 reads ---

// BaseCorpusLeases is the seam a non-tool HTTP read holds the base corpus
// through. *graphview.LeaseManager satisfies it directly, and it must be the
// lifecycle's own manager — retirement runs with that manager as its in-use
// predicate, so a reader leasing through any other one is invisible to the
// sweep and its generation can be deleted mid-read.
type BaseCorpusLeases interface {
	AcquireBaseCorpus(prefix string) *graphview.BasePin
}

// SetBaseCorpusLeases wires the lease manager the /v1 direct-store endpoints
// pin the base corpus through. Nil (or never calling it) leaves those reads
// unleased and makes them say so: the rider reports pinned:false rather than
// claiming a hold the response does not have.
func (h *Handler) SetBaseCorpusLeases(l BaseCorpusLeases) { h.baseLeases = l }

// BaseScopedRider is what a /v1 endpoint that answers from the base corpus
// says about its own answer.
//
// The vocabulary is the tool surface's rider vocabulary (requested_view /
// actual_view / exact / fallback_reason / base_scoped / base_changed — see
// internal/mcp/view_request.go's viewRiderFields), so a client reads one shape
// across both surfaces. What it must never do is present the base corpus as an
// exact answer to a caller that named a different view: these endpoints have
// no view-routed graph read, and saying so is the whole point of the block.
type BaseScopedRider struct {
	// RequestedView is the view the caller named, when it named one.
	RequestedView string `json:"requested_view,omitempty"`
	// ActualView is always "base" here: these endpoints read the shared
	// indexed corpus.
	ActualView string `json:"actual_view"`
	// Exact reports whether the answer describes the view that was asked
	// for. False whenever a caller named a checkout, and false when the
	// corpus moved underneath the read.
	Exact bool `json:"exact"`
	// FallbackReason explains an inexact answer; set exactly when Exact is
	// false.
	FallbackReason string `json:"fallback_reason,omitempty"`
	// BaseScoped names the capabilities a base-scoped read answered.
	BaseScoped []string `json:"base_scoped,omitempty"`
	// BaseChanged reports that the base corpus moved while this response
	// was being read, so the answer may mix two generations. Observed, not
	// prevented: a lease protects lifetime, not bytes.
	BaseChanged bool `json:"base_changed,omitempty"`
	// Pinned reports that the base generation was leased for the lifetime
	// of this response.
	Pinned bool `json:"pinned"`
}

// baseRead is one non-tool response's hold on the base corpus.
//
// Two things it is: a generation-zero + owner pin that lives exactly as long
// as the response body is being built (so a retirement sweep waits behind the
// read instead of through it), and the witness that answers "did the corpus
// move under me?" when the read finishes. close() is mandatory and idempotent;
// the rider it returns is nil when there is nothing to say, which is what
// keeps an ordinary unbound /v1 response byte-identical to what it was.
type baseRead struct {
	pin       *graphview.BasePin
	requested string
	caps      []graphview.CapabilityID
	// closed records that close() ran, which is the normal path and the
	// path that releases the pin. release() reads it to tell "the handler
	// finished" from "the handler died between acquire and close".
	closed bool
}

// beginBaseRead pins the base corpus for the rest of this response.
//
// prefix names the repository whose corpus is being read; "" (every
// whole-store endpoint) still pins generation zero, because the generation is
// shared and reading it is what needs pinning whether or not an owner is
// registered to speak for it (graphview.LeaseManager.AcquireBaseCorpus).
func (h *Handler) beginBaseRead(r *http.Request, prefix string, caps ...graphview.CapabilityID) *baseRead {
	br := &baseRead{caps: caps}
	if cwd := requestViewCWD(r); cwd != "" {
		br.requested = graphview.Selector{Kind: graphview.SelectorWorktree, Path: cwd}.String()
	}
	if h.baseLeases != nil {
		br.pin = h.baseLeases.AcquireBaseCorpus(prefix)
	}
	return br
}

// storeFor returns the graph.Store handle this HTTP request should read from.
// Requests admitted before a repository withdrawal began (via direct read
// admission or their base pin) keep seeing that repository via
// AllowingWithdrawnStore; pinnedWithdrawn is true so callers bypass shared
// response caches and neither read nor pollute post-withdrawal cache entries.
func (h *Handler) storeFor(r *http.Request, read *baseRead) (store graph.Store, pinnedWithdrawn bool) {
	if h == nil || h.graph == nil {
		return nil, false
	}
	withdrawn := graph.WithdrawnRepoPrefixes(h.graph)
	if len(withdrawn) == 0 {
		return h.graph, false
	}
	var allowed []string
	appendIfWithdrawn := func(prefix string) {
		if prefix == "" || !slices.Contains(withdrawn, prefix) || slices.Contains(allowed, prefix) {
			return
		}
		allowed = append(allowed, prefix)
	}
	if r != nil {
		for _, prefix := range admittedReadPrefixesFromContext(r.Context()) {
			appendIfWithdrawn(prefix)
		}
	}
	if read != nil && read.pin != nil {
		appendIfWithdrawn(read.pin.PinnedRepoPrefix())
	}
	if len(allowed) == 0 {
		return h.graph, false
	}
	return graph.AllowingWithdrawnStore(h.graph, allowed...), true
}

// close releases the pin and returns the truthful rider for the response, or
// nil when the request named no view and nothing moved — in which case the
// payload is exactly the one this endpoint has always produced.
func (b *baseRead) close() *BaseScopedRider {
	if b == nil {
		return nil
	}
	b.closed = true
	changed := b.pin.ValidateCurrent() == graphview.ErrBaseCorpusChanged
	pinned := len(b.pin.Generations()) > 0
	b.pin.Release()
	if b.requested == "" && !changed {
		return nil
	}
	rider := &BaseScopedRider{
		RequestedView: b.requested,
		ActualView:    string(graphview.SelectorBase),
		Exact:         b.requested == "" && !changed,
		BaseScoped:    capabilityNames(b.caps),
		BaseChanged:   changed,
		Pinned:        pinned,
	}
	if !rider.Exact {
		switch {
		case b.requested != "" && changed:
			rider.FallbackReason = "this endpoint reads the base corpus, which moved while the response was being read"
		case b.requested != "":
			rider.FallbackReason = "this endpoint reads the base corpus; /v1 has no view-routed graph read"
		default:
			rider.FallbackReason = "the base corpus moved while the response was being read"
		}
	}
	return rider
}

// release is the panic net every pinning handler defers.
//
// It is NOT the normal-path release: close() is, and close() is what renders
// the rider. release() fires only when close() never ran — a panic between
// acquiring the pin and finishing the response — because the ServeHTTP
// recovery middleware above turns the panic into a 500 and runs no
// release of its own, and graphview.LeaseManager finalises a closing
// repository owner only once its reader count reaches zero. A leaked reader
// therefore wedges that owner's closure for the life of the process, silently
// and once per failed request.
//
// Safe on a nil baseRead and on a nil pin, and idempotent (BasePin.Release
// is), so deferring it costs nothing on the path that already closed.
func (b *baseRead) release() {
	if b == nil || b.closed {
		return
	}
	b.pin.Release()
}

// capabilityNames renders capability ids for the wire, in declaration order.
func capabilityNames(caps []graphview.CapabilityID) []string {
	if len(caps) == 0 {
		return nil
	}
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		out = append(out, string(c))
	}
	return out
}

// --- /health ---

const (
	// APIVersion is the major version of the /v1 HTTP contract this
	// server speaks. A federation peer refuses to federate across an
	// incompatible major.
	APIVersion = 1
	// SchemaVersion is the major version of the graph schema (node/edge
	// shape) this server exposes. Federation refuses across an
	// incompatible major schema.
	SchemaVersion = 1
)

// HealthResponse is the JSON structure for the /health endpoint. The
// schema_version / api_version / read_only / capabilities fields let a
// federation peer negotiate compatibility and posture before it routes
// any query; a remote that does not advertise read_only is treated as
// read-only (fail-safe) by the consumer.
type HealthResponse struct {
	Status         string                       `json:"status"`
	Indexed        bool                         `json:"indexed"`
	Nodes          int                          `json:"nodes"`
	Edges          int                          `json:"edges"`
	Version        string                       `json:"version"`
	UptimeSeconds  float64                      `json:"uptime_seconds"`
	SchemaVersion  int                          `json:"schema_version"`
	APIVersion     int                          `json:"api_version"`
	ReadOnly       bool                         `json:"read_only"`
	Capabilities   []string                     `json:"capabilities,omitempty"`
	GraphIntegrity *daemon.GraphIntegrityStatus `json:"graph_integrity,omitempty"`
	// Reasons explain a "degraded" status: a configured repository that
	// failed to load, low disk on the store's volume, and so on. Absent when
	// the status is "ok".
	Reasons []daemon.HealthReason `json:"reasons,omitempty"`
	// View is the base-scoped rider, present when the caller named a view
	// this endpoint cannot serve, or when the corpus moved under the read.
	View *BaseScopedRider `json:"view,omitempty"`
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	// Health counts the whole indexed corpus: pin it so the counters and
	// the integrity probe describe one generation that stays alive for the
	// length of the response.
	read := h.beginBaseRead(r, "", graphview.CapSyntaxGraph)
	defer read.release()
	store, _ := h.storeFor(r, read)
	// Health reports only the totals. Stats() also builds per-kind and
	// per-language histograms with a scan of the corpus, which turns every
	// health poll into a full read on a large store; the counters are O(1).
	nodes, edges := store.NodeCount(), store.EdgeCount()
	resp := HealthResponse{
		Status:         "ok",
		Indexed:        nodes > 0,
		Nodes:          nodes,
		Edges:          edges,
		Version:        h.version,
		UptimeSeconds:  time.Since(h.startTime).Seconds(),
		SchemaVersion:  SchemaVersion,
		APIVersion:     APIVersion,
		ReadOnly:       h.readOnly,
		Capabilities:   h.advertisedCapabilities(),
		GraphIntegrity: daemon.GraphIntegrityStatusFor(h.graph),
	}
	// A degraded daemon still answers 200: federation peers treat any other
	// status as an unreachable remote, and a daemon that is short of disk or
	// failed one repository still serves the others. The source is
	// query-free, like the counters above.
	if h.healthSource != nil {
		if snap := h.healthSource(); len(snap.Reasons) > 0 {
			resp.Status = daemon.HealthStatusDegraded
			resp.Reasons = snap.Reasons
		}
	}
	resp.View = read.close()
	WriteJSON(w, http.StatusOK, resp)
}

// advertisedCapabilities returns the federation capability set this
// server exposes. The baseline is whatever registerRoutes always mounts
// (the SSE event stream); SetCapabilities lets a richer build (e.g. the
// full-node /v1/subgraph endpoint) extend it.
func (h *Handler) advertisedCapabilities() []string {
	if h.capabilities != nil {
		return h.capabilities
	}
	// Baseline: the SSE event stream and the full-node /v1/subgraph
	// endpoint are always mounted by registerRoutes.
	return []string{"events", "subgraph"}
}

// SetReadOnly records the server's self-advertised write posture, echoed
// in /v1/health.read_only. v1 denies all remote writes regardless, but a
// remote that advertises read_only:true makes its intent explicit.
func (h *Handler) SetReadOnly(ro bool) { h.readOnly = ro }

// SetCapabilities overrides the advertised federation capability set.
func (h *Handler) SetCapabilities(caps []string) { h.capabilities = caps }

// SetHealthSource wires the daemon's health reasons into /v1/health. The
// source must be cheap and query-free: health is polled. Nil (or never
// calling it) reports "ok".
func (h *Handler) SetHealthSource(source func() daemon.HealthSnapshot) { h.healthSource = source }

// SetStartTimeForTest overrides the instant /v1/health reports uptime
// from. It exists so a test in a package that embeds this handler (see
// internal/eval) can backdate the start rather than race the clock for a
// positive reading: Windows advances the runtime's monotonic clock in
// ~0.5-15.6 ms ticks, so a handler built microseconds before the request
// still lands inside the tick it started in and time.Since returns
// exactly 0 there. Production code has no reason to move the start.
func (h *Handler) SetStartTimeForTest(start time.Time) { h.startTime = start }

// --- /tools ---

type toolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (h *Handler) handleListTools(w http.ResponseWriter, _ *http.Request) {
	tools := h.mcpServer.ListTools()
	result := make([]toolInfo, 0, len(tools))
	for name, t := range tools {
		result = append(result, toolInfo{
			Name:        name,
			Description: t.Tool.Description,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	WriteJSON(w, http.StatusOK, result)
}

// --- /tool/{name} ---

// ToolRequest is the expected JSON body for POST /v1/tools/{tool_name}.
// Format is a convenience top-level alias for arguments["format"],
// merged into Arguments before the tool is invoked.
type ToolRequest struct {
	Arguments map[string]any `json:"arguments"`
	Format    string         `json:"format,omitempty"`
}

// ToolResponse wraps the MCP tool call result for JSON serialization.
type ToolResponse struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ToolContent is a simplified content item from the MCP tool result.
type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

func (h *Handler) handleToolCall(w http.ResponseWriter, r *http.Request) {
	toolName := strings.TrimPrefix(r.URL.Path, "/v1/tools/")
	if toolName == "" {
		WriteJSONError(w, http.StatusBadRequest, "missing tool name in path")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	// Session identity for the HTTP transport. `Mcp-Session-Id` (set
	// by mcp-go's Streamable HTTP client) or the `?session_id=` query
	// fallback (for curl / integration tests) is the caller's REAL
	// session id — this is what gortexmcp.WithSessionID carries, and
	// it MUST be the caller's actual identity: it drives
	// effectiveSessionPolicy / every tool-policy gate, token-stats
	// accounting, the agent registry, notes/memory scoping, and
	// diagnostics subscriptions (see session_ctx.go). It must never be
	// substituted with an unrelated selector — doing so previously let
	// a session's own tool-policy gate be bypassed by pairing a
	// restricted Mcp-Session-Id with a permissive
	// X-Gortex-Overlay-Session, since both fed the same context value.
	//
	// `X-Gortex-Overlay-Session` is a NARROWER, separate selector: it
	// names an overlay cohort WITHIN the caller's own session — e.g. a
	// CI harness orchestrating several overlay scopes from one
	// connection. Its state is keyed `<session-id>/<cohort>`, so the
	// header can never reach another session's overlays, and it is
	// refused unless the session id names a live MCP session
	// (attachOverlayCohort). It flows through
	// gortexmcp.WithOverlayCohortID, which only the overlay subsystem's
	// own accessors consult (overlay.go::wrapToolHandler and friends);
	// every other per-session subsystem keeps reading the real session
	// id above, untouched by this header.
	//
	// Both attachments MUST happen before the router decision below:
	// the router's local-fast path threads ctx straight through to the
	// in-process tool dispatch (including the deferred-tool promotion
	// gate), so attaching either only after routing would leave that
	// path evaluating the daemon's default surface instead of the
	// caller's actual session policy.
	ctx := r.Context()
	if sid := requestSessionID(r); sid != "" {
		ctx = gortexmcp.WithSessionID(ctx, sid)
	}
	ctx, ok := h.attachOverlayCohort(ctx, w, r)
	if !ok {
		return
	}

	// Peek the body for `workspace` / `cwd` overrides. `cwd` is
	// attached to ctx as the session's workspace boundary
	// (gortexmcp.WithSessionCWD) regardless of whether a router is
	// wired — the direct in-process dispatch below needs it exactly
	// as much as the router's local-fast path does; a tool that reads
	// the session's workspace boundary from context otherwise sees
	// nothing and enforces no boundary at all.
	scope, cwd := h.peekRouteContext(body, r)
	if cwd != "" && h.cwdAdmission != nil {
		if status, response, handled := h.cwdAdmission(ctx, cwd, toolName, peekToolArguments(body)); handled {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(response)
			return
		}
	}
	if cwd != "" {
		ctx = gortexmcp.WithSessionCWD(ctx, cwd)
	}

	// The same identity, in the one spelling a REMOTE can read. When the
	// router proxies this call, daemon.ServerClient.ProxyToolCtx turns this
	// into the `X-Gortex-Cwd` / `Mcp-Session-Id` headers on the outbound
	// request, so the remote resolves the same view the local dispatch
	// below would have. Without it a proxied call resolves its view from
	// the body's `cwd` argument alone — which a header-carrying client
	// never sent — and answers about the remote's base corpus instead.
	ctx = daemon.WithProxyIdentity(ctx, daemon.ProxyIdentity{
		SessionID: requestSessionID(r),
		CWD:       cwd,
	})

	// If a Router is wired, let it decide local vs remote using the
	// scope/cwd peeked above. Local path falls through to the
	// existing in-process tool dispatch below; remote path returns
	// the proxied response verbatim. Only the proxy short-circuits
	// — local routing reuses the legacy code so downstream features
	// (combo / frecency / session state) keep working unchanged.
	if h.router != nil && h.decision != nil {
		outcome := h.decision.Decide(ctx, daemon.RouteInputs{
			ToolName: toolName,
			Body:     body,
			Cwd:      cwd,
			Scope:    scope,
		}, nil)
		if outcome.Proxied {
			// Proxied to a remote server (or a gate refusal); relay
			// the response verbatim.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(outcome.Status)
			_, _ = w.Write(outcome.Out)
			return
		}
		if outcome.Err != nil && !errors.Is(outcome.Err, daemon.ErrRouteUnresolved) {
			h.logger.Warn("router: proxy failed, falling back to local",
				zap.String("tool", toolName),
				zap.Error(outcome.Err))
		}
		// Either ErrRouteUnresolved (no remote claims this scope) or
		// the local-fast path — both fall through to the in-process
		// dispatch below.
	}

	tool := h.lookupTool(ctx, toolName)
	if tool == nil {
		available := h.availableToolNames()
		WriteJSON(w, http.StatusNotFound, map[string]any{
			"error":           "tool_not_found",
			"message":         fmt.Sprintf("tool '%s' not found", toolName),
			"available_tools": available,
		})
		return
	}

	// Parse via an `any` probe rather than unmarshalling straight into
	// ToolRequest: a JSON `null` body (or `{"arguments": null}`) is a
	// silent no-op for both a struct and a map target in Go, so the
	// previous req-then-flat-fallback shape let a null body through
	// with nil arguments instead of 400ing (reviewer concern #2 — this
	// direct-dispatch path is a second producer of the same defect
	// fixed in cmd/gortex/server_router.go's newLocalToolExecutor).
	var args map[string]any
	var bodyFormat string
	if len(body) > 0 {
		var probe any
		if err := json.Unmarshal(body, &probe); err != nil {
			WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("malformed JSON: %s", err.Error()))
			return
		}
		obj, ok := probe.(map[string]any)
		if !ok {
			WriteJSONError(w, http.StatusBadRequest, "malformed JSON: expected a JSON object")
			return
		}
		if f, ok := obj["format"].(string); ok {
			bodyFormat = f
		}
		if rawArgs, present := obj["arguments"]; present {
			nested, ok := rawArgs.(map[string]any)
			if !ok {
				WriteJSONError(w, http.StatusBadRequest, `malformed JSON: "arguments" must be a JSON object`)
				return
			}
			args = nested
		} else {
			args = obj
		}
	}

	// Merge ?format=<fmt> query param or body-level "format" into the
	// arguments map so tools that understand the argument (gcx, toon,
	// compact, ...) honor it without callers having to nest it under
	// "arguments". Explicit arguments.format still wins.
	if format := firstNonEmpty(r.URL.Query().Get("format"), bodyFormat); format != "" {
		if args == nil {
			args = make(map[string]any)
		}
		if _, ok := args["format"]; !ok {
			args["format"] = format
		}
	}

	mcpReq := mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      toolName,
			Arguments: args,
		},
	}

	result, err := tool.Handler(ctx, mcpReq)
	if err != nil {
		h.logger.Error("tool call failed",
			zap.String("tool", toolName),
			zap.Error(err),
		)
		WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   "tool_error",
			"message": err.Error(),
		})
		return
	}

	resp := ToolResponse{
		IsError: result.IsError,
	}
	for _, c := range result.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			resp.Content = append(resp.Content, ToolContent{
				Type: "text",
				Text: tc.Text,
			})
		}
	}

	WriteJSON(w, http.StatusOK, resp)
}

// --- /stats ---

// StatsResponse is the JSON structure for the /v1/stats endpoint.
// ServerID is a per-machine UUID that changes on server restart so
// daemon clients can detect reconnects; StartedAt is the wall-clock
// time of this process start.
type StatsResponse struct {
	ServerID   string         `json:"server_id,omitempty"`
	StartedAt  time.Time      `json:"started_at"`
	TotalNodes int            `json:"total_nodes"`
	TotalEdges int            `json:"total_edges"`
	ByKind     map[string]int `json:"by_kind"`
	ByLanguage map[string]int `json:"by_language"`
	// View is the base-scoped rider; see HealthResponse.View.
	View *BaseScopedRider `json:"view,omitempty"`
}

func (h *Handler) handleStats(w http.ResponseWriter, r *http.Request) {
	read := h.beginBaseRead(r, "", graphview.CapSyntaxGraph)
	defer read.release()
	store, _ := h.storeFor(r, read)
	stats := store.Stats()
	resp := StatsResponse{
		ServerID:   h.serverID,
		StartedAt:  h.startTime,
		TotalNodes: stats.TotalNodes,
		TotalEdges: stats.TotalEdges,
		ByKind:     stats.ByKind,
		ByLanguage: stats.ByLanguage,
	}
	resp.View = read.close()
	WriteJSON(w, http.StatusOK, resp)
}

// --- Tool invocation helper ---

// CallTool invokes an MCP tool by name and returns the concatenated text content.
// Returns empty string on error, missing tool, or tool-level error result.
//
// This is the best-effort variant: callers cannot distinguish "tool returned
// no content" from "tool returned an error result." Use CallToolStrict when
// you need that distinction (e.g. an HTTP endpoint that should surface 5xx
// instead of pretending the call succeeded with empty data).
func (h *Handler) CallTool(ctx context.Context, toolName string, args map[string]any) string {
	text, _ := h.CallToolStrict(ctx, toolName, args)
	return text
}

// CallToolStrict invokes an MCP tool by name and returns the concatenated
// text content together with a non-nil error when the call did not produce a
// successful result. The four error cases are:
//
//   - tool name is not registered on this server (nil error from Go but
//     callers want to distinguish "no such tool" from "no content")
//   - tool handler returned a Go-level error
//   - tool handler returned a result with IsError == true (the upstream MCP
//     contract; the text content is the human-readable error message)
//   - tool returned a successful result but no text content (degenerate;
//     surfaced as an error so callers do not silently render an empty UI)
//
// The returned string carries the text content in every case, including the
// error cases — callers that want to render the message verbatim can do so
// regardless of whether they treat it as an error.
//
// A deferred tool is promoted on demand through the SetToolPromoter hook.
// Internal callers usually pass a ctx with no session attached, in which
// case the promoter's surface gate evaluates the daemon's default
// (no-session) surface — the same one an anonymous /v1/tools call gets.
func (h *Handler) CallToolStrict(ctx context.Context, toolName string, args map[string]any) (string, error) {
	tool := h.lookupTool(ctx, toolName)
	if tool == nil {
		return "", fmt.Errorf("tool %q is not registered", toolName)
	}

	req := mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      toolName,
			Arguments: args,
		},
	}

	result, err := tool.Handler(ctx, req)
	if err != nil {
		h.logger.Debug("internal tool call failed",
			zap.String("tool", toolName),
			zap.Error(err),
		)
		return "", fmt.Errorf("tool %q invocation failed: %w", toolName, err)
	}

	var sb strings.Builder
	for _, c := range result.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(tc.Text)
		}
	}
	text := sb.String()

	if result.IsError {
		// MCP contract: IsError=true means the text content describes the
		// error. Surface it as a Go error so callers can distinguish it
		// from a real result. Keep the text in the returned string so the
		// caller can include it in the response body if it wishes.
		h.logger.Debug("internal tool call returned error result",
			zap.String("tool", toolName),
			zap.String("text", text),
		)
		if text == "" {
			return "", fmt.Errorf("tool %q returned an error result", toolName)
		}
		return text, fmt.Errorf("tool %q error: %s", toolName, text)
	}

	return text, nil
}

// --- Helpers ---

func (h *Handler) availableToolNames() []string {
	tools := h.mcpServer.ListTools()
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// WriteJSON writes a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteJSONError writes a JSON error response.
func WriteJSONError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]string{
		"error":   http.StatusText(status),
		"message": message,
	})
}

// --- /v1/graph ---

// GraphResponse is the full brief-graph dump returned by /v1/graph.
// Nodes carry only the fields needed for force-directed rendering;
// heavy fields (Meta, QualName, EndLine) are stripped.
type GraphResponse struct {
	Nodes []*graph.Node    `json:"nodes"`
	Edges []*graph.Edge    `json:"edges"`
	Stats graph.GraphStats `json:"stats"`
	// View is the base-scoped rider; see HealthResponse.View.
	View *BaseScopedRider `json:"view,omitempty"`
}

// graphDumpNodeLimit and graphDumpEdgeLimit cap a /v1/graph response. The
// handler materializes every selected row and encodes one JSON document in
// memory, so past these sizes the bounded preview endpoints are the answer.
// Variables so tests can exercise the guard on small fixtures.
var (
	graphDumpNodeLimit = 200_000
	graphDumpEdgeLimit = 1_000_000
)

// graphExportReader is a store that can stream a repository-scoped export
// from one snapshot without reading the rest of the corpus.
type graphExportReader interface {
	ReadScopedGraphExport(ctx context.Context, repos []string, node func(*graph.Node) bool, edge func(*graph.Edge) bool) error
}

func graphDumpTooLarge(w http.ResponseWriter, nodes, edges int) {
	WriteJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
		"Graph dump is too large (%d nodes, %d edges; limits %d/%d); use /v1/graph/constellation or /v1/graph/3d, optionally with repo= and kind= filters",
		nodes, edges, graphDumpNodeLimit, graphDumpEdgeLimit))
}

func briefNode(n *graph.Node) *graph.Node {
	return &graph.Node{
		ID:         n.ID,
		Kind:       n.Kind,
		Name:       n.Name,
		FilePath:   n.FilePath,
		StartLine:  n.StartLine,
		Language:   n.Language,
		RepoPrefix: n.RepoPrefix,
	}
}

func (h *Handler) handleGetGraph(w http.ResponseWriter, r *http.Request) {
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))

	allowedPrefixes, err := h.resolveRepoFilter(project, repo)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// One dump at a time: two concurrent exports can jointly exceed the
	// daemon's memory budget even when each is under the limit.
	select {
	case h.graphDumpSlot <- struct{}{}:
		defer func() { <-h.graphDumpSlot }()
	case <-r.Context().Done():
		return
	default:
		WriteJSONError(w, http.StatusServiceUnavailable, "Another graph dump is running; retry shortly")
		return
	}

	// The widest read on the surface: every node and every edge, then the
	// corpus-wide stats. Unleased, a retirement sweep could collect the
	// generation between AllNodes and AllEdges and the response would
	// splice two of them together. The pin holds generation zero (and the
	// named repository's registered owner) until the payload is written,
	// and the witness reports on the way out whether the corpus moved
	// anyway — a lease protects lifetime, not bytes.
	read := h.beginBaseRead(r, singleRepoPrefix(allowedPrefixes),
		graphview.CapSyntaxGraph, graphview.CapResolutionLocal)
	defer read.release()
	store, _ := h.storeFor(r, read)

	// This endpoint materializes every selected node and edge and buffers one
	// JSON document, which on a large store is a multi-GB allocation that
	// stalls the daemon. One size guard applies to every request, scoped or
	// not, and over the limit the answer is a 413. The store's row counters
	// size it (the scoped sum reads one counter row per repository). It runs
	// under the pin because, until the counters are ready, the whole-store
	// counts fall back to a count over the generation. A refused dump loads
	// no nodes or edges.
	if allowedPrefixes == nil {
		if nodes, edges := store.NodeCount(), store.EdgeCount(); nodes > graphDumpNodeLimit || edges > graphDumpEdgeLimit {
			graphDumpTooLarge(w, nodes, edges)
			return
		}
	} else {
		estimates := store.AllRepoMemoryEstimates()
		var nodes, edges int
		for prefix := range allowedPrefixes {
			nodes += estimates[prefix].NodeCount
			edges += estimates[prefix].EdgeCount
		}
		if nodes > graphDumpNodeLimit || edges > graphDumpEdgeLimit {
			graphDumpTooLarge(w, nodes, edges)
			return
		}
	}

	if exporter, ok := store.(graphExportReader); ok && allowedPrefixes != nil {
		h.writeScopedGraphExport(w, r, exporter, allowedPrefixes, read)
		return
	}

	nodes := store.AllNodes()
	edges := store.AllEdges()

	briefNodes := make([]*graph.Node, 0, len(nodes))
	keptIDs := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if allowedPrefixes != nil {
			if _, ok := allowedPrefixes[n.RepoPrefix]; !ok {
				continue
			}
		}
		briefNodes = append(briefNodes, briefNode(n))
		keptIDs[n.ID] = struct{}{}
	}

	var filteredEdges []*graph.Edge
	if allowedPrefixes == nil {
		filteredEdges = edges
	} else {
		filteredEdges = make([]*graph.Edge, 0, len(edges))
		for _, e := range edges {
			if _, ok := keptIDs[e.From]; !ok {
				continue
			}
			if _, ok := keptIDs[e.To]; !ok {
				continue
			}
			filteredEdges = append(filteredEdges, e)
		}
	}

	// When unfiltered, report full graph stats; otherwise return zero
	// stats — the UI can derive counts from the nodes/edges arrays.
	var stats graph.GraphStats
	if allowedPrefixes == nil {
		stats = store.Stats()
	}

	WriteJSON(w, http.StatusOK, GraphResponse{
		Nodes: briefNodes,
		Edges: filteredEdges,
		Stats: stats,
		View:  read.close(),
	})
}

// writeScopedGraphExport answers a repository-scoped dump from the store's
// one-snapshot export: only the scoped repositories' rows are read, and the
// request's context cancels the read. The counters that admitted the request
// can lag the rows, so the limits are enforced again while reading.
func (h *Handler) writeScopedGraphExport(w http.ResponseWriter, r *http.Request, exporter graphExportReader, allowedPrefixes map[string]struct{}, read *baseRead) {
	prefixes := make([]string, 0, len(allowedPrefixes))
	for prefix := range allowedPrefixes {
		prefixes = append(prefixes, prefix)
	}
	briefNodes := make([]*graph.Node, 0, 256)
	edges := make([]*graph.Edge, 0, 1024)
	overflow := false
	err := exporter.ReadScopedGraphExport(r.Context(), prefixes,
		func(n *graph.Node) bool {
			if len(briefNodes) >= graphDumpNodeLimit {
				overflow = true
				return false
			}
			briefNodes = append(briefNodes, briefNode(n))
			return true
		},
		func(e *graph.Edge) bool {
			if len(edges) >= graphDumpEdgeLimit {
				overflow = true
				return false
			}
			edges = append(edges, e)
			return true
		})
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.logger.Warn("scoped graph dump read failed", zap.Error(err))
		WriteJSONError(w, http.StatusInternalServerError, "Graph dump could not be read")
		return
	}
	if overflow {
		graphDumpTooLarge(w, len(briefNodes), len(edges))
		return
	}
	WriteJSON(w, http.StatusOK, GraphResponse{
		Nodes: briefNodes,
		Edges: edges,
		View:  read.close(),
	})
}

// singleRepoPrefix names the one repository a filtered read is about, so the
// pin can hold that repository's registered owner too. A filter naming several
// repositories (or none) yields "": the read spans owners, and generation zero
// — which is shared — is what the pin then holds.
func singleRepoPrefix(allowed map[string]struct{}) string {
	if len(allowed) != 1 {
		return ""
	}
	for prefix := range allowed {
		return prefix
	}
	return ""
}

// resolveRepoFilter returns a set of allowed RepoPrefix values based on
// the ?project / ?repo query parameters. Returns nil when no filter
// was requested (meaning "return everything").
func (h *Handler) resolveRepoFilter(project, repo string) (map[string]struct{}, error) {
	if project == "" && repo == "" {
		return nil, nil
	}
	allowed := make(map[string]struct{})
	if project != "" {
		if h.configManager == nil {
			return nil, fmt.Errorf("?project= requires multi-repo config, none loaded")
		}
		repos, err := h.configManager.Global().ResolveRepos(project)
		if err != nil {
			return nil, err
		}
		for _, entry := range repos {
			allowed[filepath.Base(entry.Path)] = struct{}{}
		}
	}
	if repo != "" {
		allowed[repo] = struct{}{}
	}
	return allowed, nil
}

// --- /v1/events (SSE) ---

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Without a hub (watch mode off), emit a single comment frame and
	// close so clients can distinguish "no events ever" from "stream
	// dropped mid-session".
	if h.eventHub == nil {
		fmt.Fprintf(w, ": watch mode not active\n\n")
		flusher.Flush()
		return
	}

	flusher.Flush()

	subID, ch := h.eventHub.Subscribe()
	defer h.eventHub.Unsubscribe(subID)

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	ctx := r.Context()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: graph_change\nid: %d\ndata: %s\n\n",
				ev.Timestamp.UnixMilli(), string(data))
			flusher.Flush()

		case <-keepalive.C:
			fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()

		case <-ctx.Done():
			return
		}
	}
}
