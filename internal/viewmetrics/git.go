package viewmetrics

import "time"

var gitWaitBuckets = [...]struct {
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
	{2 * time.Second, "2000ms"},
	{5 * time.Second, "5000ms"},
	{10 * time.Second, "10000ms"},
}

func gitWaitBucketLabels() []string {
	labels := make([]string, 0, len(gitWaitBuckets)+1)
	for _, bucket := range gitWaitBuckets {
		labels = append(labels, bucket.label)
	}
	return append(labels, "inf")
}

// ObserveGitWait records an admitted Git call. Wait buckets are disjoint,
// with inclusive upper bounds and a final overflow bucket.
func ObserveGitWait(wait time.Duration, class string) {
	if wait < 0 {
		return
	}
	Observe(GitWaitSeconds, wait, class)
	label := "inf"
	for _, bucket := range gitWaitBuckets {
		if wait <= bucket.upper {
			label = bucket.label
			break
		}
	}
	Count(GitWaitBucketsTotal, class, label)
}
