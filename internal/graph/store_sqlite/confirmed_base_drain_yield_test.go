package store_sqlite

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestConfirmedBaseDrainDoesNotYieldToAnAnnouncementAlone(t *testing.T) {
	store, _, _ := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize+10)
	unannounce := store.AnnounceWrite()
	t.Cleanup(unannounce)
	yieldBefore := store.WALReclaimStats().RetirementEditYields
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var phases []string
	var siblingWriteErr error
	err := store.DrainUnreferencedBaseRepoRowsGatedContext(ctx, "provider", nil, func(phase string, _ int) {
		phases = append(phases, phase)
		if len(phases) == 1 {
			siblingWriteErr = store.AddBatchChecked([]*graph.Node{{
				ID: "consumer/app.go::EditedDuringDrain", Name: "EditedDuringDrain",
				RepoPrefix: "consumer", FilePath: "consumer/app.go", Kind: graph.KindFunction,
			}}, nil)
		}
	})
	require.NoError(t, err)
	require.NoError(t, siblingWriteErr)
	require.NotNil(t, store.GetNode("consumer/app.go::EditedDuringDrain"))
	require.Contains(t, phases, "outgoing_edges")
	require.Contains(t, phases, "unreferenced_nodes")
	require.Equal(t, yieldBefore, store.WALReclaimStats().RetirementEditYields,
		"an edit announcement without a parked writer must not delay any chunk")
}

func TestConfirmedBaseDrainYieldsForRealWriterDemand(t *testing.T) {
	for _, outcome := range []string{"grant_with_queue_still_waiting", "parked_writer_cancels", "drain_cancels"} {
		t.Run(outcome, func(t *testing.T) {
			store, _, _ := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize+10)
			started, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			pauseOnce := sync.OnceFunc(func() {
				close(started)
				<-resume
			})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			writerCtx, cancelWriters := context.WithCancel(ctx)
			var writers sync.WaitGroup
			var release func()
			done := make(chan struct{})
			var drainErr error
			t.Cleanup(func() {
				cancel()
				cancelWriters()
				unblock()
				if release != nil {
					release()
				}
				<-done
				writers.Wait()
			})

			stop := errors.New("stop at the next reach admission")
			nextAdmission := make(chan struct{})
			var admissions int
			go func() {
				defer close(done)
				drainErr = store.DrainUnreferencedBaseRepoRowsGatedContext(ctx, "provider", func(context.Context) (func(bool), error) {
					admissions++
					if admissions == 2 {
						close(nextAdmission)
						return nil, stop
					}
					return func(bool) {}, nil
				}, func(phase string, _ int) {
					if phase == "outgoing_edges" {
						pauseOnce()
					}
				})
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first outgoing chunk did not commit")
			}
			unannounce := store.AnnounceWrite()
			defer unannounce()
			var err error
			release, err = store.HoldWriteGate(ctx)
			require.NoError(t, err)
			yieldBefore := store.WALReclaimStats().RetirementEditYields
			timeoutsBefore := store.WALReclaimStats().RetirementEditYieldTimeouts
			granted := make(chan struct{}, 2)
			writerCount := 1
			if outcome == "grant_with_queue_still_waiting" {
				writerCount = 2
			}
			for range writerCount {
				writers.Go(func() {
					unlock, err := store.HoldWriteGate(writerCtx)
					if err != nil {
						return
					}
					defer unlock()
					granted <- struct{}{}
					<-writerCtx.Done()
				})
			}
			require.Eventually(t, func() bool {
				return store.writeMu.waiting() >= int32(writerCount)
			}, time.Second, time.Millisecond, "foreground writers never parked at the actual writer gate")
			unblock()
			require.Eventually(t, func() bool {
				return store.WALReclaimStats().RetirementEditYields > yieldBefore
			}, time.Second, time.Millisecond, "drain did not observe the actual queued writer")
			select {
			case <-nextAdmission:
				t.Fatal("drain entered reach admission before giving a parked writer its turn")
			default:
			}

			switch outcome {
			case "grant_with_queue_still_waiting":
				release()
				select {
				case <-granted:
				case <-ctx.Done():
					t.Fatal("no parked writer acquired the gate")
				}
			case "parked_writer_cancels":
				cancelWriters()
				writers.Wait()
			case "drain_cancels":
				cancel()
			}
			select {
			case <-done:
			case <-ctx.Done():
				if outcome == "drain_cancels" {
					select {
					case <-done:
					case <-time.After(time.Second):
						t.Fatal("canceled drain remained parked")
					}
				} else {
					t.Fatal("drain waited after writer demand resolved")
				}
			}
			if outcome == "drain_cancels" {
				require.ErrorIs(t, drainErr, context.Canceled)
				require.Equal(t, 1, admissions, "cancellation must prevent the next reach admission")
			} else {
				require.ErrorIs(t, drainErr, stop)
				require.Equal(t, 2, admissions)
				if outcome == "grant_with_queue_still_waiting" {
					require.Positive(t, store.writeMu.waiting(), "one grant must suffice when another writer stays queued")
				}
			}
			require.Equal(t, timeoutsBefore, store.WALReclaimStats().RetirementEditYieldTimeouts,
				"grant, waiter cancellation or drain cancellation must resolve the observed wait without exhausting the bound")
		})
	}
}
