//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// A and B alone would each relieve all pressure. A survives a refused
// release, so B has to go in this sweep, but C must not be offered.
func TestRefViewRetentionContinuesPastHeldLeaf(t *testing.T) {
	for _, mode := range []string{"sync", "deferred"} {
		for _, reason := range []string{viewmetrics.EvictedOverCount, viewmetrics.EvictedOverBytes} {
			for _, hold := range []string{"child", "superseded", "lease", "stale-selector"} {
				// A reader lease delays physical deletion, not a durable handoff.
				if mode == "deferred" && hold == "lease" {
					continue
				}
				t.Run(mode+"/"+reason+"/"+hold, func(t *testing.T) {
					f := newRetentionFixture(t, RefViewRetention{})
					f.ensureRowCounters()
					f.lifecycle.refViewRetentionPageSize = 2
					parent := f.publishGeneration("parent")
					a := f.publishLayer(retentionGraphID, "A", CommitLayerGenerationKind, parent, 2)
					if hold == "lease" {
						lease := f.lifecycle.leases.Acquire(a)
						defer lease.Release()
					} else {
						if hold == "superseded" {
							require.NoError(t, f.store.MarkPayloadGenerationSuperseded(t.Context(), a))
						}
						if hold == "stale-selector" {
							f.serve("stale", a, f.now.Add(-8*24*time.Hour))
						}
						// The child is outside this ref inventory and only the
						// durable reference guard can see it.
						_, err := f.catalog.CreateViewGeneration(t.Context(), store_sqlite.ViewGeneration{
							OwnerKind: checkoutLayerOwnerKind, GenerationKind: CommitLayerGenerationKind,
							BaseGenerationID: a, State: store_sqlite.ViewGenerationReady,
						})
						require.NoError(t, err)
					}
					f.now = f.now.Add(time.Minute)
					b := f.failedGeneration("B")
					f.now = f.now.Add(time.Minute)
					c := f.failedGeneration("C")
					if reason == viewmetrics.EvictedOverCount {
						f.lifecycle.refViewRetention.MaxCachedGenerations = 3
					} else {
						f.lifecycle.refViewRetention.MaxBytesPerGraph = f.graphBytes() - 1
					}
					before := viewmetrics.Read()
					if mode == "sync" {
						require.Equal(t, 1, f.lifecycle.sweepRefViewRetention(t.Context()))
						require.False(t, f.liveGenerations()[b])
					} else {
						f.lifecycle.queueRefViewRetirements(t.Context())
						require.Equal(t, map[int64]struct{}{b: {}}, f.lifecycle.owedRetirementSet())
						require.Equal(t, store_sqlite.ViewGenerationFailed, f.costs(b)[b].State)
					}
					rows := f.costs(parent, a, c)
					require.Equal(t, store_sqlite.ViewGenerationReady, rows[parent].State)
					require.Equal(t, store_sqlite.ViewGenerationFailed, rows[c].State)
					require.Positive(t, rows[a].IndexedBytesEstimate)
					if hold == "child" {
						require.Equal(t, store_sqlite.ViewGenerationReady, rows[a].State)
					}
					if hold == "stale-selector" {
						_, found, err := f.catalog.GetRefView(t.Context(), "stale")
						require.NoError(t, err)
						require.False(t, found, "releasing the selector is independent of freeing the payload")
					}
					require.EqualValues(t, 1, counterDeltaKey(before, viewmetrics.Read(), viewmetrics.RefViewEvictedTotal+"{reason="+reason+"}"))
				})
			}
		}
	}
}

func TestRefViewRetentionGuardLostAfterInventory(t *testing.T) {
	for _, mode := range []refViewRetirementMode{retireRefViewsNow, queueRefViews} {
		for _, reason := range []string{viewmetrics.EvictedOverCount, viewmetrics.EvictedOverBytes} {
			name := "sync"
			if mode == queueRefViews {
				name = "deferred"
			}
			t.Run(name+"/"+reason, func(t *testing.T) {
				ctx := t.Context()
				f := newRetentionFixture(t, RefViewRetention{})
				f.ensureRowCounters()
				parent := f.publishGeneration("parent")
				f.serve("parent", parent, f.now.Add(-8*24*time.Hour))
				a := f.publishLayer(retentionGraphID, "A", CommitLayerGenerationKind, parent, 1)
				b := f.failedGeneration("B")
				c := f.failedGeneration("C")
				if reason == viewmetrics.EvictedOverCount {
					f.lifecycle.refViewRetention.MaxCachedGenerations = 3
				} else {
					f.lifecycle.refViewRetention.MaxBytesPerGraph = f.graphBytes() - 1
				}
				inv, err := f.lifecycle.collectRefViewInventory(ctx)
				require.NoError(t, err)
				// The old leaf became active after discovery. Its parent
				// must not be detached by the stale-selector pass either.
				f.serve("new-pointer", a, f.now)
				retired, result := f.lifecycle.applyRefViewEvictions(ctx, inv[0], mode)
				if mode == queueRefViews {
					require.Zero(t, retired)
					require.Equal(t, map[int64]struct{}{b: {}}, f.lifecycle.owedRetirementSet())
				} else {
					require.Equal(t, 1, retired)
					require.False(t, f.liveGenerations()[b])
				}
				require.Equal(t, 3, result.remaining.Generations)
				require.Equal(t, store_sqlite.ViewGenerationFailed, f.costs(c)[c].State)
				for name, id := range map[string]int64{"parent": parent, "new-pointer": a} {
					view, found, err := f.catalog.GetRefView(ctx, name)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, id, view.ActiveGenerationID)
				}
				for _, cost := range f.costs(parent, a) {
					require.Equal(t, store_sqlite.ViewGenerationReady, cost.State)
				}
			})
		}
	}
}

