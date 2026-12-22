//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPendingTextWindowsRenameDenialClassification(t *testing.T) {
	for _, goos := range []string{"windows", "darwin", "linux"} {
		for _, errno := range []syscall.Errno{5, 32, 2, 13} {
			err := &os.LinkError{Op: "rename", Old: "owned", New: "owned.old", Err: errno}
			require.Equal(t, goos == "windows" && (errno == 5 || errno == 32), pendingTextWindowsRenameDenied(goos, err))
		}
	}
	require.False(t, pendingTextWindowsRenameDenied("windows", nil))
}
