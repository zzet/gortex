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

// detectDiffRoot resolves the same tree for full and deadline-limited answers.
func (s *Server) detectDiffRoot(ctx context.Context, req mcp.CallToolRequest) (repoRoot, repoPrefix string, err error) {
	repoSelector := req.GetString("repo", "")
	if root := s.embeddedIndexRoot; root != "" {
		if repoSelector != "" && !sameEmbeddedDiffRoot(root, repoSelector) {
			return "", "", fmt.Errorf("repo %q does not match the embedded index", repoSelector)
		}
		return root, "", nil
	}
	repoSelector = strings.TrimSpace(repoSelector)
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

// An inherited index can redirect a diff even when Git reports the right working tree.
func embeddedIndexMatches(root string) bool {
	path, set := os.LookupEnv("GIT_INDEX_FILE")
	if !set {
		return true
	}
	marker, ok := gitstate.ResolveFamilyDirsFromMarker(root)
	if !ok || !sameEmbeddedDiffRoot(root, marker.Root) {
		return false
	}
	if !filepath.IsAbs(path) {
		path = root + string(os.PathSeparator) + path
	}
	want, err := os.Stat(filepath.Join(marker.GitDir, "index"))
	if err != nil || !want.Mode().IsRegular() {
		return false
	}
	actual, err := os.Stat(path)
	return err == nil && os.SameFile(want, actual)
}

// detectByDeadlineRunKey marks the full run an answer_deadline call starts,
// so that run does not start another.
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
	repoRoot, repoPrefix, err := s.detectDiffRoot(ctx, req)
	if err != nil {
		return nil, false
	}
	runCtx, cancel := context.WithCancel(context.WithValue(ctx, detectByDeadlineRunKey{}, true))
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
	}
	mu.Lock()
	if !exited {
		pin = handoffRequestView(ctx, viewmetrics.HandoffAbandonedHandler)
		releaseDispatch = daemon.RetainMCPDispatchCompletion(ctx)
	}
	mu.Unlock()
	pending := map[string]any{
		"changed_symbols": []any{}, "changed_files": []string{}, "file_changes": []any{},
		"files_pending": true, "risk": "UNKNOWN", "complete": false, "graph_status": "pending",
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
