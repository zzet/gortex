//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
		name            string
		mode            config.EditAckMode
		refuse          bool
		exclude         bool
		failAfterAttach bool
	}{
		{name: "local", mode: config.EditAckLocal},
		{name: "full", mode: config.EditAckFull},
		{name: "admission_refused", mode: config.EditAckFull, refuse: true},
		{name: "excluded", mode: config.EditAckFull, exclude: true},
		{name: "failed_after_attach", mode: config.EditAckLocal, failAfterAttach: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			root := setupMiniRepo(t, "fixture")
			fileDir := root
			if tc.exclude {
				fileDir = filepath.Join(root, "dist")
				require.NoError(t, os.Mkdir(fileDir, 0o700))
			}
			a := writeAtomicBatchFixture(t, fileDir, "frontier_a.go", "package main\nfunc BeforeA() {}\n")
			b := writeAtomicBatchFixture(t, fileDir, "frontier_b.go", "package main\nfunc BeforeB() {}\n")
			gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: root, Name: "fixture"}}}
			gc.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
			require.NoError(t, gc.Save())
			cm, err := config.NewConfigManager(gc.ConfigPath())
			require.NoError(t, err)
			release := make(chan struct{})
			openGate := sync.OnceFunc(func() { close(release) })
			store := &batchWarmupGateStore{Store: graph.New(), entered: make(chan struct{}), release: release}
			registry := testRegistry()
			if tc.failAfterAttach {
				registry = parser.NewRegistry()
				registry.Register(batchFailingExtractor{languages.NewGoExtractor()})
			}
			mi := indexer.NewMultiIndexer(store, registry, search.NewNull(), cm, zap.NewNop())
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
			after := "AfterA"
			if tc.failAfterAttach {
				after = "BrokenAfter"
			}
			call := facadeFrameCaller(t, s, t.Context())
			result := call(1, "edit", map[string]any{
				"operation": "batch", "options": map[string]any{"transaction_id": id},
				"changes": []any{
					map[string]any{"op": "edit_file", "path": a, "old_string": "BeforeA", "new_string": after},
					map[string]any{"op": "edit_file", "path": b, "old_string": "BeforeB", "new_string": "AfterB"},
				},
			})
			require.False(t, result.IsError, toolResultText(result))
			ack := unmarshalResult(t, result)
			require.Equal(t, id, ack["transaction_id"])
			require.Equal(t, "committed", ack["disk_status"])
			require.Contains(t, readAtomicBatchFixture(t, a), "func "+after+"()")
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
			if tc.exclude {
				require.Equal(t, "failed", ack["graph_status"])
				require.False(t, waited.Load(), "excluded files never wait on the repository lane")
				for _, member := range status.Results {
					require.Contains(t, member.ReindexError, "path_not_tracked")
					require.Empty(t, member.ReindexReceipt)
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

			// As at daemon startup, initial relation readiness precedes
			// watcher attachment. The idle watcher has no tier for this batch.
			mi.CompleteStartupRelations()
			s.SetWatcher(&watchedTierFixture{})
			label := s.freshnessFor(t.Context(), "relations", nil, []string{a})
			require.Equal(t, "pending", label.state)
			require.Equal(t, []string{"fixture/frontier_a.go"}, label.files)
			if tc.failAfterAttach {
				// An unrelated read that started during publication may keep
				// its pending observation, but must never inherit the failure.
				readCtx := s.captureToolFreshness(t.Context())
				snapshot := readCtx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot)
				openGate()
				require.Eventually(t, func() bool {
					receipt, found, err := readBatchManifest(id)
					return err == nil && found && receipt.GraphStatus == "failed" && !slices.ContainsFunc(receipt.Results, func(member batchEditResult) bool {
						return member.ReindexPending
					})
				}, 2*time.Second, 5*time.Millisecond)
				require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{a}).state)
				require.Equal(t, "pending", s.freshnessFor(readCtx, "relations", nil, []string{a}, snapshot.receipts).state)
				return
			}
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

