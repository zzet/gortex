package indexer

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func pointPublicationFixture(t *testing.T) (string, *Indexer, *Watcher) {
	t.Helper()
	root, idx, w := inertTestWatcher(t, "edit.go", "package p\n\nfunc Before() {}\n")
	// Explicit queue admission exercises the real executor without starting an
	// fsnotify loop. Stop must still join every timer/patch and close its handle.
	w.degradedNoFsnotify = true
	t.Cleanup(func() {
		if !w.mutationAdmissionStopped() {
			require.NoError(t, w.Stop())
		}
	})
	path := filepath.Join(root, "edit.go")
	bumpMtime(t, path, "package p\n\nfunc After() {}\n")
	return path, idx, w
}

func newPointPublication(t *testing.T, name string) *PublicationPhaseRecord {
	t.Helper()
	// Keep room for the separately owned physical successor. Eviction refusal
	// has its own bounded-recorder control below.
	recorder := NewPublicationPhaseRecorder(2, 1)
	t.Cleanup(func() { runtime.KeepAlive(recorder) })
	return recorder.Begin("", name, PublicationSourceMCPEdit, time.Now())
}

func requirePointExecution(t *testing.T, record *PublicationPhaseRecord, want bool) {
	t.Helper()
	offsets := phaseOffsets(record.Snapshot())
	for _, phase := range []PublicationPhase{PublicationCycleStarted, PublicationPatchExecutionStarted, PublicationPatchExecutionFinished,
		PublicationPatchDerivedStarted, PublicationPatchDerivedFinished} {
		if want {
			require.Contains(t, offsets, phase)
		} else {
			require.NotContains(t, offsets, phase, "rejected/shared attempts must not publish receipt-owned spans")
		}
	}
	if want {
		require.NotNil(t, record.Snapshot().laneWait, "only this winning attempt owns its actual lane pair")
		require.NotNil(t, record.Snapshot().patchLaps, "real standalone/MultiWatcher paths must carry the same local scalar collector")
		require.LessOrEqual(t, offsets[PublicationPatchExecutionStarted], offsets[PublicationPatchDerivedStarted])
		require.LessOrEqual(t, offsets[PublicationPatchDerivedStarted], offsets[PublicationPatchDerivedFinished])
		require.LessOrEqual(t, offsets[PublicationPatchDerivedFinished], offsets[PublicationPatchExecutionFinished])
		timing := record.Snapshot().EditTimings()
		require.Equal(t, "measured", timing.States["derived"])
		require.NotNil(t, timing.Milliseconds["derived"])
	} else {
		require.Nil(t, record.Snapshot().laneWait, "rejected/shared attempts must not borrow the winner's lane wait")
		require.Nil(t, record.Snapshot().debounce, "rejected/shared attempts must not borrow the winner's quiet timer")
		require.Nil(t, record.Snapshot().attemptWindow, "rejected/shared attempts must not publish the winner's physical window")
		require.Nil(t, record.Snapshot().admissions, "rejected/shared attempts must not borrow admission measurements")
		require.Nil(t, record.Snapshot().patchLaps, "rejected attempts must not transfer any scalar evidence")
	}
}

func awaitPublicationSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("point execution did not reach its controlled boundary")
	}
}
