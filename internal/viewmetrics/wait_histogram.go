package viewmetrics

import (
	"strings"
	"time"
)

// waitBuckets is the ladder every wait histogram shares: disjoint buckets
// with inclusive upper bounds, then an overflow bucket. It reaches a minute
// because the waits it measures (a view build queued behind another, a
// repository lane held by a contract repair) have been seen in the tens of
// seconds; a ladder that stopped at 10 s would fold all of them into one.
var waitBuckets = [...]struct {
	upper time.Duration
	label string
}{
	{time.Millisecond, "1ms"},
	{5 * time.Millisecond, "5ms"},
	{10 * time.Millisecond, "10ms"},
	{25 * time.Millisecond, "25ms"},
	{50 * time.Millisecond, "50ms"},
	{100 * time.Millisecond, "100ms"},
	{250 * time.Millisecond, "250ms"},
	{500 * time.Millisecond, "500ms"},
	{time.Second, "1000ms"},
	{2500 * time.Millisecond, "2500ms"},
	{5 * time.Second, "5000ms"},
	{10 * time.Second, "10000ms"},
	{30 * time.Second, "30000ms"},
	{time.Minute, "60000ms"},
}

// waitBucketOverflow is the bucket past the ladder's last bound.
const waitBucketOverflow = "inf"

// waitBucketLabel is the bucket_ms label of every wait histogram.
var waitBucketLabel = labelSpec{name: "bucket_ms", values: waitBucketLabels()}

func waitBucketLabels() []string {
	labels := make([]string, 0, len(waitBuckets)+1)
	for _, bucket := range waitBuckets {
		labels = append(labels, bucket.label)
	}
	return append(labels, waitBucketOverflow)
}

func waitBucketOf(d time.Duration) string {
	for _, bucket := range waitBuckets {
		if d <= bucket.upper {
			return bucket.label
		}
	}
	return waitBucketOverflow
}

// histogramKey renders the bucket counter key one duration observation lands
// in, and reports whether the duration series keeps a histogram at all.
func histogramKey(name string, d time.Duration, labels []string) (string, bool) {
	histogram := catalog[name].histogram
	if histogram == "" {
		return "", false
	}
	withBucket := append(labels[:len(labels):len(labels)], waitBucketOf(d))
	return seriesKey(histogram, kindCounter, withBucket)
}

// waitP95 reads the 95th percentile of one duration series off its
// histogram: the upper bound of the bucket that holds the observation of
// rank ceil(0.95·n). The overflow bucket has no upper bound, so a p95 there
// is the longest observation, which still bounds the percentile from above.
// A series without a histogram, or whose buckets are empty, has none.
func (s Snapshot) waitP95(key string, stat DurationStat) (int64, bool) {
	name, labels := key, ""
	if i := strings.IndexByte(key, '{'); i >= 0 {
		name, labels = key[:i], key[i+1:len(key)-1]+","
	}
	histogram := catalog[name].histogram
	if histogram == "" {
		return 0, false
	}
	prefix := histogram + "{" + labels + waitBucketLabel.name + "="
	counts := make([]int64, 0, len(waitBuckets)+1)
	var total int64
	for _, label := range waitBucketLabel.values {
		count := s.Counters[prefix+label+"}"]
		counts = append(counts, count)
		total += count
	}
	if total == 0 {
		return 0, false
	}
	rank := (95*total + 99) / 100
	var seen int64
	for i, count := range counts {
		seen += count
		if seen >= rank && i < len(waitBuckets) {
			return waitBuckets[i].upper.Milliseconds(), true
		}
	}
	return stat.Longest.Milliseconds(), true
}
