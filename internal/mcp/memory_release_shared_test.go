package mcp

import (
	"testing"
	"time"
)

func waitForMemoryReleaseSchedulerIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !osMemoryReleaseScheduled.Load() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("memory release scheduler did not become idle")
}
