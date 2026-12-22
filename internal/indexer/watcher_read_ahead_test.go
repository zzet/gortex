//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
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
}
