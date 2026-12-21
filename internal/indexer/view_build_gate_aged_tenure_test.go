//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Interactive builds keep the queue non-empty, so a background build reaches
// the lane only through the starvation path, and it always re-arms with
// yields=0 as checkout cycles do. The first NoteYieldable of that tenure arms
// nothing, so the build completes one unit (here, its whole build) instead of
// being asked to yield at once every starvation period; the call after the
// commit point arms as usual.
func TestAgedBackgroundTenureCompletesOneUnit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			unit       = 100 * time.Millisecond
			starvation = 50 * time.Millisecond
			hold       = 10 * time.Millisecond
		)
		g := openTestViewBuildGate()
		g.backgroundStarvation = starvation
		ctx, stop := context.WithCancel(context.Background())
		// Every goroutine is joined on every exit, a failure included, so the
		// bubble never ends with one still parked.
		var load sync.WaitGroup
		defer func() {
			stop()
			load.Wait()
		}()

		for range 3 {
			load.Add(1)
			go func() {
				defer load.Done()
				for ctx.Err() == nil {
					release, err := g.Acquire(ctx, ViewBuildInteractive)
					if err != nil {
						return
					}
					time.Sleep(hold)
					release()
				}
			}()
		}
		time.Sleep(hold) // the interactive load is running before the build queues

		type outcome struct {
			attempts   int
			armedAgain bool
		}
		committed := make(chan outcome, 1)
		load.Add(1)
		go func() {
			defer load.Done()
			for attempts := 1; ctx.Err() == nil; attempts++ {
				release, err := g.Acquire(ctx, ViewBuildBackground)
				if err != nil {
					return
				}
				yield, withdraw := g.NoteYieldable(0)
				timer := time.NewTimer(unit)
				select {
				case <-yield:
					timer.Stop()
					withdraw()
					release()
					continue
				case <-ctx.Done():
					timer.Stop()
					withdraw()
					release()
					return
				case <-timer.C:
				}
				withdraw()
				again, withdrawAgain := g.NoteYieldable(0)
				armedAgain := again != nil && yieldFired(again)
				withdrawAgain()
				release()
				committed <- outcome{attempts: attempts, armedAgain: armedAgain}
				return
			}
		}()

		select {
		case got := <-committed:
			if !got.armedAgain {
				t.Error("after the unit's commit point the next NoteYieldable must arm and see the queued interactive build")
			}
			if got.attempts > 10 {
				t.Errorf("the background build took %d attempts to commit", got.attempts)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the background build never committed under sustained interactive demand")
		}
	})
}
