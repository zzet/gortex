//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestContractStuckRepairPanicBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mi := &MultiIndexer{}
		core, logs := observer.New(zapcore.InfoLevel)
		r := &ContractStuckRepair{
			options: ContractStuckRepairOptions{MultiIndexer: mi, Logger: zap.New(core)},
			period:  contractRepairTestPeriod,
			ctx:     t.Context(),
			beforeLane: func(string) {
				panic("boom")
			},
		}
		state := &contractRepoRepair{repo: "fixture", wake: make(chan struct{}, 1)}
		p := contractRepairTestPeriod
		want := []time.Duration{p, 2 * p, 4 * p, 8 * p, 16 * p, 16 * p}
		var gaps []time.Duration
		last := time.Now()
		for range want {
			signalContractRepair(state.wake)
			require.True(t, r.awaitPassBackoff(state))
			now := time.Now()
			gaps = append(gaps, now.Sub(last))
			last = now
			r.pass(state)
		}
		require.Equal(t, append([]time.Duration{0}, want[:len(want)-1]...), gaps)
		recovered := logs.FilterMessage("contract stuck repair recovered").All()
		require.Len(t, recovered, len(want))
		for i, entry := range recovered {
			require.Equal(t, want[i], entry.ContextMap()["retry_in"], "panic pass %d", i+1)
		}

		r.notePassSucceeded(state)
		require.Zero(t, state.failStreak)
		start := time.Now()
		require.True(t, r.awaitPassBackoff(state))
		require.Zero(t, time.Since(start), "no delay after a clean pass")
	})
}
