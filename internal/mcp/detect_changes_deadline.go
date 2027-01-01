package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func sameEmbeddedDiffRoot(root, candidate string) bool {
	if !filepath.IsAbs(candidate) {
		return false
	}
	if candidate == root {
		return true
	}
	indexed, err := os.Stat(root)
	if err != nil || !indexed.IsDir() {
		return false
	}
	other, err := os.Stat(candidate)
	return err == nil && os.SameFile(indexed, other)
}

// The diff layer scopes a subfolder with --relative; only a foreign working tree is refused.
func embeddedRootWithin(root, top string) bool {
	dir, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	for !sameEmbeddedDiffRoot(dir, top) {
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
	return true
}

// An inherited index can redirect a diff even when Git reports the right working tree.
func embeddedIndexMatches(root string) bool {
	path, set := os.LookupEnv("GIT_INDEX_FILE")
	if !set {
		return true
	}
	marker, ok := gitstate.ResolveFamilyDirsFromMarker(root)
	if !ok {
		return false
	}
	if !filepath.IsAbs(path) {
		// Git resolves a relative index from the top of the working tree.
		path = marker.Root + string(os.PathSeparator) + path
	}
	want, err := os.Stat(filepath.Join(marker.GitDir, "index"))
	if err != nil || !want.Mode().IsRegular() {
		return false
	}
	actual, err := os.Stat(path)
	return err == nil && os.SameFile(want, actual)
}

// detectByDeadlineRunKey carries the parsed deadline into the full run.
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
// when the caller did not ask. Both answers use the same resolved target.
func (s *Server) detectChangesByDeadline(ctx context.Context, req mcp.CallToolRequest, target detectTarget) (result *mcp.CallToolResult, answered bool) {
	var deadline time.Time
	if publication, _ := ctx.Value(detectPublicationKey{}).(*detectPublication); publication != nil {
		deadline = publication.answerBy
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return s.detectDeadlinePending(ctx, req, target), true
		}
	} else {
		deadline, _ = detectAnswerDeadline(req)
	}
	if deadline.IsZero() {
		return nil, false
	}
	if callerDeadline, ok := ctx.Deadline(); ok && !deadline.Before(callerDeadline) {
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
		full, err := s.detectChanges(runCtx, req, target)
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
	return s.detectDeadlinePending(ctx, req, target), true
}

func (s *Server) detectDeadlinePending(ctx context.Context, req mcp.CallToolRequest, target detectTarget) *mcp.CallToolResult {
	pending := map[string]any{
		"changed_symbols": []any{}, "changed_files": []string{}, "file_changes": []any{},
		"impact_seed_ids": []string{},
		"files_pending":   true, "risk": riskUnknown, "complete": false, "graph_status": "pending",
		"summary": "the full answer was not ready by answer_deadline; this names the tree being diffed",
		"scope":   target.scope, "repo": target.prefix, "repo_root": target.root,
	}
	publication, _ := ctx.Value(detectPublicationKey{}).(*detectPublication)
	publication.apply(pending, false)
	if target.file != "" {
		pending["target_file"] = target.file
	}
	if target.include != 0 {
		target.include.skip(pending, "unavailable")
		res, err := detectSummaryJSON(ctx, req, pending)
		if err != nil {
			return mcp.NewToolResultError(err.Error())
		}
		return res
	}
	if isCompact(req) {
		return mcp.NewToolResultText(compactDetectConsumer(pending, nil, nil, relationFreshness{}))
	}
	res, err := s.respondJSONOrTOON(ctx, req, pending)
	if err != nil {
		return mcp.NewToolResultError(err.Error())
	}
	return res
}
