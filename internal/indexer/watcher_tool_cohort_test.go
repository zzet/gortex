package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func toolCohortFixture(t *testing.T, files map[string]string) (string, *Indexer, *Watcher, func() error) {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		writeTestFile(t, filepath.Join(root, name), content)
	}
	idx := newTestIndexer(graph.New())
	_, err := idx.Index(root)
	require.NoError(t, err)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true
	stop := sync.OnceValue(w.Stop)
	t.Cleanup(func() { require.NoError(t, stop()) })
	return root, idx, w, stop
}

func holdToolCohortLane(t *testing.T, idx *Indexer) func() {
	t.Helper()
	entered, unblock := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	release := sync.OnceFunc(func() { close(unblock) })
	go func() {
		done <- idx.coordinateRepositoryMutation(context.Background(), OutputEntryWatcherPatchGraph, func() error {
			close(entered)
			<-unblock
			return nil
		})
	}()
	t.Cleanup(func() {
		release()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("test lane did not release")
		}
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("test lane was not acquired")
	}
	return release
}

func enqueueCohortEdit(t *testing.T, w *Watcher, owner *PublicationPhaseRecorder, path, key, content string) *MutationTicket {
	t.Helper()
	writeTestFile(t, path, content)
	record := owner.Begin("", key, PublicationSourceMCPEdit, time.Now())
	ticket, err := w.EnqueueToolMutation(WithAwaitedToolPublication(WithPublicationRecord(t.Context(), record)), path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	require.Same(t, record, ticket.PublicationRecord)
	return ticket
}

func awaitCohortBacklog(t *testing.T, w *Watcher, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.toolPublications.waiting) == count
	}, 5*time.Second, time.Millisecond, "point timers did not hand off their waiting edits")
}

func TestToolPublicationCohortKeepsReceiptsAndCallbacks(t *testing.T) {
	root, idx, w, _ := toolCohortFixture(t, map[string]string{
		"lead.go":   "package pair\nfunc Lead() {}\n",
		"caller.go": "package pair\nfunc Caller() { Old() }\n",
		"target.go": "package pair\nfunc Old() {}\n",
		"inert.go":  "package pair\nfunc Stable() { /* before */ }\n",
	})
	release := holdToolCohortLane(t, idx)
	leadPath := filepath.Join(root, "lead.go")
	leadWaiting := make(chan struct{})
	markLead := sync.OnceFunc(func() { close(leadWaiting) })
	w.pointMutationClaimed = func(path string) {
		if path == leadPath {
			markLead()
		}
	}

	type notification struct {
		path       string
		old, fresh []string
		laneErr    error
	}
	callbacks := make(chan notification, 8)
	w.OnSymbolChange(func(path string, old, fresh []*graph.Node) {
		n := notification{path: path}
		for _, node := range old {
			n.old = append(n.old, node.Name)
		}
		for _, node := range fresh {
			n.fresh = append(n.fresh, node.Name)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n.laneErr = idx.coordinateRepositoryMutation(ctx, OutputEntryWatcherPatchGraph, func() error { return nil })
		callbacks <- n
	})

	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	first := enqueueCohortEdit(t, w, owner, leadPath, "lead", "package pair\nfunc First() {}\n")
	select {
	case <-leadWaiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle edit did not enter the point path")
	}
	caller := enqueueCohortEdit(t, w, owner, filepath.Join(root, "caller.go"), "caller", "package pair\nfunc Caller() { Renamed() }\n")
	target := enqueueCohortEdit(t, w, owner, filepath.Join(root, "target.go"), "target", "package pair\nfunc Renamed() {}\n")
	inert := enqueueCohortEdit(t, w, owner, filepath.Join(root, "inert.go"), "inert", "package pair\nfunc Stable() { /* after */ }\n")
	awaitCohortBacklog(t, w, 3)
	require.Nil(t, caller.PublicationRecord.Snapshot().SharedSetExecution())
	release()
	for _, ticket := range []*MutationTicket{first, caller, target, inert} {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, ticket.Generation, result.RequestedGeneration)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
		snapshot := ticket.PublicationRecord.Snapshot()
		if ticket == first {
			require.Nil(t, snapshot.SharedSetExecution())
			continue
		}
		shared := snapshot.SharedSetExecution()
		require.NotNil(t, shared)
		require.True(t, shared.NonadditiveAcrossMembers)
		require.Equal(t, 3, shared.ExecutorFiles)
		require.Equal(t, 3, shared.ObservedMembers)
		require.Equal(t, ticket.Generation, shared.MemberGeneration)
		require.Nil(t, snapshot.attemptWindow, "do not report shared work as a point patch")
	}
	got := make(map[string]notification)
	for range 4 {
		select {
		case n := <-callbacks:
			require.NoError(t, n.laneErr, "callbacks must run outside the repository lane")
			require.NotContains(t, got, n.path, "one notification per applied file")
			got[n.path] = n
		case <-time.After(5 * time.Second):
			t.Fatal("missing file callback")
		}
	}
	require.Equal(t, []string{"Old"}, got["target.go"].old)
	require.Equal(t, []string{"Renamed"}, got["target.go"].fresh)
	require.Equal(t, []string{"Stable"}, got["inert.go"].old)
	require.Equal(t, []string{"Stable"}, got["inert.go"].fresh)
	require.Empty(t, idx.graph.FindNodesByName("Old"))
	require.Condition(t, func() bool {
		for _, edge := range idx.graph.GetOutEdges("caller.go::Caller") {
			if edge.Kind == graph.EdgeCalls && edge.To == "target.go::Renamed" {
				return true
			}
		}
		return false
	}, "the batch must resolve a caller against the new sibling declaration")
}