// The watcher has no ticket for the failed member. Hold another relation
// tier pending: without the owning receipt the wait lasts until its deadline,
// even though the batch already has a terminal failure.
func TestAtomicBatchRequireFreshSeesOwnFailureWhileWatched(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	reg := parser.NewRegistry()
	reg.Register(batchFailingExtractor{languages.NewGoExtractor()})
	s, root := setupTestServerWithRegistry(t, reg)
	t.Cleanup(s.DrainBackground)
	s.editAckMode = config.EditAckLocal
	bad := filepath.Join(root, "main.go")
	other := writeAtomicBatchFixture(t, root, "other.go", "package main\nfunc Other() {}\n")
	s.SetWatcher(&watchedTierFixture{
		mutationTestWatcher: mutationTestWatcher{reject: true},
		paths:               map[string]indexer.MutationTierState{other: {Generation: 7}},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := editOperationRequest("batch_edit", "")
	req.Params.Arguments = map[string]any{
		"transaction_id": "watched-owner", "format": "json", "require_fresh": true, "freshness_scope": "relations",
		"wait_deadline": time.Now().Add(8 * time.Second).Format(time.RFC3339Nano),
		"edits": []any{
			map[string]any{"op": "edit_file", "path": bad, "old_string": "func helper()", "new_string": "func BrokenAfter()"},
			map[string]any{"op": "edit_file", "path": other, "old_string": "func Other()", "new_string": "func Published()"},
		},
	}
	started := time.Now()
	reply, err := s.boundToolHandler(s.handleAtomicBatchEdit)(ctx, req)
	require.NoError(t, err)
	require.False(t, reply.IsError, toolResultText(reply))
	require.Equal(t, "failed", resultJSON(t, reply)["graph_status"])
	require.Contains(t, toolResultText(reply), "injected file extraction failure")
	require.Less(t, time.Since(started), 4*time.Second, "the owning failure must end the wait, not the deadline")
	require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{bad}).state)
	require.Equal(t, "pending", s.freshnessFor(t.Context(), "relations", nil, []string{other}).state)
}

func TestBatchReconciliationReceiptIsolation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
		batch     bool
	}{
		{name: "watcher_generation_zero"},
		{name: "committed_reconcile", committed: true},
		{name: "batch_reconcile", batch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, root := setupTestServer(t)
			path := filepath.Join(root, "main.go")
			s.SetWatcher(&watchedTierFixture{})
			receipt := pendingFreshnessReceipt(s, "retained", "", path, 0)
			if tc.committed {
				receipt.reconcileCommitSeq = 10
			}
			if tc.batch {
				receipt.batchPending = &mutationReceipt{path: path}
				s.batchRepairCandidates.Add(1)
			}
			// Only active admissions, not the retained receipt map, feed a watched read.
			require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{path}).state)
			err := errors.New("failed publication")
			completeFreshnessReceipt(receipt, indexer.MutationResult{Err: err})
			require.Empty(t, s.laggingMutationReceipts(t.Context()))
			require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{path}).state)
			candidates := s.batchRepairCandidateReceipts([]string{path})
			if tc.batch {
				require.Len(t, candidates, 1)
				require.Same(t, receipt, candidates[0])
			} else {
				require.Empty(t, candidates)
			}
			s.resolveReindexedPathReceipts(path, map[string]struct{}{receipt.id: {}})
			outcome := receipt.outcome(true)
			if tc.committed || tc.batch {
				require.ErrorIs(t, outcome.Err, err, "repair cannot rewrite exact history")
			} else {
				require.True(t, outcome.Reindexed, "generation zero is not a batch marker")
			}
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

