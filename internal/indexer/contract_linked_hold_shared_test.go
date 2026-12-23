package indexer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// linkedHoldProbe is a scheduler probe on a fake clock with a fake demand
// signal: busy is work in flight, calls the sequence that moves as a tool
// call starts or ends. Its linked actors reacquire their inputs at the key
// they were scheduled at, so a held actor that dropped its source still
// starts.
type linkedHoldProbe struct {
	*schedulerProbe
	base       time.Time
	clock      atomic.Int64
	busy       atomic.Bool
	calls      atomic.Uint64
	samples    atomic.Int64
	sampled    chan struct{}
	reacquired atomic.Int64
	released   atomic.Int64
}

func newLinkedHoldProbe(t *testing.T, policy ContractLinkedPolicy, adjust func(*ContractAnalysisCoordinatorOptions)) *linkedHoldProbe {
	t.Helper()
	h := &linkedHoldProbe{base: time.Unix(1_000_000, 0), sampled: make(chan struct{}, 64)}
	h.schedulerProbe = newSchedulerProbe(t, func(options *ContractAnalysisCoordinatorOptions) {
		options.Now = h.now
		options.LinkedPolicy = policy
		options.Demand = func() (bool, uint64) {
			h.samples.Add(1)
			select {
			case h.sampled <- struct{}{}:
			default:
			}
			return h.busy.Load(), h.calls.Load()
		}
		options.LinkedInputs = func(ctx context.Context, actor ContractActor, repo string) (*graphview.SelectedContractInputs, *ContractCaptureSource, error) {
			h.reacquired.Add(1)
			h.c.mu.Lock()
			key := h.c.actors[actor].want.inputs.State.InputFingerprint
			h.c.mu.Unlock()
			return linkedProbeInputs(actor.Checkout, actor.Repos(), key), &ContractCaptureSource{onRelease: func() { h.released.Add(1) }}, ctx.Err()
		}
		if adjust != nil {
			adjust(options)
		}
	})
	return h
}

func (h *linkedHoldProbe) now() time.Time { return h.base.Add(time.Duration(h.clock.Load())) }

func (h *linkedHoldProbe) advance(d time.Duration) { h.clock.Add(int64(d)) }

// call is a tool call that starts and ends between two demand samples.
func (h *linkedHoldProbe) call() { h.calls.Add(2) }

func linkedProbeInputs(checkout string, repos []string, key string) *graphview.SelectedContractInputs {
	inputs := schedulerInputs(repos, key)
	inputs.State.CheckoutID = checkout
	return inputs
}

// scheduleLinked asks for checkout's actor over repo at key with a source
// of its own, as a worktree request does.
func (h *linkedHoldProbe) scheduleLinked(ctx context.Context, checkout, repo, key string, strict bool) ContractScheduleResult {
	h.t.Helper()
	result, err := h.c.Schedule(ctx, h.linkedRequest(checkout, repo, key, strict))
	require.NoError(h.t, err)
	return result
}

func (h *linkedHoldProbe) linkedRequest(checkout, repo, key string, strict bool) ContractScheduleRequest {
	return ContractScheduleRequest{Actor: NewContractActor(checkout, []string{repo}), Key: graph.ContractAttachmentKey{RepoPrefix: repo, CheckoutID: checkout}, Inputs: linkedProbeInputs(checkout, []string{repo}, key), Source: &ContractCaptureSource{onRelease: func() { h.released.Add(1) }}, Epoch: h.c.InputEpoch(), Strict: strict}
}

// settle has repo's dispatcher run one whole evaluation that started after
// the call: it consumes one signal, then a second one only once that
// evaluation has finished and it waits again.
func (h *linkedHoldProbe) settle(repo string) {
	h.t.Helper()
	h.c.mu.Lock()
	ring := h.c.rings[repo]
	h.c.mu.Unlock()
	require.NotNil(h.t, ring)
	for range 2 {
		ring.signal()
		require.Eventually(h.t, func() bool { return len(ring.wake) == 0 }, 10*time.Second, time.Millisecond)
	}
}

func (h *linkedHoldProbe) triggered() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.triggers...)
}

// held reports whether actor waits in its queue, held by its linked policy
// now.
func (h *linkedHoldProbe) held(actor ContractActor) bool {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	a := h.c.actors[actor]
	return a != nil && a.state == contractActorQueued && a.held && h.c.linkedHeldLocked(a, h.c.now())
}

// wake signals repo's dispatcher.
func (h *linkedHoldProbe) wake(repo string) {
	h.c.mu.Lock()
	ring := h.c.rings[repo]
	h.c.mu.Unlock()
	ring.signal()
}

// slotWaiters is how many dispatchers wait for a job slot.
func (h *linkedHoldProbe) slotWaiters() int {
	h.c.slots.mu.Lock()
	defer h.c.slots.mu.Unlock()
	return len(h.c.slots.waiters)
}

// parkedYield calls a job's yield on its own goroutine with demand on and
// reports whether it was still parked after several more demand samples.
func (h *linkedHoldProbe) parkedYield(job *contractAnalysisJob) (returned chan error, parked bool) {
	for len(h.sampled) > 0 {
		<-h.sampled
	}
	h.busy.Store(true)
	returned = make(chan error, 1)
	go func() { returned <- job.yield(context.Background()) }()
	for range 4 {
		select {
		case <-h.sampled:
		case <-returned:
			return returned, false
		case <-time.After(10 * time.Second):
			return returned, false
		}
	}
	select {
	case <-returned:
		return returned, false
	default:
		return returned, true
	}
}
