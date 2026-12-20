//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/runtimeactivity"
)

// The C heap trim follows the Go release: never while tracked work runs, and
// once the quiet window admits a release decision. Go's idle heap is kept
// under the release threshold so only the trim is observed.
func TestIdleReleaseTrimsCHeapOnlyWhenQuiet(t *testing.T) {
	waitForMemoryReleaseSchedulerIdle(t)
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_MIN_MB", "1048576") // 1 TiB
	t.Setenv("GORTEX_DAEMON_MEMRELEASE_COOLDOWN", "0")
	var trims atomic.Int32
	SetCHeapTrimmer(func() { trims.Add(1) })
	t.Cleanup(func() { SetCHeapTrimmer(nil) })

	runtimeactivity.Begin("warmup")
	done, retryAfter := releaseIdleMCPHeap(nil, "busy")
	runtimeactivity.End("warmup")
	if done || retryAfter <= 0 {
		t.Fatalf("release during background work = (%v, %v), want deferred retry", done, retryAfter)
	}
	if got := trims.Load(); got != 0 {
		t.Fatalf("C heap trimmed %d times while work was active, want 0", got)
	}

	if done, retryAfter := releaseIdleMCPHeap(nil, "quiet"); !done || retryAfter != 0 {
		t.Fatalf("quiet release = (%v, %v), want (true, 0)", done, retryAfter)
	}
	if got := trims.Load(); got != 1 {
		t.Fatalf("C heap trimmed %d times after the quiet window, want 1", got)
	}
}
