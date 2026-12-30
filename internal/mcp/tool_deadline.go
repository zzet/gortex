package mcp

import (
	"context"
	"encoding/json"
	"errors"

	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/localizationauth"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// DefaultToolCallTimeout bounds how long one tool handler may occupy its
// transport before the call is answered with a terminal error. It matches the
// daemon socket's per-request budget (daemon.DefaultMCPToolCallTimeout) so a
// tool behaves the same however it was reached: over the daemon socket, over
// Streamable HTTP, or through the embedded stdio server.
//
// Parity is the point. The daemon path has had a request lifetime for a while;
// the embedded path — `gortex mcp` with no daemon available — had none, because
// mcp-go's stdio server hands every handler the *server-lifetime* context. One
// handler blocked on a lock therefore held its worker forever, and once the
// worker pool and its queue were exhausted mcp-go falls back to running tool
// calls inline on the read loop, at which point the session stops reading stdin
// and every later request — including ones that would have answered instantly —
// hangs with no output and no error.
const DefaultToolCallTimeout = 60 * time.Second

// ToolCallTimeoutEnv overrides DefaultToolCallTimeout with any Go duration.
// "0" / "off" disables the bound for operators who would rather have a call
// hang than be cut off (long analyze / ask runs on a slow box).
const ToolCallTimeoutEnv = "GORTEX_MCP_TOOL_TIMEOUT"

// maxAbandonedToolCalls caps how many timed-out handlers may still be running
// in the background. Abandoning a stuck handler frees the transport, but the
// goroutine lives on until whatever it is blocked on clears; without a cap a
// permanently wedged subsystem would accumulate one goroutine per retry
// forever. Past the cap new calls fail fast with a diagnosis instead, which is
// the honest answer — the server genuinely cannot serve them.
const maxAbandonedToolCalls = 64

// abandonedToolCalls counts handlers that outran their budget and are still
// running detached. Process-wide: the limit is about total leaked work, and a
// wedged store affects every session at once.
var abandonedToolCalls atomic.Int64
var deadlineRequestSequence atomic.Uint64

// AbandonedToolCalls reports how many tool handlers outran their deadline and
// are still running. Non-zero means some subsystem is blocking — it is the
// signal that distinguishes "this one tool is slow" from "the server is stuck".
func AbandonedToolCalls() int64 { return abandonedToolCalls.Load() }

// transportDeadlineMargin is how far ahead of an inherited transport deadline
// the handler bound fires. Without it the two deadlines race and the client
// sometimes gets a bare JSON-RPC transport error instead of the tool-shaped
// result that tells an agent what happened and what to do next.
const transportDeadlineMargin = time.Second

// toolCallTimeout resolves the effective per-call budget.
func (s *Server) toolCallTimeout() time.Duration {
	if s != nil && s.ToolCallTimeout != 0 {
		return s.ToolCallTimeout
	}
	return toolCallTimeoutFromEnv()
}

func toolCallTimeoutFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(ToolCallTimeoutEnv))
	if raw == "" {
		return DefaultToolCallTimeout
	}
	switch strings.ToLower(raw) {
	case "0", "off", "false", "none":
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultToolCallTimeout
	}
	return d
}

