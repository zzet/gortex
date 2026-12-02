package indexer

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/runtimeactivity"
)

// The initial arm consults the parent Done channel while creating its child
// context. The fallback reuses that child and consults Err before watching.
type viewBuildPressurePulseContext struct {
	context.Context
	pulse func()
	onErr bool
	once  sync.Once
}

func (c *viewBuildPressurePulseContext) Done() <-chan struct{} {
	if !c.onErr {
		c.once.Do(c.pulse)
	}
	return c.Context.Done()
}

func (c *viewBuildPressurePulseContext) Err() error {
	if c.onErr {
		c.once.Do(c.pulse)
	}
	return c.Context.Err()
}

func TestArmedViewBuildRetainsPressurePulseBeforeWatcher(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rearm bool
	}{
		{name: "initial arm"},
		{name: "private import fallback", rearm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := openTestViewBuildGate()
				release, err := gate.Acquire(t.Context(), ViewBuildBackground)
				require.NoError(t, err)
				defer release()
				for range 2 {
					runtimeactivity.BeginDispatch()
					defer runtimeactivity.EndDispatch()
				}
				busy, before := runtimeactivity.InteractivePressure()
				require.False(t, busy, "two ordinary grants must stay quiet")
				// Close any quiet-epoch signal created inside this fake-clock
				// bubble before the process tracker can outlive it.
				defer func() {
					runtimeactivity.BeginEditReceipt()
					runtimeactivity.EndEditReceipt()
				}()

				var armedAtPulse bool
				parent := &viewBuildPressurePulseContext{Context: t.Context(), onErr: tc.rearm, pulse: func() {
					gate.mu.Lock()
					armedAtPulse = gate.yield != nil
					gate.mu.Unlock()
					runtimeactivity.BeginEditReceipt()
					runtimeactivity.EndEditReceipt()
				}}
				var ctx context.Context
				var holder *backgroundLaneYield
				if tc.rearm {
					var previous *backgroundLaneYield
					parent.Context, previous = privateImportLaneContext(parent.Context)
					defer previous.close()
					ctx = parent
					holder, err = rearmBackgroundLaneYield(ctx, gate, previous)
					require.NoError(t, err)
				} else {
					ctx, holder = armBackgroundLaneYield(parent, gate, 0)
					defer holder.close()
				}
				require.NotNil(t, holder)
				require.True(t, armedAtPulse, "receipt pulse must follow physical arm registration")
				busy, after := runtimeactivity.InteractivePressure()
				require.False(t, busy, "receipt already settled before the watcher could run")
				require.Equal(t, before+2, after, "the receipt must raise and clear pressure exactly once")
				synctest.Wait()

				stats := gate.Stats()
				require.Zero(t, stats.InteractiveQueued)
				require.True(t, stats.Active, "the holder still owns the permit")
				assert.ErrorIs(t, ctx.Err(), context.Canceled)
				assert.Equal(t, laneYieldedToPressure, holder.yieldReason())
				assert.EqualValues(t, 1, stats.YieldRequests)
			})
		})
	}
}
