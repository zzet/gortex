//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// refusedByWALPressure is the shape the store returns: wrapped, and matching
// context.DeadlineExceeded as well.
func refusedByWALPressure() error {
	return fmt.Errorf("withdraw generation 7: %w (wal_bytes=2 mark=1): %w",
		store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
}

// scriptedBases is a publisher with its real queue, worker and trigger over
// publications that only a script decides. It lives in a synctest bubble, so
// pauses and build times pass on the fake clock, and the bubble itself fails
// the test if a goroutine outlives the publisher.
type scriptedBases struct {
	p       *InitialBasePublisher
	trigger *DedicatedBaseAdvanceTrigger
	runtime *DedicatedBaseRuntime
	logs    *observer.ObservedLogs
	start   time.Time

	// fail runs on the worker as the build: it may sleep, and its error is the
	// publication's. cold makes every publication a first one.
	fail func(basePublishRequest) error
	cold bool

	mu         sync.Mutex
	attempts   []string
	running    int
	overlapped bool
}

func runScriptedBases(t *testing.T, body func(*testing.T, *scriptedBases)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.DebugLevel)
		b := &scriptedBases{runtime: &DedicatedBaseRuntime{}, logs: logs, start: time.Now()}
		b.p = &InitialBasePublisher{
			lifecycle:   &CheckoutLifecycle{},
			logger:      zap.New(core),
			scheduled:   map[string]struct{}{},
			changed:     make(chan struct{}),
			wake:        make(chan struct{}, 1),
			done:        make(chan struct{}),
			publishHook: b.publish,
		}
		b.p.ctx, b.p.cancel, b.p.release = b.runtime.publicationContext(context.Background())
		b.trigger = &DedicatedBaseAdvanceTrigger{publisher: b.p, logger: b.p.logger, accepted: map[string]string{}}
		b.p.advance = b.trigger
		defer b.p.Close()
		body(t, b)
	})
}

func (b *scriptedBases) publish(_ context.Context, req basePublishRequest) InitialBasePublication {
	b.mu.Lock()
	b.attempts = append(b.attempts, fmt.Sprintf("%s@%s+%s", req.prefix, req.target.CommitOID, time.Since(b.start)))
	generation := int64(len(b.attempts))
	b.running++
	b.overlapped = b.overlapped || b.running > 1
	b.mu.Unlock()

	err := b.fail(req)

	b.mu.Lock()
	b.running--
	b.mu.Unlock()
	out := InitialBasePublication{
		RepoPrefix: req.prefix, GraphID: GraphIDFor(req.prefix),
		Live: req.live, Demanded: req.demand, Advanced: !b.cold, Err: err,
	}
	if err == nil {
		out.GenerationID = generation
	}
	return out
}

// head reports one observed HEAD movement, as the Git watcher does.
func (b *scriptedBases) head(repo, commit string) { b.trigger.HeadChanged(repo, "/"+repo, commit) }

// ran waits until the publisher is idle and lists its attempts as
// repository@commit+time.
func (b *scriptedBases) ran() []string {
	synctest.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.attempts...)
}

// lines lists what the publisher logged at info level and above.
func (b *scriptedBases) lines() []observer.LoggedEntry {
	return b.logs.Filter(func(e observer.LoggedEntry) bool { return e.Level >= zapcore.InfoLevel }).All()
}

