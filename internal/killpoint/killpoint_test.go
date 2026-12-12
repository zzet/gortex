package killpoint

import (
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// samplePhases are phase names of the kind callers pass. The package does
// not define phases; any string is one.
var samplePhases = []string{
	"indexrepo_evicted", "eviction", "node_loop", "edge_loop", "fts",
	"published", "direct_first_index", "warmup_resolve", "deferred_passes",
	"", "not_a_phase",
}

// requireUnarmed skips when this test process was itself started armed
// (only the helper child of the process test should be) and fails when an
// earlier test left the seam armed.
func requireUnarmed(t *testing.T) {
	t.Helper()
	if startValue != "" {
		t.Skipf("%s is set in this test process's environment", EnvVar)
	}
	require.Empty(t, Armed(), "an earlier test left the seam armed")
}

func TestKillPointUnarmedAllocatesNothing(t *testing.T) {
	requireUnarmed(t)
	allocs := testing.AllocsPerRun(1000, func() {
		Reached("node_loop")
	})
	require.Zero(t, allocs, "an unarmed Reached must not allocate")
}

// An unarmed process never parks, whatever phase it reaches, and setting
// the variable after start does not arm it.
func TestKillPointUnarmedNeverParks(t *testing.T) {
	requireUnarmed(t)
	t.Setenv(EnvVar, "node_loop")
	core, logs := observer.New(zapcore.DebugLevel)
	require.Empty(t, ArmFromEnv(zap.New(core)), "only the start environment arms the seam")
	require.Empty(t, Armed())
	require.Zero(t, logs.Len(), "an unarmed seam logs nothing")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, phase := range samplePhases {
			for range 1000 {
				Reached(phase)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Reached parked with the seam unarmed")
	}
}

func TestKillPointParksArmedPhaseOnly(t *testing.T) {
	requireUnarmed(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(arm("edge_loop", zap.NewNop(), func() {
		entered <- struct{}{}
		<-release
	}))
	require.Equal(t, "edge_loop", Armed())

	for _, phase := range append(samplePhases, "edge", "edge_loop_", "EDGE_LOOP", " edge_loop") {
		if phase == "edge_loop" {
			continue
		}
		Reached(phase) // not the armed phase: returns
	}
	select {
	case <-entered:
		t.Fatal("parked at a phase other than the armed one")
	default:
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		Reached("edge_loop")
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("did not park at the armed phase")
	}
	select {
	case <-done:
		t.Fatal("Reached returned while parked")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-done
}

// syncCountingCore counts Sync calls on the logger built over it.
type syncCountingCore struct {
	zapcore.Core
	syncs *atomic.Int32
}

func (c syncCountingCore) Sync() error {
	c.syncs.Add(1)
	return c.Core.Sync()
}

// Arming and parking both log at Error level and sync the logger, the
// parked line before the goroutine blocks, so a parent waiting on the log
// sees it and an accidental arming is hard to miss.
func TestKillPointArmedIsLoud(t *testing.T) {
	requireUnarmed(t)
	inner, logs := observer.New(zapcore.DebugLevel)
	var syncs atomic.Int32
	logger := zap.New(syncCountingCore{Core: inner, syncs: &syncs})

	waited := false
	var linesAtWait int
	var syncsAtWait int32
	t.Cleanup(arm("fts", logger, func() {
		waited = true
		linesAtWait = logs.Len()
		syncsAtWait = syncs.Load()
	}))

	armedLines := logs.All()
	require.Len(t, armedLines, 1)
	require.Equal(t, zapcore.ErrorLevel, armedLines[0].Level)
	require.Contains(t, armedLines[0].Message, "killpoint: armed")
	require.Contains(t, armedLines[0].Message, "test seam for crash-recovery tests")
	require.Equal(t, "fts", armedLines[0].ContextMap()["phase"])
	require.Equal(t, int32(1), syncs.Load(), "arming syncs the logger")

	Reached("fts")
	require.True(t, waited, "Reached at the armed phase parks")
	all := logs.All()
	require.Len(t, all, 2)
	require.Equal(t, 2, linesAtWait, "the parked line is logged before the goroutine parks")
	require.Equal(t, int32(2), syncsAtWait, "the logger is synced before the goroutine parks")
	parked := all[1]
	require.Equal(t, zapcore.ErrorLevel, parked.Level)
	require.Equal(t, fmt.Sprintf("%s%d", ParkedMarker("fts"), os.Getpid()), parked.Message)
}
