//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// A short first caller must not end the phase budget of a longer caller
// already waiting on the same computation.
func TestDetectSingleFlightShortLeaderKeepsLongWaiter(t *testing.T) {
	f := newBudgetDetectFixture(t)
	// The short caller answers a second before its deadline. The walk is held
	// until then, so its own fixed cap must not end it first.
	previousCap := detectImpactCap
	detectImpactCap = time.Minute
	t.Cleanup(func() { detectImpactCap = previousCap })
	held := newHeldImpact()
	stubDetectImpact(t, held.walk)
	var released sync.Once
	release := func() { released.Do(func() { close(held.release) }) }
	t.Cleanup(release)

	flights := &f.server.detectFlights
	short, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	leader := startDetect(f.server, short, nil)
	held.awaitEntered(t)
	joiner := startDetect(f.server, t.Context(), nil)
	waitUntil(t, "the longer waiter", func() bool { return flights.coalesced.Load() == 1 })
	shortResult := lifecycleResultPayload(t, receiveDetect(t, leader).result)
	require.Equal(t, false, shortResult["complete"])
	release()

	longResult := lifecycleResultPayload(t, receiveDetect(t, joiner).result)
	require.Equal(t, true, longResult["coalesced"])
	require.Equal(t, false, longResult["truncated"])
	require.NotEmpty(t, longResult["changed_symbols"])
	require.EqualValues(t, 1, flights.started.Load())
	require.EqualValues(t, 1, held.walks.Load())
}

// Every caller is ended by its own time limit or its own client. Neither may
// end the shared computation for the callers that still wait.
func TestDetectSingleFlightOutlivesTheFirstCall(t *testing.T) {
	for _, test := range []struct {
		name  string
		first func(t *testing.T) (context.Context, func())
		check func(t *testing.T, got detectCall)
	}{
		{
			name: "its time is up",
			first: func(t *testing.T) (context.Context, func()) {
				ctx, cancel := context.WithTimeout(t.Context(), transportDeadlineMargin+5*time.Second)
				t.Cleanup(cancel)
				return ctx, func() {}
			},
			check: func(t *testing.T, got detectCall) {
				require.NoError(t, got.err)
				require.Equal(t, false, lifecycleResultPayload(t, got.result)["complete"])
			},
		},
		{
			name: "its client cancels",
			first: func(t *testing.T) (context.Context, func()) {
				return context.WithCancel(t.Context())
			},
			check: func(t *testing.T, got detectCall) {
				require.ErrorIs(t, got.err, context.Canceled)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBudgetDetectFixture(t)
			previousCap := detectImpactCap
			detectImpactCap = time.Minute
			t.Cleanup(func() { detectImpactCap = previousCap })
			held := newHeldImpact()
			stubDetectImpact(t, held.walk)
			var released sync.Once
			release := func() { released.Do(func() { close(held.release) }) }
			t.Cleanup(release)

			// The calls go through the firewall that applies the time limit.
			start := func(ctx context.Context) <-chan detectCall {
				out := make(chan detectCall, 1)
				go func() {
					result, err := f.server.runBoundToolHandler(ctx, budgetDetectRequest(nil), f.server.handleDetectChanges)
					out <- detectCall{result, err}
				}()
				return out
			}
			flights := &f.server.detectFlights
			firstCtx, end := test.first(t)
			first := start(firstCtx)
			held.awaitEntered(t)
			second := start(t.Context())
			waitUntil(t, "the second caller", func() bool { return flights.coalesced.Load() == 1 })
			end()
			select {
			case got := <-first:
				test.check(t, got)
			case <-time.After(20 * time.Second):
				t.Fatal("the first call did not end")
			}
			release()

			whole := lifecycleResultPayload(t, receiveDetect(t, second).result)
			require.Equal(t, true, whole["coalesced"])
			require.Equal(t, false, whole["truncated"])
			require.NotEmpty(t, whole["changed_symbols"])
			require.EqualValues(t, 1, flights.started.Load())
			require.EqualValues(t, 1, held.walks.Load())
		})
	}
}

