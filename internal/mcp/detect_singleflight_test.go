//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

// Single-flight of identical detect_changes calls (#1070). These tests share
// the store-backed fixture and seams of detect_budget_test.go and never use
// t.Parallel(): they swap package-level seams, read the process-global
// abandonment counter, and change directory.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// heldImpact is an impact walk that waits for release (or its context) before
// walking, counts its walks, and records when its context ended it.
type heldImpact struct {
	release  chan struct{}
	entered  chan struct{}
	once     sync.Once
	walks    atomic.Int32
	mu       sync.Mutex
	stopped  time.Time
	finished atomic.Int32
}

func newHeldImpact() *heldImpact {
	return &heldImpact{release: make(chan struct{}), entered: make(chan struct{})}
}

func (h *heldImpact) walk(ctx context.Context, reader graph.Reader, ids []string, c *analysis.CommunityResult, p *analysis.ProcessResult) *analysis.ImpactResult {
	h.walks.Add(1)
	h.once.Do(func() { close(h.entered) })
	defer h.finished.Add(1)
	select {
	case <-h.release:
	case <-ctx.Done():
		h.mu.Lock()
		h.stopped = time.Now()
		h.mu.Unlock()
	}
	return analysis.AnalyzeImpactContext(ctx, reader, ids, c, p)
}

func (h *heldImpact) awaitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("detect never reached the impact walk")
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type detectCall struct {
	result *mcpgo.CallToolResult
	err    error
}

// startDetect runs one detect call in its own goroutine.
func startDetect(s *Server, ctx context.Context, args map[string]any) <-chan detectCall {
	out := make(chan detectCall, 1)
	go func() {
		result, err := s.handleDetectChanges(ctx, budgetDetectRequest(args))
		out <- detectCall{result, err}
	}()
	return out
}

func receiveDetect(t *testing.T, ch <-chan detectCall) detectCall {
	t.Helper()
	select {
	case got := <-ch:
		require.NoError(t, got.err)
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("detect call did not return")
		return detectCall{}
	}
}

func TestDetectSingleFlightCoalesces(t *testing.T) {
	f := newBudgetDetectFixture(t)
	held := newHeldImpact()
	stubDetectImpact(t, held.walk)
	flights := &f.server.detectFlights
	started, coalesced := flights.started.Load(), flights.coalesced.Load()

	calls := []<-chan detectCall{startDetect(f.server, context.Background(), nil)}
	held.awaitEntered(t)
	for range 4 {
		calls = append(calls, startDetect(f.server, context.Background(), nil))
	}
	waitUntil(t, "four joiners", func() bool { return flights.coalesced.Load()-coalesced == 4 })
	close(held.release)

	joiners, leaders := 0, 0
	for _, ch := range calls {
		payload := lifecycleResultPayload(t, receiveDetect(t, ch).result)
		require.NotEmpty(t, payload["changed_symbols"])
		if payload["coalesced"] == true {
			joiners++
			require.Contains(t, payload, "coalesced_age_ms")
		} else {
			leaders++
			require.NotContains(t, payload, "coalesced")
			require.NotContains(t, payload, "coalesced_age_ms")
		}
	}
	require.Equal(t, 4, joiners)
	require.Equal(t, 1, leaders)
	require.EqualValues(t, 1, flights.started.Load()-started, "identical calls started more than one computation")
	require.EqualValues(t, 1, held.walks.Load())
	require.Zero(t, flights.size(), "a finished flight stayed registered")
}

