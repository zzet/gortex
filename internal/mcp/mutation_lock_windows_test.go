//go:build windows

package mcp

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

const mcpHoldFileHelperEnv = "GORTEX_MCP_TEST_HOLD_SHARING_FILE"

func TestHelperHoldFileForMCPRenameSharingViolation(t *testing.T) {
	path := os.Getenv(mcpHoldFileHelperEnv)
	if path == "" {
		return
	}
	h := openBatchTargetNoDelete(t, path)
	defer func() { _ = syscall.CloseHandle(h) }()
	fmt.Fprintln(os.Stdout, "ready")
	buf := make([]byte, 1)
	_, _ = os.Stdin.Read(buf)
}

func TestEditFileRenameBlockedByAnotherProcessNamesSharingViolation(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "locked.go")
	const original = "package p\nfunc Before() {}\n"
	require.NoError(t, os.WriteFile(target, []byte(original), 0o644))

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldFileForMCPRenameSharingViolation$")
	cmd.Env = append(os.Environ(), mcpHoldFileHelperEnv+"="+target)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready", strings.TrimSpace(line))

	s := newMutationServer()
	res, err := s.handleEditFile(context.Background(), editFileRequest(map[string]any{
		"path":       target,
		"old_string": "Before",
		"new_string": "After",
	}))
	require.NoError(t, err)
	require.True(t, res.IsError)
	msg := resultText(res)
	require.True(t, strings.Contains(msg, "held open by another handle") || strings.Contains(msg, "access denied after retrying"),
		"expected held-handle or retried access-denied message, got %q", msg)

	got, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, original, string(got))
}