// Once Git has completed, an explicit answer deadline applies to the waiter,
// including when its parent context has no deadline of its own.
func TestDetectSingleFlightExplicitDeadlineKeepsFileEvidence(t *testing.T) {
	f := newBudgetDetectFixture(t)
	held := newHeldImpact()
	stubDetectImpact(t, held.walk)
	var released sync.Once
	release := func() { released.Do(func() { close(held.release) }) }
	t.Cleanup(release)

	flights := &f.server.detectFlights
	abandoned := AbandonedToolCalls()
	leader := startDetect(f.server, t.Context(), nil)
	held.awaitEntered(t)
	answerBy := time.Now().Add(1500 * time.Millisecond)
	joiner := startDetect(f.server, t.Context(), map[string]any{
		"answer_deadline": answerBy.Format(time.RFC3339Nano),
	})
	waitUntil(t, "the explicit-deadline waiter", func() bool { return flights.coalesced.Load() == 1 })
	partial := lifecycleResultPayload(t, receiveDetect(t, joiner).result)
	require.Equal(t, true, partial["coalesced"])
	require.Equal(t, false, partial["complete"])
	require.NotEmpty(t, partial["changed_files"])
	require.NotContains(t, partial, "files_pending")
	require.Contains(t, partial, "timings_ms")
	require.Equal(t, abandoned, AbandonedToolCalls())
	require.Zero(t, held.finished.Load(), "the short waiter canceled the shared worker")
	release()
	full := lifecycleResultPayload(t, receiveDetect(t, leader).result)
	require.Equal(t, false, full["truncated"])
	require.EqualValues(t, 1, held.walks.Load())
}

// Cancellation has been observed, but the worker still owns the key until
// its real exit. A retry can wait for the drain without joining its result.
func TestDetectSingleFlightRetryDuringDrain(t *testing.T) {
	f := newBudgetDetectFixture(t)
	entered := make(chan struct{})
	canceled := make(chan struct{})
	allowExit := make(chan struct{})
	var released sync.Once
	release := func() { released.Do(func() { close(allowExit) }) }
	var calls atomic.Int32
	stubDetectImpact(t, func(ctx context.Context, reader graph.Reader, ids []string, communities *analysis.CommunityResult, processes *analysis.ProcessResult) *analysis.ImpactResult {
		if calls.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-allowExit
		}
		return analysis.AnalyzeImpactContext(ctx, reader, ids, communities, processes)
	})
	t.Cleanup(release)
	waitFor := func(ch <-chan struct{}, event string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", event)
		}
	}

	flights := &f.server.detectFlights
	abandoned := AbandonedToolCalls()
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	first := startDetect(f.server, firstCtx, nil)
	waitFor(entered, "the first walk")
	cancelFirst()
	require.Contains(t, toolText(receiveDetect(t, first).result), context.Canceled.Error())
	waitFor(canceled, "the first walk to enter drain")

	retryCtx, cancelRetry := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelRetry()
	retry := startDetect(f.server, retryCtx, nil)
	partial := lifecycleResultPayload(t, receiveDetect(t, retry).result)
	require.Equal(t, false, partial["complete"])
	require.NotEmpty(t, partial["changed_files"])
	require.NotContains(t, partial, "coalesced")
	require.EqualValues(t, 1, calls.Load(), "started a second walk before the first exited")
	require.EqualValues(t, 1, flights.started.Load())
	require.Zero(t, flights.coalesced.Load(), "retry joined a canceled computation")
	require.Equal(t, abandoned, AbandonedToolCalls())

	release()
	waitUntil(t, "the draining registry entry to clear", func() bool { return flights.size() == 0 })
	full := lifecycleResultPayload(t, receiveDetect(t, startDetect(f.server, t.Context(), nil)).result)
	require.NotEmpty(t, full["changed_symbols"])
	require.NotContains(t, full, "coalesced")
	require.EqualValues(t, 2, calls.Load())
	require.Zero(t, flights.size())
}
