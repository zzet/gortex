//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

// Characterization tests for change.detect and the freshness receipts it reads
// (#1066 Part A). Each test pins what main does today, including behaviour the
// follow-up work changes; those tests say so, and the change that lands the fix
// flips their assertion. None of them uses t.Parallel(): the cancellation tests
// read process-global counters, and two of them change directory.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// failedFreshnessReceipt registers a terminally failed receipt, the state a
// graph ingest that returned an error leaves behind.
func failedFreshnessReceipt(s *Server, id, repo, path string, generation uint64) *mutationReceipt {
	receipt := pendingFreshnessReceipt(s, id, repo, path, generation)
	completeFreshnessReceipt(receipt, indexer.MutationResult{
		RequestedGeneration: generation,
		Err:                 errors.New("context deadline exceeded"),
	})
	return receipt
}

// A single-path reindex resolves a failed receipt only when the request spells
// the path byte for byte as the receipt does. On a case-insensitive volume
// (default APFS, NTFS) "foo.go" names the same file as "Foo.go", and on macOS
// "/var/..." names the same file as "/private/var/...", yet neither resolves
// the receipt today: the skip is silent and detect keeps its failed label.
func TestReindexCaseSpellingSkipsReceipt(t *testing.T) {
	t.Run("case", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "Foo.go")
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
		s := &Server{}
		failed := failedFreshnessReceipt(s, "receipt-case", "repo-a", path, 4)

		// The receipt's own spelling is captured, which proves the fixture.
		require.Len(t, s.failedReceiptsBefore([]string{"Foo.go"}, root), 1)

		eligible := s.failedReceiptsBefore([]string{"foo.go"}, root)
		require.Empty(t, eligible, "a case variant captured the receipt")
		s.resolveReindexedPathReceipts(filepath.Join(root, "foo.go"), eligible)
		require.Error(t, failed.outcome(false).Err, "a case variant resolved the receipt")

		_, statErr := os.Stat(filepath.Join(root, "foo.go"))
		t.Logf("case-insensitive volume=%t (the variant names the receipt's file); resolved=false", statErr == nil)
	})

	t.Run("symlinked temp dir", func(t *testing.T) {
		tmp := t.TempDir()
		resolved, err := filepath.EvalSymlinks(tmp)
		require.NoError(t, err)
		if resolved == tmp {
			t.Skip("the temp dir has no second spelling on this host")
		}
		path := filepath.Join(resolved, "a.go")
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
		s := &Server{}
		failed := failedFreshnessReceipt(s, "receipt-symlink", "repo-a", path, 5)

		eligible := s.failedReceiptsBefore([]string{"a.go"}, tmp)
		require.Empty(t, eligible, "the unresolved spelling captured the receipt")
		s.resolveReindexedPathReceipts(filepath.Join(tmp, "a.go"), eligible)
		require.Error(t, failed.outcome(false).Err, "the unresolved spelling resolved the receipt")
		t.Logf("receipt %s, reindex %s: resolved=false", path, filepath.Join(tmp, "a.go"))
	})
}

// A failed receipt whose repository is unknown blocks the checkout-lane
// summary of every repository (the pending case is pinned by
// TestMutationFreshnessSummaryKeepsCheckoutRepoScope), which turns a checkout
// detect into the file-only answer. On the canonical lane the same receipt is
// only labelled when its path is in the answer's relation scope, so a failed
// edit to an unrelated file neither blocks nor labels detect.
func TestUnknownRepoReceiptBlocksOtherRepo(t *testing.T) {
	s, root := newRelationFixture(t)
	writeUnindexed(t, root, "caller.go", "package p\n\nfunc Caller() {\n\tTarget()\n\tTarget()\n}\n")
	failedFreshnessReceipt(s, "receipt-unknown", "", filepath.Join(root, "other.go"), 3)

	pending, err := s.mutationFreshnessSummaryForRepos(context.Background(), "repo-b")
	require.False(t, pending)
	require.Error(t, err, "an unknown-repo failure must reach every repository's checkout summary today")
	require.Contains(t, err.Error(), "receipt-unknown")

	detect := lifecycleResultPayload(t, callChangeTool(t, s.handleDetectChanges, "detect_changes",
		map[string]any{"format": "json"}))
	require.NotContains(t, detect, "graph_freshness", "an out-of-scope failure labelled canonical detect: %v", detect)
	require.Equal(t, []any{"caller.go"}, detect["changed_files"])
	require.NotEmpty(t, detect["changed_symbols"])
}

