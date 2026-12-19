//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/runtimeactivity"
)

// One interactive-pressure signal feeds every consumer. Dispatch grants set
// it past two live grants (the daemon scheduler's own test covers the grant
// and drain brackets); an MCP edit receipt sets it from admission until its
// terminal consumer, even after the edit call returned, while whole-checkout
// recovery stays background. Contract analysis yields to it and the idle heap
// release waits for it, and its sequence moves on every rise and fall.
func TestUnifiedInteractivePressureSignal(t *testing.T) {
	waitForMemoryReleaseSchedulerIdle(t)
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_MIN_MB", "0")
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_COOLDOWN", "0")
	var released int
	previous := freeOSMemory
	freeOSMemory = func() { released++ }
	t.Cleanup(func() { freeOSMemory = previous })

	busy := func() bool { b, _ := runtimeactivity.InteractivePressure(); return b }
	require.False(t, busy(), "the fixture starts with no interactive pressure")
	s := newMutationServer()
	s.mutationReceiptAfterFunc = func(time.Duration, func()) {} // keep terminal receipts
	root := t.TempDir()

	// Dispatch grants: two clear, a third sets.
	runtimeactivity.BeginDispatch()
	runtimeactivity.BeginDispatch()
	require.False(t, busy())
	require.False(t, s.ContractAnalysisShouldYield())
	runtimeactivity.BeginDispatch()
	require.True(t, busy())
	require.True(t, s.ContractAnalysisShouldYield(), "contract analysis yields to three live grants")
	require.Zero(t, testing.AllocsPerRun(20, func() { runtimeactivity.InteractivePressure() }), "hot pressure read")
	for range 3 {
		runtimeactivity.EndDispatch()
	}
	require.False(t, busy())

	// Whole-checkout recovery is background.
	recoveryDone := make(chan indexer.MutationResult, 1)
	recovery := s.trackCheckoutRecoveryTicket(&indexer.CheckoutRefreshTicket{
		CheckoutID: "checkout", Incarnation: "fixture", Root: root,
		Ticket: &indexer.MutationTicket{Path: root, Generation: 1, Done: recoveryDone},
	}, nil)
	require.False(t, busy(), "root recovery is background")
	close(recoveryDone)
	<-recovery.done

	// An edit receipt pending after its call returned keeps the signal set.
	_, before := runtimeactivity.InteractivePressure()
	editDone := make(chan indexer.MutationResult, 1)
	edit := s.trackMutationTicket(&indexer.MutationTicket{Path: filepath.Join(root, "edit.go"), Generation: 2, Done: editDone})
	require.True(t, busy(), "a pending edit receipt is interactive pressure")
	require.True(t, s.ContractAnalysisShouldYield(), "contract analysis yields to a pending edit")
	done, retryAfter := releaseIdleMCPHeap(nil, "pressure")
	require.False(t, done)
	require.Positive(t, retryAfter)
	require.Zero(t, released, "the idle heap release waits while an edit is pending")

	editDone <- indexer.MutationResult{RequestedGeneration: 2, AppliedGeneration: 2, Reindexed: true}
	close(editDone)
	<-edit.done
	require.False(t, busy(), "the terminal consumer settled the receipt")
	require.False(t, s.ContractAnalysisShouldYield())
	_, after := runtimeactivity.InteractivePressure()
	require.GreaterOrEqual(t, after, before+2, "the rise and the fall each move the sequence")
	done, _ = releaseIdleMCPHeap(nil, "quiet")
	require.True(t, done)
	require.Equal(t, 1, released, "the release runs once the pressure clears")
}