// boundToolHandler is the hang firewall: the liveness counterpart to the panic
// firewall in wrapToolHandlerMode. A panic in one handler used to take down
// every session's transport; so does a hang, just more quietly. Both are
// contained at the same chokepoint so every tool on every transport inherits
// the protection.
//
// On expiry the caller gets a terminal, structured tool error and the
// transport's slot is returned immediately. The handler keeps running on its
// own goroutine — it may be inside a store call that cannot be interrupted —
// but it no longer owns the client's turn, so the session stays responsive and
// the next request is served normally.
//
// The derived context is cancelled on the way out, so handlers that *do* watch
// their context unwind promptly rather than finishing work nobody will read.
//
// boundHandler is the shared core; the three callable surfaces (tools,
// resources, prompts) differ only in how they render "abandoned" — a tool call
// carries it as an in-band error result, a resource read and a prompt fetch as
// a JSON-RPC error.
func boundHandler[Req, Res any](
	s *Server,
	kind, name string,
	h func(context.Context, Req) (Res, error),
	busy func(stuck int64, timeout time.Duration) (Res, error),
	expired func(timeout time.Duration, note *mutationCommitNote, retained *requestViewPin) (Res, error),
	panicked func(recovered any) (Res, error),
) func(context.Context, Req) (Res, error) {
	return func(ctx context.Context, req Req) (Res, error) {
		// A tool call carries its budget class (runBoundToolHandler); long
		// calls get the long bound, everything else the default one.
		timeout := toolCallBudgetTimeout(ctx, s.toolCallTimeout())
		if timeout <= 0 {
			return h(ctx, req)
		}
		// Fire just inside any deadline the transport already imposed (the
		// daemon socket's per-request lifetime), so the client receives this
		// diagnosis rather than the transport's opaque timeout.
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline) - transportDeadlineMargin; remaining < timeout {
				timeout = remaining
			}
			if timeout <= 0 {
				return h(ctx, req)
			}
		}

		if stuck := abandonedToolCalls.Load(); stuck >= maxAbandonedToolCalls {
			return busy(stuck, timeout)
		}

		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		// Every call carries a commit note. A read handler never writes to it
		// and pays one context value; a mutating handler stamps its disk commit
		// there, which is the only way this frame can say what landed after it
		// has stopped waiting for the handler.
		callCtx, commitNote := withMutationCommitNote(callCtx)
		// The other half of the same idea: a slot the view middleware
		// publishes the request's materialized view into, so this frame can
		// keep it pinned — and say what it is holding — if it ever stops
		// waiting for the handler that is reading it.
		callCtx, viewNote := withRetainedViewNote(callCtx)
		callCtx = daemon.WithMCPDispatchCompletionOwner(callCtx)

		type outcome struct {
			res Res
			err error
		}
		// Buffered: the detached handler must be able to finish and exit even
		// after this frame has returned, or abandoning a call would leak a
		// goroutine blocked on an unread channel — a second leak on top of the
		// one we are already tolerating.
		done := make(chan outcome, 1)
		started := time.Now()
		go func() {
			// Panic firewall. Moving the handler onto its own goroutine takes
			// it out from under whatever recover the transport provided, so it
			// has to bring its own — otherwise one panicking handler takes down
			// the process instead of the request. (Tool handlers also carry the
			// firewall in wrapToolHandlerMode; this covers the rest, and
			// double-recovering is harmless.)
			defer func() {
				if r := recover(); r != nil {
					if s != nil && s.logger != nil {
						s.logger.Error("mcp: handler panic recovered",
							zap.String("kind", kind), zap.String("name", name),
							zap.Any("panic", r), zap.Stack("stack"))
					}
					done <- func() outcome {
						res, err := panicked(r)
						return outcome{res: res, err: err}
					}()
				}
			}()
			res, err := h(callCtx, req)
			done <- outcome{res: res, err: err}
		}()

		select {
		case got := <-done:
			if kind == "tool" && finishedToolResultExpired(ctx, callCtx, name) {
				if err := ctx.Err(); err != nil {
					var zero Res
					return zero, err
				}
				// The result was already drained. No handler or view pin
				// needs the detached-work accounting below.
				return expired(timeout, commitNote, nil)
			}
			return got.res, got.err
		case <-callCtx.Done():
			// The outer dispatch may return before this inner handler. Carry
			// its unfinished physical work through the daemon's bounded drain
			// accounting, rather than releasing it when this firewall returns.
			releaseDispatch := daemon.RetainMCPDispatchCompletion(callCtx)
			if ctx.Err() != nil {
				// The *caller* went away (client cancelled, or the transport's
				// own request lifetime fired first). Report that, not a
				// deadline we did not reach.
				//
				// This frame returns, but the handler goroutine does not: it
				// is still running, still reading the view this request
				// materialized and still inside the repositories it was
				// admitted to — its own `defer view.close()` and the
				// middleware's `defer scope.Release()` have not run and will
				// not until it finally returns. That makes cancellation the
				// same class of request-outliving work a fired deadline is,
				// and it was the one such path with no hold and no accounting
				// at all. Join on the cancelled handler's behalf and release
				// when it actually exits, counted in the same handoff series
				// under the same consumer: from the payload's point of view
				// the two arms are one event — the firewall stopped waiting
				// for a handler that is still reading.
				//
				// Exactly as symmetric with the deadline arm below as that
				// reading implies: a call that materialized no payload joins
				// nothing and is recorded as nothing on BOTH arms. Its
				// repository admission is not lost by that — the middleware
				// frame holding it is inside the handler goroutine that has
				// not returned.
				//
				// abandonedToolCalls is deliberately NOT incremented here.
				// That counter gates admission (maxAbandonedToolCalls), and a
				// client that hangs up must not push the server towards
				// refusing everyone else's calls; the lifetime hole is the
				// pin, and the pin is what this fixes.
				retained := viewNote.retain()
				if retained != nil || releaseDispatch != nil {
					go func() {
						<-done
						retained.release()
						if releaseDispatch != nil {
							releaseDispatch()
						}
					}()
				}
				var zero Res
				return zero, ctx.Err()
			}
			stuck := abandonedToolCalls.Add(1)
			// The handler is still running and is still reading the view this
			// request materialized — its own `defer view.close()` has not run
			// and will not until it finally returns. Join that lease on the
			// abandoned goroutine's behalf before this frame answers, so the
			// pin covers the whole cancellation tail (the waiter below
			// releases it when the goroutine actually exits) and so the
			// answer can name what stays pinned meanwhile.
			retained := viewNote.retain()
			go func() {
				<-done
				retained.release()
				if releaseDispatch != nil {
					releaseDispatch()
				}
				abandonedToolCalls.Add(-1)
			}()
			if s != nil && s.logger != nil {
				s.logger.Warn("mcp: request exceeded its deadline; abandoning to keep the session alive",
					zap.String("kind", kind),
					zap.String("name", name),
					zap.Duration("deadline", timeout),
					zap.Duration("elapsed", time.Since(started)),
					zap.Int64("abandoned_in_flight", stuck))
			}
			return expired(timeout, commitNote, retained)
		}
	}
}

