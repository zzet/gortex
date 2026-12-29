//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// stalePauseProbe is one linked actor on a clock that only the test moves.
// refuse decides each capture by its number, from 1.
type stalePauseProbe struct {
	*linkedHoldProbe
	taken atomic.Int64
}

func newStalePauseProbe(t *testing.T, refuse func(n int64) bool) *stalePauseProbe {
	t.Helper()
	p := &stalePauseProbe{linkedHoldProbe: newLinkedHoldProbe(t, ContractLinkedEager, nil)}
	p.captureErr = func(string, int) error {
		if refuse(p.taken.Add(1)) {
			return graph.ErrContractProjectionStale
		}
		return nil
	}
	return p
}

func (p *stalePauseProbe) ask(key string, waits bool) ContractScheduleResult {
	p.t.Helper()
	return p.scheduleLinked(p.t.Context(), "wt", "r", key, waits)
}

func (p *stalePauseProbe) state() string {
	return p.c.Status(NewContractActor("wt", []string{"r"})).State
}

// pausedAfter waits until the actor pauses after n captures.
func (p *stalePauseProbe) pausedAfter(n int64) {
	p.t.Helper()
	require.Eventually(p.t, func() bool { return p.taken.Load() == n && p.state() == contractActorBackoff.String() },
		10*time.Second, time.Millisecond, "a pause after %d captures", n)
}

// nextAfter checks that capture n comes when pause is over and not before.
func (p *stalePauseProbe) nextAfter(pause time.Duration, n int64) {
	p.t.Helper()
	p.advance(pause - time.Millisecond)
	p.settle("r")
	p.pausedAfter(n - 1)
	p.advance(time.Millisecond)
	p.wake("r")
	p.pausedAfter(n)
}

func TestContractLinkedCaptureAlwaysStalePausesAndEnds(t *testing.T) {
	p := newStalePauseProbe(t, func(int64) bool { return true })
	p.ask("k", false)
	p.pausedAfter(2)
	for i, seconds := range []int{1, 2, 4, 8, 16} {
		p.nextAfter(time.Duration(seconds)*time.Second, int64(3+i))
	}
	p.advance(contractInterestTTL - 31*time.Second)
	p.settle("r")
	require.Equal(t, contractActorIdle.String(), p.state(), "nobody asked for a whole interest")
	require.EqualValues(t, 7, p.taken.Load())
	p.ask("k", false)
	p.pausedAfter(8)
}

func TestContractLinkedCaptureStaleTriesEachSecondForAWaitingCaller(t *testing.T) {
	var usable atomic.Bool
	p := newStalePauseProbe(t, func(int64) bool { return !usable.Load() })
	p.ask("k", false)
	p.pausedAfter(2)
	p.nextAfter(time.Second, 3)
	p.nextAfter(2*time.Second, 4)
	waiting := p.ask("k", true)
	p.pausedAfter(5)
	for n := int64(6); n < 10; n++ {
		p.nextAfter(time.Second, n)
	}
	usable.Store(true)
	p.advance(time.Second)
	p.wake("r")
	require.Equal(t, ContractActorPublished, p.wait(waiting).Result)
}

func TestContractLinkedCaptureStalePauseEndsWithNewInputs(t *testing.T) {
	for name, move := range map[string]func(*stalePauseProbe){
		"publication": func(p *stalePauseProbe) { p.c.Published(p.t.Context(), "r", "") },
		"new inputs":  func(p *stalePauseProbe) { p.ask("moved", false) },
	} {
		t.Run(name+" in the pause", func(t *testing.T) {
			p := newStalePauseProbe(t, func(n int64) bool { return n <= 2 })
			p.ask("k", false)
			p.pausedAfter(2)
			move(p)
			p.waitStarts(1)
			require.EqualValues(t, 3, p.taken.Load())
		})
		t.Run(name+" in a capture", func(t *testing.T) {
			var p *stalePauseProbe
			p = newStalePauseProbe(t, func(n int64) bool {
				if n == 3 {
					move(p)
				}
				return n <= 3
			})
			p.ask("k", false)
			p.pausedAfter(2)
			p.advance(time.Second)
			p.wake("r")
			p.waitStarts(1)
			require.EqualValues(t, 4, p.taken.Load())
		})
	}
}

// A long fill captures again for every slice. Single refusals between its
// slices do not add up to a pause: the clock stands still here.
func TestContractLinkedCaptureStaleBetweenSlicesRetriesAtOnce(t *testing.T) {
	p := newStalePauseProbe(t, func(n int64) bool { return n%2 == 1 })
	p.outcome = func(_ string, n int) string {
		if n < 3 {
			return viewmetrics.ContractJobFillContinued
		}
		return viewmetrics.ContractJobPublished
	}
	require.Equal(t, ContractActorPublished, p.wait(p.ask("k", false)).Result)
	require.EqualValues(t, 6, p.taken.Load())
}