func TestDetectUnknownRepoReceiptReturnsCheckoutFileOnly(t *testing.T) {
	stack := newViewStack(t)
	require.NotEmpty(t, stack.otherRoot)
	edit := filepath.Join(stack.worktreeRoot, "edit.go")
	require.NoError(t, os.WriteFile(edit, []byte(primitiveWorktreeSource), 0o644))
	checkoutMutationGit(t, stack.worktreeRoot, "init", "--initial-branch=main")
	checkoutMutationGit(t, stack.worktreeRoot, "add", "-A")
	checkoutMutationGit(t, stack.worktreeRoot, "commit", "-m", "before")
	require.NoError(t, os.WriteFile(edit, []byte("package repo\n\nfunc New() { println(\"changed\") }\n"), 0o644))

	checkout, found, err := stack.store.Catalog().GetCheckout(t.Context(), viewTestWorktree)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, stack.worktreeRoot, checkout.RootPath)
	require.NotEmpty(t, checkout.Incarnation)
	otherPath := filepath.Join(stack.otherRoot, "other.go")
	failCheckoutReceipt := func(id, repo string, generation uint64) {
		receipt := &mutationReceipt{
			id:                  id,
			repo:                repo,
			path:                otherPath,
			generation:          generation,
			done:                make(chan struct{}),
			checkoutScoped:      true,
			checkoutID:          checkout.CheckoutID,
			checkoutIncarnation: checkout.Incarnation,
		}
		stack.srv.mutationReceipts.Store(id, receipt)
		completeFreshnessReceipt(receipt, indexer.MutationResult{
			RequestedGeneration: generation,
			Err:                 errors.New("context deadline exceeded"),
		})
	}
	failCheckoutReceipt("receipt-known-other", "other", 1)
	detect := func() map[string]any {
		t.Helper()
		return lifecycleResultPayload(t, stack.callRegisteredWithView(t, "detect_changes",
			map[string]any{"scope": "unstaged", "format": "json"}))
	}
	ready := detect()
	require.Equal(t, "repo", ready["repo"])
	require.Equal(t, stack.worktreeRoot, ready["repo_root"])
	require.NotEmpty(t, ready["changed_symbols"], "a known failure in the other repo must leave the exact checkout usable")

	failCheckoutReceipt("receipt-unknown-other", "", 2)
	blocked := detect()
	require.Equal(t, "repo", blocked["repo"])
	require.Equal(t, stack.worktreeRoot, blocked["repo_root"])
	require.Equal(t, ready["changed_files"], blocked["changed_files"])
	require.Equal(t, ready["file_changes"], blocked["file_changes"])
	require.NotEmpty(t, blocked["changed_files"])
	require.Empty(t, blocked["changed_symbols"])
	require.Equal(t, false, blocked["complete"])
	require.Equal(t, "failed", blocked["graph_status"])
	require.Equal(t, "UNKNOWN", blocked["risk"])
	require.Contains(t, blocked["detail"], "receipt-unknown-other")
	require.NotContains(t, blocked["detail"], "require_fresh")
}

// The zero-symbol arm answers risk NONE even while the only changed file has a
// terminally failed receipt: the label says the graph never read the file, the
// risk says nothing changed. #1068 makes this risk UNKNOWN; that change flips
// this assertion.
func TestDetectZeroSymbolArmRiskNoneWhileFailedLabelled(t *testing.T) {
	s, root := newRelationFixture(t)
	writeUnindexed(t, root, "notes.txt", "notes\n")
	checkoutMutationGit(t, root, "add", "notes.txt")
	checkoutMutationGit(t, root, "commit", "-q", "-m", "notes")
	failedFreshnessReceipt(s, "receipt-notes", "", writeUnindexed(t, root, "notes.txt", "notes, edited\n"), 6)

	detect := lifecycleResultPayload(t, callChangeTool(t, s.handleDetectChanges, "detect_changes",
		map[string]any{"format": "json"}))
	require.Equal(t, []any{"notes.txt"}, detect["changed_files"])
	require.Empty(t, detect["changed_symbols"])
	require.Equal(t, "failed", detect["graph_freshness"])
	require.Equal(t, false, detect["complete"])
	require.Equal(t, []any{"notes.txt"}, detect["pending_files"])
	require.Equal(t, "NONE", detect["risk"], "today's zero-symbol arm; #1068 changes this to UNKNOWN")
}

// cancelOnFileLookupStore cancels the request the first time detect looks up a
// changed file's nodes, which is the middle of lowering.
type cancelOnFileLookupStore struct {
	*store_sqlite.Store
	cancel  context.CancelFunc
	lookups atomic.Int32
}

