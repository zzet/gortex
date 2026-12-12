//go:build performance

package main

import (
	"testing"
	"time"
)

// proxyStdioCPUWindow is how long the idle proxy is measured.
const proxyStdioCPUWindow = 5 * time.Minute

// A proxy with no daemon to reach redials on its backoff and otherwise idles:
// over five minutes it uses under 1% of one CPU.
func TestProxyStdioStoppedDaemonCPU(t *testing.T) {
	// The helper's proxy must outlive the measured window.
	t.Setenv(proxyStdioLifetimeEnv, (proxyStdioCPUWindow + 2*time.Minute).String())
	socket := proxyStdioSocket(t)
	driver := startProxyStdioDriver(t, socket)
	started := time.Now()
	driver.send(t, testMCPInitialize)
	requireTestColdInitialize(t, driver.next(t, testMCPColdWait))
	time.Sleep(proxyStdioCPUWindow)
	driver.requireAlive(t)
	if err := driver.close(t); err != nil {
		t.Fatalf("gortex mcp exit after stdin closed = %v, want success", err)
	}
	wall := time.Since(started)
	state := driver.cmd.ProcessState
	cpu := state.UserTime() + state.SystemTime()
	share := float64(cpu) / float64(wall)
	t.Logf("idle proxy used %s of CPU over %s (%.3f%%)", cpu, wall, share*100)
	if share >= 0.01 {
		t.Fatalf("idle proxy CPU share = %.3f%%, want under 1%%", share*100)
	}
}
