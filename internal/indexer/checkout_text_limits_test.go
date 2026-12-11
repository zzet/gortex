package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestCheckoutSearcherCap(t *testing.T) {
	for coordinatorCap, want := range map[int]int{1: 4, 2: 4, 3: 4, 4: 5, 8: 9, 16: 17} {
		assert.Equal(t, want, checkoutSearcherCap(coordinatorCap), "coordinator cap %d", coordinatorCap)
	}
}

func TestChooseSearcherReleases(t *testing.T) {
	now := time.Unix(3_000_000, 0)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	idle, protect := checkoutSearcherIdle, coordinatorParkProtect
	slots := []searcherSlot{
		{CheckoutID: "stale", UsedAt: ago(16 * time.Minute)},
		{CheckoutID: "never", UsedAt: time.Time{}},
		{CheckoutID: "parked-old", UsedAt: ago(10 * time.Minute), Parked: true},
		{CheckoutID: "live-old", UsedAt: ago(10 * time.Minute)},
		{CheckoutID: "mid", UsedAt: ago(5 * time.Minute)},
		{CheckoutID: "recent-a", UsedAt: ago(30 * time.Second)},
		{CheckoutID: "recent-b", UsedAt: ago(10 * time.Second)},
	}
	got := chooseSearcherReleases(slots, 3, idle, protect, now)
	type pick struct{ id, reason string }
	var picks []pick
	for _, r := range got {
		picks = append(picks, pick{r.CheckoutID, r.Reason})
	}
	assert.Equal(t, []pick{
		{"stale", viewmetrics.SearcherReleaseIdle},
		{"never", viewmetrics.SearcherReleaseIdle},
		{"parked-old", viewmetrics.SearcherReleaseCap},
		{"live-old", viewmetrics.SearcherReleaseCap},
	}, picks, "idle first; then least recently used, a parked snapshot before a live index of the same age")

	recent := []searcherSlot{
		{CheckoutID: "a", UsedAt: ago(time.Second)},
		{CheckoutID: "b", UsedAt: ago(2 * time.Second)},
		{CheckoutID: "c", UsedAt: ago(3 * time.Second)},
	}
	assert.Empty(t, chooseSearcherReleases(recent, 1, idle, protect, now),
		"indexes in active use are never dropped: the cap is soft")
	assert.Empty(t, chooseSearcherReleases(slots[2:4], 4, idle, protect, now), "under the cap nothing goes")
}

// searcherCoordinator registers a bare coordinator holding a built index
// last used `ago` before the lifecycle's clock.
func (tl *capTestLifecycle) searcherCoordinator(t *testing.T, id string, ago time.Duration) *CheckoutCoordinator {
	t.Helper()
	c := tl.add(id, ago)
	c.textIndex = trigram.Build(t.TempDir(), nil)
	c.textKey = "key"
	c.textLive.Store(true)
	c.noteTextUse(tl.clockNow.Add(-ago))
	return c
}

func TestCheckoutSearcherIdleRelease(t *testing.T) {
	viewmetrics.Reset()
	tl := newCapTestLifecycle(t, 4)
	stale := tl.searcherCoordinator(t, "stale", checkoutSearcherIdle+time.Second)
	fresh := tl.searcherCoordinator(t, "fresh", time.Minute)
	assert.Equal(t, int64(2), tl.checkoutSearcherCount())

	assert.Equal(t, 1, tl.releaseCheckoutSearchers())
	assert.Nil(t, stale.textIndex)
	assert.False(t, stale.textLive.Load())
	assert.Empty(t, stale.textKey, "the next search rebuilds from first use")
	assert.NotNil(t, fresh.textIndex)
	assert.Equal(t, int64(1), tl.checkoutSearcherCount())
	assert.Equal(t, int64(1), viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherReleasesTotal+"{reason="+viewmetrics.SearcherReleaseIdle+"}"])
}

func TestCheckoutSearcherCapReleasesLeastRecentlyUsed(t *testing.T) {
	viewmetrics.Reset()
	tl := newCapTestLifecycle(t, 3) // searcher cap 4
	ages := map[string]time.Duration{
		"a": 10 * time.Minute, "b": 9 * time.Minute, "c": 8 * time.Minute,
		"d": 7 * time.Minute, "e": 6 * time.Minute, "f": 30 * time.Second,
	}
	coordinators := map[string]*CheckoutCoordinator{}
	for id, age := range ages {
		coordinators[id] = tl.searcherCoordinator(t, id, age)
	}
	assert.Equal(t, 2, tl.releaseCheckoutSearchers())
	for id, c := range coordinators {
		want := id != "a" && id != "b"
		assert.Equal(t, want, c.textLive.Load(), id)
	}
	assert.Equal(t, int64(4), tl.checkoutSearcherCount())
	assert.Equal(t, int64(2), viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherReleasesTotal+"{reason="+viewmetrics.SearcherReleaseCap+"}"])
}

func TestCheckoutSearcherReleaseSkipsAnIndexInUse(t *testing.T) {
	tl := newCapTestLifecycle(t, 4)
	held := tl.searcherCoordinator(t, "held", time.Hour)
	held.textMu.Lock()
	assert.Zero(t, tl.releaseCheckoutSearchers(), "a search or patch holding the index keeps it")
	held.textMu.Unlock()
	assert.True(t, held.textLive.Load())

	usedAt := unixNanoTime(held.textUsedAt.Load())
	held.noteTextUse(tl.clockNow)
	assert.False(t, held.releaseTextIfUnusedSince(usedAt), "a search after the choice keeps the index")
	assert.True(t, held.releaseTextIfUnusedSince(tl.clockNow.Truncate(0)))
}

func TestCheckoutSearchersGaugeIsReadAtStatusTime(t *testing.T) {
	viewmetrics.Reset()
	tl := newCapTestLifecycle(t, 4)
	tl.searcherCoordinator(t, "a", time.Minute)
	tl.searcherCoordinator(t, "b", time.Minute)
	tl.add("no-index", time.Minute)
	health, _ := tl.ViewsHealth(context.Background()) // no catalog: the metric block is still filled
	assert.Equal(t, int64(2), health.Counters[viewmetrics.CheckoutSearchers])
}

func TestNoteTextUseOnlyMovesForward(t *testing.T) {
	c := &CheckoutCoordinator{}
	later := time.Unix(10, 0)
	c.noteTextUse(later)
	c.noteTextUse(later.Add(-time.Second))
	assert.Equal(t, later, unixNanoTime(c.textUsedAt.Load()))
}
