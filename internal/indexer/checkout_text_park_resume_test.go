package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// A text search that is the first read after an idle park waits for the
// coordinator its use resumes and answers from the kept searcher. A resume
// that cannot finish ends the wait at its bound, and a checkout nothing is
// bringing back is refused without waiting.
func TestTextSearchFirstOnParkedCheckoutWaitsForResume(t *testing.T) {
	const marker = "parked-text-resume-marker"
	const file = "island.go"
	want := []trigram.Match{{Path: file, Line: 3, Text: "// " + marker}}

	// parked indexes the checkout, answers one search so its searcher exists,
	// and parks its coordinator through the park primitive.
	parked := func(t *testing.T, name string) (*familyFixture, string, CheckoutTextQuery) {
		t.Helper()
		f := newFamilyFixture(t, name)
		id := f.automatic.CheckoutID
		worktreeWrite(t, f.worktree, file, "package a\n\n// "+marker+"\nfunc Island() {}\n")
		ticket, err := f.lc.RequestCheckoutRefresh(t.Context(), id, f.worktree)
		require.NoError(t, err)
		require.NoError(t, awaitCheckoutRefresh(t, ticket).Err)
		query := CheckoutTextQuery{CheckoutID: id, Query: marker}
		matches, served, err := f.lc.GrepCheckout(t.Context(), query)
		require.NoError(t, err)
		require.True(t, served)
		require.Equal(t, want, matches)
		coordinator := lifecycleCoordinator(t, f.lc, id)
		require.True(t, f.lc.parkCoordinator(t.Context(), id, coordinator, viewmetrics.ParkReasonIdle))
		require.True(t, f.lc.checkoutParked(id))
		require.False(t, f.lc.coordinatorRegistered(id))
		return f, id, query
	}

	t.Run("resumes and answers", func(t *testing.T) {
		f, id, query := parked(t, "text-park-resume")
		defer f.close()
		// Generous, so a slow race run measures the resume, not the bound.
		f.lc.textResumeWait = 30 * time.Second
		built := viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherBuiltTotal]
		matches, served, err := f.lc.GrepCheckout(t.Context(), query)
		require.NoError(t, err)
		require.True(t, served, "the first text search after a park was refused instead of waiting for the resume")
		require.Equal(t, want, matches)
		require.True(t, f.lc.coordinatorRegistered(id))
		require.False(t, f.lc.checkoutParked(id))
		assert.Equal(t, built, viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherBuiltTotal],
			"resuming an unchanged tree rebuilt the checkout's searcher")
	})

	t.Run("bounded when the resume cannot finish", func(t *testing.T) {
		f, id, query := parked(t, "text-park-bounded")
		defer f.close()
		// A cancelled transition context ends the activation at its first
		// catalog read, so the parked record is never claimed.
		restore := f.lc.transitionCtx
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		f.lc.transitionCtx = cancelled
		defer func() {
			f.lc.coordinatorStartWG.Wait()
			f.lc.transitionCtx = restore
		}()
		const bound = 300 * time.Millisecond
		f.lc.textResumeWait = bound
		started := time.Now()
		matches, served, err := f.lc.GrepCheckout(t.Context(), query)
		elapsed := time.Since(started)
		require.NoError(t, err)
		require.False(t, served)
		require.Empty(t, matches)
		require.GreaterOrEqual(t, elapsed, bound-50*time.Millisecond, "the search gave up before its bound")
		require.Less(t, elapsed, checkoutTextResumeWait, "the search waited past its bound")
		require.False(t, f.lc.coordinatorRegistered(id))
	})

	t.Run("refused at once when nothing is coming back", func(t *testing.T) {
		f, id, query := parked(t, "text-park-gone")
		defer f.close()
		// Draining the parked record is what every teardown does; with no
		// record, park or activation left, nothing will serve the checkout.
		f.lc.coordMu.Lock()
		record := f.lc.detachParkedLocked(id, "")
		f.lc.coordMu.Unlock()
		require.NotNil(t, record)
		f.lc.drainParkedCheckout(record)
		started := time.Now()
		matches, served, err := f.lc.GrepCheckout(t.Context(), query)
		require.NoError(t, err)
		require.False(t, served)
		require.Empty(t, matches)
		require.Less(t, time.Since(started), time.Second, "a checkout nothing is bringing back was waited for")
	})
}
