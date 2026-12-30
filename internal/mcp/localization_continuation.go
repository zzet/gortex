package mcp

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

type localizationContinuationAcceptanceKey struct{}

// Only an explicit continuation installs this single reservation handoff.
// The facade owns the leaf verdict and the outer handler owns acceptance.
type localizationContinuationAcceptance struct {
	mu            sync.Mutex
	finish        func(bool)
	closed        bool
	leafSucceeded atomic.Bool
}

func (a *localizationContinuationAcceptance) stage(finish func(bool)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.finish != nil {
		return false
	}
	a.finish = finish
	return true
}

func (a *localizationContinuationAcceptance) complete(accepted bool) {
	a.mu.Lock()
	finish := a.finish
	a.finish = nil
	a.closed = true
	a.mu.Unlock()
	if finish != nil {
		finish(accepted && a.leafSucceeded.Load())
	}
}

func requestHasLocalizationContinuation(req mcpgo.CallToolRequest) bool {
	if req.Params.Name != "explore" || normalizeFacadeOperation(req.GetString("operation", "")) != "task" {
		return false
	}
	options, _ := req.GetArguments()["options"].(map[string]any)
	continuation, _ := options["continue_task"].(bool)
	newUserTask, _ := options["new_user_task"].(bool)
	return continuation && !newUserTask
}

func localizationContinuationChildExpired(parent, child context.Context) bool {
	if _, ok := parent.Value(localizationContinuationAcceptanceKey{}).(*localizationContinuationAcceptance); !ok {
		return false
	}
	return receiptDeadlineExpired(child)
}

func receiptDeadlineExpired(child context.Context) bool {
	deadline, ok := child.Deadline()
	return child.Err() != nil || (ok && !time.Now().Before(deadline))
}

func (s *Server) runBoundLocalizationContinuation(ctx context.Context, req mcpgo.CallToolRequest, h mcpserver.ToolHandlerFunc) (result *mcpgo.CallToolResult, err error) {
	acceptance := &localizationContinuationAcceptance{}
	defer func() {
		acceptance.complete(err == nil && result != nil && !result.IsError && ctx.Err() == nil)
	}()
	return s.runBoundToolHandler(context.WithValue(ctx, localizationContinuationAcceptanceKey{}, acceptance), req, h)
}
