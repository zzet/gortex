package store_sqlite

import (
	"testing"
	"time"
)

// walBoundSnapshot is what the bound cases read of the store's bound.
type walBoundSnapshot struct {
	parks, resets, misses int64
	waiting               int32
	logReads              int64
	bytes                 int64
	hookInstalled         bool
	boundAttempt          bool // a reclaim attempt now would be a bound attempt
}

func walBoundProbe(s *Store) walBoundSnapshot {
	b := &s.walBound
	return walBoundSnapshot{
		parks: b.parks.Load(), resets: b.resets.Load(), misses: b.misses.Load(),
		waiting: b.waiting.Load(), logReads: b.logReads.Load(), bytes: b.bytes.Load(),
		hookInstalled: s.writeMu.admit.Load() != nil,
		boundAttempt:  s.walBoundAttempt(),
	}
}

// setWALBoundTiming shortens the park cap and the miss cool-down for one case.
func setWALBoundTiming(t *testing.T, maxPark, cooldown time.Duration) {
	t.Helper()
	prevPark, prevCooldown := walBoundMaxPark, walBoundMissCooldown
	walBoundMaxPark, walBoundMissCooldown = maxPark, cooldown
	t.Cleanup(func() { walBoundMaxPark, walBoundMissCooldown = prevPark, prevCooldown })
}