func TestDetectSingleFlightScopeIsolation(t *testing.T) {
	t.Run("key fields", func(t *testing.T) {
		base := detectFlightKey{
			session: "*", repoPrefix: "repo", repoRoot: "/repo", scope: "compare",
			baseRef: "main", head: "h1", diff: "d1", generation: "g1",
		}
		variants := map[string]func(*detectFlightKey){
			"scope":         func(k *detectFlightKey) { k.scope = "staged" },
			"base_ref":      func(k *detectFlightKey) { k.baseRef = "release" },
			"repo":          func(k *detectFlightKey) { k.repoPrefix, k.repoRoot = "other", "/other" },
			"checkout":      func(k *detectFlightKey) { k.checkoutID, k.incarnation = "wt-1", "i1" },
			"session scope": func(k *detectFlightKey) { k.session = "repo" },
			"head":          func(k *detectFlightKey) { k.head = "h2" },
			"generation":    func(k *detectFlightKey) { k.generation = "g2" },
			"diff":          func(k *detectFlightKey) { k.diff = "d2" },
			"require_fresh": func(k *detectFlightKey) { k.requireFresh = true },
		}
		var r detectFlightRegistry
		budget := newDetectBudget(context.Background())
		first, leader, draining := r.join(context.Background(), base, budget)
		require.False(t, draining)
		require.True(t, leader)
		keys := map[detectFlightKey]*detectFlight{base: first}
		for name, vary := range variants {
			key := base
			vary(&key)
			flight, leader, draining := r.join(context.Background(), key, budget)
			require.False(t, draining)
			require.True(t, leader, "%s did not start its own computation", name)
			require.NotSame(t, first, flight, name)
			keys[key] = flight
		}
		require.EqualValues(t, 1+len(variants), r.started.Load())
		again, leader, draining := r.join(context.Background(), base, budget)
		require.False(t, draining)
		require.False(t, leader)
		require.Same(t, first, again)
		for key, flight := range keys {
			r.finish(key, flight, nil, nil)
		}
		require.Zero(t, r.size())
	})

	t.Run("calls with different scopes", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		held := newHeldImpact()
		stubDetectImpact(t, held.walk)
		flights := &f.server.detectFlights
		started := flights.started.Load()
		compare := startDetect(f.server, context.Background(), map[string]any{"scope": "compare"})
		all := startDetect(f.server, context.Background(), map[string]any{"scope": "all"})
		waitUntil(t, "both walks", func() bool { return held.walks.Load() == 2 })
		close(held.release)
		for scope, ch := range map[string]<-chan detectCall{"compare": compare, "all": all} {
			payload := lifecycleResultPayload(t, receiveDetect(t, ch).result)
			require.Equal(t, scope, payload["scope"])
			require.NotContains(t, payload, "coalesced")
		}
		require.EqualValues(t, 2, flights.started.Load()-started)
		require.Zero(t, flights.size())
	})
}

func TestDetectSingleFlightJoinerCancel(t *testing.T) {
	t.Run("one joiner leaves", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		held := newHeldImpact()
		stubDetectImpact(t, held.walk)
		flights := &f.server.detectFlights
		coalesced := flights.coalesced.Load()
		leader := startDetect(f.server, context.Background(), nil)
		held.awaitEntered(t)
		joinerCtx, cancelJoiner := context.WithCancel(context.Background())
		defer cancelJoiner()
		joiner := startDetect(f.server, joinerCtx, nil)
		waitUntil(t, "the joiner", func() bool { return flights.coalesced.Load()-coalesced == 1 })

		cancelJoiner()
		got := receiveDetect(t, joiner)
		require.True(t, got.result.IsError)
		require.Contains(t, toolText(got.result), context.Canceled.Error())
		require.Zero(t, held.finished.Load(), "the joiner's cancel stopped the shared walk")

		close(held.release)
		payload := lifecycleResultPayload(t, receiveDetect(t, leader).result)
		require.NotEmpty(t, payload["changed_symbols"])
		require.Zero(t, flights.size())
	})

	t.Run("every waiter leaves", func(t *testing.T) {
		f := newBudgetDetectFixture(t)
		held := newHeldImpact()
		stubDetectImpact(t, held.walk)
		flights := &f.server.detectFlights
		coalesced := flights.coalesced.Load()
		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		defer cancelLeader()
		leader := startDetect(f.server, leaderCtx, nil)
		held.awaitEntered(t)
		joinerCtx, cancelJoiner := context.WithCancel(context.Background())
		defer cancelJoiner()
		joiner := startDetect(f.server, joinerCtx, nil)
		waitUntil(t, "the joiner", func() bool { return flights.coalesced.Load()-coalesced == 1 })

		cancelLeader()
		receiveDetect(t, leader)
		require.Zero(t, held.finished.Load(), "the leader's cancel stopped a walk another caller still waits for")
		lastCancel := time.Now()
		cancelJoiner()
		receiveDetect(t, joiner)
		waitUntil(t, "the shared walk to stop", func() bool { return held.finished.Load() == 1 })
		held.mu.Lock()
		stopped := held.stopped
		held.mu.Unlock()
		require.False(t, stopped.IsZero(), "the walk finished instead of being cancelled")
		require.Less(t, stopped.Sub(lastCancel), 100*time.Millisecond)
		waitUntil(t, "the registry to empty", func() bool { return flights.size() == 0 })
	})
}

