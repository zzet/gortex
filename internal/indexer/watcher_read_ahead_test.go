//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The first save of a file reads its stored rows while the lane belongs to
// somebody else; the next save does not read them again.
func TestFirstSaveReadsItsInputsOutsideTheLane(t *testing.T) {
	body := func(n string) string { return "package sample\nfunc Target(" + n + ") {}\n" }
	f := newCatchupCarryFixture(t, map[string]string{"main.go": body(""), "use.go": "package sample\nfunc Use() { Target() }\n"})
	reads := func() int { return f.logs.FilterMessage("watcher: save inputs read ahead").Len() }

	var first *MutationTicket
	require.NoError(t, f.idx.coordinateRepositoryMutation(t.Context(), OutputEntryRepositoryReconcileLane, func() error {
		first = f.save(t, "main.go", body("a int"))
		require.Eventually(t, func() bool { return reads() == 1 }, 10*time.Second, time.Millisecond, "nothing was read while the lane was held")
		return nil
	}))
	require.NoError(t, awaitCarriedTicket(t, first).Err)

	require.NoError(t, awaitCarriedTicket(t, f.save(t, "main.go", body("b int"))).Err)
	require.Equal(t, 1, reads(), "a file saved a moment ago was read again")
	require.NoError(t, awaitCarriedTicket(t, f.save(t, "use.go", "package sample\nfunc Use() { Target(1) }\n")).Err)
	require.Equal(t, 2, reads())

	other := filepath.Join(f.root, "other.go")
	writeFile(t, other, "package sample\nfunc Other() {}\n")
	require.NoError(t, f.watcher.patchGraphAfterReceiptCheck(other, ChangeCreated))
	require.Equal(t, 2, reads(), "a startup replay read ahead")
}

// Whatever happens to the read, the save lands.
func TestFailedReadAheadLeavesTheSaveAlone(t *testing.T) {
	f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\n"})
	tried := make(chan struct{}, 1)
	f.watcher.readAhead.read = func(context.Context, *Indexer, string) error {
		tried <- struct{}{}
		panic("storage")
	}
	require.NoError(t, awaitCarriedTicket(t, f.save(t, "main.go", "package sample\nfunc Landed() {}\n")).Err)
	require.Len(t, tried, 1)
	require.NotNil(t, f.store.GetNode("repo/main.go::Landed"))
	read, other := f.watcher.readAhead.begin("another", 1)
	require.True(t, read, "the failed read kept its place")
	require.Nil(t, other)
}

func TestReadAheadDoesNotQueue(t *testing.T) {
	var ahead pointReadAhead
	begin := func(path string) (bool, <-chan struct{}) { return ahead.begin(path, 2) }
	for _, path := range []string{"a", "b"} {
		read, _ := begin(path)
		require.True(t, read)
	}
	read, other := begin("c")
	require.False(t, read)
	require.Nil(t, other, "a save of a third file would wait")

	read, other = begin("a")
	require.False(t, read)
	require.NotNil(t, other, "a newer save of the same file must wait for its rows")
	ahead.end("a", true)
	<-other
	read, other = begin("a")
	require.False(t, read, "a file read a moment ago is read again")
	require.Nil(t, other)

	ahead.end("b", false)
	read, _ = begin("b")
	require.True(t, read, "a read cut short counts as complete")
}

// saveDuringCallerRead lands a body of main.go and returns while the imports of
// its callers are being read. The read ends when release is closed.
func saveDuringCallerRead(t *testing.T) (f *catchupCarryFixture, ticket *MutationTicket, release chan struct{}) {
	t.Helper()
	f = newCatchupCarryFixture(t, map[string]string{
		"main.go":  "package sample\nfunc Target() {}\n",
		"use.go":   "package sample\nfunc Use() { Target() }\nfunc Late() { Added() }\n",
		"other.go": "package sample\nfunc Other() {}\n",
	})
	reading := make(chan struct{})
	release = make(chan struct{})
	f.watcher.readAhead.callerLimit = time.Minute
	f.watcher.readAhead.readCallers = func(ctx context.Context, _ *Indexer, path string) (int, error) {
		if filepath.Base(path) != "main.go" {
			return 0, nil
		}
		close(reading)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 1, ctx.Err()
	}
	ticket = f.save(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
	select {
	case <-reading:
	case <-time.After(20 * time.Second):
		t.Fatal("the imports of the callers were never read")
	}
	return f, ticket, release
}

func (f *catchupCarryFixture) awaitNode(t *testing.T, id string, stored bool) {
	t.Helper()
	require.Eventually(t, func() bool { return (f.store.GetNode(id) != nil) == stored }, 10*time.Second, time.Millisecond, id)
}

func (f *catchupCarryFixture) requireSettled(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return !f.idx.catchup.parked() }, 10*time.Second, time.Millisecond)
	require.Empty(t, f.store.RepoWork("repo"))
	files := map[string]string{}
	for _, name := range []string{"main.go", "use.go", "other.go"} {
		if content, err := os.ReadFile(filepath.Join(f.root, name)); err == nil {
			files[name] = string(content)
		}
	}
	require.Equal(t, catchupEdges(newCatchupCarryFixture(t, files).store), catchupEdges(f.store))
}

