package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Hold only the real catch-up boundary: the first structural graph is already
// written, then a second physical tool save arrives before its resolver runs.
// Both callbacks still run the real parser/resolver/publication consumer.
func TestOverlappingToolReceiptsResolveEarlierNewSameFileCalls(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	base := "package main\nfunc Target() {}\n"
	first := base + "func Earlier() { Target() }\n"
	last := first + "func Later() { Target() }\n"
	require.NoError(t, os.WriteFile(path, []byte(base), 0600))
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "coalesced.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	core, logs := observer.New(zap.DebugLevel)
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(store, registry, config.Default().Index, zap.New(core))
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.NoError(t, idx.IndexFile(path))
	watcher, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.New(core))
	require.NoError(t, err)
	// Keep the native frontend alive but idle so this control identifies the
	// two explicit tool callbacks; the shared-file fixture exercises echoes.
	require.NoError(t, watcher.Start([]string{t.TempDir()}))
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var held atomic.Bool
	idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind == "resolve" && held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	t.Cleanup(func() {
		unblock()
		require.NoError(t, watcher.Stop())
		if t.Failed() {
			for _, entry := range logs.All() {
				t.Logf("native pipeline %s: %v", entry.Message, entry.ContextMap())
			}
		}
	})
	require.NoError(t, os.WriteFile(path, []byte(first), 0600))
	one, err := watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first real structural patch did not reach the held resolver boundary")
	}
	require.NotNil(t, store.GetNode("main.go::Earlier"))
	prior := store.GetOutEdges("main.go::Earlier")
	require.Len(t, prior, 1)
	require.Contains(t, []string{graph.UnresolvedMarker + "Target", "main.go::Target"}, prior[0].To)
	t.Logf("real pre-catch-up Earlier target: %s", prior[0].To)
	require.NoError(t, os.WriteFile(path, []byte(last), 0600))
	two, err := watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	require.Greater(t, two.Generation, one.Generation)
	unblock()
	for _, ticket := range []*MutationTicket{one, two} {
		result := awaitMutationRetryResult(t, ticket)
		require.NoError(t, result.Err)
		require.GreaterOrEqual(t, result.AppliedGeneration, ticket.Generation)
		require.False(t, ticket.TierState().RelationsAt.IsZero())
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, last, string(raw))
	for _, name := range []string{"Earlier", "Later"} {
		edges := store.GetOutEdges("main.go::" + name)
		require.Len(t, edges, 1)
		require.Equal(t, "main.go::Target", edges[0].To, "a completed own receipt must retain its real caller binding")
	}
}

func TestQueuedToolEditsCoalesceWithTheirOwnReceipts(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		root, idx, watcher := inertMutationSetWatcher(t, "leader.go", "package main\nfunc Target() {}\n")
		assertQueuedToolEditsCoalesce(t, root, idx, watcher, watcher.EnqueueToolMutation)
	})
	t.Run("daemon-owned", func(t *testing.T) {
		root, idx, multi := queuedToolEditsDaemonFixture(t)
		assertQueuedToolEditsCoalesce(t, root, idx, multi.watchers["repo"], multi.EnqueueToolMutation)
	})
}

func queuedToolEditsDaemonFixture(t *testing.T) (string, *Indexer, *MultiWatcher) {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "leader.go"), "package main\nfunc Target() {}\n")
	store := openTestSqlite(t)
	idx := newTestIndexer(store)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("repo")
	_, err := idx.Index(root)
	require.NoError(t, err)
	mi := &MultiIndexer{graph: store, repos: map[string]*RepoMetadata{"repo": {RepoPrefix: "repo", RootPath: root, FileMtimes: idx.FileMtimes()}}, indexers: map[string]*Indexer{"repo": idx}, logger: zap.NewNop()}
	idx.repositoryMutationOwner = mi
	multi, err := NewMultiWatcher(mi, map[string]config.WatchConfig{"repo": {}}, zap.NewNop())
	require.NoError(t, err)
	watcher := multi.watchers["repo"]
	require.NotNil(t, watcher)
	watcher.degradedNoFsnotify = true
	multi.started["repo"] = true
	return root, idx, multi
}