func TestToolPublicationCohortPublishesInOrderWithoutWaitingForSiblingCallback(t *testing.T) {
	testToolPublicationSiblingCallbacks(t, false)
}

func TestToolPublicationCohortPointFallbacksDoNotWaitForSiblingCallback(t *testing.T) {
	testToolPublicationSiblingCallbacks(t, true)
}

func testToolPublicationSiblingCallbacks(t *testing.T, deleteBeforeAdmission bool) {
	t.Helper()
	root, idx, w, _ := toolCohortFixture(t, map[string]string{
		"lead.go": "package pair\nfunc Lead() {}\n",
		"a.go":    "package pair\nfunc A() {}\n",
		"b.go":    "package pair\nfunc B() {}\n",
	})
	release := holdToolCohortLane(t, idx)
	enteredA, unblockA := make(chan struct{}), make(chan struct{})
	resumeA := sync.OnceFunc(func() { close(unblockA) })
	t.Cleanup(resumeA)
	w.OnSymbolChange(func(path string, _, _ []*graph.Node) {
		if path == "a.go" {
			close(enteredA)
			<-unblockA
		}
	})
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	lead := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)
	a := enqueueCohortEdit(t, w, owner, filepath.Join(root, "a.go"), "a", "package pair\nfunc NextA() {}\n")
	awaitCohortBacklog(t, w, 1)
	b := enqueueCohortEdit(t, w, owner, filepath.Join(root, "b.go"), "b", "package pair\nfunc NextB() {}\n")
	awaitCohortBacklog(t, w, 2)
	if deleteBeforeAdmission {
		require.NoError(t, os.Remove(a.Path))
		require.NoError(t, os.Remove(b.Path))
	}
	release()

	select {
	case <-enteredA:
	case <-time.After(5 * time.Second):
		t.Fatal("the cohort did not enter a.go's callback")
	}
	bHistory := func() []GraphChangeEvent {
		var events []GraphChangeEvent
		for _, event := range w.History() {
			if event.FilePath == b.Path {
				events = append(events, event)
			}
		}
		return events
	}
	if !deleteBeforeAdmission {
		require.Len(t, bHistory(), 1, "b.go's committed cohort event must precede callback dispatch")
	}
	require.NoError(t, awaitMutationSetTicket(t, b).Err, "b.go's receipt must not wait for a.go's callback")
	published := bHistory()
	require.Len(t, published, 1)
	if deleteBeforeAdmission {
		require.Empty(t, idx.graph.FindNodesByName("B"), "b.go's deletion must not wait for a.go's callback")
	} else {
		require.NotEmpty(t, idx.graph.FindNodesByName("NextB"))
	}

	newer := enqueueCohortEdit(t, w, owner, b.Path, "newer", "package pair\nfunc NewestB() {}\n")
	require.NoError(t, awaitMutationSetTicket(t, newer).Err)
	history := bHistory()
	require.Len(t, history, 2)
	require.Equal(t, published[0], history[0])
	require.NotEmpty(t, idx.graph.FindNodesByName("NewestB"))
	select {
	case <-a.Done:
		t.Fatal("a.go's receipt completed before its own callback returned")
	default:
	}
	resumeA()
	require.NoError(t, awaitMutationSetTicket(t, a).Err)
	require.NoError(t, awaitMutationSetTicket(t, lead).Err)
}

