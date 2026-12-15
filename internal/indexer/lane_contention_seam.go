package indexer

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// LaneContentionEnv names the test seam that keeps background work present on
// every repository mutation lane. Its value is "<n>x<ms>": n contenders per
// repository, each holding the lane for ms, back to back. A benchmark sets it
// to measure how an edit is admitted while background work is queued; it has
// no production use.
const LaneContentionEnv = "GORTEX_TEST_LANE_CONTENTION"

const (
	laneContentionMaxContenders = 16
	laneContentionMaxHold       = time.Minute
	// laneContentionScan is how often the seam looks for repositories that
	// gained a lane since its last look.
	laneContentionScan = 250 * time.Millisecond
	// laneContentionRetry is the pause after an admission the lane refused
	// (closed, untracking, or a repository without a lane right now).
	laneContentionRetry = 100 * time.Millisecond
)

type laneContentionSpec struct {
	contenders int
	hold       time.Duration
}

func parseLaneContention(value string) (laneContentionSpec, error) {
	n, ms, ok := strings.Cut(strings.TrimSpace(value), "x")
	if !ok {
		return laneContentionSpec{}, fmt.Errorf("%s=%q: want <n>x<ms>", LaneContentionEnv, value)
	}
	contenders, err := strconv.Atoi(n)
	if err != nil || contenders < 1 || contenders > laneContentionMaxContenders {
		return laneContentionSpec{}, fmt.Errorf("%s=%q: contenders must be 1..%d", LaneContentionEnv, value, laneContentionMaxContenders)
	}
	holdMS, err := strconv.Atoi(ms)
	hold := time.Duration(holdMS) * time.Millisecond
	if err != nil || hold <= 0 || hold > laneContentionMaxHold {
		return laneContentionSpec{}, fmt.Errorf("%s=%q: hold must be 1..%d ms", LaneContentionEnv, value, laneContentionMaxHold.Milliseconds())
	}
	return laneContentionSpec{contenders: contenders, hold: hold}, nil
}

// StartLaneContentionSeam reads LaneContentionEnv once. Unset (the normal
// case) it starts nothing and returns a no-op stop. Set, it runs the requested
// contenders on every repository that has a mutation lane, each admitted
// through the same batch-gate-then-lane door as real background work and
// attributed to OutputEntryLaneContentionSeam. stop cancels and joins them.
func StartLaneContentionSeam(mi *MultiIndexer, logger *zap.Logger) (stop func()) {
	value, set := os.LookupEnv(LaneContentionEnv)
	if !set || mi == nil {
		return func() {}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	spec, err := parseLaneContention(value)
	if err != nil {
		logger.Warn("lane contention seam disabled", zap.Error(err))
		return func() {}
	}
	logger.Warn("lane contention seam running (test only)",
		zap.Int("contenders_per_repository", spec.contenders), zap.Duration("hold", spec.hold))
	ctx, cancel := context.WithCancel(context.Background())
	seam := &laneContentionSeam{mi: mi, spec: spec}
	seam.wg.Add(1)
	go seam.supervise(ctx)
	return sync.OnceFunc(func() {
		cancel()
		seam.wg.Wait()
	})
}

type laneContentionSeam struct {
	mi   *MultiIndexer
	spec laneContentionSpec
	wg   sync.WaitGroup
}

func (s *laneContentionSeam) supervise(ctx context.Context) {
	defer s.wg.Done()
	started := make(map[string]bool)
	ticker := time.NewTicker(laneContentionScan)
	defer ticker.Stop()
	for {
		s.mi.repositoryMutationMu.Lock()
		prefixes := slices.Sorted(maps.Keys(s.mi.repositoryMutations))
		s.mi.repositoryMutationMu.Unlock()
		for _, prefix := range prefixes {
			if started[prefix] {
				continue
			}
			started[prefix] = true
			for range s.spec.contenders {
				s.wg.Add(1)
				go s.contend(ctx, prefix)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// contend holds prefix's lane for the configured time, again and again. It
// looks the lane up on every turn, so an untrack and retrack moves it to the
// new lane instead of creating one.
func (s *laneContentionSeam) contend(ctx context.Context, prefix string) {
	defer s.wg.Done()
	for ctx.Err() == nil {
		lane := s.mi.existingRepositoryMutationCoordinator(prefix)
		if lane == nil {
			_ = sleepLaneContention(ctx, laneContentionRetry) // the loop rechecks ctx
			continue
		}
		// runExclusiveFor's door (batch gate, then lane). The seam writes
		// nothing, so it opens no output receipt; its registered entry is
		// passed as the holder.
		err := lane.runExclusiveMode(ctx, true, OutputEntryLaneContentionSeam, func() error {
			return sleepLaneContention(ctx, s.spec.hold)
		})
		if err != nil && ctx.Err() == nil {
			_ = sleepLaneContention(ctx, laneContentionRetry) // the loop rechecks ctx
		}
	}
}

func sleepLaneContention(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
