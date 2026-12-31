package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

func TestReloadScopeReady(t *testing.T) {
	loading := daemon.TrackedRepoStatus{Prefix: "app", Name: "app", Path: "/work/app", Loading: true, RebuildPhase: "resolving"}
	ready := daemon.TrackedRepoStatus{Prefix: "lib", Name: "lib", Path: "/work/lib"}
	failed := daemon.TrackedRepoStatus{Prefix: "app", Name: "app", Path: "/work/app", LoadState: daemon.RepoStateFailed, LoadReason: "checkout changed"}
	gone := daemon.TrackedRepoStatus{Prefix: "app", Name: "app", Path: "/work/app", Missing: true}

	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{ready}}, ""))

	pending := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{loading, ready}}, "")
	require.NotNil(t, pending)
	require.False(t, pending.failed)
	require.Equal(t, "app: resolving", pending.reason)

	// A named scope ignores repositories outside it.
	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{loading, ready}}, "lib"))
	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{gone, ready}}, "lib"))
	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{ready}}, "/work/lib/pkg"))

	broken := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{failed}}, "app")
	require.NotNil(t, broken)
	require.True(t, broken.failed)
	require.Equal(t, "app: checkout changed", broken.reason)

	missingRow := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{gone, ready}}, "")
	require.NotNil(t, missingRow)
	require.True(t, missingRow.failed)
	require.Contains(t, missingRow.reason, "missing")

	missing := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{ready}}, "nowhere")
	require.NotNil(t, missing)
	require.True(t, missing.failed)
}

func TestReloadWaitFlagsDefaultToOff(t *testing.T) {
	require.Equal(t, "0s", daemonReloadCmd.Flags().Lookup("wait").DefValue)
	require.Equal(t, "", daemonReloadCmd.Flags().Lookup("repo").DefValue)
}

func TestDaemonReloadWaitRejectsLateReadyStatus(t *testing.T) {
	ctrl := &reloadStatusTestController{
		statusDelay: 60 * time.Millisecond,
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{{Prefix: "lib", Name: "lib", Path: "/work/lib"}},
		},
	}
	err := runReloadWaitTest(t, ctrl, 25*time.Millisecond, "")
	require.ErrorContains(t, err, "was not ready")
}

func TestDaemonReloadWaitRejectsMissingRepo(t *testing.T) {
	ctrl := &reloadStatusTestController{
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{{Prefix: "app", Name: "app", Path: "/work/app", Missing: true}},
		},
	}
	err := runReloadWaitTest(t, ctrl, time.Second, "")
	require.ErrorContains(t, err, "missing")
}

func TestDaemonReloadWaitRespectsReloadErrorsByScope(t *testing.T) {
	const reason = "recover legacy: target checkout changed"
	ctrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["` + reason + `"]}`),
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{{Prefix: "lib", Name: "lib", Path: "/work/lib"}},
		},
	}
	err := runReloadWaitTest(t, ctrl, time.Second, "")
	require.ErrorContains(t, err, reason)

	// Errors for unrelated repositories stay outside a named wait.
	err = runReloadWaitTest(t, ctrl, time.Second, "lib")
	require.NoError(t, err)
}

func runReloadWaitTest(t *testing.T, ctrl daemon.Controller, wait time.Duration, scope string) error {
	t.Helper()
	prevWait, prevScope := daemonReloadWait, daemonReloadScope
	daemonReloadWait, daemonReloadScope = wait, scope
	t.Cleanup(func() {
		daemonReloadWait, daemonReloadScope = prevWait, prevScope
	})

	dir := testenv.ShortTempDir(t)
	socket := filepath.Join(dir, "s")
	t.Setenv("GORTEX_DAEMON_SOCKET", socket)
	t.Setenv("GORTEX_DAEMON_PIDFILE", filepath.Join(dir, "p"))
	t.Setenv("GORTEX_DAEMON_STATEFILE", filepath.Join(dir, "state.json"))

	server := daemon.New(socket, "test", zap.NewNop())
	server.Controller = ctrl
	require.NoError(t, server.Listen())
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() { stopProxyRestartDaemon(t, server, done) })

	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	return runDaemonReload(cmd, nil)
}

type reloadStatusTestController struct {
	daemon.Controller
	reloadResult json.RawMessage
	status       daemon.StatusResponse
	statusDelay  time.Duration
}

func (c *reloadStatusTestController) Reload(context.Context) (json.RawMessage, error) {
	return c.reloadResult, nil
}

func (c *reloadStatusTestController) Status(context.Context) (daemon.StatusResponse, error) {
	if c.statusDelay > 0 {
		time.Sleep(c.statusDelay)
	}
	return c.status, nil
}
