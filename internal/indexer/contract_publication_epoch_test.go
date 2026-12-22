//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestContractSchedulerEqualAcceptanceTimesKeepPublicationOrderAndFences(t *testing.T) {
	for _, mode := range []string{"latest-repository", "relevant-input-fences"} {
		t.Run(mode, func(t *testing.T) {
			p := newSchedulerProbe(t, nil)
			// Model a clock tick shared by distinct real notifications. Do not
			// sleep or require the host clock to advance between publications.
			stamp := time.Unix(1700000000, 0)
			publish := func(repo string) {
				p.c.Published(t.Context(), repo, "")
				p.c.mu.Lock()
				p.c.acceptedAt[repo] = stamp
				p.c.mu.Unlock()
			}
			publish("repo-b")
			publish("repo-a")
			var validations atomic.Int64
			var reject atomic.Bool
			capture := p.c.options.Capture
			p.c.options.Capture = func(ctx context.Context, source *ContractCaptureSource, inputs *graphview.SelectedContractInputs, repo, checkout string) (ContractFollowupSnapshot, []ContractFollowupTarget, error) {
				snapshot, targets, err := capture(ctx, source, inputs, repo, checkout)
				snapshot.inputsCurrent = func(context.Context) error {
					validations.Add(1)
					if reject.Load() {
						return graph.ErrContractProjectionStale
					}
					return nil
				}
				return snapshot, targets, err
			}
			jobs := make(chan *contractAnalysisJob, 1)
			resume := make(chan struct{})
			defer close(resume)
			p.c.run = func(job *contractAnalysisJob) string {
				defer job.snapshot.Release()
				select {
				case jobs <- job:
				case <-p.c.ctx.Done():
					return viewmetrics.ContractJobPreempted
				}
				select {
				case <-resume:
				case <-p.c.ctx.Done():
				}
				return viewmetrics.ContractJobPublished
			}
			repos := []string{"repo-a", "repo-b"}
			actor := NewContractActor("", repos)
			_, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: actor, Key: graph.ContractAttachmentKey{RepoPrefix: "repo-b"}, Inputs: schedulerInputs(repos, "same"), Epoch: p.c.InputEpoch()})
			require.NoError(t, err)
			var job *contractAnalysisJob
			select {
			case job = <-jobs:
			case <-time.After(time.Minute):
				t.Fatal("scheduler never dispatched")
			}
			if mode == "latest-repository" {
				require.Equal(t, []string{"repo-a"}, job.priorityRepos, "publication order wins over equal timestamps and the selected repository")
				return
			}
			require.NoError(t, job.backgroundCurrent(t.Context()))
			publish("outside-cohort")
			require.NoError(t, job.backgroundCurrent(t.Context()))
			require.Zero(t, validations.Load(), "unchanged and unrelated notifications do not reread the cohort")
			for expected := int64(1); expected <= 2; expected++ {
				publish("repo-a")
				require.NoError(t, job.backgroundCurrent(t.Context()))
				require.Equal(t, expected, validations.Load(), "each relevant notification is observed despite an identical timestamp")
				require.NoError(t, job.backgroundCurrent(t.Context()))
				require.Equal(t, expected, validations.Load(), "a validated epoch is not reread")
			}
			reject.Store(true)
			publish("repo-b")
			require.ErrorIs(t, job.backgroundCurrent(t.Context()), errContractJobKeyMoved, "the full input fence still refuses a real stale input")
			require.EqualValues(t, 3, validations.Load())
		})
	}
}