func (s *cancelOnFileLookupStore) GetFileNodes(path string) []*graph.Node {
	s.lookups.Add(1)
	s.cancel()
	return s.Store.GetFileNodes(path)
}

func (s *cancelOnFileLookupStore) GetFileNodesContext(ctx context.Context, path string) []*graph.Node {
	s.lookups.Add(1)
	s.cancel()
	// A shared run is cancelled when its last caller leaves, which happens just
	// after that caller's own cancellation.
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	return s.Store.GetFileNodesContext(ctx, path)
}

// detectCancellationServer is the store-backed detect fixture of
// TestDiffConsumersMatchFullViewsWithoutHydration: three changed functions in
// a compare range, analysis persisted, and the full views released so detect
// reads memberships from the store.
func detectCancellationServer(t *testing.T) (*Server, *store_sqlite.Store) {
	t.Helper()
	dir, a, b, c := siblingDiffGitRepo(t)
	t.Chdir(dir)
	store, err := store_sqlite.Open(t.TempDir() + "/detect.sqlite")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch([]*graph.Node{
		{ID: "Alpha", Name: "Alpha", Kind: graph.KindFunction, FilePath: a, StartLine: 3, EndLine: 7, Language: "go"},
		{ID: "Beta", Name: "Beta", Kind: graph.KindFunction, FilePath: b, StartLine: 3, EndLine: 7, Language: "go"},
		{ID: "Gamma", Name: "Gamma", Kind: graph.KindFunction, FilePath: c, StartLine: 3, EndLine: 7, Language: "go"},
		{ID: "Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "caller.go", StartLine: 1, EndLine: 3, Language: "go"},
	}, []*graph.Edge{{From: "Caller", To: "Alpha", Kind: graph.EdgeCalls, FilePath: "caller.go", Line: 2}})
	server, metrics := populateAnalysisForTest(store)
	require.NoError(t, metrics.cacheSaveErr)
	require.True(t, server.releaseTransientAnalysisIfIdle())
	server.session = newSessionState()
	return server, store
}

// awaitGoroutines waits for the goroutine count to settle at or below limit and
// returns the last count it saw.
func awaitGoroutines(limit int, within time.Duration) int {
	deadline := time.Now().Add(within)
	n := runtime.NumGoroutine()
	for n > limit && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		n = runtime.NumGoroutine()
	}
	return n
}

func detectCompareRequest() mcpgo.CallToolRequest {
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{"scope": "compare", "base_ref": "base-ref", "format": "json"}
	return req
}

// Cancelling detect in the middle of lowering ends the handler promptly with
// the context error, leaves no goroutine behind and abandons nothing. Lowering
// checks ctx around every file lookup (analysis.MapDiffSpansContext), and the
// store's GetFileNodesContext takes ctx.
func TestDetectCancelMidLoweringExitsPromptly(t *testing.T) {
	server, store := detectCancellationServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lowering := &cancelOnFileLookupStore{Store: store, cancel: cancel}
	server.graph = lowering
	server.engine = query.NewEngine(lowering)

	goroutines, abandoned := runtime.NumGoroutine(), AbandonedToolCalls()
	started := time.Now()
	result, err := server.handleDetectChanges(ctx, detectCompareRequest())
	elapsed := time.Since(started)
	require.NoError(t, err)
	require.True(t, result.IsError, "a cancelled lowering answered: %s", toolText(result))
	require.Contains(t, toolText(result), context.Canceled.Error())
	require.Equal(t, int32(1), lowering.lookups.Load(), "lowering kept looking up files after the cancel")
	require.Less(t, elapsed, time.Second)
	require.Equal(t, abandoned, AbandonedToolCalls())
	after := awaitGoroutines(goroutines+3, 2*time.Second)
	require.LessOrEqual(t, after, goroutines+3, "detect left goroutines behind")
	t.Logf("handler exit %v after the mid-lowering cancel; goroutines %d -> %d; abandoned delta %d",
		elapsed, goroutines, after, AbandonedToolCalls()-abandoned)
}