// A base update that WAL pressure refuses is repeated for the same commit, on
// a pause that doubles to its cap, until it is published. HEAD does not move
// again, and the whole episode is two log lines.
func TestABaseUpdateIsRetriedUntilWALPressurePasses(t *testing.T) {
	runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
		var pressure atomic.Bool
		pressure.Store(true)
		b.fail = func(basePublishRequest) error {
			if pressure.Load() {
				return refusedByWALPressure()
			}
			return nil
		}
		b.head("repo", "A")
		time.Sleep(30 * time.Minute)
		pressure.Store(false)
		time.Sleep(3 * time.Hour)

		want := []string{
			"repo@A+0s", "repo@A+30s", "repo@A+1m30s", "repo@A+3m30s",
			"repo@A+7m30s", "repo@A+15m30s", "repo@A+25m30s", "repo@A+35m30s",
		}
		require.Equal(t, want, b.ran())

		lines := b.lines()
		require.Len(t, lines, 2, "one line for the first refusal and one for the success")
		require.Equal(t, zapcore.WarnLevel, lines[0].Level)
		require.Equal(t, "daemon: committed base update failed; the dedicated base stays where it was", lines[0].Message)
		require.Equal(t, 30*time.Second, lines[0].ContextMap()["retry_in"])
		require.Equal(t, zapcore.InfoLevel, lines[1].Level)
		require.Equal(t, "daemon: committed base published", lines[1].Message)
		require.EqualValues(t, len(want)-1, lines[1].ContextMap()["retries"])

		// The attempt that succeeded left the trigger's memo.
		b.head("repo", "A")
		require.Equal(t, want, b.ran(), "a repeat of the published commit was published again")
	})
}

// Whatever state the newer commit is in, the older one's retry neither
// replaces it nor follows it.
func TestANewerCommitEndsTheRetryOfAnOlderOne(t *testing.T) {
	refuse := func(commits ...string) func(basePublishRequest) error {
		return func(req basePublishRequest) error {
			for _, commit := range commits {
				if req.target.CommitOID == commit {
					return refusedByWALPressure()
				}
			}
			return nil
		}
	}

	t.Run("it arrives during the pause", func(t *testing.T) {
		runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
			b.fail = refuse("A")
			b.head("repo", "A")
			time.Sleep(10 * time.Second)
			b.head("repo", "B")
			time.Sleep(2 * time.Hour)
			require.Equal(t, []string{"repo@A+0s", "repo@B+10s"}, b.ran())
		})
	})

	t.Run("it is queued while the older one is being built", func(t *testing.T) {
		runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
			refused := refuse("A")
			b.fail = func(req basePublishRequest) error {
				time.Sleep(5 * time.Minute)
				return refused(req)
			}
			b.head("repo", "A")
			time.Sleep(time.Minute)
			b.head("repo", "B")
			time.Sleep(2 * time.Hour)
			require.Equal(t, []string{"repo@A+0s", "repo@B+5m0s"}, b.ran())
		})
	})

	t.Run("it fails for good", func(t *testing.T) {
		runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
			b.fail = func(req basePublishRequest) error {
				if req.target.CommitOID == "B" {
					return syscall.ENOSPC
				}
				return refusedByWALPressure()
			}
			b.head("repo", "A")
			time.Sleep(10 * time.Second)
			b.head("repo", "B")
			time.Sleep(2 * time.Hour)
			require.Equal(t, []string{"repo@A+0s", "repo@B+10s"}, b.ran())
		})
	})

	t.Run("it starts again from the shortest pause", func(t *testing.T) {
		runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
			b.fail = refuse("A", "B")
			b.head("repo", "A")
			time.Sleep(2 * time.Minute)
			b.head("repo", "B")
			time.Sleep(2 * time.Minute)
			require.Equal(t, []string{
				"repo@A+0s", "repo@A+30s", "repo@A+1m30s",
				"repo@B+2m0s", "repo@B+2m30s", "repo@B+3m30s",
			}, b.ran())
		})
	})

	// HEAD going back to the commit the base describes is dropped as a repeat
	// and queues nothing, so it has to end the retry by itself.
	t.Run("HEAD returns to the published commit during the pause", func(t *testing.T) {
		runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
			b.fail = refuse("B")
			b.head("repo", "P")
			time.Sleep(time.Minute)
			b.head("repo", "B")
			time.Sleep(10 * time.Second)
			b.head("repo", "P")
			time.Sleep(2 * time.Hour)
			require.Equal(t, []string{"repo@P+0s", "repo@B+1m0s"}, b.ran())
		})
	})

	t.Run("HEAD returns to the published commit during the build", func(t *testing.T) {
		runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
			refused := refuse("B")
			b.fail = func(req basePublishRequest) error {
				if req.target.CommitOID == "B" {
					time.Sleep(5 * time.Minute)
				}
				return refused(req)
			}
			b.head("repo", "P")
			time.Sleep(time.Minute)
			b.head("repo", "B")
			time.Sleep(time.Minute)
			b.head("repo", "P")
			time.Sleep(2 * time.Hour)
			require.Equal(t, []string{"repo@P+0s", "repo@B+1m0s"}, b.ran())
		})
	})
}

