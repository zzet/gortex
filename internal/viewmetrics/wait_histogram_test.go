package viewmetrics_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// The wait histograms answer "how long does the slow end of this wait take",
// which a count and a total cannot: a mean of 40 ms says nothing about whether
// one caller in twenty waited two seconds. Each one is a duration series plus
// a bucket counter series, and the status payload carries the p95 read off the
// buckets next to the series' count and total.
//
// The keys are spelled out rather than composed from the constants, because
// the flattened key is what the status payload and a benchmark summary read.

// waitHistogramSeries is every duration series that carries a histogram, one
// row per label set the test drives. absent is a sibling label set that must
// not move when this one is observed.
var waitHistogramSeries = []struct {
	series  string
	labels  []string
	key     string
	buckets string
	absent  string
}{
	{
		series:  "views_build_wait_seconds",
		labels:  []string{"interactive"},
		key:     "views_build_wait_seconds{priority=interactive}",
		buckets: "views_build_wait_buckets_total{priority=interactive,bucket_ms=",
		absent:  "views_build_wait_seconds{priority=background}|p95_ms",
	},
	{
		series:  "views_build_wait_seconds",
		labels:  []string{"background"},
		key:     "views_build_wait_seconds{priority=background}",
		buckets: "views_build_wait_buckets_total{priority=background,bucket_ms=",
		absent:  "views_build_wait_seconds{priority=interactive}|p95_ms",
	},
	{
		series:  "views_mutation_route_wait_seconds",
		key:     "views_mutation_route_wait_seconds",
		buckets: "views_mutation_route_wait_buckets_total{bucket_ms=",
	},
	{
		series:  "views_repository_lane_wait_seconds",
		labels:  []string{"interactive"},
		key:     "views_repository_lane_wait_seconds{class=interactive}",
		buckets: "views_repository_lane_wait_buckets_total{class=interactive,bucket_ms=",
		absent:  "views_repository_lane_wait_seconds{class=background}|p95_ms",
	},
	{
		series:  "views_repository_lane_hold_seconds",
		labels:  []string{"background"},
		key:     "views_repository_lane_hold_seconds{class=background}",
		buckets: "views_repository_lane_hold_buckets_total{class=background,bucket_ms=",
		absent:  "views_repository_lane_hold_seconds{class=interactive}|p95_ms",
	},
}

func TestWaitHistogramsReportP95OnTheStatusPayload(t *testing.T) {
	for _, row := range waitHistogramSeries {
		t.Run(row.key, func(t *testing.T) {
			r := viewmetrics.New()
			for range 19 {
				r.Observe(row.series, 10*time.Millisecond, row.labels...)
			}
			r.Observe(row.series, 2*time.Second, row.labels...)
			flat := r.Snapshot().Flat()

			require.Equal(t, int64(20), flat[row.key+"|count"])
			require.Equal(t, int64(19), flat[row.buckets+"10ms}"], "19 waits of 10 ms land in the 10 ms bucket")
			require.Equal(t, int64(1), flat[row.buckets+"2500ms}"], "a 2 s wait lands in the 2.5 s bucket")
			require.Equal(t, int64(10), flat[row.key+"|p95_ms"], "the 19th of 20 waits is the p95")
			if row.absent != "" {
				require.NotContains(t, flat, row.absent, "one label set's waits move only its own p95")
			}

			// One more slow wait moves the p95 to the slow bucket: 2 of 21
			// observations sit above the 95th percentile's rank.
			r.Observe(row.series, 2*time.Second, row.labels...)
			require.Equal(t, int64(2500), r.Snapshot().Flat()[row.key+"|p95_ms"])
		})
	}

	// A duration series without a histogram keeps its count and total and
	// gains no p95: the percentile is only reported where buckets back it.
	r := viewmetrics.New()
	r.Observe(viewmetrics.CoordinatorBuildSeconds, time.Second, viewmetrics.SlotCommit)
	flat := r.Snapshot().Flat()
	require.Equal(t, int64(1), flat["views_coordinator_build_seconds{slot=commit}|count"])
	require.NotContains(t, flat, "views_coordinator_build_seconds{slot=commit}|p95_ms")
}

// A wait past the last bounded bucket has no upper bound to report, so the
// p95 there is the longest wait observed: still an honest upper bound for
// the percentile, and the one number the overflow bucket can stand behind.
func TestWaitP95InTheOverflowBucketIsTheLongestWait(t *testing.T) {
	r := viewmetrics.New()
	r.Observe("views_repository_lane_hold_seconds", 90*time.Second, "background")
	r.Observe("views_repository_lane_hold_seconds", 2*time.Minute, "background")
	flat := r.Snapshot().Flat()
	require.Equal(t, int64(2), flat["views_repository_lane_hold_buckets_total{class=background,bucket_ms=inf}"])
	require.Equal(t, int64(120000), flat["views_repository_lane_hold_seconds{class=background}|p95_ms"])
}

// The route-wait counter is the entry count of the edit admission's wait for
// a rebuilding worktree route, split by how the wait ended. Its sum is the
// number of edits that entered the wait at all.
func TestRouteWaitOutcomesAreDeclared(t *testing.T) {
	r := viewmetrics.New()
	for _, outcome := range []string{"routed", "timed_out", "cancelled", "error"} {
		r.Count("views_mutation_route_wait_total", outcome)
	}
	r.Count("views_mutation_route_wait_total", "something_else")
	require.Equal(t, map[string]int64{
		"views_mutation_route_wait_total{outcome=routed}":    1,
		"views_mutation_route_wait_total{outcome=timed_out}": 1,
		"views_mutation_route_wait_total{outcome=cancelled}": 1,
		"views_mutation_route_wait_total{outcome=error}":     1,
		"views_mutation_route_wait_total{outcome=other}":     1,
	}, r.Snapshot().Flat())
}
