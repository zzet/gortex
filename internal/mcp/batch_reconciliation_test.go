package mcp

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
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

			openGate()
			require.Eventually(t, func() bool {
				// Prove the journal settles without a status call re-admitting work.
				receipt, found, err := readBatchManifest(id)
				return err == nil && found && receipt.DiskStatus == "committed" && receipt.GraphStatus == "fresh"
			}, 2*time.Second, 5*time.Millisecond)
			require.NotNil(t, store.GetNode("fixture/frontier_a.go::AfterA"))
			require.NotNil(t, store.GetNode("fixture/frontier_b.go::AfterB"))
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
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	w := &blockedBatchAdmissionWatcher{entered: make(chan struct{}), release: release}
	s := newAtomicBatchTestServer(t, w)
	t.Cleanup(s.DrainBackground)
	t.Cleanup(unblock)
	root := t.TempDir()
	a := writeAtomicBatchFixture(t, root, "a.txt", "before\n")
	b := writeAtomicBatchFixture(t, root, "b.txt", "before\n")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	joined := make(chan struct{})
	var receipt batchTransactionReceipt
	var runErr error
	go func() {
		defer close(joined)
		receipt, runErr = s.runBatchTransaction(ctx, []batchEditItem{atomicFileEdit(a, "before", "after"), atomicFileEdit(b, "before", "after")}, "blocked-admission")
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
	unblock()
	require.Eventually(t, func() bool {
		receipt, found, err := readBatchManifest("blocked-admission")
		return err == nil && found && receipt.GraphStatus == "fresh"
	}, 2*time.Second, 5*time.Millisecond)
	s.DrainBackground()
	require.Equal(t, [][]string{{a, b}}, w.sets)
}