func TestQueuedToolEditsAttributeSharedSQLiteWrites(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		root, idx, watcher := writerWriteFixture(t, openTestSqlite(t), map[string]string{
			"leader.go": "package main\nfunc Target() {}\n",
		})
		leader, first, second := assertQueuedToolEditsCoalesce(t, root, idx, watcher, watcher.EnqueueToolMutation)
		assertSharedToolWriterAttribution(t, leader, first, second)
	})
	t.Run("daemon-owned", func(t *testing.T) {
		root, idx, multi := queuedToolEditsDaemonFixture(t)
		leader, first, second := assertQueuedToolEditsCoalesce(t, root, idx, multi.watchers["repo"], multi.EnqueueToolMutation)
		assertSharedToolWriterAttribution(t, leader, first, second)
	})
}

func assertSharedToolWriterAttribution(t *testing.T, leader, first, second *MutationTicket) {
	t.Helper()
	var leaderSnapshot PublicationPhaseSnapshot
	require.Eventually(t, func() bool {
		leaderSnapshot = leader.PublicationRecord.Snapshot()
		return leaderSnapshot.attemptWindow != nil
	}, 5*time.Second, time.Millisecond, "the leader freezes its physical window after its receipt can finish")
	require.Nil(t, leaderSnapshot.SharedSetExecution())
	leaderAccounting := leaderSnapshot.attemptWindow.projectAccounting()
	require.Equal(t, leader.Generation, leaderAccounting.AttemptTicket)
	leaderWriter := leaderAccounting.WriterWrite
	if leaderWriter.State == "unavailable" && leaderWriter.Reason != nil && *leaderWriter.Reason == "vfs_write_hooks_unavailable" {
		t.Skip("SQLite VFS write hooks are not installed in this process")
	}

	firstSnapshot := first.PublicationRecord.Snapshot()
	secondSnapshot := second.PublicationRecord.Snapshot()
	firstShared, secondShared := firstSnapshot.SharedSetExecution(), secondSnapshot.SharedSetExecution()
	require.NotNil(t, firstShared)
	require.NotNil(t, secondShared)
	require.True(t, firstShared.NonadditiveAcrossMembers)
	require.True(t, secondShared.NonadditiveAcrossMembers)
	require.Equal(t, firstShared.Accounting.WriterWrite, secondShared.Accounting.WriterWrite)
	firstWriter := firstSnapshot.sharedSetExecution.window.accounting.writer.total
	secondWriter := secondSnapshot.sharedSetExecution.window.accounting.writer.total
	require.Equal(t, firstWriter, secondWriter, "both members project the same frozen writer evidence")
	for _, writer := range []struct {
		name     string
		evidence EditWriterWrite
	}{
		{"leader", leaderWriter},
		{"shared executor", firstShared.Accounting.WriterWrite},
	} {
		require.Equal(t, "measured", writer.evidence.State, "%s writer evidence: %+v", writer.name, writer.evidence)
		require.Nil(t, writer.evidence.Reason, writer.name)
		require.NotNil(t, writer.evidence.Holds, writer.name)
		require.Positive(t, *writer.evidence.Holds, writer.name)
		require.NotNil(t, writer.evidence.XWriteBytes, writer.name)
		require.Positive(t, *writer.evidence.XWriteBytes, writer.name)
	}
	lastLeaderHold := leaderSnapshot.attemptWindow.accounting.writer.total.LastHoldEnd
	require.False(t, firstWriter.FirstHoldStart.Before(lastLeaderHold), "the shared writer's holds belong to the subsequent batch")
}

