package citest

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A retry is one process, not one charge per failing name. A budget or
// cancellation check can prevent it from starting at all.
type retryAttempt struct {
	scope, pkg, target, outcome string
	elapsed, remaining          time.Duration
	started                     bool
}

func (a *retryAttempt) finish(start, deadline time.Time) {
	end := time.Now()
	a.started = true
	a.elapsed = end.Sub(start)
	a.remaining = max(0, deadline.Sub(end))
}

// Both retry loops run serially after the first pass has drained.
func (j *job) recordRetry(a retryAttempt, passed bool) {
	if !a.started {
		a.remaining = max(0, time.Until(j.deadline))
	}
	switch {
	case passed:
		a.outcome = "pass"
	case j.ctx.Err() != nil:
		a.outcome = "cancelled"
	case !a.started && a.remaining == 0:
		a.outcome = "budget exhausted"
	case !a.started:
		a.outcome = "start failed"
	default:
		a.outcome = "fail"
	}
	j.retries = append(j.retries, a)
}

func (j *job) reportRetries(summary *strings.Builder) {
	var total time.Duration
	processes := 0
	for _, a := range j.retries {
		if a.started {
			processes++
			total += a.elapsed
		}
	}
	heading := fmt.Sprintf("Isolated reruns (%s): %.3fs, processes: %d, not started: %d", j.partition, total.Seconds(), processes, len(j.retries)-processes)
	j.printf("\n%s\n", heading)
	fmt.Fprintf(summary, "\n### %s\n", heading)
	if len(j.retries) == 0 {
		return
	}
	slices.SortStableFunc(j.retries, func(a, b retryAttempt) int {
		return cmp.Compare(b.elapsed, a.elapsed)
	})
	summary.WriteString("\n| seconds | budget left (s) | scope | package | test or batch | outcome |\n| ---: | ---: | --- | --- | --- | --- |\n")
	for i, a := range j.retries {
		j.printf("  %.3fs (%.3fs left) %s %s %s: %s\n", a.elapsed.Seconds(), a.remaining.Seconds(), a.scope, a.pkg, a.target, a.outcome)
		if i < 10 {
			fmt.Fprintf(summary, "| %.3f | %.3f | %s | `%s` | `%s` | %s |\n", a.elapsed.Seconds(), a.remaining.Seconds(), a.scope, a.pkg, a.target, a.outcome)
		}
	}
}

func (j *job) report() error {
	type duration struct {
		name    string
		seconds float64
	}
	slowest := make([]duration, 0, len(j.durations))
	for name, seconds := range j.durations {
		slowest = append(slowest, duration{name, seconds})
	}
	slices.SortFunc(slowest, func(a, b duration) int {
		if a.seconds > b.seconds {
			return -1
		}
		if a.seconds < b.seconds {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	slowest = slowest[:min(20, len(slowest))]
	var summary strings.Builder
	summary.WriteString("### Slowest tests\n\n| seconds | test |\n| ---: | --- |\n")
	j.printf("\nSlowest tests:\n")
	for _, d := range slowest {
		fmt.Fprintf(&summary, "| %.1f | `%s` |\n", d.seconds, d.name)
		j.printf("  %8.1fs %s\n", d.seconds, d.name)
	}
	j.reportRetries(&summary)
	for _, e := range j.flaky {
		j.printf("\n::group::FLAKY %s (first run's output)\n%s\n::endgroup::\n", e.Title, strings.TrimRight(e.Output, "\n"))
		j.printf("::warning title=Flaky test::%s failed beside other tests and passed when rerun alone\n", e.Title)
	}
	if len(j.flaky) > 0 {
		summary.WriteString("\n### Flaky: failed beside other tests, passed rerun alone\n\n")
		for _, e := range j.flaky {
			fmt.Fprintf(&summary, "- `%s`\n", e.Title)
		}
	}
	for _, e := range j.failures {
		j.printf("\n::group::FAIL %s\n%s\n::endgroup::\n", e.Title, strings.TrimRight(e.Output, "\n"))
		j.printf("::error title=Test failed::%s\n", e.Title)
	}
	if len(j.failures) > 0 {
		summary.WriteString("\n### Failed\n\n")
		for _, e := range j.failures {
			fmt.Fprintf(&summary, "- `%s`\n", e.Title)
		}
	}
	return appendFile(envValue(j.env, "GITHUB_STEP_SUMMARY"), summary.String())
}
