package mcp

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/progress"
)

// longCallProgressInterval is the heartbeat of a long-budget call: when no
// stage report went out for this long, the call's reporter repeats its last
// stage with the elapsed time. It keeps progress at most this far apart.
var longCallProgressInterval = 5 * time.Second

// callProgressMinGap throttles stage reports on a long call's reporter so a
// tight loop of Report calls does not flood the client.
var callProgressMinGap = time.Second

// notificationSender is the small slice of *server.MCPServer that
// mcpProgressReporter depends on. Defined here so tests can inject a fake
// without constructing a full MCP server.
type notificationSender interface {
	SendNotificationToClient(ctx context.Context, method string, params map[string]any) error
}

// mcpProgressReporter translates progress.Reporter.Report calls into MCP
// `notifications/progress` messages sent back to the originating client.
//
// The MCP spec requires the `progress` field to increase monotonically, so we
// ignore the per-stage `current` counter for that purpose and instead emit a
// strictly-increasing tick. The human-readable stage + counters go into
// `message`; `total` is omitted because the total work unit count changes
// across stages (files, symbols, batches) and reporting a moving total is more
// confusing than helpful.
type mcpProgressReporter struct {
	ctx    context.Context
	sender notificationSender
	token  mcp.ProgressToken
	tick   atomic.Int64

	// call is set on the one reporter a long-budget call owns (see
	// startCallProgress). Its sends are serialized, throttled and stop when
	// the call's firewall frame returns.
	call *callProgressState
}

type callProgressState struct {
	// interval and minGap are fixed when the call starts.
	interval, minGap time.Duration

	mu        sync.Mutex
	started   time.Time
	lastSent  time.Time
	lastStage string
	closed    bool
}

// newProgressReporter builds a reporter when the client supplied a
// progressToken. Returns nil (caller substitutes progress.Nop) when token is
// nil or the sender is nil.
func newProgressReporter(ctx context.Context, sender notificationSender, token mcp.ProgressToken) progress.Reporter {
	if sender == nil || token == nil {
		return nil
	}
	return &mcpProgressReporter{ctx: ctx, sender: sender, token: token}
}

func (r *mcpProgressReporter) Report(stage string, current, total int) {
	msg := progressMessage(stage, current, total)
	if r.call != nil {
		r.call.mu.Lock()
		defer r.call.mu.Unlock()
		if r.call.closed {
			return
		}
		r.call.lastStage = msg
		now := time.Now()
		if !r.call.lastSent.IsZero() && now.Sub(r.call.lastSent) < r.call.minGap {
			return
		}
		r.call.lastSent = now
	}
	r.send(msg)
}

// beat repeats the last stage when nothing was sent for a heartbeat interval.
func (r *mcpProgressReporter) beat(now time.Time) {
	if r.call == nil {
		return
	}
	r.call.mu.Lock()
	defer r.call.mu.Unlock()
	if r.call.closed || (!r.call.lastSent.IsZero() && now.Sub(r.call.lastSent) < r.call.interval) {
		return
	}
	r.call.lastSent = now
	stage := r.call.lastStage
	if stage == "" {
		stage = "running"
	}
	r.send(fmt.Sprintf("%s · %ds", stage, int(now.Sub(r.call.started)/time.Second)))
}

// send emits one notification. A long call's reporter holds its mutex here,
// so progress values reach the client in increasing order.
func (r *mcpProgressReporter) send(msg string) {
	n := r.tick.Add(1)
	params := map[string]any{
		"progressToken": r.token,
		"progress":      float64(n),
		"message":       msg,
	}
	// Errors sending notifications are non-fatal — the operation must continue.
	_ = r.sender.SendNotificationToClient(r.ctx, "notifications/progress", params)
}

func progressMessage(stage string, current, total int) string {
	var msg string
	switch {
	case total > 0:
		msg = fmt.Sprintf("%s (%d/%d)", stage, current, total)
	case current > 0:
		msg = fmt.Sprintf("%s (%d)", stage, current)
	default:
		msg = stage
	}
	return msg
}

// callProgressKey marks a context that already carries its call's reporter.
type callProgressKey struct{}

// progressSender is the server's notification path, or nil without one.
func (s *Server) progressSender() notificationSender {
	if s == nil || s.mcpServer == nil {
		return nil
	}
	return s.mcpServer
}

// startCallProgress gives a long-budget call one progress reporter when the
// client sent a progressToken: every progress.FromContext site below reports
// through it, and a heartbeat repeats the last stage so ticks are never more
// than longCallProgressInterval apart. stop ends the heartbeat and silences
// the reporter; a handler still running after its call returned sends nothing.
func startCallProgress(ctx context.Context, req mcp.CallToolRequest, sender notificationSender) (context.Context, func()) {
	if sender == nil || req.Params.Meta == nil || req.Params.Meta.ProgressToken == nil {
		return ctx, func() {}
	}
	now := time.Now()
	state := &callProgressState{interval: longCallProgressInterval, minGap: callProgressMinGap, started: now}
	r := &mcpProgressReporter{ctx: ctx, sender: sender, token: req.Params.Meta.ProgressToken, call: state}
	ctx = context.WithValue(progress.WithReporter(ctx, r), callProgressKey{}, r)
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(max(time.Millisecond, state.interval/2))
		defer ticker.Stop()
		for {
			select {
			case at := <-ticker.C:
				r.beat(at)
			case <-done:
				return
			}
		}
	}()
	return ctx, sync.OnceFunc(func() {
		close(done)
		r.call.mu.Lock()
		r.call.closed = true
		r.call.mu.Unlock()
	})
}

// progressCtx returns a context with a reporter attached when the request
// carries a _meta.progressToken. When no token is present or the server has
// no MCP backend, the returned context is ctx unchanged (FromContext will
// yield progress.Nop, so callers need no conditional logic).
func (s *Server) progressCtx(ctx context.Context, req mcp.CallToolRequest) context.Context {
	if req.Params.Meta == nil || req.Params.Meta.ProgressToken == nil {
		return ctx
	}
	// A long call already owns a reporter for this token. A second one would
	// restart the progress counter and break its required monotonic order.
	if r, _ := ctx.Value(callProgressKey{}).(*mcpProgressReporter); r != nil {
		return ctx
	}
	r := newProgressReporter(ctx, s.mcpServer, req.Params.Meta.ProgressToken)
	if r == nil {
		return ctx
	}
	return progress.WithReporter(ctx, r)
}
