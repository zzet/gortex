//go:build unix

package lsp

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func assertChildKilledByPlatformSignal(t *testing.T, state *os.ProcessState) {
	t.Helper()
	wait, ok := state.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, wait.Signaled(), "expected escalated signal kill, got state %v", state)
	require.Equal(t, syscall.SIGKILL, wait.Signal(), "expected SIGKILL after ignoring TERM, got %v", wait.Signal())
}
