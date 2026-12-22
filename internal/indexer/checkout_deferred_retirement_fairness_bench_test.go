//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Keep the offered build work fixed. Sample interactive admission and read
// an unrelated catalog row until both the sparse builds and cleanup finish.
func BenchmarkRetirementUnderBuildLoad(b *testing.B) {
	for _, requesters := range []int{1, 8} {
		b.Run(fmt.Sprintf("interactive=%d", requesters), func(b *testing.B) {
			benchmarkRetirementUnderBuildLoad(b, requesters)
		})
	}
}

func benchmarkRetirementUnderBuildLoad(b *testing.B, requesters int) {
	const producers, builds = 3, 4
	f := newSparseBuildFlightFixture(b)
	template := payloadRequestForBuild(f.request)
	template.LayerID = "read-control"
	control := seedLifecycleListingGeneration(b, f.store, template, store_sqlite.ViewGenerationReady)
	l := newGenerationRetirementLifecycle(f.store, time.Now())
	g := NewViewBuildGate()
	g.Open()
	l.SetBuildGate(g)
	l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
	samples := make([][]time.Duration, requesters)
	var drain, wall time.Duration
	var reads int64
	b.ReportAllocs()
	b.ResetTimer()
	for run := range b.N {
		b.StopTimer()
		id := seedRetirementPayload(b, f.store, template, fmt.Sprintf("debt-%d", run), 4096, 0)
		l.owed[id] = struct{}{}
		l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
		ctx, cancel := context.WithTimeout(b.Context(), 15*time.Second)
		var work, observers errgroup.Group
		settled := make(chan struct{})
		b.StartTimer()
		start := time.Now()
		for producer := range producers {
			work.Go(func() error {
				for i := range builds {
					req := f.request
					req.Identity.LayerID = fmt.Sprintf("build-%d-%d-%d", run, producer, i)
					release, err := g.Acquire(ctx, ViewBuildBackground)
					if err != nil {
						return err
					}
					_, _, err = f.builder.Build(ctx, req)
					release()
					if err != nil {
						return err
					}
				}
				return nil
			})
		}
		work.Go(func() error {
			// Offer just the failed payload, not the benchmark's new builds.
			DeferredRetirementLoop{
				Progress: DeferredRetirementProgress,
				Sweep: func(ctx context.Context) (int, bool, error) {
					return l.serveDeferredRetirementBurst(ctx, g, []int64{id}, nil, nil, nil)
				},
			}.Run(ctx)
			drain += time.Since(start)
			return ctx.Err()
		})
		for requester := range requesters {
			observers.Go(func() error {
				ticker := time.NewTicker(2 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-settled:
						return nil
					case <-ticker.C:
						queued := time.Now()
						release, err := g.Acquire(ctx, ViewBuildInteractive)
						if err != nil {
							return err
						}
						samples[requester] = append(samples[requester], time.Since(queued))
						release()
					}
				}
			})
		}
		observers.Go(func() error {
			for {
				select {
				case <-settled:
					return nil
				default:
				}
				if _, ok, err := l.catalog.GetViewGeneration(ctx, control); err != nil || !ok {
					return fmt.Errorf("control read: found=%t err=%v", ok, err)
				}
				reads++
			}
		})
		err := work.Wait()
		close(settled)
		readErr := observers.Wait()
		wall += time.Since(start)
		cancel()
		b.StopTimer()
		if err != nil || readErr != nil {
			b.Fatalf("work: %v; observers: %v", err, readErr)
		}
		requireGenerationRetired(b, f.store, id)
	}
	waits := slices.Concat(samples...)
	if len(waits) == 0 {
		b.Fatal("no interactive admission samples")
	}
	slices.Sort(waits)
	b.ReportMetric(float64(len(waits))/float64(b.N), "tickets/op")
	b.ReportMetric(float64(waits[(len(waits)*95-1)/100].Microseconds()), "p95-us")
	b.ReportMetric(float64(waits[(len(waits)*99-1)/100].Microseconds()), "p99-us")
	b.ReportMetric(float64(reads)/wall.Seconds(), "reads/s")
	b.ReportMetric(float64(b.N*producers*builds)/wall.Seconds(), "builds/s")
	b.ReportMetric(float64(drain.Microseconds())/float64(b.N), "drain-us")
}