// retainedViewNoteKey carries the per-call slot below.
type retainedViewNoteKey struct{}

// retainedViewNote is the channel between the view middleware and the
// deadline firewall above it.
//
// The firewall owns the decision to stop waiting for a handler, but the view
// that handler reads through is resolved *inside* it — the middleware is the
// bounded function. Without this slot the frame that abandons a handler
// cannot tell whether anything is still pinned, so an abandoned call silently
// held generations nobody could account for. The middleware publishes its
// view here; the firewall joins the lease only if it actually abandons.
type retainedViewNote struct {
	mu   sync.Mutex
	view *requestView
	// scope is the request's repository admission. It is published beside the
	// view rather than inside it because an unrouted call materializes no view
	// at all and still holds one.
	scope *graphview.RepositoryReadLease
}

func withRetainedViewNote(ctx context.Context) (context.Context, *retainedViewNote) {
	note := &retainedViewNote{}
	return context.WithValue(ctx, retainedViewNoteKey{}, note), note
}

func retainedViewNoteFrom(ctx context.Context) *retainedViewNote {
	if ctx == nil {
		return nil
	}
	note, _ := ctx.Value(retainedViewNoteKey{}).(*retainedViewNote)
	return note
}

// noteRetainedRequest publishes what this call is reading — the view that
// answers it and the repository admission it holds — to the deadline firewall
// bounding it. A call with no firewall frame above it — an unbounded tool
// timeout, or a handler invoked directly — carries no note and this is a
// no-op. Either half may be nil: an unrouted call has no view, and a server
// with no owner registry has no scope.
func noteRetainedRequest(ctx context.Context, view *requestView, scope *graphview.RepositoryReadLease) {
	note := retainedViewNoteFrom(ctx)
	if note == nil || (view == nil && scope == nil) {
		return
	}
	note.mu.Lock()
	defer note.mu.Unlock()
	if view != nil {
		note.view = view
	}
	if scope != nil {
		note.scope = scope
	}
}

