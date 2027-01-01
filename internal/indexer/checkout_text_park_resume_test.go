//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

	// parkedTree indexes the checkout, answers one search so its searcher
	// exists, and parks its coordinator through the park primitive. A dirty
	// tree carries an uncommitted file; a clean one is exactly its commit.
	parkedTree := func(t *testing.T, name string, dirty bool) (*familyFixture, string, CheckoutTextQuery, []trigram.Match) {
		t.Helper()
		f := newFamilyFixture(t, name)
		id := f.automatic.CheckoutID
		query := CheckoutTextQuery{CheckoutID: id, Query: "func A"}
		var expect []trigram.Match
		if dirty {
			worktreeWrite(t, f.worktree, file, "package a\n\n// "+marker+"\nfunc Island() {}\n")
			query.Query, expect = marker, want
		}
		ticket, err := f.lc.RequestCheckoutRefresh(t.Context(), id, f.worktree)
		require.NoError(t, err)
		require.NoError(t, awaitCheckoutRefresh(t, ticket).Err)
		matches, served, err := f.lc.GrepCheckout(t.Context(), query)
		require.NoError(t, err)
		require.True(t, served)
		require.Len(t, matches, 1)
		if expect == nil {
			expect = matches
		}
		require.Equal(t, expect, matches)
		coordinator := lifecycleCoordinator(t, f.lc, id)
		// A refresh is reported done inside the cycle that answered it, shortly
		// before that cycle releases its lock, and a busy coordinator is not
		// parked. So a refused park is tried again, as the park loop does.
		for deadline := time.Now().Add(15 * time.Second); !f.lc.parkCoordinator(t.Context(), id, coordinator, viewmetrics.ParkReasonIdle); {
			require.True(t, time.Now().Before(deadline), "the coordinator was never idle enough to park: %q", coordinator.capBusy())
			time.Sleep(time.Millisecond)
		}
		require.True(t, f.lc.checkoutParked(id))
		require.False(t, f.lc.coordinatorRegistered(id))
		f.lc.coordMu.Lock()
		slot := f.lc.textRestarts[id]
		kept := slot != nil && slot.snapshot.Load() != nil
		f.lc.coordMu.Unlock()
		require.True(t, kept, "the park did not keep the checkout's searcher for its successor")
		return f, id, query, expect
	}
	parked := func(t *testing.T, name string) (*familyFixture, string, CheckoutTextQuery) {
		t.Helper()
		f, id, query, _ := parkedTree(t, name, true)
		return f, id, query
	}

	// Each tree, in three orders: searched as the very first read after the
	// park; searched right after a request noted its use, the order a view
	// request takes (the use starts the resume, which claims the parked record
	// before the new coordinator is registered); and searched after something
	// else resumed the coordinator and its first cycle sampled the tree. In
	// every case the route keeps its working-tree layer, the search is served,
	// and the parked searcher is adopted rather than rebuilt.
	const (
		searchFirst      = "search first"
		useNotedFirst    = "use noted then searched"
		resumedThenFound = "resumed then searched"
	)
	for _, tree := range []struct {
		name  string
		dirty bool
	}{{"uncommitted file", true}, {"clean unchanged tree", false}} {
		for _, order := range []string{searchFirst, useNotedFirst, resumedThenFound} {
			t.Run(tree.name+"/"+order, func(t *testing.T) {
				f, id, query, expect := parkedTree(t, "text-park-resume", tree.dirty)
				defer f.close()
				// Generous, so a slow race run measures the resume, not the bound.
				f.lc.textResumeWait = 30 * time.Second
				parkedRoute, _ := f.routeOf(id)
				switch order {
				case useNotedFirst:
					f.lc.NoteCheckoutUse(id, "view requested")
				case resumedThenFound:
					f.activateAndWait(id)
					resumed := lifecycleCoordinator(t, f.lc, id)
					require.Eventually(t, func() bool { return resumed.dirtyKey() != "" }, 15*time.Second, 5*time.Millisecond,
						"the resumed coordinator never sampled its tree")
				}
				answer, err := f.lc.SearchCheckoutText(t.Context(), query)
				require.NoError(t, err)
				route, found := f.routeOf(id)
				require.True(t, found)
				require.Positive(t, route.DirtyGenerationID, "the resume withdrew the route's working-tree layer: %+v", route)
				require.True(t, answer.Served, "a text search after a park was refused: %q", answer.Unserved)
				require.Equal(t, expect, answer.Matches)
				require.True(t, f.lc.coordinatorRegistered(id))
				require.False(t, f.lc.checkoutParked(id))
				assert.Empty(t, lifecycleCoordinator(t, f.lc, id).textSearchStats().Rebuilds,
					"resuming an unchanged tree rebuilt the checkout's searcher; route while parked %+v, now %+v", parkedRoute, route)
			})
		}
	}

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
		// Draining the parked record is what every teardown does, and the
		// teardown's catalog row says the checkout is on its way out; with no
		// record, park or activation left, nothing will serve the checkout. (A
		// drained checkout whose row stays ready and routed is started by the
		// search instead: checkout_text_search_dormant_test.go.)
		setCheckoutState(t, f.lifecycleFixture, id, store_sqlite.CheckoutStateForgetting)
		f.lc.coordMu.Lock()
		record := f.lc.detachParkedLocked(id, "")
		f.lc.coordMu.Unlock()
		require.NotNil(t, record)
		f.lc.drainParkedCheckout(record)
		started := time.Now()
		answer, err := f.lc.SearchCheckoutText(t.Context(), query)
		require.NoError(t, err)
		require.False(t, answer.Served)
		require.Empty(t, answer.Matches)
		require.Equal(t, searchStopUntracking, answer.Unserved)
		require.Less(t, time.Since(started), time.Second, "a checkout nothing is bringing back was waited for")
	})
}