func TestToolPublicationCohortReportsLandedSiblingDuringRebindRetry(t *testing.T) {
	root, idx, w, stop := toolCohortFixture(t, map[string]string{
		"lead.go": "package pair\nfunc Lead() {}\n",
		"a.go":    "package pair\nfunc A() { OldB() }\n",
		"b.go":    "package pair\nfunc OldB() {}\n",
	})
	release := holdToolCohortLane(t, idx)
	refused := make(chan struct{})
	idx.incrementalResolveFilesHook = func(files []string) []string {
		if idx.graph.GetNode("b.go::NextB") != nil {
			for _, file := range files {
				if file == "a.go" {
					select {
					case <-refused:
						return nil
					default:
						close(refused)
						return []string{file}
					}
				}
			}
		}
		return nil
	}
	callbackEntered, unblock := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(resume)
	pause := sync.OnceFunc(func() {
		close(callbackEntered)
		<-unblock
	})
	var mu sync.Mutex
	var deltas [][2]string
	w.OnSymbolChange(func(path string, old, fresh []*graph.Node) {
		if path == "b.go" && len(old) == 1 && len(fresh) == 1 && old[0].Name != fresh[0].Name {
			mu.Lock()
			deltas = append(deltas, [2]string{old[0].Name, fresh[0].Name})
			mu.Unlock()
			pause()
		}
	})
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	lead := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)
	a := enqueueCohortEdit(t, w, owner, filepath.Join(root, "a.go"), "a", "package pair\nfunc NextA() { NextB() }\n")
	b := enqueueCohortEdit(t, w, owner, filepath.Join(root, "b.go"), "b", "package pair\nfunc NextB() {}\n")
	awaitCohortBacklog(t, w, 2)
	release()
	select {
	case <-callbackEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the cohort did not deliver b.go's landed declaration delta")
	}
	for _, ticket := range []*MutationTicket{lead, a} {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err, "sibling retries must not wait for b.go's callback")
		require.True(t, result.Reindexed)
	}
	require.True(t, func() bool {
		for _, event := range w.History() {
			if event.FilePath == b.Path && event.NodesAdded > 0 && event.NodesRemoved > 0 {
				return true
			}
		}
		return false
	}(), "recent changes must include the landed declaration delta")
	select {
	case <-b.Done:
		t.Fatal("b.go acknowledged before its own landed-delta callback returned")
	default:
	}
	resume()
	require.NoError(t, awaitMutationSetTicket(t, b).Err)
	select {
	case <-refused:
	default:
		t.Fatal("the cohort did not hit the resolver refusal after b.go landed")
	}
	require.NoError(t, stop())
	require.Equal(t, [][2]string{{"OldB", "NextB"}}, deltas,
		"the committed sibling's removal must be announced once despite the relation retry")
}

