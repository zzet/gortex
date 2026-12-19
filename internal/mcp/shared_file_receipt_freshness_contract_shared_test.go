package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"go.uber.org/zap"
)

// Delegate the REAL completed SQLite write before holding its caller. This
// point is after apply/sidecars/read-version acceptance, before resolver catchup.
// No SQL transaction/writeMu/parse lease is held by this wrapper's channel.
type sharedReceiptFreshContractStore struct {
	*store_sqlite.Store
	armed   atomic.Bool
	applied chan struct{}
	release chan struct{}
	unblock func()
}

func (s *sharedReceiptFreshContractStore) BulkSetFileMtimes(repo string, mtimes map[string]int64) error {
	if err := s.Store.BulkSetFileMtimes(repo, mtimes); err != nil {
		return err
	}
	if s.armed.Load() && s.GetNode("main.go::Stream1Edit00") != nil && s.armed.CompareAndSwap(true, false) {
		close(s.applied)
		<-s.release
	}
	return nil
}
func newSharedReceiptFreshContractFixture(t *testing.T) (*sharedReceiptFixture, *sharedReceiptFreshContractStore, *sharedReceiptFreshContractWatcher) {
	t.Helper()
	return newSharedReceiptFreshContractFixtureWithRetirement(t, true)
}

func newSharedReceiptFreshContractFixtureWithRetirement(t *testing.T, autoRetirement bool) (*sharedReceiptFixture, *sharedReceiptFreshContractStore, *sharedReceiptFreshContractWatcher) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc Target() {}\n// stream-0-tail\n// stream-1-tail\n"), 0600))
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "tier-gap.sqlite"))
	require.NoError(t, err)
	closeStore := sync.OnceFunc(func() { require.NoError(t, sql.Close()) })
	t.Cleanup(closeStore)
	store := &sharedReceiptFreshContractStore{Store: sql, applied: make(chan struct{}), release: make(chan struct{})}
	store.unblock = sync.OnceFunc(func() { close(store.release) })
	logger := zap.NewNop()
	idx := indexer.New(store, testRegistry(), config.Default().Index, logger)
	closeIndexer := sync.OnceFunc(idx.Close)
	t.Cleanup(closeIndexer)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(store), store, idx, nil, logger, nil)
	if !autoRetirement {
		// Indexing still publishes through the real store. The test controls
		// the later canonical projection acknowledgement explicitly.
		s.graph = &projectionRetirementCoreOnlyStore{Store: store}
	}
	closeLog := sync.OnceFunc(func() { s.DrainBackground(); s.queryLog.Close() })
	t.Cleanup(closeLog)
	s.editAckMode = config.EditAckLocal
	watcher, err := indexer.NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, logger)
	require.NoError(t, err)
	closeWatcher := sync.OnceFunc(func() { require.NoError(t, watcher.Stop()) })
	t.Cleanup(closeWatcher)
	require.NoError(t, watcher.Start([]string{root}))
	observed := &sharedReceiptFreshContractWatcher{sharedReceiptWatcher: &sharedReceiptWatcher{Watcher: watcher}, path: filepath.Join(root, "main.go"), pending: make(chan struct{})}
	s.SetWatcher(observed)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	f := &sharedReceiptFixture{server: s, root: root}
	var sessions []string
	f.close = sync.OnceFunc(func() {
		store.unblock()
		for _, id := range sessions {
			s.DisconnectSession(id)
		}
		cancel()
		closeWatcher()
		s.DrainBackground()
		closeIndexer()
		closeLog()
		closeStore()
	})
	t.Cleanup(f.Close)
	for agent := range f.contexts {
		id := fmt.Sprintf("tier-gap-stream-%d", agent)
		require.NoError(t, s.ConnectSession(id, func([]byte) error { return nil }))
		sessions = append(sessions, id)
		f.contexts[agent] = s.WithClientSession(WithSessionID(ctx, id), id)
		s.NoteSessionToolPolicy(id, "all", "defer")
		require.NotNil(t, s.MCPServer().HandleMessage(f.contexts[agent], []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"tier-gap-contract","version":"1"}}}`)))
	}
	return f, store, observed
}
func sharedReceiptFreshContractPublication(t *testing.T, ctx context.Context, f *sharedReceiptFixture, offer *sharedReceiptOffer) (*indexer.MutationTicket, *mutationReceipt) {
	t.Helper()
	require.NoError(t, offer.err)
	var ticket *indexer.MutationTicket
	select {
	case ticket = <-offer.ticket:
	case <-ctx.Done():
		t.Fatal("real own admission absent within original observation deadline")
	}
	record, found := f.server.mutationCommits.byReceipt(offer.receipt)
	require.True(t, found)
	record.mu.RLock()
	key := record.publicationReceipt
	requested := record.reindexGeneration
	record.mu.RUnlock()
	value, found := f.server.mutationReceipts.Load(key)
	require.True(t, found)
	receipt, ok := value.(*mutationReceipt)
	require.True(t, ok)
	require.Same(t, ticket, receipt.ticket)
	require.Equal(t, ticket.Generation, requested)
	return ticket, receipt
}
func sharedReceiptFreshContractOwnEdges(t *testing.T, result *mcplib.CallToolResult, own string) (int, map[string]json.RawMessage) {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, resultText(result))
	body, err := sharedReceiptJSONBody(result)
	require.NoError(t, err)
	var edges []graph.Edge
	require.NoError(t, json.Unmarshal(body["edges"], &edges))
	n := 0
	for _, e := range edges {
		if e.From == own && e.To == "main.go::Target" && e.Kind == graph.EdgeCalls {
			n++
		}
	}
	return n, body
}

// Observe the REAL watcher snapshot, unchanged. This is a test-only interface
// adapter, not a synthetic ready/pending map or a new production wait hook.
type sharedReceiptFreshContractWatcher struct {
	*sharedReceiptWatcher
	path         string
	generation   atomic.Uint64
	armed        atomic.Bool
	once         sync.Once
	pending      chan struct{}
	pendingState indexer.MutationTierState
}

func (w *sharedReceiptFreshContractWatcher) TierPaths() map[string]indexer.MutationTierState {
	paths := w.Watcher.TierPaths()
	if state, ok := paths[w.path]; ok && w.armed.Load() && sharedReceiptInsideActualFreshWait() && state.Generation >= w.generation.Load() && !state.AckAt.IsZero() && state.RelationsAt.IsZero() && !state.Failed {
		w.once.Do(func() { w.pendingState = state; close(w.pending) })
	}
	return paths
}

// The watcher also serves pre-handler/decoration snapshots. Signal ONLY the
// existing actual awaitWatchedFreshness call stack, so an early snapshot cannot
// release B and turn this into a flag-map mirror. This observes the test call;
// it does not add a production hook, modify a map or block the read extractor.
func sharedReceiptInsideActualFreshWait() bool {
	var pcs [16]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".(*Server).awaitWatchedFreshness") {
			return true
		}
		if !more {
			return false
		}
	}
}