func assertQueuedToolEditsCoalesce(t *testing.T, root string, idx *Indexer, watcher *Watcher, enqueue func(context.Context, string) (*MutationTicket, error)) (*MutationTicket, *MutationTicket, *MutationTicket) {
	t.Helper()
	recorder := NewPublicationPhaseRecorder(8, 1)
	defer runtime.KeepAlive(recorder)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		unblock()
		require.NoError(t, watcher.Stop())
	})

	var mu sync.Mutex
	var frontiers [][]string
	var changed []string
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind != "resolve" {
			return
		}
		mu.Lock()
		first := len(frontiers) == 0
		frontiers = append(frontiers, append([]string(nil), files...))
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
	}
	watcher.OnSymbolChange(func(path string, _, _ []*graph.Node) {
		mu.Lock()
		defer mu.Unlock()
		changed = append(changed, filepath.Base(path))
	})
	edit := func(name, content string) *MutationTicket {
		t.Helper()
		path := filepath.Join(root, name)
		writeTestFile(t, path, "package main\n"+content)
		record := recorder.Begin("", content, PublicationSourceMCPEdit, time.Now())
		ticket, err := enqueue(WithPublicationRecord(t.Context(), record), path)
		require.NoError(t, err)
		require.NotNil(t, ticket)
		return ticket
	}
	leader := edit("leader.go", "func Target() {}\nfunc Leader() { Target() }\n")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first tool edit did not enter the real resolver tail")
	}
	a1 := edit("a.go", "func Earlier() { Target() }\n")
	b := edit("b.go", "func Other() { Target() }\n")
	a2 := edit("a.go", "func Earlier() { Target() }\nfunc Later() { Target() }\n")
	require.Eventually(t, func() bool {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		aReady, bReady := watcher.readyToolPoints.byPath[a2.Path], watcher.readyToolPoints.byPath[b.Path]
		return aReady != nil && bReady != nil && aReady.generation == a2.Generation && bReady.generation == b.Generation
	}, time.Second, time.Millisecond, "ready followers should park while the lead point still owns the resolver")
	require.Len(t, watcher.mutationSlots(), 1, "parked followers do not hold cohort slots")
	unblock()

	for _, entry := range []struct{ ticket, applied *MutationTicket }{{leader, leader}, {a1, a2}, {b, b}, {a2, a2}} {
		result := awaitMutationSetTicket(t, entry.ticket)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, entry.ticket.Generation, result.RequestedGeneration)
		require.Equal(t, entry.applied.Generation, result.AppliedGeneration)
		require.False(t, entry.ticket.TierState().RelationsAt.IsZero())
	}
	for _, ticket := range []*MutationTicket{b, a2} {
		shared := ticket.PublicationRecord.Snapshot().SharedSetExecution()
		require.NotNil(t, shared)
		require.Equal(t, ticket.Generation, shared.MemberGeneration)
		require.Equal(t, 2, shared.ExecutorFiles)
		require.Zero(t, shared.Accounting.AttemptTicket, "one shared execution is not a point attempt")
	}
	require.Nil(t, a1.PublicationRecord.Snapshot().SharedSetExecution(), "a superseded caller keeps its own timing identity")
	for _, symbol := range []string{"a.go::Earlier", "a.go::Later", "b.go::Other"} {
		var calls []string
		for _, edge := range idx.graph.GetOutEdges(idx.prefixPath(symbol)) {
			if edge.Kind == graph.EdgeCalls {
				calls = append(calls, edge.To)
			}
		}
		require.Equal(t, []string{idx.prefixPath("leader.go::Target")}, calls, "relations published for %s", symbol)
	}

	mu.Lock()
	defer mu.Unlock()
	require.ElementsMatch(t, []string{"leader.go", "a.go", "b.go"}, changed)
	require.Len(t, watcher.History(), 3)
	require.Len(t, frontiers, 2, "queued tool paths should share one resolver pass")
	require.ElementsMatch(t, []string{idx.prefixPath("a.go"), idx.prefixPath("b.go")}, frontiers[1])
	return leader, b, a2
}

func TestReadyToolPointBatchesAreBoundedAndDrainInGenerationOrder(t *testing.T) {
	const paths = 4096
	w := &Watcher{pendingGeneration: make(map[string]uint64)}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notePointPatchWork(time.Millisecond, 1)
	for i := paths; i > 0; i-- { // timers become ready out of admission order
		path := strconv.Itoa(i)
		w.setPendingGenerationLocked(path, uint64(i))
		w.readyToolPoints.add(pointTimerWork{path: path, generation: uint64(i)})
	}
	w.setPendingGenerationLocked("1", paths+1)
	w.clearPendingGenerationLocked("2")
	require.Nil(t, w.readyToolPoints.byPath["1"], "new admission invalidates the previously ready callback")
	require.Nil(t, w.readyToolPoints.byPath["2"], "completion removes the ready callback from the ordered queue")
	w.readyToolPoints.add(pointTimerWork{path: "1", generation: paths + 1})
	next := uint64(3)
	for remaining := paths - 1; remaining > 0; {
		ready := w.takeReadyToolPointsLocked()
		require.Len(t, ready, min(toolPointBatchLimit, remaining))
		require.LessOrEqual(t, cap(ready), toolPointBatchLimit, "the drain allocates only its bounded set")
		for _, work := range ready {
			require.Equal(t, next, work.generation)
			next++
		}
		remaining -= len(ready)
		require.Equal(t, remaining, w.readyToolPoints.Len())
	}
	require.Equal(t, uint64(paths+2), next)
	require.Empty(t, w.takeReadyToolPointsLocked())
	require.False(t, w.drainingToolPoints)
}

