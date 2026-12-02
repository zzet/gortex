package mcp

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/runtimeactivity"
)

func TestScheduledIdleHeapReturnsOnlyAfterSharedPressureClears(t *testing.T) {
	waitForMemoryReleaseSchedulerIdle(t)
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "1")
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_MIN_MB", "0")
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_COOLDOWN", "0")
	for _, grants := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d ordinary grants after the receipt", grants), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				previous := freeOSMemory
				freeOSMemory = func() { calls.Add(1) }
				t.Cleanup(func() { freeOSMemory = previous })
				// Establish the normal idle clock in the synctest time domain.
				runtimeactivity.Begin("memory-release-fixture")
				runtimeactivity.End("memory-release-fixture")
				s := &Server{mutationReceiptAfterFunc: func(time.Duration, func()) {}}
				published := make(chan indexer.MutationResult, 1)
				receipt := s.trackMutationTicket(&indexer.MutationTicket{Path: "/fixture/heap.go", Generation: 1, Done: published})
				defer func() { close(published); <-receipt.done }()
				busy, _ := runtimeactivity.InteractivePressure()
				require.True(t, busy, "the admitted receipt is the only pressure producer")
				require.Zero(t, runtimeactivity.Current().Active)

				ScheduleMemoryReleaseAfterBurst(nil, "pressure-fixture")
				time.Sleep(idleReleaseQuiet() + 5*defaultIdleReleaseDelay)
				assert.Zero(t, calls.Load(), "receipt-only pressure must defer the release callback")
				assert.True(t, osMemoryReleaseScheduled.Load(), "the deferred scheduler still owns its retry")

				held := make(chan struct{})
				entered := make(chan struct{}, grants)
				returned := make(chan error, grants)
				defer func() {
					close(held)
					for range grants {
						require.NoError(t, <-returned)
					}
				}()
				for id := range grants {
					frame := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"get_symbol","arguments":{}}}`, id+1))
					reply := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, id+1))
					go func() {
						_, err := daemon.DispatchMCPFrame(t.Context(), nil, frame, pressureDispatchFunc(func(context.Context) ([]byte, error) {
							entered <- struct{}{}
							<-held // Physical grant held before ordinary MCP handler activity.
							return reply, nil
						}))
						returned <- err
					}()
				}
				synctest.Wait()
				require.Len(t, entered, grants, "both requested ordinary grants must reach their owned bodies")
				require.Equal(t, grants, daemon.MCPDispatchSnapshot().Lanes[daemon.MCPDispatchFast.String()].InFlight)
				published <- indexer.MutationResult{RequestedGeneration: 1, AppliedGeneration: 1, Reindexed: true}
				<-receipt.done
				busy, _ = runtimeactivity.InteractivePressure()
				require.False(t, busy)
				time.Sleep(idleReleaseQuiet() + 5*defaultIdleReleaseDelay)
				require.EqualValues(t, 1, calls.Load(), "the same scheduled owner releases once after the receipt")
				require.False(t, osMemoryReleaseScheduled.Load())
			})
		})
	}
}

// A tool call that arrives while the idle heap release is running is admitted
// at once: the release runs outside the activity tracker's exclusive gate.
// The stand-in release takes 200 ms; the call may wait a few milliseconds at
// most (the release's decision, never the release).
func TestToolCallIsNotDelayedByARunningIdleHeapRelease(t *testing.T) {
	waitForMemoryReleaseSchedulerIdle(t)
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_MIN_MB", "0")
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_COOLDOWN", "0")

	started := make(chan struct{})
	previous := freeOSMemory
	freeOSMemory = func() {
		close(started)
		time.Sleep(200 * time.Millisecond)
	}
	t.Cleanup(func() { freeOSMemory = previous })

	released := make(chan bool, 1)
	go func() {
		done, _ := releaseIdleMCPHeap(nil, "gate-test")
		released <- done
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle release never started")
	}
	begin := time.Now()
	beginMCPToolCall()
	waited := time.Since(begin)
	runtimeactivity.End("mcp") // not endMCPToolCall: that would schedule another release
	if waited > 20*time.Millisecond {
		t.Fatalf("a tool call waited %v for a running idle heap release", waited)
	}
	select {
	case done := <-released:
		if !done {
			t.Fatal("the release did not report done")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the release never finished")
	}
}
