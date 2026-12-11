package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
	"go.uber.org/zap"
)

// The physical ACK installs its projection before enqueueing. Hold the real
// watcher's next parse so canonical publication cannot catch up during either read.
type ownedBudgetWatcher struct {
	*indexer.Watcher
	extractor *pendingBudgetExtractor
}

func (w *ownedBudgetWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	w.extractor.hold.Store(true)
	return w.Watcher.EnqueueToolMutation(ctx, path)
}

type ownedBudgetCarryResult struct {
	deadline time.Time
	waits    int64
	holder   error
	query    error
}

type ownedBudgetCarryStore struct {
	*store_sqlite.Store
	armed    atomic.Bool
	observed chan ownedBudgetCarryResult
}

var errOwnedBudgetRelease = errors.New("test-only reader lease released")

func (s *ownedBudgetCarryStore) GetOutEdgesByNodeIDsWithMetadataContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	if _, marked := ctx.Value(checkedProjectionReadObserverKey{}).(checkedProjectionReadObserver); !marked || !s.armed.CompareAndSwap(true, false) {
		return s.Store.GetOutEdgesByNodeIDsWithMetadataContext(ctx, ids, limit)
	}
	leaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var rows map[string][]*graph.Edge
	var truncated bool
	evidence := ownedBudgetCarryResult{deadline: deadline}
	evidence.holder = s.WithFileEditingContextReader(leaseCtx, func(_ context.Context, _ graph.FileEditingContextRows) error {
		// Use the original build context, which does not own this lease.
		before := s.ReaderWaitMark()
		rows, truncated, evidence.query = s.Store.GetOutEdgesByNodeIDsWithMetadataContext(ctx, ids, limit)
		evidence.waits = s.Store.ReaderWaitMark().PoolWaits - before.PoolWaits
		return errOwnedBudgetRelease
	})
	s.observed <- evidence
	if !errors.Is(evidence.holder, errOwnedBudgetRelease) {
		return nil, false, evidence.holder
	}
	return rows, truncated, evidence.query
}

func TestRegisteredSummaryKeepsOwnedProjectionAfterCarryBudgetExpires(t *testing.T) {
	// The write would hand its parse to the patch, which then never enters
	// the held parser; make the patch parse as it does without a handoff.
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
	store := &ownedBudgetCarryStore{Store: sql, observed: make(chan ownedBudgetCarryResult, 1)}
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
	// Avoid attributing a native source event for the tool write to the read.
	// The actual indexer-owned point ticket still runs the real watcher parser.
	require.NoError(t, watch.Start([]string{t.TempDir()}))
	t.Cleanup(func() { close(extractor.release); require.NoError(t, watch.Stop()) })
	require.Empty(t, watch.DegradedReason())
	s.SetWatcher(&ownedBudgetWatcher{Watcher: watch, extractor: extractor})

	const session = "owned-projection-budget"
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
		"path": name, "old_string": before, "new_string": after, "mutation_id": "owned-budget", "format": "json",
	})
	require.False(t, ack.IsError, resultText(ack))
	fields := extractTextResult(t, ack)
	require.Equal(t, "local", fields["ack_mode"])
	require.Equal(t, "committed", fields["disk_status"])
	require.Equal(t, true, fields["readback_exact"])
	view, ok := fields["file_view"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "projected", view["state"])
	receiptID, ok := fields["reindex_receipt"].(string)
	require.True(t, ok)
	receiptValue, found := s.mutationReceipts.Load(receiptID)
	require.True(t, found)
	receipt := receiptValue.(*mutationReceipt)
	select {
	case <-extractor.entered:
	case <-ctx.Done():
		t.Fatal("real same-file watcher publication did not enter the held parser")
	}
	generation := watch.TierState(path).Generation
	require.Positive(t, generation)
	require.Equal(t, receipt.outcome(true).Generation, generation)
	entry := liveEntry(pendingFileProjections, path)
	require.NotNil(t, entry)
	require.Positive(t, entry.commitSeq)
	require.True(t, liveProjectionForAcknowledgement(entry))
	hasCarry := false
	for edge := range entry.layer.Edges() {
		if edge.Kind == graph.EdgeCalls && edge.From == newID && edge.FilePath == name && graph.IsUnresolvedTarget(edge.To) && !graph.IsFnValuePlaceholder(edge.To) {
			hasCarry = true
			break
		}
	}
	require.True(t, hasCarry, "the acknowledged layer has a real optional carry candidate")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(raw), after)
	require.Equal(t, blake3.Sum256(raw), entry.rawHash)
	require.NotNil(t, store.GetNode(oldID))
	require.Nil(t, store.GetNode(newID))

	quiet := preselectionRegisteredCall(t, s, ctx, 4, "get_file_summary", args)
	require.False(t, quiet.IsError, resultText(quiet))
	require.Contains(t, resultText(quiet), newID)
	require.NotContains(t, resultText(quiet), oldID)
	quietFresh, ok := extractTextResult(t, quiet)["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "projected", quietFresh["file_view"])
	require.Equal(t, true, quietFresh["readback_exact"])

	var checked atomic.Pointer[projectionEntry]
	// Use the existing test-only allowance so race instrumentation does not
	// consume the window before the actual SQLite lease has been acquired.
	read := context.WithValue(ctx, projectedReadBudgetKey{}, canonicalLifecycleFixtureBudget)
	read = context.WithValue(read, checkedProjectionReadObserverKey{}, checkedProjectionReadObserver(func(_ context.Context, got *projectionEntry) {
		checked.Store(got)
	}))
	store.armed.Store(true)
	timed := preselectionRegisteredCall(t, s, read, 5, "get_file_summary", args)
	var observation ownedBudgetCarryResult
	select {
	case observation = <-store.observed:
	default:
		t.Fatal("registered read did not enter the owned optional carry SQL")
	}
	require.ErrorIs(t, observation.holder, errOwnedBudgetRelease)
	require.ErrorIs(t, observation.query, context.DeadlineExceeded)
	require.Positive(t, observation.waits, "actual SQLite checkout waited while its sole reader was held")
	require.False(t, observation.deadline.IsZero())
	require.False(t, time.Now().Before(observation.deadline))
	require.NoError(t, read.Err(), "only the private projection allowance expired")
	require.Same(t, entry, checked.Load(), "disk checks accepted the actual ACK owner")
	require.Same(t, entry, liveEntry(pendingFileProjections, path))
	require.True(t, liveProjectionForAcknowledgement(entry))
	require.Equal(t, generation, watch.TierState(path).Generation)
	require.NotNil(t, store.GetNode(oldID), "watcher has yet to publish the edit")
	require.Nil(t, store.GetNode(newID))

	body := resultText(timed)
	require.False(t, timed.IsError, body)
	require.Contains(t, body, newID, "expired optional carry must preserve the exact owned definitions: %s", body)
	require.NotContains(t, body, oldID)
	fresh, ok := extractTextResult(t, timed)["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "projected", fresh["file_view"])
	require.Equal(t, true, fresh["readback_exact"])
	require.Equal(t, "pending", fresh["graph_freshness"], "retaining source gives no relation publication credit")
}