func TestReadyToolPointBatchUsesInitialWorkBudget(t *testing.T) {
	w := &Watcher{}
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := 1; i <= 6; i++ {
		w.readyToolPoints.add(pointTimerWork{path: strconv.Itoa(i), generation: uint64(i)})
	}
	// The tracked baseline took about 600 ms per patch. It allows three
	// paths under a two-second work estimate until this watcher has samples.
	require.Len(t, w.takeReadyToolPointsLocked(), 3)
	require.Equal(t, 3, w.readyToolPoints.Len())
}

func TestReadyToolPointBatchAdaptsToPatchWork(t *testing.T) {
	w := &Watcher{}
	w.notePointPatchWork(1600*time.Millisecond, 4)
	require.Equal(t, 400*time.Millisecond, w.pointPatchWork())
	require.Equal(t, 5, w.pointBatchLimit())
	w.notePointPatchWork(3200*time.Millisecond, 4)
	require.Equal(t, 500*time.Millisecond, w.pointPatchWork())
	require.Equal(t, 4, w.pointBatchLimit())
	w.notePointPatchWork(10*time.Second, 0)
	require.Equal(t, 4, w.pointBatchLimit(), "an empty executor should leave the estimate alone")

	expensive := &Watcher{}
	expensive.notePointPatchWork(3*time.Second, 1)
	require.Equal(t, 1, expensive.pointBatchLimit())
}

func TestBusyWatcherOwnerParksToolPointsWithinItsRepository(t *testing.T) {
	for _, owner := range []string{"ordinary_point", "explicit_batch"} {
		t.Run(owner, func(t *testing.T) {
			rootA, idxA, watcherA := inertMutationSetWatcher(t, "owner.go", "package main\nfunc Target() {}\n")
			rootB, idxB, watcherB := inertMutationSetWatcher(t, "other.go", "package main\nfunc Before() {}\n")
			multi := &MultiWatcher{
				multi:    &MultiIndexer{repos: map[string]*RepoMetadata{"a": {RootPath: rootA}, "b": {RootPath: rootB}}},
				watchers: map[string]*Watcher{"a": watcherA, "b": watcherB},
				started:  map[string]bool{"a": true, "b": true},
			}
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(func() {
				unblock()
				require.NoError(t, watcherA.Stop())
				require.NoError(t, watcherB.Stop())
			})
			var frontiers [][]string
			idxA.incrementalCatchupHook = func(kind string, files []string) {
				if kind == "resolve" {
					frontiers = append(frontiers, append([]string(nil), files...))
					if len(frontiers) == 1 {
						close(entered)
						<-release
					}
				}
			}
			otherLaneEntered := make(chan string, 1)
			// Use the other watcher's real repository lane without taking the
			// process-wide topology gate used by standalone Indexers.
			watcherB.pointMutationPatch = func(path string, _ ChangeKind, _ uint64) error {
				return idxB.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() error {
					otherLaneEntered <- path
					return nil
				})
			}

			leadPath := filepath.Join(rootA, "owner.go")
			writeTestFile(t, leadPath, "package main\nfunc Target() {}\nfunc Lead() { Target() }\n")
			var owners []*MutationTicket
			ownerSlots := 1
			if owner == "ordinary_point" {
				watcherA.config.DebounceMs = 1
				ticket, err := multi.EnqueueFileMutation(t.Context(), leadPath)
				require.NoError(t, err)
				require.NotNil(t, ticket)
				owners = append(owners, ticket)
			} else {
				ownerSlots = 0
				other := filepath.Join(rootA, "owner_side.go")
				writeTestFile(t, other, "package main\nfunc Side() { Target() }\n")
				tickets, err := multi.EnqueueFileMutations(t.Context(), []string{leadPath, other})
				require.NoError(t, err)
				require.Len(t, tickets, 2)
				for _, ticket := range tickets {
					owners = append(owners, ticket)
				}
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("owner did not reach its lane-held resolver")
			}

			var followers []*MutationTicket
			for _, file := range []string{"queued1.go", "queued2.go"} {
				path := filepath.Join(rootA, file)
				writeTestFile(t, path, "package main\nfunc Queued() { Target() }\n")
				ticket, err := multi.EnqueueToolMutation(t.Context(), path)
				require.NoError(t, err)
				require.NotNil(t, ticket)
				followers = append(followers, ticket)
			}
			otherPath := filepath.Join(rootB, "other.go")
			writeTestFile(t, otherPath, "package main\nfunc OtherRepository() {}\n")
			other, err := multi.EnqueueToolMutation(t.Context(), otherPath)
			require.NoError(t, err)
			require.NotNil(t, other)
			require.NoError(t, awaitMutationSetTicket(t, other).Err)
			require.Equal(t, otherPath, <-otherLaneEntered)
			require.Eventually(t, func() bool {
				watcherA.mu.Lock()
				defer watcherA.mu.Unlock()
				return watcherA.readyToolPoints.Len() == len(followers)
			}, time.Second, time.Millisecond, "point callbacks should park behind either watcher owner")
			require.Len(t, watcherA.mutationSlots(), ownerSlots, "parked work must hold no cohort slot")
			unblock()

			for _, ticket := range append(owners, followers...) {
				result := awaitMutationSetTicket(t, ticket)
				require.NoError(t, result.Err)
				require.Equal(t, ticket.Generation, result.RequestedGeneration)
				require.Equal(t, ticket.Generation, result.AppliedGeneration)
			}
			require.Len(t, frontiers, 2, "queued edits should share one follow-up resolver")
			require.ElementsMatch(t, []string{"queued1.go", "queued2.go"}, frontiers[1])
		})
	}
}

