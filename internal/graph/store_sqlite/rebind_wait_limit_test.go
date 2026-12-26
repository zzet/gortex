package store_sqlite

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLimitedRebindWaits(t *testing.T) {
	const window, budget = 5 * time.Second, 8 * time.Second
	hold := func(t *testing.T, s *Store) func() {
		release, err := s.HoldWriteGate(t.Context())
		require.NoError(t, err)
		return release
	}
	waited := func(s *Store, outlast bool) (time.Duration, error) {
		started := time.Now()
		err := s.lockForRebind(window, outlast)
		if err == nil {
			s.writeMu.Unlock()
		}
		return time.Since(started), err
	}
	spend := func(t *testing.T, s *Store) {
		release := hold(t, s)
		defer release()
		for _, want := range []time.Duration{window, budget - window, 0} {
			took, err := waited(s, true)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, want, took)
		}
	}

	t.Run("the waits share one budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Store{storeCore: &storeCore{}}
			restore := s.LimitRebindWaits(budget)
			spend(t, s)
			took, err := waited(s, true)
			require.NoError(t, err, "a free writer costs no budget")
			require.Zero(t, took)
			restore()
			release := hold(t, s)
			defer release()
			took, err = waited(s, false)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, window, took, "the limit must end")
		})
	})

	t.Run("a free writer is admitted like any other", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Store{storeCore: &storeCore{}}
			admitted, park := 0, false
			admit := func(ctx context.Context) error {
				admitted++
				if park {
					<-ctx.Done()
				}
				return ctx.Err()
			}
			s.writeMu.admit.Store(&admit)
			defer s.LimitRebindWaits(budget)()
			_, err := waited(s, true)
			require.NoError(t, err)
			require.Equal(t, 1, admitted)
			spend(t, s)
			admitted = 0
			_, err = waited(s, true)
			require.NoError(t, err)
			require.Equal(t, 1, admitted, "a spent budget must not skip admission")
			park = true
			took, err := waited(s, true)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, spentRebindWait, took)
		})
	})

	t.Run("an index build does not extend the budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Store{storeCore: &storeCore{}}
			release := hold(t, s)
			defer release()
			defer s.writeMu.beginIndexBuild()()
			defer s.LimitRebindWaits(window)()
			took, err := waited(s, true)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, window, took)
		})
	})

	t.Run("a store without a core", func(t *testing.T) {
		(&Store{}).LimitRebindWaits(budget)()
	})
}
