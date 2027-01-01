package main

import (
	"fmt"
	"io"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

// applyWatcherStatus stamps live-vs-poller watcher status onto each tracked
// repository row and updates the top-level fallback count. Calling it with an
// updated map after background live-watcher promotion clears stale fallback
// fields cleanly.
func applyWatcherStatus(st *daemon.StatusResponse, statuses map[string]indexer.RepoWatchStatus) {
	st.WatcherFallbackRepos = 0
	for i := range st.TrackedRepos {
		r := &st.TrackedRepos[i]
		r.WatchMode = ""
		r.WatcherFallback = false
		r.WatcherFallbackReason = ""
		r.WatcherFallbackSinceUnix = 0
		r.WatcherRetryCount = 0
		r.WatcherNextRetryUnix = 0

		ws, ok := statuses[r.Prefix]
		r.StrictRelationFallbackReason = ws.StrictRelationFallbackReason
		if !ok {
			continue
		}
		r.WatchMode = string(ws.Mode)
		if ws.PollerFallback {
			r.WatcherFallback = true
			r.WatcherFallbackReason = ws.Reason
			if !ws.FallbackSince.IsZero() {
				r.WatcherFallbackSinceUnix = ws.FallbackSince.Unix()
			}
			r.WatcherRetryCount = ws.RetryCount
			if ws.Retrying && !ws.NextRetryAt.IsZero() {
				r.WatcherNextRetryUnix = ws.NextRetryAt.Unix()
			}
			st.WatcherFallbackRepos++
		} else if ws.Mode == indexer.WatchModeFailed {
			r.WatcherFallbackReason = ws.Reason
		}
	}
}

// renderWatcherFallbackWarning reports strict-read full checks separately
// from adaptive poller fallback and watcher startup failures.
func renderWatcherFallbackWarning(w io.Writer, rows []daemon.TrackedRepoStatus) {
	renderWatcherFallbackWarningAt(w, rows, time.Now())
}

func renderWatcherFallbackWarningAt(w io.Writer, rows []daemon.TrackedRepoStatus, now time.Time) {
	var fallbacks []daemon.TrackedRepoStatus
	var failed []daemon.TrackedRepoStatus
	printedRelationHeader := false
	for _, r := range rows {
		if r.StrictRelationFallbackReason != "" {
			if !printedRelationHeader {
				fmt.Fprintln(w, "\nStrict relation reads use full checks until the watcher restarts:")
				printedRelationHeader = true
			}
			fmt.Fprintf(w, "     %-24s %s\n", r.Prefix, r.StrictRelationFallbackReason)
		}
		if r.WatcherFallback {
			fallbacks = append(fallbacks, r)
		} else if r.WatchMode == string(indexer.WatchModeFailed) {
			failed = append(failed, r)
		}
	}
	if len(fallbacks) > 0 {
		subject := "repo is using the adaptive poller fallback"
		if len(fallbacks) > 1 {
			subject = "repos are using the adaptive poller fallback"
		}
		fmt.Fprintf(w, "\n!! %d tracked %s (live file watcher unavailable):\n", len(fallbacks), subject)
		for _, r := range fallbacks {
			reason := r.WatcherFallbackReason
			if reason == "" {
				reason = "native file watcher unavailable; using adaptive poller"
			}
			retryNote := formatWatcherRetryNote(r, now)
			if retryNote != "" {
				fmt.Fprintf(w, "     %-24s %s [%s]\n", r.Prefix, reason, retryNote)
			} else {
				fmt.Fprintf(w, "     %-24s %s\n", r.Prefix, reason)
			}
		}
		fmt.Fprintln(w, "   The daemon retries the live file watcher automatically in the background; raise GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT if startup load is persistent.")
	}
	if len(failed) > 0 {
		subject := "repo has no active file watcher"
		if len(failed) > 1 {
			subject = "repos have no active file watcher"
		}
		fmt.Fprintf(w, "\n!! %d tracked %s:\n", len(failed), subject)
		for _, r := range failed {
			reason := r.WatcherFallbackReason
			if reason == "" {
				reason = "file watcher failed to start"
			}
			fmt.Fprintf(w, "     %-24s %s\n", r.Prefix, reason)
		}
	}
}

func formatWatcherRetryNote(r daemon.TrackedRepoStatus, now time.Time) string {
	if r.WatcherNextRetryUnix <= 0 && r.WatcherRetryCount <= 0 {
		return ""
	}
	var parts string
	if r.WatcherRetryCount == 1 {
		parts = "1 retry"
	} else if r.WatcherRetryCount > 1 {
		parts = fmt.Sprintf("%d retries", r.WatcherRetryCount)
	}
	if r.WatcherNextRetryUnix > 0 {
		nextIn := time.Unix(r.WatcherNextRetryUnix, 0).Sub(now).Truncate(time.Second)
		if nextIn < 0 {
			nextIn = 0
		}
		nextStr := "next live-watcher retry in " + formatDuration(nextIn)
		if parts != "" {
			return parts + ", " + nextStr
		}
		return nextStr
	}
	return parts
}
