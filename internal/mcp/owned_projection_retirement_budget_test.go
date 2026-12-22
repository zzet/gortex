//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
)

// retirementStall is how long the stand-in for a stalled watcher patch holds
// SQLite's sole reader: well past the read's projection allowance, like the
// 0.7-3.4 s stalls measured under load (#1699).
const retirementStall = 3 * canonicalLifecycleFixtureBudget

// retirementStallWatcher holds the real watcher's next parse, so the store
// stays behind the acknowledged edit. While idle is set it reports the file's
// mutation tier as idle, so a read takes the catch-up retirement path, which
// only runs for a file with no admitted generation.
type retirementStallWatcher struct {
	*indexer.Watcher
	extractor *pendingBudgetExtractor
	idle      atomic.Bool
}

func (w *retirementStallWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	w.extractor.hold.Store(true)
	return w.Watcher.EnqueueToolMutation(ctx, path)
}

func (w *retirementStallWatcher) TierState(path string) indexer.MutationTierState {
	if w.idle.Load() {
		return indexer.MutationTierState{}
	}
	return w.Watcher.TierState(path)
}

type retirementStallResult struct {
	bounded bool  // the retirement read carried the read's deadline
	err     error // what the real SQLite read returned
	waits   int64 // reader-pool waits during the read
	holder  error // how the reader hold ended
}

// retirementStallStore runs the armed metadata read, through whichever entry
// point retirement uses, while another goroutine holds SQLite's sole reader.
// The rows always come from the real store; only the timing is arranged.
type retirementStallStore struct {
	*store_sqlite.Store
	armed    atomic.Bool
	observed chan retirementStallResult
}

func (s *retirementStallStore) FileMetasByPaths(prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	if !s.armed.CompareAndSwap(true, false) {
		return s.Store.FileMetasByPaths(prefix, paths)
	}
	var rows map[string]graph.FileMetaRow
	var err error
	s.report(s.whileReaderHeld(false, func() error {
		rows, err = s.Store.FileMetasByPaths(prefix, paths)
		return err
	}))
	return rows, err
}

func (s *retirementStallStore) FileMetasByPathsContext(ctx context.Context, prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	if !s.armed.CompareAndSwap(true, false) {
		return s.Store.FileMetasByPathsContext(ctx, prefix, paths)
	}
	var rows map[string]graph.FileMetaRow
	var err error
	s.report(s.whileReaderHeld(true, func() error {
		rows, err = s.Store.FileMetasByPathsContext(ctx, prefix, paths)
		return err
	}))
	return rows, err
}

func (s *retirementStallStore) report(result retirementStallResult) {
	select {
	case s.observed <- result:
	default:
	}
}

// whileReaderHeld holds the sole reader for up to retirementStall and runs
// read meanwhile. The hold ends as soon as read returns, so a bounded read
// frees the store for the rest of the response.
func (s *retirementStallStore) whileReaderHeld(bounded bool, read func() error) retirementStallResult {
	held, done, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var holder error
	go func() {
		defer close(finished)
		leaseCtx, cancel := context.WithTimeout(context.Background(), 2*retirementStall)
		defer cancel()
		holder = s.WithFileEditingContextReader(leaseCtx, func(context.Context, graph.FileEditingContextRows) error {
			close(held)
			select {
			case <-done:
			case <-time.After(retirementStall):
			}
			return errOwnedBudgetRelease
		})
	}()
	select {
	case <-held:
	case <-finished:
	}
	before := s.ReaderWaitMark()
	err := read()
	waits := s.Store.ReaderWaitMark().PoolWaits - before.PoolWaits
	close(done)
	<-finished
	return retirementStallResult{bounded: bounded, err: err, waits: waits, holder: holder}
}