// A consumer's request names no commit: it publishes whatever the checkout row
// holds, which can be the older tree. It may run during the pause, but it must
// not end the retry of the commit the watcher observed, refused or not.
func TestAConsumersRequestDoesNotEndABaseUpdateRetry(t *testing.T) {
	for name, demandErr := range map[string]error{"published": nil, "refused": refusedByWALPressure()} {
		t.Run(name, func(t *testing.T) {
			runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
				var refusals atomic.Int32
				b.fail = func(req basePublishRequest) error {
					if req.demand {
						return demandErr
					}
					if refusals.Add(1) == 1 {
						return refusedByWALPressure()
					}
					return nil
				}
				b.p.BeginDraining()
				b.head("repo", "A")
				time.Sleep(10 * time.Second)
				require.True(t, b.p.RequestBase("repo"))
				time.Sleep(2 * time.Hour)
				require.Equal(t, []string{"repo@A+0s", "repo@+10s", "repo@A+30s"}, b.ran())
			})
		})
	}
}

// Both stops end a waiting retry and the worker that holds its timer: Close,
// and the daemon's route, which only closes publisher admission.
func TestShutdownEndsABaseUpdateRetry(t *testing.T) {
	stops := map[string]func(*scriptedBases){
		"close":           func(b *scriptedBases) { b.p.Close() },
		"admission close": func(b *scriptedBases) { <-b.runtime.CloseDedicatedBaseAdmission() },
	}
	builds := map[string]time.Duration{"during the pause": 0, "during the build": 5 * time.Minute}
	for stopName, stop := range stops {
		for buildName, build := range builds {
			t.Run(stopName+" "+buildName, func(t *testing.T) {
				runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
					b.fail = func(basePublishRequest) error {
						time.Sleep(build)
						return refusedByWALPressure()
					}
					b.head("repo", "A")
					time.Sleep(10 * time.Second)
					stop(b)
					time.Sleep(build)
					synctest.Wait()
					select {
					case <-b.p.done:
					default:
						t.Fatal("the worker outlived the publisher")
					}
					b.head("repo", "B")
					time.Sleep(2 * time.Hour)
					require.Equal(t, []string{"repo@A+0s"}, b.ran())
					require.Zero(t, b.p.Pending())

					failed := b.logs.FilterMessageSnippet("committed base update failed").All()
					require.Len(t, failed, 1)
					_, promised := failed[0].ContextMap()["retry_in"]
					require.Equal(t, build == 0, promised, "a refusal after the stop must not announce a retry")
				})
			})
		}
	}
}

// A retry is one more request in the one queue: it waits for the build in
// progress and for what was queued before its pause ended.
func TestABaseUpdateRetryNeverRunsBesideAnotherBuild(t *testing.T) {
	runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
		var refusals atomic.Int32
		b.fail = func(req basePublishRequest) error {
			if req.prefix == "slow" {
				time.Sleep(20 * time.Minute)
				return nil
			}
			time.Sleep(time.Minute)
			if req.prefix == "repo" && refusals.Add(1) <= 2 {
				return refusedByWALPressure()
			}
			return nil
		}
		b.head("repo", "A")
		b.head("slow", "S")
		time.Sleep(10 * time.Minute)
		b.head("other", "O")
		time.Sleep(2 * time.Hour)

		require.Equal(t, []string{
			"repo@A+0s",
			"slow@S+1m0s",   // the pause of repo ends at 1m30s, inside this build
			"other@O+21m0s", // queued at 10m
			"repo@A+22m0s",  // refused again, and its pause is now a minute
			"repo@A+24m0s",
		}, b.ran())
		require.False(t, b.overlapped, "two committed bases were built at once")
	})
}