func TestOverlappingWatcherOwnersHandOffParkedToolPoints(t *testing.T) {
	root, idx, watcher := inertMutationSetWatcher(t, "target.go", "package main\nfunc Target() {}\n")
	watcher.config.DebounceMs = 1
	first, second := filepath.Join(root, "first.go"), filepath.Join(root, "second.go")
	firstReady, secondReady := make(chan struct{}), make(chan struct{})
	firstRelease, secondRelease := make(chan struct{}), make(chan struct{})
	finishFirst := sync.OnceFunc(func() { close(firstRelease) })
	finishSecond := sync.OnceFunc(func() { close(secondRelease) })
	batchReady, batchRelease := make(chan struct{}), make(chan struct{})
	finishBatch := sync.OnceFunc(func() { close(batchRelease) })
	t.Cleanup(func() {
		finishFirst()
		finishSecond()
		finishBatch()
		require.NoError(t, watcher.Stop())
	})
	watcher.mutationBeforeComplete = func(path string, _ uint64) {
		switch path {
		case first:
			close(firstReady)
			<-firstRelease
		case second:
			close(secondReady)
			<-secondRelease
		}
	}
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind == "resolve" && len(files) == 2 {
			close(batchReady)
			<-batchRelease
		}
	}
	waitFor := func(ready <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}
	for _, owner := range []struct {
		path  string
		ready <-chan struct{}
	}{{first, firstReady}, {second, secondReady}} {
		writeTestFile(t, owner.path, "package main\nfunc Lead() { Target() }\n")
		_, err := watcher.EnqueueFileMutation(t.Context(), owner.path)
		require.NoError(t, err)
		waitFor(owner.ready, "ordinary owner did not reach its completion boundary")
	}
	queueTool := func(name string) *MutationTicket {
		t.Helper()
		path := filepath.Join(root, name)
		writeTestFile(t, path, "package main\nfunc Queued() { Target() }\n")
		ticket, err := watcher.EnqueueToolMutation(t.Context(), path)
		require.NoError(t, err)
		require.NotNil(t, ticket)
		require.Eventually(t, func() bool {
			watcher.mu.Lock()
			defer watcher.mu.Unlock()
			return watcher.readyToolPoints.byPath[path] != nil
		}, time.Second, time.Millisecond, "tool point should park")
		return ticket
	}
	queued := []*MutationTicket{queueTool("queued1.go"), queueTool("queued2.go")}
	finishFirst()
	waitFor(batchReady, "first finishing owner did not start a batch while the second owner remained active")
	queued = append(queued, queueTool("queued3.go"))
	finishSecond()
	require.Eventually(t, func() bool {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		return watcher.pointDrainOwners == 0
	}, time.Second, time.Millisecond, "ordinary owners should finish independently of the active drain")
	watcher.mu.Lock()
	stillQueued := watcher.readyToolPoints.Len()
	watcher.mu.Unlock()
	require.Equal(t, 1, stillQueued, "a second finishing owner must not claim work already assigned to a drain")
	finishBatch()
	for _, ticket := range queued {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
	}
}

