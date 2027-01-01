package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// A require_fresh relation read must answer from a whole published state:
// the files as they were before a re-index, or as they are after it. An
// ordinary save replaces a file in one SQLite transaction, but an answer takes
// several reads, and some of them can run before the commit and some after.
// Other re-indexes use separate store writes (restub, eviction, re-add;
// structural_replace_gate.go), so a read inside their window sees the file
// with no rows at all: no target node, no callers, an empty answer. The tier wait before the handler cannot see this, because
// a window can open after the wait (a new edit admitted between the wait and
// the read), and a re-index with no watcher ticket is never pending there.
//
// So a fresh relation read observes the replace windows over the files its
// answer depends on (the targets' files and their callers' files, before and
// after the read): it reads only once none of those is open, and a window
// over one of them that opened or closed during the read voids the answer.
// Windows over other files neither delay nor void it. The voided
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
	case "verify_change", "get_edit_plan", "get_test_targets", "change_contract", "preview_edit":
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

// freshReadGuard is what a fresh read observed before its handler: each
// indexer's replace sequence and each whole-repository re-index sequence,
// taken while no window was open over the files the read depends on.
type freshReadGuard struct {
	files map[*indexer.Indexer]uint64
	repos map[repositoryReindexer]uint64
	paths []string
	base  *indexer.BaseReplaceScope
}

// freshReadDependencyFiles is the graph files a relation answer about ids
// and files depends on, as the store holds them now: each target's own file
// and the files recording its incoming edges. A caller file whose rows were
// already evicted is not among them; the check after the read catches it once
// its rows are back.
func (s *Server) freshReadDependencyFiles(ctx context.Context, ids, files []string) []string {
	if len(ids) == 0 && len(files) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids)+len(files))
	var out []string
	add := func(path string) {
		if path == "" {
			return
		}
		if _, dup := seen[path]; !dup {
			seen[path] = struct{}{}
			out = append(out, path)
		}
	}
	for _, file := range files {
		add(s.graphRelPath(ctx, file))
	}
	reader := s.readerFor(ctx)
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		add(graph.IDFile(id))
		if node := reader.GetNode(id); node != nil {
			add(node.FilePath)
		}
		for _, edge := range reader.GetInEdges(id) {
			if edge.FilePath != "" {
				add(edge.FilePath)
			} else {
				add(graph.IDFile(edge.From))
			}
		}
	}
	return out
}

// repoCoversAny reports whether a whole-repository re-index of repo can
// touch any of paths. An unprefixed repository holds every path.
func repoCoversAny(repo string, paths []string) bool {
	if repo == "" || len(paths) == 0 {
		return true
	}
	for _, path := range paths {
		if strings.HasPrefix(path, repo+"/") {
			return true
		}
	}
	return false
}

// awaitQuietReplace returns what the read observed once no window over paths
// (every file in baseRepo for a dedicated BASE read; every file when both
// are empty) and no whole-repository re-index of their
// repositories is in flight, waiting until deadline. Windows over other files
// do not delay it. A nil guard with a refusal means the wait expired; with
// neither, nothing is guarded (no indexer).
func (s *Server) awaitQuietReplace(ctx context.Context, deadline time.Time, paths []string, baseRepo string) (*freshReadGuard, *mcp.CallToolResult, error) {
	indexers, repoReindexers := s.reindexSources()
	if len(indexers) == 0 && len(repoReindexers) == 0 {
		return nil, nil, nil
	}
	started := time.Now()
	waited := false
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	guard := &freshReadGuard{
		files: make(map[*indexer.Indexer]uint64, len(indexers)),
		repos: make(map[repositoryReindexer]uint64, len(repoReindexers)),
		paths: paths,
	}
	if baseRepo != "" {
		guard.base = s.multiIndexer.BaseReplaceScope(baseRepo, indexers)
	}
	for {
		repoBusy := false
		for _, r := range repoReindexers {
			if guard.base != nil {
				seq, busy := r.BaseReindexState(guard.base)
				guard.repos[r] = seq
				repoBusy = repoBusy || busy
				continue
			}
			seq, inFlight := r.RepositoryReindexState()
			guard.repos[r] = seq
			for _, repo := range inFlight {
				repoBusy = repoBusy || repoCoversAny(repo, paths)
			}
		}
		var busy <-chan struct{}
		for _, idx := range indexers {
			var seq uint64
			var wake <-chan struct{}
			if guard.base != nil {
				seq, wake = guard.base.StructuralState(idx)
			} else if len(paths) == 0 {
				seq, wake = idx.StructuralReplaceState()
			} else {
				var open bool
				seq, open, wake = idx.StructuralReplaceOpenFor(paths)
				if !open {
					wake = nil
				}
			}
			guard.files[idx] = seq
			if busy == nil {
				busy = wake
			}
		}
		if !repoBusy && busy == nil {
			return guard, nil, nil
		}
		if !waited {
			waited = true
			viewmetrics.Count(viewmetrics.FreshReadReplaceTotal, viewmetrics.FreshReadReplaceWaited)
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
			viewmetrics.Count(viewmetrics.FreshReadReplaceTotal, viewmetrics.FreshReadReplaceRefused)
			return nil, freshReadReplacePending(time.Since(started)), nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// overlapped reports whether a window over any of the guarded files, or over
// paths (the files the answer depends on after the read), began or ended
// since the guard was taken, or a whole-repository re-index of them did.
func (g *freshReadGuard) overlapped(paths []string) bool {
	if g.base != nil {
		for idx, seq := range g.files {
			if g.base.StructuralTouchedSince(idx, seq) {
				return true
			}
		}
		for r, seq := range g.repos {
			if now, _ := r.BaseReindexState(g.base); now != seq {
				return true
			}
		}
		return g.base.InstalledIndexerTouched()
	}
	all := append(append([]string(nil), g.paths...), paths...)
	for idx, seq := range g.files {
		if len(g.paths) == 0 {
			if now, _ := idx.StructuralReplaceState(); now != seq {
				return true
			}
			continue
		}
		if idx.StructuralReplaceTouchedSince(seq, all) {
			return true
		}
	}
	for r, seq := range g.repos {
		if now, inFlight := r.RepositoryReindexState(); now != seq {
			for _, repo := range inFlight {
				if repoCoversAny(repo, all) {
					return true
				}
			}
			// A re-index that began and ended in between is gone from
			// inFlight; its sequence moved by two or more.
			if now-seq > 1 {
				return true
			}
		}
	}
	return false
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
			"reason":      "reindex_in_flight",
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
				viewmetrics.Count(viewmetrics.FreshReadReplaceTotal, viewmetrics.FreshReadReplaceRefused)
				return freshReadReplacePending(time.Since(started)), nil
			}
			viewmetrics.Count(viewmetrics.FreshReadReplaceTotal, viewmetrics.FreshReadReplaceReplayed)
			rearmProjectedReadBudget(ctx)
		}
	}
}

// rearmProjectedReadBudget clears the projection window a voided attempt
// started, so its replay waits for the re-index and then starts its own
// window, as a first attempt does. The voided attempt's window would
// otherwise cut the replay's waits short. The caller's ceiling still caps
// both the waits and the new window, and the allowance still bounds the
// number of attempts.
func rearmProjectedReadBudget(ctx context.Context) {
	allowance, _ := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
	if allowance == nil {
		return
	}
	allowance.deadlineMu.Lock()
	allowance.deadline = time.Time{}
	allowance.deadlineMu.Unlock()
}
