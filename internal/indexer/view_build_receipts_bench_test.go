package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// One concurrent reader per 32 foreground grants. Include its drain in the
// throughput and allocation totals, but not in the grant lock measurement.
func BenchmarkBuildReceiptAdmission(b *testing.B) {
	for _, mode := range []string{"quiet", "status"} {
		b.Run(mode, func(b *testing.B) {
			gate := NewViewBuildGate()
			gate.Open()
			var reads chan struct{}
			done := make(chan struct{})
			if mode == "status" {
				reads = make(chan struct{}, 1)
				go func() {
					defer close(done)
					for range reads {
						gate.Stats()
						gate.RecentBuilds()
					}
				}()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				ctx := gate.withAttempt(context.Background(), "refresh_ticket", "checkout", nil)
				release, err := gate.Acquire(ctx, ViewBuildInteractive)
				if err != nil {
					b.Fatal(err)
				}
				if reads != nil && i%32 == 0 {
					reads <- struct{}{}
				}
				attemptFrom(ctx).finish(&CheckoutCycle{}, nil)
				release()
			}
			if reads != nil {
				close(reads)
				<-done
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "grants/s")
		})
	}
}

// Time only the locked decision for a queued interactive grant, with the
// same clock pair and queue accounting on both revisions.
func BenchmarkBuildReceiptGrantLock(b *testing.B) {
	gate := NewViewBuildGate()
	gate.Open()
	var held time.Duration
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		w := &viewBuildWaiter{ready: make(chan struct{}), priority: ViewBuildInteractive, enqueuedAt: time.Now()}
		w.attempt = &buildAttempt{request: BuildLaneRequest{AttemptID: uint64(i + 1), Kind: "refresh_ticket"}}
		viewmetrics.AddGauge(viewmetrics.ViewBuildQueue, 1, viewBuildPriorityLabel(w.priority))
		gate.mu.Lock()
		gate.interactive = append(gate.interactive, w)
		started := time.Now()
		gate.grantNextLocked()
		held += time.Since(started)
		gate.mu.Unlock()
		gate.release()
	}
	b.ReportMetric(float64(held.Nanoseconds())/float64(b.N), "ns/locked-grant")
}