func TestBusyIndexFileParksToolPointsBeforeCohortAdmission(t *testing.T) {
	root, idx, watcher := inertMutationSetWatcher(t, "direct.go", "package main\nfunc Target() {}\n")
	direct := filepath.Join(root, "direct.go")
	writeTestFile(t, direct, "package main\nfunc Target() {}\nfunc Direct() { Target() }\n")
	entered, release := make(chan struct{}), make(chan struct{})
	finishDirect := sync.OnceFunc(func() { close(release) })
	directDone := make(chan struct{})
	var directErr error
	t.Cleanup(func() {
		finishDirect()
		<-directDone
		require.NoError(t, watcher.Stop())
	})
	var mu sync.Mutex
	var frontiers [][]string
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind != "resolve" {
			return
		}
		mu.Lock()
		frontiers = append(frontiers, append([]string(nil), files...))
		first := len(frontiers) == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
	}
	go func() {
		defer close(directDone)
		directErr = idx.IndexFile(direct)
	}()
	select {
	case <-entered:
	case <-directDone:
		t.Fatalf("IndexFile returned before its resolver was held: %v", directErr)
	case <-time.After(5 * time.Second):
		t.Fatal("IndexFile did not reach its lane-held resolver")
	}
	status := idx.repositoryMutations().laneStatus("", time.Now())
	require.NotNil(t, status.Holder)
	require.Equal(t, string(OutputEntryIndexFile), status.Holder.Kind)

	tickets := make([]*MutationTicket, 0, 2)
	for _, name := range []string{"follower1.go", "follower2.go"} {
		path := filepath.Join(root, name)
		writeTestFile(t, path, "package main\nfunc Follower() { Target() }\n")
		ticket, err := watcher.EnqueueToolMutation(t.Context(), path)
		require.NoError(t, err)
		require.NotNil(t, ticket)
		tickets = append(tickets, ticket)
	}
	slots := watcher.mutationSlots()
	require.Eventually(t, func() bool {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		if len(slots) != 0 || watcher.readyToolPoints.Len() != len(tickets) {
			return false
		}
		for _, ticket := range tickets {
			if ready := watcher.readyToolPoints.byPath[ticket.Path]; ready == nil || ready.generation != ticket.Generation {
				return false
			}
		}
		return true
	}, time.Second, time.Millisecond, "both tool timers must park before cohort admission behind the real IndexFile holder")
	for _, ticket := range tickets {
		select {
		case result := <-ticket.Done:
			t.Fatalf("tool ticket finished inside the held direct patch: %+v", result)
		default:
		}
	}
	finishDirect()
	select {
	case <-directDone:
		require.NoError(t, directErr)
	case <-time.After(5 * time.Second):
		t.Fatal("IndexFile did not release its lane")
	}
	for _, ticket := range tickets {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, ticket.Generation, result.RequestedGeneration)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
		id := filepath.Base(ticket.Path) + "::Follower"
		require.NotNil(t, idx.graph.GetNode(id))
		edges := idx.graph.GetOutEdges(id)
		require.Len(t, edges, 1)
		require.Equal(t, "direct.go::Target", edges[0].To)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, [][]string{{"direct.go"}, {"follower1.go", "follower2.go"}}, frontiers)
}

func TestToolPointBatchFallbackRepairsRelationsAfterBatchFailure(t *testing.T) {
	root, idx, watcher := inertMutationSetWatcher(t, "target.go", "package main\nfunc Target() {}\n")
	watcher.config.DebounceMs = int(time.Hour / time.Millisecond)
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	var injected bool
	var added []string
	watcher.OnSymbolChange(func(path string, old, current []*graph.Node) {
		if len(old) == 0 && len(current) > 0 {
			added = append(added, filepath.Base(path))
		}
	})
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind == "resolve" && len(files) > 1 && !injected {
			injected = true
			panic(&store_sqlite.StorageError{})
		}
	}
	paths := []string{filepath.Join(root, "first.go"), filepath.Join(root, "second.go")}
	for _, path := range paths {
		writeTestFile(t, path, "package main\nfunc Caller() { Target() }\n")
	}
	tickets := runToolPointBatchFixture(t, watcher, paths)
	require.True(t, injected, "the failure must occur after the full batch reached its resolver")
	for _, ticket := range tickets {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
		var calls []string
		for _, edge := range idx.graph.GetOutEdges(filepath.Base(ticket.Path) + "::Caller") {
			if edge.Kind == graph.EdgeCalls {
				calls = append(calls, edge.To)
			}
		}
		require.Equal(t, []string{"target.go::Target"}, calls)
	}
	require.ElementsMatch(t, []string{"first.go", "second.go"}, added, "fallback should announce changes from before the partial batch")
}

func TestToolPointBatchIsolatesFailedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file-read denial requires a non-root process")
	}
	root, idx, watcher := inertMutationSetWatcher(t, "target.go", "package main\nfunc Target() {}\n")
	watcher.config.DebounceMs = int(time.Hour / time.Millisecond)
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	good, bad := filepath.Join(root, "good.go"), filepath.Join(root, "bad.go")
	writeTestFile(t, good, "package main\nfunc Good() { Target() }\n")
	writeTestFile(t, bad, "package main\nfunc Bad() { Target() }\n")
	denyFileRead(t, bad)
	tickets := runToolPointBatchFixture(t, watcher, []string{good, bad})
	ok := awaitMutationSetTicket(t, tickets[0])
	failed := awaitMutationSetTicket(t, tickets[1])
	require.NoError(t, ok.Err)
	require.Equal(t, tickets[0].Generation, ok.AppliedGeneration)
	require.Error(t, failed.Err)
	require.False(t, failed.DerivedFanout.Observed)
	require.True(t, tickets[1].TierState().RelationsAt.IsZero())
	require.Len(t, watcher.History(), 1)
	require.Equal(t, good, watcher.History()[0].FilePath)
	require.NotNil(t, idx.graph.GetNode("good.go::Good"))
}

func TestToolPointBatchKeepsByteIdenticalMemberSilent(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		rebindPending bool
	}{{name: "settled"}, {name: "pending_rebind", rebindPending: true}} {
		t.Run(scenario.name, func(t *testing.T) {
			root, idx, watcher := inertMutationSetWatcher(t, "steady.go", "package main\nfunc Stable() {}\n")
			watcher.config.DebounceMs = int(time.Hour / time.Millisecond)
			t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
			steady, changed := filepath.Join(root, "steady.go"), filepath.Join(root, "changed.go")
			require.True(t, idx.fileMtimeMatches(steady), "control must match the existing content receipt")
			writeTestFile(t, changed, "package main\nfunc New() { Stable() }\n")
			var notices, resolved []string
			watcher.OnSymbolChange(func(path string, _, _ []*graph.Node) { notices = append(notices, filepath.Base(path)) })
			idx.incrementalCatchupHook = func(kind string, files []string) {
				if kind == "resolve" {
					resolved = append(resolved, files...)
				}
			}
			if scenario.rebindPending {
				idx.recordPendingResolutionRetry([]string{"steady.go"}, false, DerivedInvalidationPlan{})
			}
			for _, ticket := range runToolPointBatchFixture(t, watcher, []string{steady, changed}) {
				result := awaitMutationSetTicket(t, ticket)
				require.NoError(t, result.Err)
				require.Equal(t, ticket.Generation, result.AppliedGeneration)
			}
			if scenario.rebindPending {
				require.Contains(t, resolved, "steady.go", "matching bytes cannot skip an existing relation repair")
				return
			}
			require.Equal(t, []string{"changed.go"}, notices)
			require.Len(t, watcher.History(), 1)
			require.Equal(t, changed, watcher.History()[0].FilePath)
		})
	}
}

func TestToolPointBatchAnnouncesDeletionWithOriginalPathSpelling(t *testing.T) {
	const name = "cafe\u0301.go"
	root := t.TempDir()
	deleted, changed := filepath.Join(root, name), filepath.Join(root, "changed.go")
	writeTestFile(t, deleted, "package main\nfunc Removed() {}\n")

	// The cold walk opens the physical spelling and writes a canonical
	// graph key. IndexFile uses its canonical key as a filename, which
	// cannot seed an NFD-only file on a normalization-sensitive volume.
	idx := newTestIndexer(graph.New())
	t.Cleanup(idx.Close)
	_, err := idx.Index(root)
	require.NoError(t, err)
	const key = "caf\u00e9.go::Removed"
	require.Equal(t, key, idx.relKey(deleted)+"::Removed")
	require.NotNil(t, idx.graph.GetNode(key))

	watcher, err := NewWatcher(idx, config.WatchConfig{DebounceMs: int(time.Hour / time.Millisecond)}, zap.NewNop())
	require.NoError(t, err)
	watcher.degradedNoFsnotify = true
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	var announced []string
	watcher.OnSymbolChange(func(path string, _, _ []*graph.Node) {
		announced = append(announced, path)
	})
	require.NoError(t, os.Remove(deleted))
	writeTestFile(t, changed, "package main\nfunc Added() {}\n")
	for _, ticket := range runToolPointBatchFixture(t, watcher, []string{deleted, changed}) {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
	}
	require.Nil(t, idx.graph.GetNode(key))
	require.Len(t, watcher.History(), 2)
	require.Equal(t, deleted, watcher.History()[0].FilePath)
	require.Equal(t, ChangeDeleted, watcher.History()[0].Kind)
	require.ElementsMatch(t, []string{"caf\u00e9.go", "changed.go"}, announced)
	require.NotNil(t, idx.graph.GetNode("changed.go::Added"))
}

