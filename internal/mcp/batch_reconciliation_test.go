package mcp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type batchWarmupGateStore struct {
	graph.Store
	armed   atomic.Bool
	entered chan struct{}
	release <-chan struct{}
}

func (s *batchWarmupGateStore) CheckpointWAL() error {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return nil
}

func TestAtomicBatchACKDuringWatcherlessWarmup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   config.EditAckMode
		refuse bool
	}{
		{"local", config.EditAckLocal, false},
		{"full", config.EditAckFull, false},
		{"admission_refused", config.EditAckFull, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			root := setupMiniRepo(t, "fixture")
			a := writeAtomicBatchFixture(t, root, "frontier_a.go", "package main\nfunc BeforeA() {}\n")
			b := writeAtomicBatchFixture(t, root, "frontier_b.go", "package main\nfunc BeforeB() {}\n")
			gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: root, Name: "fixture"}}}
			gc.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
			require.NoError(t, gc.Save())
			cm, err := config.NewConfigManager(gc.ConfigPath())
			require.NoError(t, err)
			release := make(chan struct{})
			openGate := sync.OnceFunc(func() { close(release) })
			store := &batchWarmupGateStore{Store: graph.New(), entered: make(chan struct{}), release: release}
			mi := indexer.NewMultiIndexer(store, testRegistry(), search.NewNull(), cm, zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			registerMCPFixtureRepos(t, mi, cm)
			s := NewServer(query.NewEngine(store), store, mi.GetIndexer("fixture"), nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi})
			s.editAckMode = tc.mode
			s.ToolCallTimeout = 2 * time.Second
			s.mutationReindexWait = 250 * time.Millisecond
			var waited atomic.Bool
			s.releaseDispatchSlot = func(context.Context, <-chan struct{}) bool { waited.Store(true); return true }
			t.Cleanup(s.DrainBackground)
			mi.BeginBatch()
			store.armed.Store(true)
			endDone := make(chan struct{})
			go func() { defer close(endDone); mi.EndBatch() }()
			t.Cleanup(func() { openGate(); <-endDone })
			select {
			case <-store.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("warmup did not acquire the batch gate")
			}
			if tc.refuse {
				s.BeginBackgroundClose()
			}

			id := "warmup-" + tc.name
			call := facadeFrameCaller(t, s, t.Context())
			result := call(1, "edit", map[string]any{
				"operation": "batch", "options": map[string]any{"transaction_id": id},
				"changes": []any{
					map[string]any{"op": "edit_file", "path": a, "old_string": "BeforeA", "new_string": "AfterA"},
					map[string]any{"op": "edit_file", "path": b, "old_string": "BeforeB", "new_string": "AfterB"},
				},
			})
			require.False(t, result.IsError, toolResultText(result))
			ack := unmarshalResult(t, result)
			require.Equal(t, id, ack["transaction_id"])
			require.Equal(t, "committed", ack["disk_status"])
			require.Contains(t, readAtomicBatchFixture(t, a), "func AfterA()")
			require.Contains(t, readAtomicBatchFixture(t, b), "func AfterB()")
			status, err := s.batchTransactionStatus(t.Context(), id)
			require.NoError(t, err)
			if tc.refuse {
				require.Equal(t, "failed", ack["graph_status"])
				require.Equal(t, "failed", status.GraphStatus)
				for _, file := range status.Results {
					require.Contains(t, file.ReindexError, "admission refused")
				}
				return
			}
			require.Equal(t, "pending", ack["graph_status"])
			require.Equal(t, "pending", status.GraphStatus)
			require.Equal(t, tc.mode == config.EditAckFull, waited.Load(), "local ACK never enters graph wait")
			for _, file := range status.Files {
				require.NotEmpty(t, file.ReindexReceipt)
			}
			require.Nil(t, store.GetNode("fixture/frontier_a.go::AfterA"))
			require.Nil(t, store.GetNode("fixture/frontier_b.go::AfterB"))

			// The watcher starts idle: it has no tier for already-admitted work.
			s.SetWatcher(&watchedTierFixture{})
			label := s.freshnessFor(t.Context(), "relations", nil, []string{a})
			require.Equal(t, "pending", label.state)
			require.Equal(t, []string{"fixture/frontier_a.go"}, label.files)
			openGate()
			require.Eventually(t, func() bool {
				// Prove the journal settles without a status call re-admitting work.
				receipt, found, err := readBatchManifest(id)
				return err == nil && found && receipt.DiskStatus == "committed" && receipt.GraphStatus == "fresh"
			}, 2*time.Second, 5*time.Millisecond)
			require.NotNil(t, store.GetNode("fixture/frontier_a.go::AfterA"))
			require.NotNil(t, store.GetNode("fixture/frontier_b.go::AfterB"))
			require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{a}).files)
		})
	}
}