// A read of a file whose acknowledged edit the store has not caught up with
// runs the optional catch-up retirement before serving the projection. That
// retirement read the store's file metadata without the read's context, so a
// stalled store held the read until the stall ended, and by then the
// projection allowance had expired and the read gave up the live projection
// for the pending fallback (#1699). The retirement read must stop at the
// allowance, and the acknowledged projection must still be served exactly.
func TestRegisteredSummaryKeepsOwnedProjectionWhenRetirementReadStalls(t *testing.T) {
	t.Cleanup(indexer.SuspendProjectedHandoffs())
	selectedProjectionRegistry(t)
	require.True(t, tokens.EncoderReady())
	t.Setenv("GORTEX_FORCE_FSNOTIFY", "1")
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	const (
		name   = "main.go"
		before = "func Before() int { return Target() }"
		after  = "func After() int { return Target() }"
		oldID  = name + "::Before"
		newID  = name + "::After"
	)
	path := filepath.Join(root, name)
	require.NoError(t, os.WriteFile(path, []byte("package probe\n\nfunc Target() int { return 1 }\n\n"+before+"\n"), 0o600))
	sql, err := store_sqlite.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	store := &retirementStallStore{Store: sql, observed: make(chan retirementStallResult, 1)}
	extractor := &pendingBudgetExtractor{base: languages.NewGoExtractor(), entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
	registry := parser.NewRegistry()
	registry.Register(extractor)
	logger := zap.NewNop()
	indexConfig := config.Default().Index
	indexConfig.Workers = 1
	idx := indexer.New(store, registry, indexConfig, logger)
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(store), store, idx, nil, logger, nil)
	t.Cleanup(func() { s.DrainBackground(); s.queryLog.Close() })
	s.editAckMode = config.EditAckLocal
	watch, err := indexer.NewWatcher(idx, config.WatchConfig{DebounceMs: 5}, logger)
	require.NoError(t, err)
	require.NoError(t, watch.Start([]string{t.TempDir()}))
	t.Cleanup(func() { close(extractor.release); require.NoError(t, watch.Stop()) })
	require.Empty(t, watch.DegradedReason())
	watcher := &retirementStallWatcher{Watcher: watch, extractor: extractor}
	s.SetWatcher(watcher)

	const session = "owned-projection-retirement-budget"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	ctx, cancel := context.WithTimeout(s.WithClientSession(WithSessionID(t.Context(), session), session), 15*time.Second)
	defer cancel()
	s.NoteSessionToolPolicy(session, "all", "defer")
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"gortex-load","version":"1"}}}`)))
	s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	args := map[string]any{"path": name, "format": "json", "max_bytes": 0}
	canonical := preselectionRegisteredCall(t, s, ctx, 2, "get_file_summary", args)
	require.False(t, canonical.IsError, resultText(canonical))
	require.Contains(t, resultText(canonical), oldID)
	require.Nil(t, liveEntry(pendingFileProjections, path))

	ack := preselectionRegisteredCall(t, s, ctx, 3, "edit_file", map[string]any{
		"path": name, "old_string": before, "new_string": after, "mutation_id": "owned-retirement-budget", "format": "json",
	})
	require.False(t, ack.IsError, resultText(ack))
	fields := extractTextResult(t, ack)
	require.Equal(t, "local", fields["ack_mode"])
	require.Equal(t, true, fields["readback_exact"])
	select {
	case <-extractor.entered:
	case <-ctx.Done():
		t.Fatal("real same-file watcher publication did not enter the held parser")
	}
	entry := liveEntry(pendingFileProjections, path)
	require.NotNil(t, entry)
	require.Positive(t, entry.commitSeq, "the acknowledged edit owns the projection")
	require.True(t, liveProjectionForAcknowledgement(entry))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, blake3.Sum256(raw), entry.rawHash)
	require.NotNil(t, store.GetNode(oldID), "the held parse keeps the store behind the edit")
	require.Nil(t, store.GetNode(newID))

	var checked atomic.Pointer[projectionEntry]
	var arm sync.Once
	// The test-only allowance keeps race instrumentation from spending the
	// window before retirement starts. Arming in the observer puts the stall
	// on the next metadata read, which is the catch-up retirement's.
	read := context.WithValue(ctx, projectedReadBudgetKey{}, canonicalLifecycleFixtureBudget)
	read = context.WithValue(read, checkedProjectionReadObserverKey{}, checkedProjectionReadObserver(func(_ context.Context, got *projectionEntry) {
		checked.Store(got)
		arm.Do(func() { store.armed.Store(true) })
	}))
	watcher.idle.Store(true)
	timed := preselectionRegisteredCall(t, s, read, 4, "get_file_summary", args)
	watcher.idle.Store(false)

	var observation retirementStallResult
	select {
	case observation = <-store.observed:
	default:
		t.Fatal("the read did not reach the catch-up retirement's metadata read")
	}
	require.ErrorIs(t, observation.holder, errOwnedBudgetRelease, "the sole reader was held during the read")
	require.Positive(t, observation.waits, "the retirement read waited on the held reader")
	require.True(t, observation.bounded, "the retirement read must carry the read's deadline")
	require.ErrorIs(t, observation.err, context.DeadlineExceeded, "the retirement read must stop at the projection allowance")
	require.NoError(t, read.Err(), "only the private projection allowance expired")
	require.Same(t, entry, checked.Load(), "disk checks accepted the actual ACK owner")
	require.Same(t, entry, liveEntry(pendingFileProjections, path), "a cut-short retirement retires nothing")
	require.NotNil(t, store.GetNode(oldID), "watcher has yet to publish the edit")

	body := resultText(timed)
	require.False(t, timed.IsError, body)
	require.Contains(t, body, newID, "a stalled retirement must still serve the exact acknowledged definitions: %s", body)
	require.NotContains(t, body, oldID)
	fresh, ok := extractTextResult(t, timed)["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "projected", fresh["file_view"])
	require.Equal(t, true, fresh["readback_exact"])
}
