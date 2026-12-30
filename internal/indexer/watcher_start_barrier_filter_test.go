//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/gortexhq/fswatcher/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// TestWatcherStartCompletesOnCanonicalGitRoot is the regression for the
// watcher that never started on macOS. The startup barrier writes its marker
// into <root>/.git to keep it out of git status, and the backend was handed an
// exclude matcher whose builtin list drops .git — so the barrier waited five
// seconds for an event the backend had already thrown away, Start failed for
// every tracked repo on every daemon start, and live watching was dead while
// the daemon kept reporting the index fresh.
func TestWatcherStartCompletesOnCanonicalGitRoot(t *testing.T) {
	dir := canonicalTempRoot(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc Value() {}\n")

	w := newBarrierTestWatcher(t, dir, config.WatchConfig{Enabled: true, DebounceMs: 1})
	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })

	require.Empty(t, w.DegradedReason(), "a healthy start must not report degradation")
}

// TestWatcherExcludeFilterAdmitsHandshakeProbes pins the asymmetry the fix
// depends on: ignored trees stay filtered at the backend, but the watcher's
// own handshake probe is never filtered at either supported location. Both the
// Darwin startup barrier and the Linux confirmWatchActive probe rely on
// observing their own marker, so filtering it is always a self-inflicted hang.
func TestWatcherExcludeFilterAdmitsHandshakeProbes(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(&Indexer{rootPath: root}, config.WatchConfig{Paths: []string{root}}, zap.NewNop())
	require.NoError(t, err)
	filter := &watcherExcludeFilter{w: w}

	for _, rel := range []string{
		filepath.Join(".git", nextProbeBase(0)),
		nextProbeBase(1),
	} {
		require.True(t, filter.ShouldInclude(filepath.Join(root, rel)),
			"%s is the watcher's own handshake and must reach the barrier", rel)
	}

	// The optimisation the filter exists for is unchanged.
	for _, rel := range []string{
		".git/objects/ab/cdef", "node_modules/pkg/index.js",
		filepath.Join("node_modules", nextProbeBase(0)),
		filepath.Join(".git", nextProbeBase(0)+".go"),
		filepath.Join(".git", probeMarker+"123-456-789-0"),
	} {
		require.False(t, filter.ShouldInclude(filepath.Join(root, rel)),
			"%s must still be filtered at the backend", rel)
	}
}

func TestWatcherOnlyAbsorbsOwnProbeEvents(t *testing.T) {
	root := canonicalTempRoot(t)
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(root)
	w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	probe := nextProbeBase(0)
	var observed []string
	w.OnSourceEvent(func(path string) { observed = append(observed, path) })
	replay := make(map[string]fswatcher.WatchEvent)
	deliver := func(path string) {
		event := fswatcher.WatchEvent{Path: path, Types: []fswatcher.EventType{fswatcher.EventChmod}}
		w.mergeInitialReplayEvent(replay, event)
		w.handleEvent(event)
	}
	deliver(filepath.Join(root, probe))
	deliver(filepath.Join(root, ".git", probe))
	files := []string{
		filepath.Join(root, "notes"+probe+".go"),
		filepath.Join(root, probe+".go"),
		filepath.Join(root, probeMarker+"123-456-789-0"),
		filepath.Join(root, "sub", probe),
		filepath.Join(root, "sub", ".git", probe),
	}
	for _, path := range files {
		deliver(path)
		require.Contains(t, replay, path)
	}
	require.Len(t, replay, len(files))
	require.Equal(t, files, observed)
}