type blockedBatchAdmissionWatcher struct {
	batchSetSchedulerSpy
	entered chan struct{}
	release <-chan struct{}
}

func (w *blockedBatchAdmissionWatcher) EnqueueFileMutations(ctx context.Context, paths []string) (map[string]*indexer.MutationTicket, error) {
	close(w.entered)
	<-w.release
	return w.batchSetSchedulerSpy.EnqueueFileMutations(ctx, paths)
}

func TestAtomicBatchFullACKBoundsBlockedAdmission(t *testing.T) {
	t.Run("apply", func(t *testing.T) { testAtomicBatchBlockedAdmission(t, false) })
	t.Run("recover", func(t *testing.T) { testAtomicBatchBlockedAdmission(t, true) })
}

func testAtomicBatchBlockedAdmission(t *testing.T, recoverPrepared bool) {
	t.Helper()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	w := &blockedBatchAdmissionWatcher{entered: make(chan struct{}), release: release}
	s := newAtomicBatchTestServer(t, w)
	s.editAckMode = config.EditAckFull
	t.Cleanup(s.DrainBackground)
	t.Cleanup(unblock)
	root := t.TempDir()
	a := writeAtomicBatchFixture(t, root, "a.txt", "before\n")
	b := writeAtomicBatchFixture(t, root, "b.txt", "before\n")
	const id = "blocked-admission"
	if recoverPrepared {
		prepareAtomicRecoveryFixture(t, s, id, []string{a, b}, []string{"before\n", "before\n"}, []string{"after\n", "after\n"})
		for _, path := range []string{a, b} {
			require.NoError(t, os.WriteFile(path, []byte("after\n"), 0o644))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	joined := make(chan struct{})
	var receipt batchTransactionReceipt
	var runErr error
	go func() {
		defer close(joined)
		receipt, runErr = s.runBatchTransaction(ctx, []batchEditItem{atomicFileEdit(a, "before\n", "after\n"), atomicFileEdit(b, "before\n", "after\n")}, id)
	}()
	select {
	case <-w.entered:
	case <-ctx.Done():
		t.Fatal("batch did not enter admission")
	}
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("full ACK waited for blocked admission")
	}
	require.NoError(t, runErr)
	require.Equal(t, "committed", receipt.DiskStatus)
	require.Equal(t, "pending", receipt.GraphStatus)
	require.Equal(t, "after\n", readAtomicBatchFixture(t, a))
	require.Equal(t, "after\n", readAtomicBatchFixture(t, b))
	stored, err := (&Server{}).batchTransactionStatus(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "committed", stored.DiskStatus, "a restart can verify the ACK while admission is still blocked")
	require.Equal(t, recoverPrepared, stored.Recovered)
	unblock()
	require.Eventually(t, func() bool {
		receipt, found, err := readBatchManifest(id)
		return err == nil && found && receipt.GraphStatus == "fresh"
	}, 2*time.Second, 5*time.Millisecond)
	s.DrainBackground()
	require.Equal(t, [][]string{{a, b}}, w.sets)
}

type batchFailingExtractor struct{ parser.Extractor }

func (e batchFailingExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if bytes.Contains(src, []byte("func BrokenAfter()")) {
		return nil, errors.New("injected file extraction failure")
	}
	return e.Extractor.Extract(path, src)
}

func TestAtomicBatchWatcherlessPartialFailureAndRepair(t *testing.T) {
	for _, repair := range []string{"edit", "delete", "explicit_reindex"} {
		t.Run(repair, func(t *testing.T) { testAtomicBatchWatcherlessRepair(t, repair) })
	}
}

func testAtomicBatchWatcherlessRepair(t *testing.T, repair string) {
	t.Helper()
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	reg := parser.NewRegistry()
	reg.Register(batchFailingExtractor{languages.NewGoExtractor()})
	s, root := setupTestServerWithRegistry(t, reg)
	s.editAckMode = config.EditAckFull
	t.Cleanup(s.DrainBackground)
	good := filepath.Join(root, "main.go")
	bad := writeAtomicBatchFixture(t, root, "bad.go", "package main\nfunc BeforeBad() {}\n")
	_, err := s.indexer.IncrementalReindexPaths(root, []string{bad})
	require.NoError(t, err)
	first, err := s.runBatchTransaction(t.Context(), []batchEditItem{
		atomicFileEdit(good, "func helper()", "func HealthyAfter()"),
		atomicFileEdit(bad, "func BeforeBad()", "func BrokenAfter()"),
	}, "partial-watcherless")
	require.NoError(t, err)
	require.Equal(t, "committed", first.DiskStatus)
	require.Equal(t, "failed", first.GraphStatus)
	byFile := func(receipt batchTransactionReceipt) map[string]batchEditResult {
		results := make(map[string]batchEditResult, len(receipt.Results))
		for _, member := range receipt.Results {
			results[filepath.Base(member.FilePath)] = member
		}
		return results
	}
	members := byFile(first)
	require.True(t, members["main.go"].Reindexed, "%+v", members)
	require.Empty(t, members["main.go"].ReindexError)
	require.False(t, members["bad.go"].Reindexed)
	require.Contains(t, members["bad.go"].ReindexError, "injected file extraction failure")
	require.NotNil(t, s.graph.GetNode("main.go::HealthyAfter"))
	require.Equal(t, "failed", s.freshnessFor(t.Context(), "relations", nil, []string{bad}).state)

	switch repair {
	case "edit":
		second, err := s.runBatchTransaction(t.Context(), []batchEditItem{
			atomicFileEdit(bad, "func BrokenAfter()", "func RepairedAfter()"),
		}, "repair-watcherless")
		require.NoError(t, err)
		require.Equal(t, "fresh", second.GraphStatus)
		require.NotNil(t, s.graph.GetNode("bad.go::RepairedAfter"))
	case "delete":
		require.NotEmpty(t, s.graph.GetFileNodes("bad.go"), "the failed file has graph rows to evict")
		second, err := s.runBatchTransaction(t.Context(), []batchEditItem{{Op: "delete_file", Path: bad}}, "delete-watcherless")
		require.NoError(t, err)
		require.Equal(t, "committed", second.DiskStatus)
		require.Equal(t, "fresh", second.GraphStatus)
		require.NoFileExists(t, bad)
		require.Empty(t, s.graph.GetFileNodes("bad.go"))
	case "explicit_reindex":
		bumpFile(t, bad, "package main\nfunc RepairedAfter() {}\n")
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"paths": []any{bad}}
		res, err := s.handleReindexRepository(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, 1, decodeReindexResult(t, res).StaleFileCount)
		require.NotNil(t, s.graph.GetNode("bad.go::RepairedAfter"))
	}
	require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{bad}).state)
	historical, err := s.batchTransactionStatus(t.Context(), first.TransactionID)
	require.NoError(t, err)
	require.Equal(t, "failed", historical.GraphStatus)
	require.Equal(t, members["bad.go"].ReindexError, byFile(historical)["bad.go"].ReindexError)
	ticket, ok := s.mutationReceiptState(members["bad.go"].ReindexReceipt)
	require.True(t, ok)
	require.ErrorContains(t, ticket.Err, "injected file extraction failure")
}