// A cancel that arrives after the membership batch has returned still turns
// detect into a tool error: analysisMembershipsForNodes checks ctx after its
// last batch and analyzeDiffImpact ends with `return result, ctx.Err()`, so a
// finished impact walk and finished memberships are dropped. #1069 returns the
// finished result instead; that change flips this test. The handler still
// exits promptly and abandons nothing.
func TestDetectCancelAfterMembershipsDropsFinishedResult(t *testing.T) {
	server, store := detectCancellationServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	memberships := &diffMembershipStore{Store: store, t: t, cancel: cancel}
	server.graph = memberships
	server.engine = query.NewEngine(memberships)

	goroutines, abandoned := runtime.NumGoroutine(), AbandonedToolCalls()
	started := time.Now()
	result, err := server.handleDetectChanges(ctx, detectCompareRequest())
	elapsed := time.Since(started)
	require.NoError(t, err)
	require.Equal(t, 1, memberships.calls, "the membership batch did not run to completion")
	require.True(t, result.IsError, "today's behaviour: the finished result is dropped; got %s", toolText(result))
	require.Contains(t, toolText(result), context.Canceled.Error())
	require.Less(t, elapsed, time.Second)
	require.Equal(t, abandoned, AbandonedToolCalls())
	after := awaitGoroutines(goroutines+3, 2*time.Second)
	require.LessOrEqual(t, after, goroutines+3, "detect left goroutines behind")
	t.Logf("handler exit %v after the post-membership cancel; goroutines %d -> %d; abandoned delta %d",
		elapsed, goroutines, after, AbandonedToolCalls()-abandoned)
}

// cancelAtMembershipEntryStore cancels at entry to the active membership read,
// before any batch can return. This exercises the handler's read-error path.
type cancelAtMembershipEntryStore struct {
	*diffMembershipStore
	atEntry func(context.Context)
}

func (s *cancelAtMembershipEntryStore) AnalysisMembershipsContext(ctx context.Context, generationID int64, ids []string) ([]graph.AnalysisMembership, error) {
	s.atEntry(ctx)
	return s.diffMembershipStore.AnalysisMembershipsContext(ctx, generationID, ids)
}

// Keep this serial because the fixture changes directory and the abandonment
// counter is process global. The clock starts at cancellation in the phase.
func TestDetectActivePhaseCancellationLatency(t *testing.T) {
	for _, phase := range []string{"lowering", "membership"} {
		t.Run(phase, func(t *testing.T) {
			server, store := detectCancellationServer(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var canceledAt time.Time
			cancelPhase := func() {
				require.NoError(t, ctx.Err(), "the request must still be live when the phase is entered")
				canceledAt = time.Now()
				cancel()
			}
			var lowering *cancelOnFileLookupStore
			var memberships *diffMembershipStore
			membershipErr := make(chan error, 2)
			switch phase {
			case "lowering":
				lowering = &cancelOnFileLookupStore{Store: store, cancel: cancelPhase}
				server.graph = lowering
			case "membership":
				memberships = &diffMembershipStore{Store: store, t: t}
				server.graph = &cancelAtMembershipEntryStore{
					diffMembershipStore: memberships,
					atEntry: func(phaseCtx context.Context) {
						require.NoError(t, phaseCtx.Err(), "membership read must start live")
						cancelPhase()
						// The shared run is cancelled when its last caller leaves,
						// which happens just after this caller's own cancellation.
						select {
						case <-phaseCtx.Done():
						case <-time.After(time.Second):
						}
						membershipErr <- phaseCtx.Err()
					},
				}
			}
			server.engine = query.NewEngine(server.graph)

			goroutines, abandoned := runtime.NumGoroutine(), AbandonedToolCalls()
			result, err := server.handleDetectChanges(ctx, detectCompareRequest())
			exitedAt := time.Now()

			require.False(t, canceledAt.IsZero(), "the phase never triggered cancellation")
			elapsed := exitedAt.Sub(canceledAt)
			require.NoError(t, err)
			require.True(t, result.IsError, "canceled %s answered: %s", phase, toolText(result))
			require.Contains(t, toolText(result), context.Canceled.Error())
			if lowering != nil {
				require.Equal(t, int32(1), lowering.lookups.Load())
			} else {
				select {
				case phaseErr := <-membershipErr:
					require.ErrorIs(t, phaseErr, context.Canceled, "the caller's cancellation must reach the membership read")
				case <-time.After(2 * time.Second):
					t.Fatal("the membership read did not observe the cancellation")
				}
			}
			require.Less(t, elapsed, time.Second)
			require.Equal(t, abandoned, AbandonedToolCalls())
			after := awaitGoroutines(goroutines+3, 2*time.Second)
			require.LessOrEqual(t, after, goroutines+3, "detect left goroutines behind")
			if memberships != nil {
				require.Eventually(t, func() bool { return server.detectFlights.size() == 0 }, 2*time.Second, 5*time.Millisecond, "the cancelled run did not finish")
				require.Equal(t, 1, memberships.calls, "cancellation must prevent another membership batch")
			}
			t.Logf("%s cancellation-to-handler-exit %v; goroutines %d -> %d; abandoned delta %d",
				phase, elapsed, goroutines, after, AbandonedToolCalls()-abandoned)
		})
	}
}