// Startup counts a refused update as attempted: no join waits for the pause.
// The retry is counted when it is queued, so the joins stay exact around it.
func TestNoJoinWaitsForABaseUpdateRetry(t *testing.T) {
	runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
		var attempts atomic.Int32
		b.fail = func(basePublishRequest) error {
			if attempts.Add(1) == 1 {
				return refusedByWALPressure()
			}
			time.Sleep(5 * time.Minute)
			return nil
		}
		joinAll := func() {
			t.Helper()
			require.NoError(t, b.p.JoinFirstCopyAttempts(t.Context()))
			require.NoError(t, b.p.Wait(t.Context()))
			require.Zero(t, b.p.Pending())
		}
		b.p.Schedule("repo")
		b.p.BeginDraining()

		outcomes, err := b.p.JoinScheduled(t.Context())
		require.NoError(t, err)
		require.Len(t, outcomes, 1)
		require.ErrorIs(t, outcomes[0].Err, store_sqlite.ErrWarmupWALPressure)
		require.Equal(t, 30*time.Second, outcomes[0].RetryIn)
		joinAll()
		require.Zero(t, time.Since(b.start), "a startup join waited for a retry pause")

		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, 1, b.p.Pending(), "a retry being built is not counted")
		joinAll()
		require.Equal(t, 30*time.Second+5*time.Minute, time.Since(b.start), "Wait did not join the running retry")

		require.Equal(t, []string{"repo@+0s", "repo@+30s"}, b.ran())
		outcomes = b.p.Outcomes()
		require.Len(t, outcomes, 2)
		require.NoError(t, outcomes[1].Err)
		require.Equal(t, 1, outcomes[1].Retries)
	})
}

// Everything but an update under WAL pressure is attempted once: the next
// commit, the consumer without a base or the transfer's recovery asks again.
func TestOnlyABaseUpdateUnderWALPressureIsRetried(t *testing.T) {
	live := func(_ context.Context, b *scriptedBases) { b.head("repo", "A") }
	for name, tc := range map[string]struct {
		err     error
		cold    bool
		request func(context.Context, *scriptedBases)
		message string
	}{
		"a full disk": {
			err: fmt.Errorf("indexer: persist bulk graph batch: %w", syscall.ENOSPC), request: live,
			message: "daemon: committed base update failed; the dedicated base stays where it was",
		},
		"a deadline that is not WAL pressure": {
			err: context.DeadlineExceeded, request: live,
			message: "daemon: committed base update failed; the dedicated base stays where it was",
		},
		"a first publication": {
			err: refusedByWALPressure(), cold: true, request: live,
			message: "daemon: committed base publication failed; the dedicated base stays where it was",
		},
		"a bare-owner transfer": {
			err: refusedByWALPressure(),
			request: func(ctx context.Context, b *scriptedBases) {
				b.p.publishBareOwner(ctx, basePublishRequest{prefix: "repo", recovery: &bareOwnerFence{}})
			},
			message: "daemon: committed base update failed; the dedicated base stays where it was",
		},
	} {
		t.Run(name, func(t *testing.T) {
			runScriptedBases(t, func(t *testing.T, b *scriptedBases) {
				b.cold = tc.cold
				b.fail = func(basePublishRequest) error { return tc.err }
				tc.request(t.Context(), b)
				time.Sleep(2 * time.Hour)
				require.Len(t, b.ran(), 1)

				outcomes := b.p.Outcomes()
				require.Len(t, outcomes, 1)
				require.Zero(t, outcomes[0].RetryIn)
				lines := b.lines()
				require.Len(t, lines, 1)
				require.Equal(t, zapcore.WarnLevel, lines[0].Level)
				require.Equal(t, tc.message, lines[0].Message)
			})
		})
	}
}

