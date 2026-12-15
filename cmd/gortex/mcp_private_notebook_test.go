package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/testenv"
)

func TestEmbeddedMCPPrivateNotebookServesLinkedCheckout(t *testing.T) {
	const childIndex = "GORTEX_TEST_PRIVATE_NOTEBOOK_INDEX"
	if index := os.Getenv(childIndex); index != "" {
		redirectTempRoot(t)
		t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(testenv.ShortTempDir(t), "unused.sock"))
		t.Setenv("GORTEX_AUTOSTART", "0")
		t.Setenv("GORTEX_TOOLS", "facade-v1")
		t.Setenv("XDG_DATA_HOME", filepath.Join(filepath.Dir(index), "data"))
		writeTestGlobalConfig(t, config.DefaultGlobalConfigPath(), "mcp:\n  allow_embedded: true\n")
		rootCmd.SetArgs([]string{"mcp", "--index", index, "--private-notebook"})
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))
		return
	}

	testenv.Sandbox(t)
	git := initTestGit(t)
	primary, root := t.TempDir(), t.TempDir()
	checkout := filepath.Join(root, "linked")
	git(primary, "init", "-q")
	git(primary, "commit", "--allow-empty", "-qm", "base")
	git(primary, "worktree", "add", "--detach", checkout, "HEAD")
	writeInitTree(t, checkout, map[string]string{"source.go": "package fixture\nfunc LinkedCheckoutOnly() {}\n"})

	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*testMCPColdWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), childIndex+"="+checkout)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	session := &testMCPSession{frames: testFrameChannel(stdout), stderr: &lockedBuffer{}}
	cmd.Stderr = session.stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("embedded MCP exited with %v", err)
		}
		if t.Failed() {
			t.Logf("embedded MCP stderr:\n%s", session.stderr.String())
		}
	}()

	mustWriteTestFrame(t, stdin, []byte(testMCPInitialize+"\n"))
	requireTestResult(t, nextTestMCPResponse(t, session, "1"), "1")
	mustWriteTestFrame(t, stdin, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"))
	require.Eventually(t, func() bool {
		return strings.Contains(session.stderr.String(), "[gortex] indexed ")
	}, testMCPColdWait, 10*time.Millisecond)
	read := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"operation":"file","target":{"file":%q}}}}`, filepath.Join(checkout, "source.go"))
	mustWriteTestFrame(t, stdin, []byte(read+"\n"))
	reply := nextTestMCPResponse(t, session, "2")
	requireTestResult(t, reply, "2")
	require.Contains(t, strings.Join(testResultTexts(t, reply), ""), "func LinkedCheckoutOnly()")
	require.FileExists(t, filepath.Join(root, "data", "gortex", "notebook-cache", ".gortex", "sidecar.sqlite"))
	require.NoDirExists(t, filepath.Join(checkout, ".gortex"))
}
