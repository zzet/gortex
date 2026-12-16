package indexer

import (
	"sort"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// Checkout searchers are bounded too.
//
// A routed checkout's trigram index is built on its first search and kept
// while its coordinator lives (checkout_text_search.go). Under the
// coordinator cap that is at most one per live coordinator, plus the
// snapshots parked coordinators leave for their replacement. Two limits apply
// to all of them as one least-recently-used set:
//
//   - An index unused for checkoutSearcherIdle is dropped. The next search
//     rebuilds it from first use.
//   - Past checkoutSearcherCap, the least recently used index goes first, a
//     parked snapshot before a live index of the same age. An index used in
//     the last coordinatorParkProtect is never dropped, so the cap is soft
//     while agents are actively searching: a hard cap there would rebuild an
//     index on every search.
//
// Both run in the park loop's pass and only while parking is on.

const (
	// checkoutSearcherIdle is how long an unused checkout index is kept.
	checkoutSearcherIdle = 15 * time.Minute
	// minCheckoutSearcherCap is the searcher cap's floor.
	minCheckoutSearcherCap = 4
)

// checkoutSearcherCap is the searcher cap for a coordinator cap: one index
// per live coordinator plus one, so the most recently parked checkout keeps
// its snapshot and reactivates without a rebuild.
func checkoutSearcherCap(coordinatorCap int) int {
	return max(minCheckoutSearcherCap, coordinatorCap+1)
}

// searcherSlot is one built checkout index as the limits see it.
type searcherSlot struct {
	CheckoutID string
	// UsedAt is the index's last search; zero for never.
	UsedAt time.Time
	// Parked marks a snapshot a parked coordinator left for its replacement.
	Parked bool
}

// searcherRelease is one index the limits drop, and why.
type searcherRelease struct {
	searcherSlot
	Reason string // viewmetrics.SearcherReleaseIdle or SearcherReleaseCap
}

// chooseSearcherReleases is the pure searcher policy: every slot unused for
// idle is released; then, while more than limit remain, the least recently
// used slot not used within protect is released (parked before live at equal
// age, then by checkout id).
func chooseSearcherReleases(slots []searcherSlot, limit int, idle, protect time.Duration, now time.Time) []searcherRelease {
	var out []searcherRelease
	kept := make([]searcherSlot, 0, len(slots))
	for _, slot := range slots {
		if now.Sub(slot.UsedAt) >= idle {
			out = append(out, searcherRelease{searcherSlot: slot, Reason: viewmetrics.SearcherReleaseIdle})
			continue
		}
		kept = append(kept, slot)
	}
	excess := len(kept) - limit
	if excess <= 0 {
		return out
	}
	sort.Slice(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if !a.UsedAt.Equal(b.UsedAt) {
			return a.UsedAt.Before(b.UsedAt)
		}
		if a.Parked != b.Parked {
			return a.Parked
		}
		return a.CheckoutID < b.CheckoutID
	})
	for _, slot := range kept {
		if excess == 0 {
			break
		}
		if now.Sub(slot.UsedAt) < protect {
			continue
		}
		out = append(out, searcherRelease{searcherSlot: slot, Reason: viewmetrics.SearcherReleaseCap})
		excess--
	}
	return out
}

// releaseCheckoutSearchers applies both limits once and returns how many
// indexes it dropped.
func (l *CheckoutLifecycle) releaseCheckoutSearchers() int {
	if l == nil || !l.capState.limits.Parking {
		return 0
	}
	now := l.clock()
	l.coordMu.Lock()
	registered := make(map[string]*CheckoutCoordinator, len(l.coordinators))
	for checkoutID, coordinator := range l.coordinators {
		registered[checkoutID] = coordinator
	}
	l.coordMu.Unlock()

	slots := make([]searcherSlot, 0, len(registered))
	for checkoutID, coordinator := range registered {
		if coordinator == nil || !coordinator.textLive.Load() {
			continue
		}
		slots = append(slots, searcherSlot{CheckoutID: checkoutID, UsedAt: unixNanoTime(coordinator.textUsedAt.Load())})
	}
	slots = append(slots, l.parkedTextSlots()...)
	limit := checkoutSearcherCap(l.coordinatorCap().Max)
	released := 0
	for _, release := range chooseSearcherReleases(slots, limit, checkoutSearcherIdle, coordinatorParkProtect, now) {
		var dropped bool
		if release.Parked {
			dropped = l.releaseParkedText(release.CheckoutID)
		} else {
			dropped = registered[release.CheckoutID].releaseTextIfUnusedSince(release.UsedAt)
		}
		if dropped {
			released++
			viewmetrics.Count(viewmetrics.CheckoutSearcherReleasesTotal, release.Reason)
		}
	}
	return released
}

// checkoutSearcherCount is how many checkout indexes the process holds, for
// the views_checkout_searchers gauge. It reads atomics only.
func (l *CheckoutLifecycle) checkoutSearcherCount() int64 {
	if l == nil {
		return 0
	}
	l.coordMu.Lock()
	var n int64
	for _, coordinator := range l.coordinators {
		if coordinator != nil && coordinator.textLive.Load() {
			n++
		}
	}
	l.coordMu.Unlock()
	return n + int64(len(l.parkedTextSlots()))
}

// releaseTextIfUnusedSince drops the coordinator's index if no search used
// it after usedAt and no patch or full build holds it now. A held textMu or a
// build in flight means the index is in use, so the release is skipped
// rather than waited for.
func (c *CheckoutCoordinator) releaseTextIfUnusedSince(usedAt time.Time) bool {
	if c == nil || !c.textMu.TryLock() {
		return false
	}
	defer c.textMu.Unlock()
	if c.textIndex == nil || c.textState.buildDone != nil || !unixNanoTime(c.textUsedAt.Load()).Equal(usedAt) {
		return false
	}
	c.dropTextIndexLocked()
	return true
}

// parkedTextSlots lists the text snapshots stopped coordinators left for
// their replacement (checkout_text_restart.go): restart slots with no actor
// and a stored snapshot, aged by the search their coordinator last served.
func (l *CheckoutLifecycle) parkedTextSlots() []searcherSlot {
	if l == nil {
		return nil
	}
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	var out []searcherSlot
	for checkoutID, restart := range l.textRestarts {
		if restart == nil || restart.actor != nil {
			continue
		}
		if snapshot := restart.snapshot.Load(); snapshot != nil {
			out = append(out, searcherSlot{CheckoutID: checkoutID, UsedAt: unixNanoTime(snapshot.usedAt), Parked: true})
		}
	}
	return out
}

// releaseParkedText revokes one parked text snapshot, if it is still waiting
// for a replacement. The next coordinator then builds from first use.
func (l *CheckoutLifecycle) releaseParkedText(checkoutID string) bool {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	restart := l.textRestarts[checkoutID]
	if restart == nil || restart.actor != nil || restart.snapshot.Load() == nil {
		return false
	}
	l.revokeCheckoutTextRestartLocked(checkoutID)
	return true
}

// unixNanoTime turns a stored unix-nanosecond stamp back into a time, with 0
// as the zero time.
func unixNanoTime(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}