// retain joins the still-running handler to the payload it is still reading:
// the view's generation stack, the base corpus beneath it, and the repository
// owner that speaks for that stack. It returns nil when this call materialized
// no payload — the unrouted base-corpus shape, whose repository admission is
// still held by the middleware frame the handler has not returned from — or
// when every hold has already been released; the pin's counters separate the
// two. The returned pin is released by the waiter that observes the handler
// goroutine exit.
func (n *retainedViewNote) retain() *requestViewPin {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	view, scope := n.view, n.scope
	n.mu.Unlock()
	return handoffRequest(view, scope, viewmetrics.HandoffAbandonedHandler)
}

// retainedLeaseNote states what an abandoned handler is still holding, for
// the diagnosis the caller gets.
//
// "The work may still complete in the background" is only half the truth when
// the handler also still owns a payload: an operator reading `gortex daemon
// status` sees a generation retirement refusing, and the abandoned call is
// the reason. Empty when nothing is retained, so an unrouted call's message
// is unchanged.
func retainedLeaseNote(retained *requestViewPin) string {
	ids := retained.generations()
	if len(ids) == 0 {
		return ""
	}
	rendered := make([]string, 0, len(ids))
	for _, id := range ids {
		rendered = append(rendered, strconv.FormatInt(id, 10))
	}
	noun, verb := "generation", "stays"
	if len(ids) > 1 {
		noun, verb = "generations", "stay"
	}
	return fmt.Sprintf(
		" It is also still holding the view it read: payload %s %s %s pinned "+
			"(retirement is refused for them) until that handler exits.",
		noun, strings.Join(rendered, ", "), verb)
}

// requestScoped binds one non-tool request — a resources/read or a
// prompts/get — to the view its session reads through, then prepares the
// session's editor buffers over it.
//
// It is the second half of the same defect overlayPrepared below fixed. The
// buffer overlay was installed for resources and prompts, but the *view* was
// not: nothing called resolveRequestView outside the tools/call middleware
// (overlay.go:202), so s.readerFor(ctx) fell through to s.graph
// (overlay_view.go:171-176) for every resource and every prompt. A session
// bound to a worktree therefore got the base corpus out of gortex://stats
// while the graph_stats *tool* answered from the routed view — two surfaces
// documented byte-for-byte equal (tools_core.go:3513-3515) disagreeing
// whenever a view was in play, because both call the same view-aware builder
// and only one of them ever had a view on its context.
//
// The ordering mirrors the tool middleware exactly: resolve the view first so
// the buffers layer on top of whatever answers, honour the same
// acceptsBufferOverlay gate a grace fallback sets (overlay.go:253), and
// release the lease with the request.
//
// A view that cannot be resolved is not fatal here. A resource read names no
// selector — there is nothing the caller asked for that could be refused, and
// no rider to report a fallback on — so the base corpus answers exactly as it
// did before, which is the availability posture bootstrap resources are read
// under. The lease is closed on that path too.
func requestScoped[Req, Res any](s *Server, stats, orientation bool, h func(context.Context, Req) (Res, error)) func(context.Context, Req) (Res, error) {
	return func(ctx context.Context, req Req) (Res, error) {
		// A resource read and a prompt fetch are serving requests too, and
		// they read the same repositories a tool call does — including on the
		// base-corpus path below, where no view is resolved at all. Admitted
		// for the request's lifetime on the same terms as the tool middleware.
		var scope *graphview.RepositoryReadLease
		var fences []store_sqlite.BareOwnerTransition
		var zero Res
		selector := graphview.Selector{Kind: graphview.SelectorAuto}
		if stats || orientation {
			var err error
			scope, fences, err = s.acquireBareOwnerReadScope(ctx)
			if err != nil {
				return zero, err
			}
		} else {
			scope = s.acquireServingRepositoryScope()
		}
		ctx = withRequestRepositoryScope(ctx, scope)
		defer scope.Release()
		if len(fences) != 0 {
			var aggregate mcp.CallToolRequest
			aggregate.Params.Name = "graph_stats"
			excluded, err := s.checkBareOwnerSelection(ctx, selector, aggregate, fences)
			if err != nil {
				return zero, err
			}
			ctx = withBareOwnerExclusions(ctx, excluded)
		}
		view, err := s.resolveRequestView(ctx, selector, requestViewPolicy{})
		if err != nil {
			view.close()
			if len(fences) != 0 {
				return zero, err
			}
			view = nil
		}
		if view != nil {
			ctx = withRequestView(ctx, view)
			defer view.close()
		}
		// Native reads can outlive a cancelled caller. Retain the actual
		// view and the same admission snapshot through handler teardown.
		noteRetainedRequest(ctx, view, scope)
		if len(fences) != 0 {
			if err := checkBareOwnerAggregate(ctx, fences, stats); err != nil {
				return zero, err
			}
			checked := func(prepared context.Context, req Req) (Res, error) {
				if err := checkBareOwnerAggregate(prepared, fences, stats); err != nil {
					return zero, err
				}
				return h(prepared, req)
			}
			if view.acceptsBufferOverlay() {
				return overlayPrepared(s, checked)(ctx, req)
			}
			return h(ctx, req)
		}
		if !view.acceptsBufferOverlay() {
			return h(ctx, req)
		}
		return overlayPrepared(s, h)(ctx, req)
	}
}