// A request that asks again for the running job's key, after another key
// came and went, keeps the job's background work; only a different wanted
// key supersedes it.
func TestContractSchedulerBackgroundCurrentComparesWantedKey(t *testing.T) {
	p := newSchedulerProbe(t, nil)
	jobs := make(chan *contractAnalysisJob, 1)
	resume := make(chan struct{})
	defer close(resume)
	p.c.run = func(job *contractAnalysisJob) string {
		defer job.snapshot.Release()
		select {
		case jobs <- job:
		case <-p.c.ctx.Done():
			return viewmetrics.ContractJobPreempted
		}
		select {
		case <-resume:
		case <-p.c.ctx.Done():
		}
		return viewmetrics.ContractJobPreempted
	}
	repos := []string{"repo-a", "repo-b"}
	actor := NewContractActor("", repos)
	schedule := func(key string) uint64 {
		t.Helper()
		result, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: actor, Key: graph.ContractAttachmentKey{RepoPrefix: "repo-a"}, Inputs: schedulerInputs(repos, key), Epoch: p.c.InputEpoch()})
		require.NoError(t, err)
		return result.ArrivalSeq
	}
	first := schedule("first")
	var job *contractAnalysisJob
	select {
	case job = <-jobs:
	case <-time.After(time.Minute):
		t.Fatal("scheduler never dispatched")
	}
	require.NoError(t, job.backgroundCurrent(t.Context()))
	schedule("other")
	again := schedule("first")
	require.Greater(t, again, first, "the returning key is asked for at a newer seq")
	require.NoError(t, job.backgroundCurrent(t.Context()), "the running job's key is wanted again")
	schedule("other")
	require.ErrorIs(t, job.backgroundCurrent(t.Context()), errContractJobKeyMoved, "a different wanted key supersedes the job")
}

// A request that returns to the running job's key after another key came and
// went (want: same, other, same) asks at a newer seq. The running job's
// publication answers it: its waiter sees Published at its own seq, and the
// actor does not run the same key a second time.
func TestContractSchedulerReturningKeyAcceptsTheRunningPublication(t *testing.T) {
	p := newSchedulerProbe(t, nil)
	repos := []string{"repo-a", "repo-b"}
	label := "repo-a/@same"
	p.hold(label)
	first := p.schedule("", repos, "repo-a", "same")
	p.waitStarts(1)
	p.schedule("", repos, "repo-a", "other")
	again := p.schedule("", repos, "repo-a", "same")
	require.Greater(t, again.ArrivalSeq, first.ArrivalSeq, "the returning key is asked for at a newer seq")
	p.release(label)

	require.Equal(t, ContractActorPublished, p.wait(again).Result, "the returning request accepts the running job's publication")
	require.Equal(t, ContractActorPublished, p.wait(first).Result)
	require.Never(t, func() bool { return len(p.started()) > 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"the same key must not run again: %v", p.started())
}

func TestContractSchedulerReturningLinkedSourceReleased(t *testing.T) {
	for _, mode := range []string{"published", "job-noop", "capture-noop"} {
		t.Run(mode, func(t *testing.T) {
			p := newSchedulerProbe(t, nil)
			entered := make(chan struct{})
			resume := make(chan struct{})
			var calls atomic.Int64
			capture := p.c.options.Capture
			p.c.options.Capture = func(ctx context.Context, source *ContractCaptureSource, inputs *graphview.SelectedContractInputs, repo, checkout string) (ContractFollowupSnapshot, []ContractFollowupTarget, error) {
				if calls.Add(1) == 1 {
					close(entered)
					select {
					case <-resume:
					case <-ctx.Done():
						return ContractFollowupSnapshot{}, nil, ctx.Err()
					}
				}
				if mode == "capture-noop" {
					return ContractFollowupSnapshot{}, nil, nil
				}
				return capture(ctx, source, inputs, repo, checkout)
			}
			if mode == "job-noop" {
				p.outcome = func(string, int) string { return "" }
			}
			first := scheduleLinkedProbe(t, p, "same", &ContractCaptureSource{})
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("capture did not start")
			}
			scheduleLinkedProbe(t, p, "other", &ContractCaptureSource{})
			released := make(chan struct{})
			again := scheduleLinkedProbe(t, p, "same", &ContractCaptureSource{onRelease: func() {
				// Release must happen outside the scheduler mutex.
				p.c.Status(first.Actor)
				close(released)
			}})
			require.Greater(t, again.ArrivalSeq, first.ArrivalSeq)
			close(resume)
			require.Equal(t, ContractActorPublished, p.wait(again).Result)
			select {
			case <-released:
			case <-time.After(10 * time.Second):
				t.Fatal("returning source was not released")
			}
			p.c.mu.Lock()
			a := p.c.actors[first.Actor]
			running, queued, source := a.running.seq, len(a.ring.queue), a.want.source
			p.c.mu.Unlock()
			require.Zero(t, running)
			require.Zero(t, queued)
			require.Nil(t, source)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}
