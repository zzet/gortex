package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// schedulerProbe drives a coordinator whose captures and job bodies are
// fakes: a capture names one target per actor and key, a job records its
// start, waits on its key's gate and ends with the outcome the test chose.
type schedulerProbe struct {
	t         *testing.T
	f         *contractWorkerFixture
	c         *ContractAnalysisCoordinator
	mu        sync.Mutex
	starts    []string
	triggers  []string
	startedAt []time.Time
	ends      []time.Time
	gates     map[string]chan struct{}
	running   map[string]int
	// maxActor is the most jobs one actor ran at once, maxAll across all.
	maxActor, all, maxAll int
	jobs                  map[string]int
	// outcome chooses each job's end by key and the key's job count.
	outcome func(key string, n int) string
	// captureErr, when set, refuses a key's capture.
	captureErr func(key string, n int) error
	captures   map[string]int
	releases   atomic.Int64
	// inputs is what a primary actor's recapture finds, by repo.
	inputs map[string]string
}

func newSchedulerProbe(t *testing.T, adjust func(*ContractAnalysisCoordinatorOptions)) *schedulerProbe {
	t.Helper()
	p := &schedulerProbe{t: t, f: newContractWorkerFixture(t), gates: make(map[string]chan struct{}), running: make(map[string]int), jobs: make(map[string]int), captures: make(map[string]int), inputs: make(map[string]string)}
	options := ContractAnalysisCoordinatorOptions{Store: p.f.store, Leases: p.f.leases, Registry: p.f.registry, Config: p.f.cfg, Capture: p.capture, Yield: func(ctx context.Context) error { return ctx.Err() }}
	if adjust != nil {
		adjust(&options)
	}
	c, err := NewContractAnalysisCoordinator(options)
	require.NoError(t, err)
	c.run = p.run
	p.c = c
	t.Cleanup(func() {
		p.mu.Lock()
		for key, gate := range p.gates {
			select {
			case <-gate:
			default:
				close(gate)
			}
			delete(p.gates, key)
		}
		p.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		require.NoError(t, c.CloseContext(ctx))
	})
	return p
}

// schedulerInputs is a cohort's accepted inputs at key.
func schedulerInputs(repos []string, key string) *graphview.SelectedContractInputs {
	witnesses := make([]graph.ContractInputWitness, 0, len(repos))
	for _, repo := range repos {
		witnesses = append(witnesses, graph.ContractInputWitness{State: graph.ContractInputState{RepoPrefix: repo, InputVersion: "scheduler-v", InputFingerprint: key, Accepted: true}, Found: true})
	}
	return &graphview.SelectedContractInputs{State: graph.ContractInputState{RepoPrefix: repos[0], InputVersion: "scheduler-v", InputFingerprint: key, Accepted: true}, Witnesses: witnesses}
}

func (p *schedulerProbe) capture(ctx context.Context, source *ContractCaptureSource, inputs *graphview.SelectedContractInputs, repo, checkout string) (ContractFollowupSnapshot, []ContractFollowupTarget, error) {
	defer source.Release()
	label := repo + "/" + checkout + "@" + inputs.State.InputFingerprint
	p.mu.Lock()
	p.captures[label]++
	n, refuse := p.captures[label], p.captureErr
	p.mu.Unlock()
	if refuse != nil {
		if err := refuse(label, n); err != nil {
			return ContractFollowupSnapshot{}, nil, err
		}
	}
	key := graph.ContractAttachmentKey{RepoPrefix: repo, CheckoutID: checkout, InputVersion: "scheduler-v", InputFingerprint: label}
	snapshot := ContractFollowupSnapshot{Key: key, Core: p.f.store, Inputs: inputs.Witnesses, Release: func() { p.releases.Add(1) }}
	return snapshot, []ContractFollowupTarget{{Key: key, Catalog: p.f.store}}, ctx.Err()
}

func (p *schedulerProbe) gate(label string) chan struct{} {
	gate := p.gates[label]
	if gate == nil {
		gate = make(chan struct{})
		close(gate)
		p.gates[label] = gate
	}
	return gate
}

// hold makes the jobs at label wait until release(label).
func (p *schedulerProbe) hold(label string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gates[label] = make(chan struct{})
}

func (p *schedulerProbe) release(label string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if gate := p.gates[label]; gate != nil {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}
}

func (p *schedulerProbe) run(job *contractAnalysisJob) string {
	label := job.snapshot.Key.InputFingerprint
	// The actor is the job's checkout and cohort, whichever repository
	// the request selected.
	actor := job.snapshot.Key.CheckoutID + "|"
	for _, witness := range job.snapshot.Inputs {
		actor += witness.State.RepoPrefix + ","
	}
	defer job.snapshot.Release()
	p.mu.Lock()
	p.starts = append(p.starts, label)
	p.triggers = append(p.triggers, job.trigger)
	p.startedAt = append(p.startedAt, time.Now())
	p.running[actor]++
	p.maxActor = max(p.maxActor, p.running[actor])
	p.all++
	p.maxAll = max(p.maxAll, p.all)
	p.jobs[label]++
	n := p.jobs[label]
	gate := p.gate(label)
	outcome := p.outcome
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running[actor]--
		p.all--
		p.ends = append(p.ends, time.Now())
		p.mu.Unlock()
	}()
	select {
	case <-gate:
	case <-p.c.ctx.Done():
		return viewmetrics.ContractJobPreempted
	}
	if outcome == nil {
		return viewmetrics.ContractJobPublished
	}
	return outcome(label, n)
}