// overlayPrepared installs the calling session's overlay view on the request
// context before the handler runs — the same installation the tool wrapper
// applies in wrapToolHandlerMode.
//
// Resources and prompts read the graph through s.readerFor(ctx) exactly like
// tools do, but nothing had ever put a view on their context, so every
// resource read and prompt fetch silently answered from the base graph while
// the session's editor buffers were live. That made gortex://report and the
// orientation prompt disagree with every tool call in the same session.
//
// Applied inside the bound handler, so preparation runs under the same
// deadline and on the same detached goroutine as the handler it feeds.
func overlayPrepared[Req, Res any](s *Server, h func(context.Context, Req) (Res, error)) func(context.Context, Req) (Res, error) {
	return func(ctx context.Context, req Req) (Res, error) {
		prepared, _, err := s.prepareOverlayRequest(ctx)
		if err != nil {
			var zero Res
			if ctxErr := requestContextError(ctx, err); ctxErr != nil {
				return zero, ctxErr
			}
			return zero, err
		}
		return h(prepared, req)
	}
}

// busyMessage is the shared diagnosis for "too many handlers are already
// stuck to admit another".
func busyMessage(what string, stuck int64, timeout time.Duration) string {
	return fmt.Sprintf(
		"gortex is not serving %s: %d handlers are blocked past their %s deadline. "+
			"Something the graph depends on is wedged (most often a long index / enrichment holding the store). "+
			"Check `gortex daemon status`; `gortex daemon restart` clears it.",
		what, stuck, timeout)
}

// abandonedMessage is the shared diagnosis for a request that outran its
// budget. It names the side-effect uncertainty explicitly: the handler is
// still running, so the agent must not conclude the work did not happen.
func abandonedMessage(what, name string, timeout time.Duration) string {
	return fmt.Sprintf(
		"%s %q exceeded its %s deadline and was abandoned so the session stays responsive. "+
			"The work may still complete in the background, so treat any side effect as unknown. "+
			"This usually means the graph is busy (indexing, enrichment, or a slow store) — "+
			"retry, or check `gortex daemon status`.",
		what, name, timeout)
}

// abandonedToolMessage is abandonedMessage plus what the handler managed to do
// to the filesystem before this frame gave up on it.
//
// The generic "treat any side effect as unknown" wording is correct only when
// nothing is known. Once a disk commit has been confirmed it is actively
// harmful: a client that reads it as "nothing happened" retries, or falls back
// to its own editor, and applies the same logical change twice. So the three
// states are reported separately and the JSON tail is machine-readable.
func abandonedToolMessage(name string, timeout time.Duration, verdict mutationCommitVerdict, retained *requestViewPin) string {
	base := abandonedMessage("tool", name, timeout)
	switch verdict.Status {
	case "":
		// No mutating handler registered a commit, so nothing was written by
		// this call. Read tools land here, and so does a write refused during
		// validation. The retained lease is still worth saying: a read tool
		// is exactly the kind of handler that gets abandoned mid-scan while
		// holding a whole generation stack, and the empty verdict carries no
		// information a JSON tail would add.
		return base + retainedLeaseNote(retained)
	case mutationDiskNotApplied:
		base = fmt.Sprintf(
			"tool %q exceeded its %s deadline and was abandoned so the session stays responsive. "+
				"No filesystem change was applied — the handler stopped at its cancellation gate before the disk commit, "+
				"so retrying is safe. This usually means the graph is busy (indexing, enrichment, or a slow store) — "+
				"retry, or check `gortex daemon status`.",
			name, timeout)
	case mutationDiskCommitted:
		base = fmt.Sprintf(
			"tool %q exceeded its %s deadline, but its filesystem change WAS COMMITTED before the deadline fired. "+
				"Do NOT retry this edit and do NOT apply it by another route — you would duplicate it. "+
				"Only the graph refresh is still outstanding; the files below are already on disk with the listed SHAs.",
			name, timeout)
	case mutationDiskInFlight:
		base = fmt.Sprintf(
			"tool %q exceeded its %s deadline while a filesystem write was in progress, so the outcome is genuinely unknown. "+
				"Do not retry blindly: query the receipt below (`mutation_status`, or `edit` with operation:\"receipt\") "+
				"to learn whether the bytes landed.",
			name, timeout)
	}
	// Whatever the disk verdict, the retained lease is a separate fact about
	// the same abandoned handler, so it is appended after the switch rather
	// than baked into one of the four wordings above.
	base += retainedLeaseNote(retained)
	if encoded, err := json.Marshal(verdict); err == nil {
		base += "\nmutation_commit=" + string(encoded)
	}
	return base
}

