//go:build linux || (darwin && cgo)

package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProxySessionStaysInItsProject: the host starts the server in another
// project than its own directory, as an editor with several windows does. The
// calls name that project until the host moves, and again once it is back.
func TestProxySessionStaysInItsProject(t *testing.T) {
	host, project, moved := gitProjectDir(t), gitProjectDir(t), gitProjectDir(t)
	socket := proxyStdioSocket(t)
	server := startProxyStdioDaemon(t, socket)
	t.Chdir(host)
	driver := startProxyStdioDriverIn(t, socket, project)
	server.waitSession(t)
	driver.send(t, testMCPInitialize)
	requireTestResult(t, driver.next(t, proxyStdioDriverWait), "1")

	id := 1
	callCWD := func() string {
		t.Helper()
		id++ // the daemon answers a repeated request from its cache
		driver.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"search","arguments":{}}}`, id))
		requireTestResult(t, driver.next(t, proxyStdioDriverWait), fmt.Sprint(id))
		return server.dispatcher.lastCallCWD()
	}
	require.Equal(t, project, callCWD())
	t.Chdir(moved)
	require.Equal(t, moved, callCWD())
	t.Chdir(host)
	require.Equal(t, project, callCWD())
}

// TestParentProcessCWDHelper is the child half of
// TestParentProcessCWD_FollowsParentChdir: for each line on stdin it prints
// what parentProcessCWD reports.
func TestParentProcessCWDHelper(t *testing.T) {
	if os.Getenv("GORTEX_PARENT_CWD_HELPER") != "1" {
		t.Skip("helper process")
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		fmt.Println(parentProcessCWD())
	}
}

// TestParentProcessCWD_FollowsParentChdir: a running child sees each chdir its
// parent makes after the child started, as the proxy does when the MCP host
// enters a worktree, and sees nothing once that directory is deleted.
func TestParentProcessCWD_FollowsParentChdir(t *testing.T) {
	launch, moved := t.TempDir(), t.TempDir()
	t.Chdir(launch)

	cmd := exec.Command(os.Args[0], "-test.run=^TestParentProcessCWDHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GORTEX_PARENT_CWD_HELPER=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	out := bufio.NewScanner(stdout)

	childSees := func() string {
		t.Helper()
		_, err := fmt.Fprintln(stdin)
		require.NoError(t, err)
		require.True(t, out.Scan(), "helper exited: %v", out.Err())
		return out.Text()
	}
	realPath := func(dir string) string {
		t.Helper()
		resolved, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		return resolved
	}

	require.Equal(t, realPath(launch), childSees())
	t.Chdir(moved)
	require.Equal(t, realPath(moved), childSees())

	removed := filepath.Join(moved, "removed")
	require.NoError(t, os.Mkdir(removed, 0o755))
	t.Chdir(removed)
	require.NoError(t, os.Remove(removed))
	require.Empty(t, childSees(), "a deleted directory is not a place to resolve against")
}