// TestWatcherStartDegradesWhenBarrierIncomplete pins the second half of the
// outage: a barrier that does not complete used to fail Start outright, which
// left the repository with no live watching, no poller and no degraded reason
// — staleness with nothing to report it. The barrier is an ordering guarantee,
// not a liveness requirement, so an incomplete one now degrades loudly and
// keeps watching.
func TestWatcherStartDegradesWhenBarrierIncomplete(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the startup marker barrier is Darwin-specific")
	}
	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "1ns")
	dir := canonicalTempRoot(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc Value() {}\n")

	w := newBarrierTestWatcher(t, dir, config.WatchConfig{Enabled: true, DebounceMs: 1})
	var degraded string
	w.OnDegraded(func(reason string) { degraded = reason })

	require.NoError(t, w.Start([]string{dir}),
		"an unobserved barrier must not leave the repository unwatched")
	t.Cleanup(func() { _ = w.Stop() })

	require.NotEmpty(t, w.DegradedReason(), "silent staleness: the watcher degraded without saying so")
	require.NotEmpty(t, degraded, "the degraded callback drives the daemon health push")
	require.NotNil(t, w.poller, "the adaptive poller is the fallback for what the barrier missed")

	// Live watching still works — the whole point of degrading over failing.
	writeTestFile(t, filepath.Join(dir, "added.go"), "package sample\n\nfunc Added() {}\n")
	require.Eventually(t, func() bool {
		return len(w.indexer.graph.FindNodesByName("Added")) > 0
	}, 10*time.Second, 25*time.Millisecond, "a degraded watcher must still deliver live edits")
}

// TestStartupBarrierIncompleteErrorIsDiagnosable pins the operator-facing half
// of the report: the single warn line named neither which root was waiting nor
// whether any events arrived at all, so a dead stream and a filter swallowing
// the handshake were indistinguishable.
func TestStartupBarrierIncompleteErrorIsDiagnosable(t *testing.T) {
	dir := t.TempDir()
	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(dir)
	w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
	require.NoError(t, err)
	w.fsw = newStartupBarrierFakeWatcher()

	err = w.reconcileInitialReplayThroughMarkers([]string{dir}, 10*time.Millisecond)
	require.ErrorIs(t, err, errStartupBarrierIncomplete,
		"a published-but-unobserved barrier is a liveness fault, not a setup fault")
	require.ErrorContains(t, err, "did not complete")
	require.ErrorContains(t, err, dir, "the failing root must be named")
	require.ErrorContains(t, err, "0 event(s) observed",
		"an empty stream must be distinguishable from a filtered handshake")
}

// TestStartupBarrierMarkerCreationStaysFailClosed guards the line between the
// two failure classes: a root we cannot write a marker into is a setup fault
// the operator must fix, and degrading past it would hide a broken install.
func TestStartupBarrierMarkerCreationStaysFailClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permissions")
	}
	dir := t.TempDir()
	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(dir)
	w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
	require.NoError(t, err)
	w.fsw = newStartupBarrierFakeWatcher()
	w.initialReplayMarkerCreating = blockStartupMarkerCreation(t, dir)

	err = w.reconcileInitialReplayThroughMarkers([]string{dir}, time.Second)
	require.Error(t, err)
	require.NotErrorIs(t, err, errStartupBarrierIncomplete,
		"an unwritable root must stay fail-closed rather than degrade")
	require.ErrorContains(t, err, "create startup stream marker")
}

func TestStartupBarrierTimeoutHonoursEnvOverride(t *testing.T) {
	require.Equal(t, defaultStartupBarrierTimeout, startupBarrierTimeout())

	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "30s")
	require.Equal(t, 30*time.Second, startupBarrierTimeout())

	for _, bad := range []string{"", "nonsense", "0s", "-5s"} {
		t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", bad)
		require.Equal(t, defaultStartupBarrierTimeout, startupBarrierTimeout(),
			"%q must fall back to the default rather than disarm the barrier", bad)
	}
}

// The root handed to the backend must be spelled as in the events it reports.
// The backend drops an event that lies below none of its roots.
func TestBackendWatchPathMatchesReportedEventForm(t *testing.T) {
	raw := t.TempDir()
	resolved, err := filepath.EvalSymlinks(raw)
	require.NoError(t, err)

	require.Equal(t, resolved, backendWatchPath(raw))

	// A path that cannot be resolved is registered as given rather than dropped.
	missing := filepath.Join(raw, "no-such-dir")
	require.Equal(t, missing, backendWatchPath(missing))
}