// When both select arms are ready, localization still guards its session
// transition. Batch hooks only observe the race: suppress a late receipt,
// never replace the result that an unhooked caller would have received.
func finishedToolResultExpired(parent, child context.Context, name string) bool {
	switch name {
	case "explore":
		return localizationContinuationChildExpired(parent, child)
	case "edit", "batch_edit":
		if window, _ := parent.Value(batchReceiptKey{}).(*batchReplyWindow); window != nil {
			window.late = receiptDeadlineExpired(child)
		}
	}
	return false
}

func (s *Server) boundToolHandler(h mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if s != nil && measuredSourceEdit(req) {
			return s.runAcknowledgedEdit(ctx, req, h)
		}
		ctx, actual := s.withProjectionAcknowledgement(ctx, req, h)
		if requestHasLocalizationContinuation(req) {
			return s.runBoundLocalizationContinuation(ctx, req, actual)
		}
		// Reads keep the original handler: no projection owner, observer or
		// clock. Source-only tools share the actual lifetime independently.
		return s.runBoundToolHandler(ctx, req, actual)
	}
}

func (s *Server) runAcknowledgedEdit(ctx context.Context, req mcp.CallToolRequest, h mcpserver.ToolHandlerFunc) (result *mcp.CallToolResult, err error) {
	// Strip the reserved hook argument before validation, logging and facade
	// lowering. Only the accepted outer reply may publish, never a detached
	// committer that finishes after the deadline response.
	if req.Params.Name == "edit" || req.Params.Name == "batch_edit" {
		if claim := localizationauth.TakeBatch(req.Params.Name, req.GetArguments()); claim != nil {
			window := &batchReplyWindow{}
			ctx = context.WithValue(ctx, batchReceiptKey{}, window)
			defer func() {
				if err == nil {
					window.publishBatchReceipt(ctx, claim, result)
				}
			}()
		}
	}
	if s.editAckConfigErr != nil {
		return mcp.NewToolResultError(s.editAckConfigErr.Error()), nil
	}
	if policy, captured := ctx.Value(sourceAckPolicyKey{}).(sourceAckPolicy); !captured || policy.owner != s {
		policy = s.sourceAckPolicy(ctx)
		policy.freshness = takeRequestFreshness(&req)
		if policy.freshness.err != nil {
			return mcp.NewToolResultError(policy.freshness.err.Error()), nil
		}
		ctx = context.WithValue(ctx, sourceAckPolicyKey{}, policy)
	}
	ctx, ack, owner := s.withEditAcknowledgement(ctx)
	ctx, projected := s.withProjectionAcknowledgement(ctx, req, h)
	if owner {
		defer func() { ack.finishReply(result, err) }()
	}
	actual := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if owner {
			defer ack.finishActual()
		}
		// Actual completion and its counters stay INSIDE the firewall.
		return s.runMeasuredEditOperation(ctx, req, projected)
	}
	return s.runBoundToolHandler(ctx, req, actual)
}