func TestToolPublicationCohortDoesNotAcknowledgeRejectedContractAcceptance(t *testing.T) {
	f := newContractJobFixture(t, map[string]string{
		"lead.go": "package pair\nfunc Lead() {}\n",
		"a.go":    "package pair\nfunc A() {}\n",
		"b.go":    "package pair\nfunc B() {}\n",
	})
	f.mi.mu.RLock()
	idx := f.mi.indexers["fixture"]
	f.mi.mu.RUnlock()
	require.NotNil(t, idx)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true
	t.Cleanup(func() { require.NoError(t, w.Stop()) })
	release := holdToolCohortLane(t, idx)
	// Drive the scheduled drain ourselves so only its contract accept sees
	// cancellation. Both source writes must already have landed.
	w.mu.Lock()
	w.toolPublications.scheduled = true
	w.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	idx.incrementalCatchupHook = func(phase string, _ []string) {
		if phase == "derived" && idx.graph.GetNode("fixture/b.go::NextB") != nil {
			cancel()
		}
	}
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	lead := enqueueCohortEdit(t, w, owner, filepath.Join(f.root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)
	a := enqueueCohortEdit(t, w, owner, filepath.Join(f.root, "a.go"), "a", "package pair\nfunc NextA() {}\n")
	b := enqueueCohortEdit(t, w, owner, filepath.Join(f.root, "b.go"), "b", "package pair\nfunc NextB() {}\n")
	awaitCohortBacklog(t, w, 2)
	release()
	w.publishQueuedToolPublications(ctx, nil)
	require.NoError(t, awaitMutationSetTicket(t, lead).Err)
	for _, ticket := range []*MutationTicket{a, b} {
		result := awaitMutationSetTicket(t, ticket)
		require.ErrorIs(t, result.Err, context.Canceled)
		require.False(t, result.Reindexed)
		file := "fixture/" + filepath.Base(ticket.Path)
		row, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", file)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.False(t, row.Accepted, "no receipt may succeed unless its contract rows were accepted")
	}
	require.NotNil(t, idx.graph.GetNode("fixture/a.go::NextA"))
	require.NotNil(t, idx.graph.GetNode("fixture/b.go::NextB"))
}

func TestToolPublicationCohortIneligibleQueueDoesNotOpenOutputMutation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		duplicate bool
	}{
		{name: "singleton"},
		{name: "singleton_with_queued_duplicate", duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, idx, w, stop := toolCohortFixture(t, map[string]string{
				"lead.go": "package pair\nfunc Lead() {}\n",
				"a.go":    "package pair\nfunc A() {}\n",
				"b.go":    "package pair\nfunc B() {}\n",
			})
			var laneAdmissions atomic.Int64
			idx.primaryWatcherWriteIntent = func() func() {
				laneAdmissions.Add(1)
				return func() {}
			}
			release := holdToolCohortLane(t, idx)
			before := laneAdmissions.Load()
			authority := idx.outputGenerationAuthority()
			issued := authority.Stats().Issued
			owner := NewPublicationPhaseRecorder(16, 2)
			defer runtime.KeepAlive(owner)
			lead := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
			require.Eventually(t, func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.toolPublications.running == 1
			}, 5*time.Second, time.Millisecond)
			a := enqueueCohortEdit(t, w, owner, filepath.Join(root, "a.go"), "a", "package pair\nfunc NextA() {}\n")
			tickets := []*MutationTicket{lead, a}
			if tc.duplicate {
				b, err := w.EnqueueToolMutation(WithAwaitedToolPublication(t.Context()), filepath.Join(root, "b.go"))
				require.NoError(t, err)
				require.NotNil(t, b)
				tickets = append(tickets, b)
			}
			awaitCohortBacklog(t, w, len(tickets)-1)
			release()
			for _, ticket := range tickets {
				require.NoError(t, awaitMutationSetTicket(t, ticket).Err)
			}
			require.NoError(t, stop())
			require.EqualValues(t, len(tickets), authority.Stats().Issued-issued,
				"declining a cohort must not consume an extra output admission")
			if !tc.duplicate {
				require.EqualValues(t, 2, laneAdmissions.Load()-before, "a singleton must not wait on the lane twice")
			}
			window := a.PublicationRecord.Snapshot().EditTimings().Window
			require.NotNil(t, window.PatchAccounting, "the point fallback retains per-edit accounting")
			require.Nil(t, window.SharedSetExecution)
			require.NotEmpty(t, idx.graph.FindNodesByName("NextA"))
		})
	}
}