func TestQueueRefViewRetirementCreditsOnlyFreshDebt(t *testing.T) {
	for _, blocker := range []string{"lease", "wal", "already queued", "superseded", "retiring"} {
		for _, reason := range []string{viewmetrics.EvictedOverCount, viewmetrics.EvictedOverBytes} {
			t.Run(blocker+"/"+reason, func(t *testing.T) {
				f := newRetentionFixture(t, RefViewRetention{})
				f.ensureRowCounters()
				l, ctx := f.lifecycle, t.Context()
				first := f.publishGeneration("blocked")
				f.now = f.now.Add(time.Minute)
				next := f.failedGeneration("eligible")
				if reason == viewmetrics.EvictedOverCount {
					l.refViewRetention.MaxCachedGenerations = 1
				} else {
					l.refViewRetention.MaxBytesPerGraph = f.graphBytes() - 1
				}
				switch blocker {
				case "already queued":
					l.oweRetirement(first)
				case "superseded", "retiring":
					// The durable state survives a restart even when the queue doesn't.
					require.NoError(t, f.store.MarkPayloadGenerationSuperseded(ctx, first))
					if blocker == "retiring" {
						require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, first))
					}
					require.Empty(t, l.owedRetirementSet())
				default:
					gate := NewViewBuildGate()
					gate.Open()
					l.SetBuildGate(gate)
					if blocker == "lease" {
						lease := l.leases.Acquire(first)
						defer lease.Release()
					} else {
						l.walBytes = func() int64 { return deferredRetirementWALPause + 1 }
					}
					l.queueRefViewRetirements(ctx)
					require.Equal(t, map[int64]struct{}{first: {}}, l.owedRetirementSet())
					n, pending, err := l.serveDeferredRetirementBurst(ctx, gate, []int64{first}, nil, nil, nil)
					require.NoError(t, err)
					require.Zero(t, n)
					require.True(t, pending)
				}
				before := viewmetrics.Read()
				l.queueRefViewRetirements(ctx)
				require.Equal(t, map[int64]struct{}{first: {}, next: {}}, l.owedRetirementSet())
				require.Equal(t, store_sqlite.ViewGenerationFailed, f.costs(next)[next].State)
				l.queueRefViewRetirements(ctx)
				require.EqualValues(t, 1, counterDeltaKey(before, viewmetrics.Read(), viewmetrics.RefViewEvictedTotal+"{reason="+reason+"}"))
			})
		}
	}
}

func TestRefViewRetentionConcurrentRemovalIsNotOurCollection(t *testing.T) {
	ctx := t.Context()
	f := newRetentionFixture(t, RefViewRetention{MaxCachedGenerations: 1})
	first := f.publishGeneration("first")
	require.NoError(t, f.store.MarkPayloadGenerationSuperseded(ctx, first))
	next := f.failedGeneration("next")
	inv, err := f.lifecycle.collectRefViewInventory(ctx)
	require.NoError(t, err)
	require.NoError(t, f.store.RetirePayloadGeneration(ctx, first, f.lifecycle.leases.InUse))
	before := viewmetrics.Read()
	retired, result := f.lifecycle.applyRefViewEvictions(ctx, inv[0], retireRefViewsNow)
	require.Zero(t, retired)
	require.Equal(t, 1, result.remaining.Generations)
	require.Equal(t, map[int64]bool{next: true}, f.liveGenerations())
	require.Zero(t, counterDeltaKey(before, viewmetrics.Read(), viewmetrics.RefViewEvictedTotal+"{reason="+viewmetrics.EvictedOverCount+"}"))
}