// While the callers' imports are read, the new symbol is there, what depends on
// unresolved references says it is pending, and another file's save lands.
func TestCallerReadLeavesTheLaneToOthers(t *testing.T) {
	f, ticket, release := saveDuringCallerRead(t)
	require.NotNil(t, f.store.GetNode("repo/main.go::Added"))
	require.True(t, parkedImpact(t, f.store, "repo/main.go::Target"))
	require.True(t, ticket.TierState().RelationsAt.IsZero())

	other := f.save(t, "other.go", "package sample\nfunc Other() { Added() }\nfunc Second() {}\n")
	f.awaitNode(t, "repo/other.go::Second", true)
	time.Sleep(2 * catchupDrainRecheck) // the drain looks at the parked work meanwhile
	require.True(t, f.idx.catchup.readingCallers())
	require.True(t, other.TierState().RelationsAt.IsZero(), "relations reported before they were resolved")
	parks := f.logs.FilterMessage("indexer: relation catch-up parked").Len()
	require.LessOrEqual(t, parks, 6, "somebody took the lane again and again")

	close(release)
	require.NoError(t, awaitCarriedTicket(t, ticket).Err)
	require.NoError(t, awaitCarriedTicket(t, other).Err)
	require.False(t, parkedImpact(t, f.store, "repo/main.go::Target"))
	f.requireSettled(t)
}

func TestNewerSaveWinsOverCallerRead(t *testing.T) {
	f, first, release := saveDuringCallerRead(t)
	second := f.save(t, "main.go", "package sample\nfunc Target() {}\nfunc Newer() { Target() }\n")
	f.awaitNode(t, "repo/main.go::Newer", true)
	require.Nil(t, f.store.GetNode("repo/main.go::Added"))
	close(release)
	require.NoError(t, awaitCarriedTicket(t, first).Err)
	require.NoError(t, awaitCarriedTicket(t, second).Err)
	f.requireSettled(t)
}

func TestDeleteWinsOverCallerRead(t *testing.T) {
	f, first, release := saveDuringCallerRead(t)
	path := filepath.Join(f.root, "main.go")
	require.NoError(t, os.Remove(path))
	second, err := f.watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	f.awaitNode(t, "repo/main.go::Added", false)
	close(release)
	require.NoError(t, awaitCarriedTicket(t, first).Err)
	require.NoError(t, awaitCarriedTicket(t, second).Err)
	require.Nil(t, f.store.GetNode("repo/main.go::Target"))
	f.requireSettled(t)
}

func TestUntrackWinsOverCallerRead(t *testing.T) {
	f, ticket, release := saveDuringCallerRead(t)
	f.mi.UntrackRepo("repo")
	require.Empty(t, catchupEdges(f.store))
	close(release)
	require.Error(t, awaitCarriedTicket(t, ticket).Err)
	require.Nil(t, f.store.GetNode("repo/main.go::Added"))
	require.False(t, f.idx.catchup.parked())
	require.Empty(t, catchupEdges(f.store))
	require.Empty(t, f.store.RepoWork("repo"))
}

func TestCallerReadHasALimit(t *testing.T) {
	f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\nfunc Target() {}\n"})
	f.watcher.readAhead.callerLimit = 20 * time.Millisecond
	f.watcher.readAhead.readCallers = func(ctx context.Context, _ *Indexer, _ string) (int, error) {
		<-ctx.Done()
		return 7, ctx.Err()
	}
	require.NoError(t, awaitCarriedTicket(t, f.save(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")).Err)
	late := f.logs.FilterMessage("watcher: caller imports not read in time").All()
	require.Len(t, late, 1)
	require.EqualValues(t, 7, late[0].ContextMap()["files"])
	require.GreaterOrEqual(t, late[0].ContextMap()["elapsed"], 20*time.Millisecond)
	require.Len(t, f.store.GetOutEdges("repo/main.go::Added"), 1)
}
