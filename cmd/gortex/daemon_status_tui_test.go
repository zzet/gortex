package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

var tuiANSI = regexp.MustCompile("\x1b\\[[0-9;]*m")

// driveStatusTUI renders one --watch frame without a terminal: seed the
// window size, then feed the status snapshot the fetch loop would deliver.
func driveStatusTUI(t *testing.T, width int, st daemon.StatusResponse) string {
	t.Helper()
	m := newStatusTUI(time.Second)
	model, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 40})
	m = model.(statusTUI)
	model, _ = m.Update(tuiStatusMsg(st))
	return model.(statusTUI).View()
}

// Strict-relation fallback is not a degraded watcher: the watcher can be
// live (the inotify-coverage reason fires precisely there), so the reason
// shows in its own section while the repo row keeps its ordinary state —
// counts for a healthy repo, its failure state for a failed one, the
// poller state for a poller repo. Mirrors the plain status warning block.
func TestStatusTUIViewShowsStrictRelationFallback(t *testing.T) {
	const reason = "inotify coverage unverified after queue overflow or dropped events"
	base := func(row daemon.TrackedRepoStatus) daemon.StatusResponse {
		return daemon.StatusResponse{
			Version:            "v0.65.0",
			PID:                1234,
			Ready:              true,
			EnrichmentComplete: true,
			TrackedRepos:       []daemon.TrackedRepoStatus{row},
		}
	}

	t.Run("healthy watcher keeps counts and is not degraded", func(t *testing.T) {
		view := driveStatusTUI(t, 100, base(daemon.TrackedRepoStatus{
			Prefix:                       "healthy",
			Path:                         "/work/healthy",
			Files:                        42,
			Nodes:                        1000,
			Edges:                        2000,
			WatchMode:                    "live",
			StrictRelationFallbackReason: reason,
		}))
		// The frame is logged so a `go test -v` run in a PTY shows the
		// actual rendered --watch layout for eyeballing.
		t.Logf("\n%s", view)
		plain := tuiANSI.ReplaceAllString(view, "")
		require.Contains(t, plain, "strict relation reads use full checks until the watcher restarts")
		require.Contains(t, plain, reason)
		require.Contains(t, plain, "42f", "the healthy row must keep its counts: %s", plain)
		require.Contains(t, plain, "1,000n")
		require.NotContains(t, plain, "DEGRADED")
		require.NotContains(t, plain, "POLLER")
	})

	t.Run("ordinary failure state is not hidden by the strict note", func(t *testing.T) {
		view := driveStatusTUI(t, 100, base(daemon.TrackedRepoStatus{
			Prefix:                       "failed",
			Path:                         "/work/failed",
			Files:                        42,
			FailedFiles:                  3,
			UnreadableFiles:              1,
			WatchMode:                    "live",
			StrictRelationFallbackReason: reason,
		}))
		t.Logf("\n%s", view)
		plain := tuiANSI.ReplaceAllString(view, "")
		require.Contains(t, plain, "DEGRADED — 3 failed, 1 unreadable")
		require.Contains(t, plain, reason)
	})

	t.Run("poller fallback row still shows the strict note", func(t *testing.T) {
		view := driveStatusTUI(t, 100, base(daemon.TrackedRepoStatus{
			Prefix:                       "poller",
			Path:                         "/work/poller",
			Files:                        42,
			WatchMode:                    "poller",
			WatcherFallback:              true,
			StrictRelationFallbackReason: reason,
		}))
		t.Logf("\n%s", view)
		plain := tuiANSI.ReplaceAllString(view, "")
		require.Contains(t, plain, "POLLER — adaptive poller fallback")
		require.Contains(t, plain, reason)
	})

	t.Run("no strict reason, no section", func(t *testing.T) {
		view := driveStatusTUI(t, 100, base(daemon.TrackedRepoStatus{
			Prefix:    "healthy",
			Path:      "/work/healthy",
			Files:     42,
			WatchMode: "live",
		}))
		plain := tuiANSI.ReplaceAllString(view, "")
		require.NotContains(t, plain, "strict relation reads")
	})

	t.Run("many affected repos are capped", func(t *testing.T) {
		var rows []daemon.TrackedRepoStatus
		for i := range 8 {
			rows = append(rows, daemon.TrackedRepoStatus{
				Prefix:                       fmt.Sprintf("repo-%d", i),
				Path:                         "/work/x",
				Files:                        1,
				WatchMode:                    "live",
				StrictRelationFallbackReason: reason,
			})
		}
		st := daemon.StatusResponse{
			Version:            "v0.65.0",
			PID:                1234,
			Ready:              true,
			EnrichmentComplete: true,
			TrackedRepos:       rows,
		}
		view := driveStatusTUI(t, 100, st)
		t.Logf("\n%s", view)
		plain := tuiANSI.ReplaceAllString(view, "")
		require.Equal(t, tuiStrictNotesMax, strings.Count(plain, reason),
			"the strict section caps at %d rows instead of growing offscreen", tuiStrictNotesMax)
		require.Contains(t, plain, "+5 more")
		require.LessOrEqual(t, strings.Count(plain, "\n")+1, 40,
			"the frame must fit the 40-line terminal it was sized for")
	})

	t.Run("narrow terminal truncates instead of overflowing", func(t *testing.T) {
		const width = 48
		view := driveStatusTUI(t, width, base(daemon.TrackedRepoStatus{
			Prefix:                       "healthy",
			Path:                         "/work/healthy",
			Files:                        42,
			Nodes:                        1000,
			Edges:                        2000,
			WatchMode:                    "live",
			StrictRelationFallbackReason: reason,
		}))
		t.Logf("\n%s", view)
		var sawReason bool
		for _, line := range strings.Split(view, "\n") {
			plain := tuiANSI.ReplaceAllString(line, "")
			if strings.Contains(plain, "strict relation reads") || strings.Contains(plain, "inotify") {
				sawReason = true
				require.LessOrEqual(t, lipgloss.Width(line), width,
					"strict-note line overflows a %d-col terminal: %q", width, plain)
			}
		}
		require.True(t, sawReason, "the strict note vanished at narrow width")
	})
}
