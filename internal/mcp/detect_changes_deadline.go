package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// detectDiffRoot resolves the working tree detect_changes diffs, with the
// same calls and in the same order as handleDetectChanges: the checkout of a
// checkout-scoped request, else an explicit repo selector, the lone tracked
// repo, or the session's cwd-bound repo, then the session scope check.
// TestDetectChangesAnswersByDeadline pins that the two agree.
func (s *Server) detectDiffRoot(ctx context.Context, req mcp.CallToolRequest) (repoRoot, repoPrefix string, err error) {
	repoSelector := strings.TrimSpace(req.GetString("repo", ""))
	control := checkoutControlFromContext(ctx)
	if control != nil && control.CheckoutScoped {
		err = control.validateRepoSelector(repoSelector)
		repoRoot, repoPrefix = control.Checkout.RootPath, control.RepoPrefix
	} else {
		repoRoot, repoPrefix, err = s.resolveDiffRoot(ctx, repoSelector)
	}
	if err != nil {
		return "", "", err
	}
	if err = s.repoPrefixInSessionScope(ctx, repoPrefix, repoPrefix); err != nil {
		return "", "", err
	}
	return repoRoot, repoPrefix, nil
}

// detectByDeadlineRunKey carries the parsed deadline into the full run and
// prevents that run from starting another deadline wrapper.
type detectByDeadlineRunKey struct{}

// detectAnswerDeadline is the caller's answer_deadline, or false when it sent
// none or one that is not a future RFC3339 time.
func detectAnswerDeadline(req mcp.CallToolRequest) (time.Time, bool) {
	raw := strings.TrimSpace(req.GetString("answer_deadline", ""))
	if raw == "" {
		return time.Time{}, false
	}
	when, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || !when.After(time.Now()) {
		return time.Time{}, false
	}
	return when, true
}

// detectChangesByDeadline serves answer_deadline (#1655). A caller with its
// own time budget, the Stop hook, sets it near the end of that budget: when
// the full answer (labelled partials included) is not ready by then, the
// caller still learns which tree is being diffed and can tell whether any of
// its writes lie there, instead of getting no answer at all. answered is false
// when the caller did not ask, or when the tree does not resolve; the handler
// then answers as usual.
func (s *Server) detectChangesByDeadline(ctx context.Context, req mcp.CallToolRequest) (result *mcp.CallToolResult, answered bool) {
	if ctx.Value(detectByDeadlineRunKey{}) != nil {
		return nil, false
	}
	deadline, ok := detectAnswerDeadline(req)
	if !ok {
		return nil, false
	}
	if callerDeadline, ok := ctx.Deadline(); ok && !deadline.Before(callerDeadline) {
		return nil, false
	}
	repoRoot, repoPrefix, err := s.detectDiffRoot(ctx, req)
	if err != nil {
		return nil, false
	}
	runCtx, cancel := context.WithCancel(context.WithValue(ctx, detectByDeadlineRunKey{}, deadline))
	defer cancel()
	// A full run this answer leaves behind joins the request's view and
	// repository holds and keeps its dispatch slot counted, as the deadline
	// firewall does for a handler it stops waiting for, and releases both when
	// it actually exits. The joins happen only once the run is abandoned, so an
	// answer that arrives in time is not counted as one. The run is cancelled,
	// not abandoned to a stall, so abandonedToolCalls is left alone: a burst of
	// short hook deadlines must not push the server into refusing other calls.
	var (
		mu              sync.Mutex
		exited          bool
		pin             *requestViewPin
		releaseDispatch func()
	)
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		defer func() {
			mu.Lock()
			exited = true
			mu.Unlock()
			pin.release()
			if releaseDispatch != nil {
				releaseDispatch()
			}
		}()
		defer func() {
			if r := recover(); r != nil {
				if s.logger != nil {
					s.logger.Error("detect_changes: answer_deadline run panic recovered",
						zap.Any("panic", r), zap.Stack("stack"))
				}
				done <- mcp.NewToolResultError(fmt.Sprintf("detect_changes: %v", r))
			}
		}()
		full, err := s.handleDetectChanges(runCtx, req)
		if err != nil {
			full = mcp.NewToolResultError(err.Error())
		}
		done <- full
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case full := <-done:
		return full, true
	case <-timer.C:
	case <-ctx.Done():
	}
	mu.Lock()
	if !exited {
		pin = handoffRequestView(ctx, viewmetrics.HandoffAbandonedHandler)
		releaseDispatch = daemon.RetainMCPDispatchCompletion(ctx)
	}
	mu.Unlock()
	if err := ctx.Err(); err != nil {
		return mcp.NewToolResultError(err.Error()), true
	}
	pending := map[string]any{
		"changed_symbols": []any{}, "changed_files": []string{}, "file_changes": []any{},
		"files_pending": true, "risk": riskUnknown, "complete": false, "graph_status": "pending",
		"summary": "the full answer was not ready by answer_deadline; this names the tree being diffed",
		"scope":   req.GetString("scope", "unstaged"), "repo": repoPrefix, "repo_root": repoRoot,
	}
	if isCompact(req) {
		return mcp.NewToolResultText(compactDetectConsumer(pending, nil, nil, relationFreshness{})), true
	}
	res, err := s.respondJSONOrTOON(ctx, req, pending)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), true
	}
	return res, true
}