func TestToolPublicationCohortExcludesUnwaitedToolWrites(t *testing.T) {
	root, idx, w, stop := toolCohortFixture(t, map[string]string{
		"lead.go":  "package pair\nfunc Lead() {}\n",
		"local.go": "package pair\nfunc Local() {}\n",
		"a.go":     "package pair\nfunc A() {}\n",
		"b.go":     "package pair\nfunc B() {}\n",
	})
	release := holdToolCohortLane(t, idx)
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	lead := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)

	localPath := filepath.Join(root, "local.go")
	writeTestFile(t, localPath, "package pair\nfunc LocalNext() {}\n")
	localRecord := owner.Begin("", "local", PublicationSourceMCPEdit, time.Now())
	local, err := w.EnqueueToolMutation(WithPublicationRecord(t.Context(), localRecord), localPath)
	require.NoError(t, err)
	require.NotNil(t, local)
	a := enqueueCohortEdit(t, w, owner, filepath.Join(root, "a.go"), "a", "package pair\nfunc NextA() {}\n")
	b := enqueueCohortEdit(t, w, owner, filepath.Join(root, "b.go"), "b", "package pair\nfunc NextB() {}\n")
	awaitCohortBacklog(t, w, 2)
	release()
	for _, ticket := range []*MutationTicket{lead, local, a, b} {
		require.NoError(t, awaitMutationSetTicket(t, ticket).Err)
	}
	require.NoError(t, stop())
	window := localRecord.Snapshot().EditTimings().Window
	require.NotNil(t, window.PatchAccounting)
	require.Nil(t, window.SharedSetExecution, "the unwaited write ran as a point")
	for _, ticket := range []*MutationTicket{a, b} {
		shared := ticket.PublicationRecord.Snapshot().SharedSetExecution()
		require.NotNil(t, shared)
		require.Equal(t, 2, shared.ExecutorFiles)
	}
}

func TestToolPublicationCohortRetriesCurrentEditsAfterLaneTimeout(t *testing.T) {
	root, idx, w, _ := toolCohortFixture(t, map[string]string{
		"lead.go": "package pair\nfunc Lead() {}\n",
		"a.go":    "package pair\nfunc A() {}\n",
		"b.go":    "package pair\nfunc B() {}\n",
	})
	release := holdToolCohortLane(t, idx)
	// Let the real timers queue their edits, but supply the scheduled drain
	// with a short deadline instead of the watcher's production budget.
	w.mu.Lock()
	w.toolPublications.scheduled = true
	w.mu.Unlock()
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	lead := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)
	older := enqueueCohortEdit(t, w, owner, filepath.Join(root, "a.go"), "older", "package pair\nfunc OlderA() {}\n")
	awaitCohortBacklog(t, w, 1)
	a := enqueueCohortEdit(t, w, owner, older.Path, "newest", "package pair\nfunc NewestA() {}\n")
	b := enqueueCohortEdit(t, w, owner, filepath.Join(root, "b.go"), "b", "package pair\nfunc NextB() {}\n")
	awaitCohortBacklog(t, w, 3)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	w.publishQueuedToolPublications(ctx, nil)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	release()

	for _, ticket := range []*MutationTicket{lead, a, b} {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
	}
	covered := awaitMutationSetTicket(t, older)
	require.NoError(t, covered.Err)
	require.Equal(t, older.Generation, covered.RequestedGeneration)
	require.Equal(t, a.Generation, covered.AppliedGeneration)
	require.Empty(t, idx.graph.FindNodesByName("OlderA"))
	require.NotEmpty(t, idx.graph.FindNodesByName("NewestA"))
	require.NotEmpty(t, idx.graph.FindNodesByName("NextB"))
}