func (s *Server) runBoundToolHandler(ctx context.Context, req mcp.CallToolRequest, h mcpserver.ToolHandlerFunc) (result *mcp.CallToolResult, err error) {
	name := req.Params.Name
	started := time.Now()
	budget := s.ToolBudget(name, req.GetArguments())
	ctx = withToolCallBudget(ctx, budget)
	ctx = s.withMutationPublicationStamps(ctx, name)
	ctx, batchID, err := s.prepareBatchDeadline(ctx, &req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// One latency row per call, written here where every outcome is known.
	var queryLog *queryLogger
	if s != nil {
		queryLog = s.queryLog
	}
	ctx, call := queryLog.beginToolCall(ctx)
	if call != nil {
		limit := toolCallBudgetTimeout(ctx, s.toolCallTimeout())
		defer func() { queryLog.finishToolCall(s, ctx, req, call, result, err, started, budget, limit) }()
	}
	if budget == daemon.MCPToolBudgetLong {
		// Long calls report progress at least every longCallProgressInterval
		// so the client's idle timer stays alive and the user sees a status.
		var stop func()
		ctx, stop = startCallProgress(ctx, req, s.progressSender())
		defer stop()
	}
	return boundHandler(s, "tool", name, (func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error))(h),
		func(stuck int64, timeout time.Duration) (*mcp.CallToolResult, error) {
			call.setOutcome(daemon.MCPToolOutcomeRefused)
			return mcp.NewToolResultError(busyMessage("tool calls", stuck, timeout)), nil
		},
		func(timeout time.Duration, note *mutationCommitNote, retained *requestViewPin) (*mcp.CallToolResult, error) {
			call.setOutcome(daemon.MCPToolOutcomeTimeout)
			wait := indexer.PublicationWaitFrom(ctx)
			requestID := fmt.Sprintf("%d-%d", os.Getpid(), deadlineRequestSequence.Add(1))
			diagnostic, _ := json.Marshal(struct {
				RequestID string `json:"request_id"`
				indexer.PublicationWaitSnapshot
			}{requestID, wait})
			var message string
			if batchID != "" {
				message = abandonedBatchMessage(name, batchID, timeout, retained)
			} else {
				message = abandonedToolMessage(name, timeout, note.verdict(), retained)
			}
			return mcp.NewToolResultError("request_diagnostic=" + string(diagnostic) + "\n" + message), nil
		},
		func(r any) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultError(fmt.Sprintf("tool %q internal error: %v", name, r)), nil
		},
	)(ctx, req)
}

// Allocate a handle before starting the deadline clock. A request-scoped
// value crosses facade lowering without changing caller-owned arguments.
func (s *Server) prepareBatchDeadline(ctx context.Context, req *mcp.CallToolRequest) (context.Context, string, error) {
	if req.Params.Name != "batch_edit" && req.Params.Name != "edit" {
		return ctx, "", nil
	}
	if legacy, _ := s.legacyToolName(req); legacy != "batch_edit" {
		return ctx, "", nil
	}
	args := s.batchRequestArguments(req)
	dryRun, _ := args["dry_run"].(bool)
	if dryRun || batchStatusRequest(args) {
		return ctx, "", nil
	}
	if id := batchExecutionID(ctx, args); id != "" {
		return ctx, id, nil
	}
	id, err := normalizeBatchTransactionID("")
	if err != nil {
		return ctx, "", err
	}
	return context.WithValue(ctx, generatedBatchIDKey{}, id), id, nil
}

func abandonedBatchMessage(name, id string, timeout time.Duration, retained *requestViewPin) string {
	ref, _ := json.Marshal(map[string]string{"transaction_id": id})
	return fmt.Sprintf("tool %q exceeded its %s deadline; the batch outcome is unknown. "+
		"Do not submit a new edit: query change.receipt with options.transaction_id in the same view. "+
		"If replaying, use the same transaction_id and identical changes.%s\nbatch_transaction=%s",
		name, timeout, retainedLeaseNote(retained), ref)
}

