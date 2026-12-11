package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/zzet/gortex/internal/indexer"
)

// A require_fresh relation read must answer from a whole published state:
// the files as they were before a re-index, or as they are after it. An
// incremental re-index replaces a file in separate store writes (restub,
// eviction, re-add; structural_replace_gate.go), so a read that runs inside
// that window sees the file with no rows at all: no target node, no callers,
// an empty answer. The tier wait before the handler cannot see this, because
// a window can open after the wait (a new edit admitted between the wait and
// the read), and a re-index with no watcher ticket is never pending there.
//
// So a fresh relation read observes the indexers' replace windows around the
// handler, as safe_delete_symbol does: it reads only once none is open, and
// a window that opened or closed during the read voids the answer. The voided
// attempt is replayed once; a second overlap answers with a typed retriable
// pending refusal, never the half-replaced read. Windows never wait on
// readers: edit latency is unchanged.

// errFreshReadReplaced voids an attempt whose handler ran while a replace
// window opened or closed. retryFreshReadReplaced replays it.
var errFreshReadReplaced = errors.New("a re-index replaced indexed files during the read")

// freshReadReplaceAttempts is how many attempts a fresh relation read gets
// before it refuses: the first read and one replay.
const freshReadReplaceAttempts = 2

// freshReadReplaceWaitHook runs when a fresh read waits on an open window.
// freshReadReplaceProbe runs after the read observed no window and before its
// handler. Tests use them to end a window, or open one, at those points.
var (
	freshReadReplaceWaitHook func()
	freshReadReplaceProbe    func()
)

// freshReadReplaceGuarded reports whether this request's answer is a
// require_fresh relation read that the replace windows can tear. File-scope
// reads are served from exact projections; the relation consumers that own
// their scoped wait, and a view reading its own checkout, keep their own
// controllers, as in awaitWatchedFreshness.
func freshReadReplaceGuarded(ctx context.Context, name string, req mcp.CallToolRequest, freshness requestFreshness) bool {
	if !freshness.requireFresh || freshness.err != nil {
		return false
	}
	switch name {
	case "verify_change", "get_edit_plan", "change_contract", "preview_edit":
		return false
	}
	if view := requestViewFromContext(ctx); view != nil && view.readsOwnCheckout() {
		return false
	}
	scope, _, _ := freshnessTargets(name, req)
	if freshness.scope != "" && scope != "" {
		scope = freshness.scope
	}
	return scope != "" && scope != "file"
}

// awaitQuietReplace returns the replace sequences once no window and no
// whole-repository re-index is in flight, waiting until deadline. A nil
// snapshot with a refusal means the wait expired; with neither, nothing is
// guarded (no indexer).
func (s *Server) awaitQuietReplace(ctx context.Context, deadline time.Time) (*reindexSnapshot, *mcp.CallToolResult, error) {
	indexers, repoReindexers := s.reindexSources()
	if len(indexers) == 0 && len(repoReindexers) == 0 {
		return nil, nil, nil
	}
	started := time.Now()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		snapshot := reindexSnapshot{
			files: make(map[*indexer.Indexer]uint64, len(indexers)),
			repos: make(map[repositoryReindexer]uint64, len(repoReindexers)),
		}
		repoBusy := false
		for _, r := range repoReindexers {
			seq, inFlight := r.RepositoryReindexState()
			snapshot.repos[r] = seq
			repoBusy = repoBusy || len(inFlight) > 0
		}
		var busy <-chan struct{}
		for _, idx := range indexers {
			seq, idle := idx.StructuralReplaceState()
			snapshot.files[idx] = seq
			if busy == nil {
				busy = idle
			}
		}
		if !repoBusy && busy == nil {
			return &snapshot, nil, nil
		}
		if hook := freshReadReplaceWaitHook; hook != nil {
			hook()
		}
		// A whole-repository re-index has no idle signal; poll it.
		var tick <-chan time.Time
		if repoBusy {
			if ticker == nil {
				ticker = time.NewTicker(25 * time.Millisecond)
			}
			tick = ticker.C
		}
		select {
		case <-busy:
		case <-tick:
		case <-timer.C:
			return nil, freshReadReplacePending(time.Since(started)), nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// freshReadReplacePending answers a fresh relation read that found indexed
// files being replaced until its deadline, or overlapped a replacement on
// every attempt. It is typed and retriable, and carries no partial answer.
func freshReadReplacePending(waited time.Duration) *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeFileViewPending,
		Message: fmt.Sprintf("require_fresh: relations: pending after waiting %d ms: a re-index is replacing indexed files",
			waited.Milliseconds()),
		Retriable: true,
		Data: map[string]any{
			"reason": "reindex_in_flight", "graph_freshness": "pending",
			"retry_scope": "read_only", "delivery_unknown": false,
		},
	})
}

// retryFreshReadReplaced replays an attempt voided by errFreshReadReplaced,
// once, under the caller's context and deadline. Every attempt selects its
// view, waits and reads afresh.
func retryFreshReadReplaced(attempt mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		started := time.Now()
		for attempts := 1; ; attempts++ {
			res, err := attempt(ctx, req)
			if !errors.Is(err, errFreshReadReplaced) {
				return res, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempts >= freshReadReplaceAttempts {
				return freshReadReplacePending(time.Since(started)), nil
			}
		}
	}
}