func TestToolPublicationCohortSupersessionDoesNotDonateExecution(t *testing.T) {
	root, _, w, _ := toolCohortFixture(t, map[string]string{
		"lead.go": "package pair\nfunc Lead() {}\n",
		"a.go":    "package pair\nfunc Before() {}\n",
		"b.go":    "package pair\nfunc B() {}\n",
	})
	release := holdToolCohortLane(t, w.indexer)
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	first := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)
	a := filepath.Join(root, "a.go")
	older := enqueueCohortEdit(t, w, owner, a, "older", "package pair\nfunc Older() {}\n")
	awaitCohortBacklog(t, w, 1)
	newest := enqueueCohortEdit(t, w, owner, a, "newest", "package pair\nfunc Newest() {}\n")
	other := enqueueCohortEdit(t, w, owner, filepath.Join(root, "b.go"), "other", "package pair\nfunc Other() {}\n")
	awaitCohortBacklog(t, w, 3)
	release()
	for _, ticket := range []*MutationTicket{first, newest, other} {
		result := awaitMutationSetTicket(t, ticket)
		require.NoError(t, result.Err)
		require.Equal(t, ticket.Generation, result.AppliedGeneration)
	}
	covered := awaitMutationSetTicket(t, older)
	require.NoError(t, covered.Err)
	require.Equal(t, older.Generation, covered.RequestedGeneration)
	require.Equal(t, newest.Generation, covered.AppliedGeneration)
	require.Nil(t, older.PublicationRecord.Snapshot().SharedSetExecution())
	shared := newest.PublicationRecord.Snapshot().SharedSetExecution()
	require.NotNil(t, shared)
	require.Equal(t, 2, shared.ExecutorFiles, "only the newest generation of each file can join the executor")
}

func TestToolPublicationCohortStopCompletesWaitingReceipts(t *testing.T) {
	root, idx, w, stop := toolCohortFixture(t, map[string]string{
		"lead.go": "package pair\nfunc Lead() {}\n",
		"a.go":    "package pair\nfunc A() {}\n",
		"b.go":    "package pair\nfunc B() {}\n",
	})
	release := holdToolCohortLane(t, idx)
	defer release()
	owner := NewPublicationPhaseRecorder(16, 2)
	defer runtime.KeepAlive(owner)
	first := enqueueCohortEdit(t, w, owner, filepath.Join(root, "lead.go"), "lead", "package pair\nfunc First() {}\n")
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.toolPublications.running == 1
	}, 5*time.Second, time.Millisecond)
	a := enqueueCohortEdit(t, w, owner, filepath.Join(root, "a.go"), "a", "package pair\nfunc NextA() {}\n")
	b := enqueueCohortEdit(t, w, owner, filepath.Join(root, "b.go"), "b", "package pair\nfunc NextB() {}\n")
	awaitCohortBacklog(t, w, 2)
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not cancel the lane wait and join the cohort")
	}
	for _, ticket := range []*MutationTicket{first, a, b} {
		outcome := awaitMutationSetTicket(t, ticket)
		require.ErrorIs(t, outcome.Err, errWatcherStopped)
		require.Nil(t, ticket.PublicationRecord.Snapshot().SharedSetExecution())
	}
}