// A joiner whose deadline comes before the shared computation finishes
// answers with a labelled partial before its deadline and is not abandoned.
func TestDetectSingleFlightShortJoinerGetsPartial(t *testing.T) {
	f := newBudgetDetectFixture(t)
	held := newHeldImpact()
	stubDetectImpact(t, held.walk)
	flights := &f.server.detectFlights
	coalesced, abandoned := flights.coalesced.Load(), AbandonedToolCalls()
	leader := startDetect(f.server, context.Background(), nil)
	held.awaitEntered(t)

	ctx, cancel := context.WithTimeout(context.Background(), detectSerializeReserve/2+300*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	joiner := startDetect(f.server, ctx, nil)
	waitUntil(t, "the joiner", func() bool { return flights.coalesced.Load()-coalesced == 1 })
	got := receiveDetect(t, joiner)
	require.True(t, time.Now().Before(deadline), "the joiner answered after its deadline")
	payload := lifecycleResultPayload(t, got.result)
	require.Equal(t, true, payload["coalesced"])
	require.Equal(t, false, payload["complete"])
	require.Equal(t, true, payload["lowering_truncated"])
	require.Equal(t, "UNKNOWN", payload["risk"])
	require.Empty(t, payload["changed_symbols"])
	require.Equal(t, abandoned, AbandonedToolCalls())

	close(held.release)
	payload = lifecycleResultPayload(t, receiveDetect(t, leader).result)
	require.NotEmpty(t, payload["changed_symbols"])
	require.Zero(t, flights.size())
}

// A shared computation that panics answers every waiter with an error and
// leaves no entry behind; the daemon keeps running.
func TestDetectSingleFlightPanicIsAnError(t *testing.T) {
	f := newBudgetDetectFixture(t)
	stubDetectImpact(t, func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
		panic("walk exploded")
	})
	got := receiveDetect(t, startDetect(f.server, context.Background(), nil))
	require.True(t, got.result.IsError)
	require.Contains(t, toolText(got.result), "detect computation panicked")
	require.Zero(t, f.server.detectFlights.size())
}

// The shared walk starts from tracked structural symbols only: a changed
// local or parameter must not add its own blast radius.
func TestDetectImpactSeedsSkipBindingsAndUntracked(t *testing.T) {
	seeds := detectImpactSeeds(&analysis.DiffResult{ChangedSymbols: []analysis.ChangedSymbol{
		{ID: "a.go::F", Kind: string(graph.KindFunction)},
		{ID: "a.go::F#param:x", Kind: string(graph.KindParam)},
		{ID: "a.go::F#local:y", Kind: string(graph.KindLocal)},
		{ID: "new.go::G", Kind: string(graph.KindFunction), Untracked: true},
	}})
	require.Equal(t, []string{"a.go::F"}, seeds)
}