func TestSingleEditRepairsOnlyItsFailedBatchMember(t *testing.T) {
	for _, backend := range []string{"registered", "standalone"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			reg := parser.NewRegistry()
			reg.Register(batchFailingExtractor{languages.NewGoExtractor()})
			var s *Server
			var root, prefix string
			if backend == "registered" {
				root = setupMiniRepo(t, "fixture")
				gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: root, Name: "fixture"}}}
				gc.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
				require.NoError(t, gc.Save())
				cm, err := config.NewConfigManager(gc.ConfigPath())
				require.NoError(t, err)
				store := graph.New()
				mi := indexer.NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				registerMCPFixtureRepos(t, mi, cm)
				mi.CompleteStartupRelations()
				s = NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi})
				prefix = "fixture/"
			} else {
				s, root = setupTestServerWithRegistry(t, reg)
			}
			t.Cleanup(s.DrainBackground)
			s.editAckMode = config.EditAckFull
			a := writeAtomicBatchFixture(t, root, "a.go", "package main\nfunc BeforeA() {}\n")
			b := writeAtomicBatchFixture(t, root, "b.go", "package main\nfunc BeforeB() {}\n")
			batch, err := s.runBatchTransaction(t.Context(), []batchEditItem{
				atomicFileEdit(a, "BeforeA", "BrokenAfter"),
				atomicFileEdit(b, "BeforeB", "BrokenAfter"),
			}, "two-failures")
			require.NoError(t, err)
			require.Equal(t, "failed", batch.GraphStatus)
			for _, path := range []string{a, b} {
				require.Equal(t, "failed", s.freshnessFor(t.Context(), "relations", nil, []string{path}).state)
			}
			req := editOperationRequest("edit_file", "")
			req.Params.Arguments = map[string]any{"path": a, "old_string": "BrokenAfter", "new_string": "RepairedA", "format": "json"}
			reply, err := s.handleEditFile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, "fresh", resultJSON(t, reply)["graph_status"])
			require.NotNil(t, s.graph.GetNode(prefix+"a.go::RepairedA"))
			require.Empty(t, s.freshnessFor(t.Context(), "relations", nil, []string{a}).state)
			require.Equal(t, "failed", s.freshnessFor(t.Context(), "relations", nil, []string{b}).state)
			history, err := s.batchTransactionStatus(t.Context(), batch.TransactionID)
			require.NoError(t, err)
			require.Equal(t, "failed", history.GraphStatus)
			for _, result := range history.Results {
				ticket, ok := s.mutationReceiptState(result.ReindexReceipt)
				require.True(t, ok)
				require.ErrorContains(t, ticket.Err, "injected file extraction failure")
			}
		})
	}
}

func TestBatchRepairUsesAdmissionOrderNotCompletionOrder(t *testing.T) {
	for _, tc := range []struct {
		name         string
		successFirst bool
		wantFailure  bool
	}{
		{name: "older_success_completes_last", successFirst: true, wantFailure: true},
		{name: "older_failure_completes_last"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			path := filepath.Join(t.TempDir(), "file.go")
			done := make(chan indexer.MutationResult, 1)
			var success *mutationReceipt
			admit := func() {
				success = s.trackMutationTicket(&indexer.MutationTicket{Path: path, Generation: 42, Done: done})
			}
			if tc.successFirst {
				admit()
			}
			failed := newMutationReceipt(path, "")
			failed.batchPending = &mutationReceipt{path: path}
			s.batchRepairCandidates.Add(1)
			s.mutationReceipts.Store(failed.id, failed)
			failure := indexer.MutationResult{Err: errors.New("batch failed")}
			if tc.successFirst {
				completeFreshnessReceipt(failed, failure)
			} else {
				admit()
			}
			done <- indexer.MutationResult{Reindexed: true, AppliedGeneration: 42}
			close(done)
			select {
			case <-success.done:
			case <-time.After(time.Second):
				t.Fatal("watcher publication did not settle")
			}
			if !tc.successFirst {
				require.Contains(t, s.laggingMutationReceipts(t.Context()), failed, "an in-flight receipt stays pending")
				completeFreshnessReceipt(failed, failure)
			}
			_, err := s.mutationFreshnessSummaryForRepos(t.Context())
			if tc.wantFailure {
				require.ErrorIs(t, err, failure.Err)
			} else {
				require.NoError(t, err)
			}
			require.ErrorIs(t, failed.outcome(true).Err, failure.Err)
		})
	}
}

func TestAtomicBatchWatcherlessPartialFailureAndRepair(t *testing.T) {
	for _, repair := range []string{"edit", "delete", "explicit_reindex", "watcher_attaches"} {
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
	case "watcher_attaches":
		// The failed batch can still read its terminal result, but other
		// reads use watcher tiers and no longer carry the old failure.
		s.SetWatcher(&watchedTierFixture{})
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