func TestToolPointBatchFailureCoversAllAdmittedFileSpellings(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file-read denial requires a non-root process")
	}
	root, _, watcher := inertMutationSetWatcher(t, "target.go", "package main\nfunc Target() {}\n")
	watcher.config.DebounceMs = int(time.Hour / time.Millisecond)
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	bad, alias := filepath.Join(root, "caf\u00e9.go"), filepath.Join(root, "cafe\u0301.go")
	writeTestFile(t, bad, "package main\nfunc Bad() { Target() }\n")
	primary, err := os.Stat(bad)
	require.NoError(t, err)
	other, err := os.Stat(alias)
	if err != nil || !os.SameFile(primary, other) {
		t.Skip("filesystem does not expose both spellings of the same file")
	}
	denyFileRead(t, bad)
	good := filepath.Join(root, "good.go")
	writeTestFile(t, good, "package main\nfunc Good() { Target() }\n")
	tickets := runToolPointBatchFixture(t, watcher, []string{good, bad, alias})
	require.NoError(t, awaitMutationSetTicket(t, tickets[0]).Err)
	for _, ticket := range tickets[1:] {
		result := awaitMutationSetTicket(t, ticket)
		require.Error(t, result.Err, "each spelling must receive the failure for its file")
		require.True(t, ticket.TierState().Failed)
	}
	require.Len(t, watcher.History(), 1)
	require.Equal(t, good, watcher.History()[0].FilePath)
}

func TestToolPointBatchStopFailsParkedTickets(t *testing.T) {
	root, _, watcher := inertMutationSetWatcher(t, "leader.go", "package main\nfunc Lead() {}\n")
	leaderPath := filepath.Join(root, "leader.go")
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	watcher.pointMutationPatch = func(path string, _ ChangeKind, _ uint64) error {
		if path == leaderPath {
			close(entered)
			<-release
		}
		return nil
	}
	stopped := make(chan error, 1)
	stop := sync.OnceFunc(func() { go func() { stopped <- watcher.Stop() }() })
	t.Cleanup(func() {
		unblock()
		stop()
		select {
		case err := <-stopped:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("watcher did not stop after releasing the active point")
		}
	})
	leader, err := watcher.EnqueueToolMutation(t.Context(), leaderPath)
	require.NoError(t, err)
	require.NotNil(t, leader)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("lead point did not reach its held executor")
	}
	follower, err := watcher.EnqueueToolMutation(t.Context(), filepath.Join(root, "follower.go"))
	require.NoError(t, err)
	require.NotNil(t, follower)
	require.Eventually(t, func() bool {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		ready := watcher.readyToolPoints.byPath[follower.Path]
		return ready != nil && ready.generation == follower.Generation
	}, time.Second, time.Millisecond)
	stop()
	for _, ticket := range []*MutationTicket{leader, follower} {
		require.ErrorIs(t, awaitMutationSetTicket(t, ticket).Err, errWatcherStopped)
	}
}

func runToolPointBatchFixture(t *testing.T, watcher *Watcher, paths []string) []*MutationTicket {
	t.Helper()
	var tickets []*MutationTicket
	var ready []pointTimerWork
	for _, path := range paths {
		ticket, err := watcher.EnqueueFileMutation(t.Context(), path)
		require.NoError(t, err)
		require.NotNil(t, ticket)
		tickets = append(tickets, ticket)
		ready = append(ready, pointTimerWork{path: path, kind: ChangeModified, generation: ticket.Generation})
	}
	watcher.runToolPointBatch(ready, time.Time{})
	return tickets
}