// The acceptance case on a real store: the Git watcher reports a commit once,
// that update is refused, and the base still reaches the commit without a
// second report. Only the refusal is scripted; the retry publishes for real.
func TestARefusedBaseUpdateReachesTheCommitWithoutAnotherHeadMovement(t *testing.T) {
	f := newAdvanceFixture(t, "wal-pressure")
	published := make(chan InitialBasePublication, 8)
	var refused atomic.Bool
	f.publisher.publishHook = func(ctx context.Context, req basePublishRequest) InitialBasePublication {
		if req.prefix != f.prefix {
			return f.publisher.publish(ctx, req)
		}
		if refused.CompareAndSwap(false, true) {
			return InitialBasePublication{RepoPrefix: req.prefix, GraphID: f.graphID, Live: req.live,
				Advanced: true, Err: refusedByWALPressure()}
		}
		out := f.publisher.publish(ctx, req)
		published <- out
		return out
	}

	sha := f.commit(t, "pressed.go", "package a\n\nfunc Pressed() {}\n", "refused at first")
	f.reconcileAndWait(t)
	require.True(t, refused.Load(), "the watcher queued no update")
	require.Equal(t, f.baseGen, f.activeGeneration(t), "a refused update moved the base")

	// End the pause instead of waiting it out.
	f.publisher.mu.Lock()
	retry, waiting := f.publisher.retries[f.prefix]
	if waiting {
		retry.due = time.Now()
		f.publisher.retries[f.prefix] = retry
	}
	f.publisher.mu.Unlock()
	require.True(t, waiting, "a refused update left no retry")
	f.publisher.nudge()

	select {
	case out := <-published:
		require.NoError(t, out.Err)
		require.Empty(t, out.Skipped)
		require.True(t, out.Advanced)
		require.Equal(t, gitTree(t, f.root, sha), out.TreeOID)
		require.Equal(t, out.GenerationID, f.activeGeneration(t))
	case <-time.After(2 * time.Minute):
		t.Fatal("the refused update was never attempted again")
	}
	f.settlePublisher(t)
	advances := f.trigger.Advances()
	require.Len(t, advances, 2)
	require.ErrorIs(t, advances[0].Err, store_sqlite.ErrWarmupWALPressure)
	require.True(t, advances[1].Published)
	require.Equal(t, sha, advances[1].CommitOID)
}

// The retry depends on publish reporting a failed update as an update. This
// one fails for real, on a commit whose blob is gone, and is not retried.
func TestARealFailedBaseUpdateIsReportedAsAnUpdate(t *testing.T) {
	f := newAdvanceFixture(t, "missing-object")
	sha := f.commit(t, "gone.go", "package a\n\nfunc Gone() {}\n", "a blob goes missing")
	blob, err := gitcmd.Output(t.Context(), f.root, "rev-parse", sha+":gone.go")
	require.NoError(t, err)
	blob = strings.TrimSpace(blob)
	require.NoError(t, os.Remove(filepath.Join(f.root, ".git", "objects", blob[:2], blob[2:])))

	require.Error(t, f.dispatchAndWait(t, f.root, sha).Err)
	outcome := f.publisher.Outcomes()[0]
	require.Equal(t, f.prefix, outcome.RepoPrefix)
	require.Error(t, outcome.Err)
	require.True(t, outcome.Advanced, "a failed update was reported as a first publication")
	require.Zero(t, outcome.RetryIn)
	require.Equal(t, f.baseGen, f.activeGeneration(t))
}
