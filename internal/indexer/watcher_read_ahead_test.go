//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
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