// addResource registers a resource with the same hang firewall tool calls get.
//
// Resources need it more, not less. mcp-go's stdio transport queues tool calls
// onto a worker pool but handles every other method — resources/read included —
// inline on the single goroutine that reads stdin. A slow
// `gortex://index-health` or `gortex://report` read therefore stops the server
// reading its own input: not one hung call, a hung session, with the client's
// notifications/cancelled sitting unread in the pipe behind it.
func (s *Server) addResource(resource mcp.Resource, handler mcpserver.ResourceHandlerFunc) {
	s.mcpServer.AddResource(resource, s.boundResourceHandler(resource.URI, handler))
}

// addResourceTemplate is addResource for URI-templated resources; same
// transport, same firewall.
func (s *Server) addResourceTemplate(tmpl mcp.ResourceTemplate, handler mcpserver.ResourceTemplateHandlerFunc) {
	uri := tmpl.URITemplate.Raw()
	s.mcpServer.AddResourceTemplate(tmpl,
		mcpserver.ResourceTemplateHandlerFunc(s.boundResourceHandler(uri, mcpserver.ResourceHandlerFunc(handler))))
}

// addPrompt registers a prompt with the same firewall. Prompts travel the same
// inline read-loop path as resources on the embedded stdio transport, and
// gortex's prompt handlers do real graph work (whole-edge scans, communities,
// processes, a git diff) — exactly the shape that blocks.
func (s *Server) addPrompt(prompt mcp.Prompt, handler mcpserver.PromptHandlerFunc) {
	s.mcpServer.AddPrompt(prompt, s.boundPromptHandler(prompt.Name, handler))
}

func (s *Server) boundResourceHandler(uri string, h mcpserver.ResourceHandlerFunc) mcpserver.ResourceHandlerFunc {
	bounded := boundHandler(s, "resource", uri, requestScoped(s, uri == "gortex://stats", false, (func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error))(h)),
		func(stuck int64, timeout time.Duration) ([]mcp.ResourceContents, error) {
			return nil, errors.New(busyMessage("resource reads", stuck, timeout))
		},
		func(timeout time.Duration, _ *mutationCommitNote, retained *requestViewPin) ([]mcp.ResourceContents, error) {
			return nil, errors.New(abandonedMessage("resource", uri, timeout) + retainedLeaseNote(retained))
		},
		func(r any) ([]mcp.ResourceContents, error) {
			return nil, fmt.Errorf("resource %s internal error: %v", uri, r)
		},
	)
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		if w, deferred := s.deferAnalyzerResource(uri); deferred {
			return jsonResource(uri, map[string]any{"warming": newEnrichmentPendingEnvelope(w)})
		}
		// Resources are not cheap reads: gortex://report and
		// gortex://surprises materialise AllEdges and run whole-graph
		// dead-code and cycle passes. They need the same bracket every
		// tool call gets — without it the process reads as idle mid-scan,
		// so a scheduled FreeOSMemory can fire on top of the scan, and
		// nothing schedules a release once it finishes.
		beginMCPToolCall()
		defer func() {
			endMCPToolCall(s.logger, "resource:"+uri)
			s.releaseTransientAnalysisIfIdle()
		}()
		return bounded(ctx, req)
	}
}

func (s *Server) boundPromptHandler(name string, h mcpserver.PromptHandlerFunc) mcpserver.PromptHandlerFunc {
	bounded := boundHandler(s, "prompt", name, requestScoped(s, false, name == "orientation", (func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error))(h)),
		func(stuck int64, timeout time.Duration) (*mcp.GetPromptResult, error) {
			return nil, errors.New(busyMessage("prompt requests", stuck, timeout))
		},
		func(timeout time.Duration, _ *mutationCommitNote, retained *requestViewPin) (*mcp.GetPromptResult, error) {
			return nil, errors.New(abandonedMessage("prompt", name, timeout) + retainedLeaseNote(retained))
		},
		func(r any) (*mcp.GetPromptResult, error) {
			return nil, fmt.Errorf("prompt %s internal error: %v", name, r)
		},
	)
	// Same reasoning as boundResourceHandler: the orientation prompt runs
	// scopedNodes twice and materialises AllEdges, so it belongs inside
	// the activity bracket and owes a release on the way out.
	return func(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		beginMCPToolCall()
		defer func() {
			endMCPToolCall(s.logger, "prompt:"+name)
			s.releaseTransientAnalysisIfIdle()
		}()
		return bounded(ctx, req)
	}
}
