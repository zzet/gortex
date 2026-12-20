//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

func TestCanonicalReadCallbackFatalDoesNotStrandHandler(t *testing.T) {
	const markerEnv = "GORTEX_CANONICAL_CALLBACK_JOIN_TEST"
	if marker := os.Getenv(markerEnv); marker != "" {
		_, _ = canonicalReadWithOwner(t, func(onOwner func(func()) bool) (*mcplib.CallToolResult, error) {
			if onOwner(func() { t.Fatal("controlled owning-test callback failure") }) {
				return mcplib.NewToolResultError("fatal callback returned"), nil
			}
			// This runs only after the owner's fatal assertion stopped the callback.
			// The helper must join this completion before test-process cleanup exits.
			if err := os.WriteFile(marker, []byte("handler joined"), 0600); err != nil {
				return nil, err
			}
			return mcplib.NewToolResultError("fixture callback aborted"), nil
		})
		return
	}
	marker := filepath.Join(t.TempDir(), "handler-joined")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, executable, "-test.run=^TestCanonicalReadCallbackFatalDoesNotStrandHandler$")
	child.Env = append(os.Environ(), markerEnv+"="+marker)
	output, err := child.CombinedOutput()
	require.NoError(t, ctx.Err(), "fatal fixture callback must not wait for the production firewall: %s", output)
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "the child's controlled test assertion must fail: %s", output)
	require.Contains(t, string(output), "controlled owning-test callback failure")
	joined, err := os.ReadFile(marker)
	require.NoError(t, err, "the aborted callback's handler must finish before the failed test exits")
	require.Equal(t, "handler joined", string(joined))
}