func (p *schedulerProbe) started() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.starts...)
}

func (p *schedulerProbe) waitStarts(n int) []string {
	p.t.Helper()
	require.Eventually(p.t, func() bool { return len(p.started()) >= n }, 10*time.Second, time.Millisecond, "starts: %v", p.started())
	return p.started()
}

func (p *schedulerProbe) schedule(checkout string, repos []string, selected, key string) ContractScheduleResult {
	p.t.Helper()
	result, err := p.c.Schedule(p.t.Context(), ContractScheduleRequest{Actor: NewContractActor(checkout, repos), Key: graph.ContractAttachmentKey{RepoPrefix: selected, CheckoutID: checkout}, Inputs: schedulerInputs(repos, key), Epoch: p.c.InputEpoch()})
	require.NoError(p.t, err)
	return result
}

func (p *schedulerProbe) wait(result ContractScheduleResult) ContractActorStatus {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 30*time.Second)
	defer cancel()
	status, err := p.c.WaitActor(ctx, result.Actor, result.ArrivalSeq)
	require.NoError(p.t, err)
	return status
}

func scheduleWithCaptureBlocked(t *testing.T, record func(time.Duration)) {
	t.Helper()
	blocked := make(chan struct{})
	entered := make(chan struct{}, 64)
	p := newSchedulerProbe(t, nil)
	p.c.options.Capture = func(ctx context.Context, source *ContractCaptureSource, inputs *graphview.SelectedContractInputs, repo, checkout string) (ContractFollowupSnapshot, []ContractFollowupTarget, error) {
		entered <- struct{}{}
		select {
		case <-blocked:
		case <-ctx.Done():
		}
		return p.capture(ctx, source, inputs, repo, checkout)
	}
	defer close(blocked)
	scheduled := make(chan error, 1)
	go func() {
		_, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: NewContractActor("", []string{"a"}), Key: graph.ContractAttachmentKey{RepoPrefix: "a"}, Inputs: schedulerInputs([]string{"a"}, "k0")})
		scheduled <- err
	}()
	select {
	case err := <-scheduled:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a request waited on its own capture")
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first capture never started")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			var start time.Time
			if record != nil {
				start = time.Now()
			}
			_, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: NewContractActor("", []string{fmt.Sprintf("b%d", i%4)}), Key: graph.ContractAttachmentKey{RepoPrefix: "b"}, Inputs: schedulerInputs([]string{fmt.Sprintf("b%d", i%4)}, fmt.Sprintf("k%d", i))})
			if record != nil {
				record(time.Since(start))
			}
			if err != nil && !errors.Is(err, ErrContractQueueFull) {
				t.Error(err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a request waited on a blocked capture")
	}
}

// recoverPanicPin schedules an actor whose first job panics and pins what
// the recovery leaves: the panic counted, its waiter served, every
// captured snapshot released exactly once, the actor schedulable, and Close.
func recoverPanicPin(t *testing.T, p *schedulerProbe, checkout string, source *ContractCaptureSource, observeServed func()) {
	t.Helper()
	panics := contractCounter("views_contract_analysis_jobs_total{mode=cold,outcome=panic}")
	first, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: NewContractActor(checkout, []string{"r"}), Key: graph.ContractAttachmentKey{RepoPrefix: "r", CheckoutID: checkout}, Inputs: schedulerInputs([]string{"r"}, "k1"), Source: source})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	status, err := p.c.WaitActor(ctx, first.Actor, first.ArrivalSeq)
	require.NoError(t, err)
	require.Equal(t, ContractActorPanic, status.Result)
	if observeServed != nil {
		observeServed()
	}
	require.Equal(t, panics+1, contractCounter("views_contract_analysis_jobs_total{mode=cold,outcome=panic}"))
	if checkout == "" {
		// The one retry publishes the same key.
		require.Eventually(t, func() bool {
			s, _ := p.c.WaitActor(ctx, first.Actor, first.ArrivalSeq)
			return s.Result == ContractActorPublished
		}, 10*time.Second, 10*time.Millisecond)
	}
	later, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: first.Actor, Key: graph.ContractAttachmentKey{RepoPrefix: "r", CheckoutID: checkout}, Inputs: schedulerInputs([]string{"r"}, "k2"), Source: &ContractCaptureSource{}})
	require.NoError(t, err)
	require.Equal(t, ContractActorPublished, p.wait(later).Result, "the actor stays schedulable")
	p.mu.Lock()
	captured := 0
	for _, n := range p.captures {
		captured += n
	}
	p.mu.Unlock()
	require.EqualValues(t, captured, p.releases.Load(), "every captured snapshot is released exactly once")
	closed := make(chan error, 1)
	go func() { closed <- p.c.CloseContext(t.Context()) }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("close did not return after a panic")
	}
}
