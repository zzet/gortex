package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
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

	// Errors for the selected repository still fail even when the previous graph is ready.
	const appReason = "read tracking intents of app: temporary catalog error"
	appCtrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["` + appReason + `"]}`),
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "app", Name: "app", Path: "/work/app"},
				{Prefix: "lib", Name: "lib", Path: "/work/lib"},
			},
		},
	}
	err = runReloadWaitTest(t, appCtrl, time.Second, "app")
	require.ErrorContains(t, err, appReason)

	err = runReloadWaitTest(t, appCtrl, time.Second, "/work/app")
	require.ErrorContains(t, err, appReason)

	err = runReloadWaitTest(t, appCtrl, time.Second, "lib")
	require.NoError(t, err)

	// Repository prefixes containing spaces keep their full identity so an error
	// for "team app" fails waits for "team app" (by name or path) without failing
	// an unrelated repository named "app".
	const spacedReason = "read tracking intents of team app: temporary catalog error"
	spacedCtrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["` + spacedReason + `"]}`),
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "team app", Name: "team app", Path: "/work/team app"},
				{Prefix: "app", Name: "app", Path: "/work/app"},
			},
		},
	}
	err = runReloadWaitTest(t, spacedCtrl, time.Second, "team app")
	require.ErrorContains(t, err, spacedReason)

	err = runReloadWaitTest(t, spacedCtrl, time.Second, "/work/team app")
	require.ErrorContains(t, err, spacedReason)

	err = runReloadWaitTest(t, spacedCtrl, time.Second, "app")
	require.NoError(t, err)

	err = runReloadWaitTest(t, spacedCtrl, time.Second, "/work/app")
	require.NoError(t, err)

	// Admitted repository names containing colons keep their full identity both
	// for legacy error strings (matched against known repos) and for structured
	// error_details responses.
	const colonReason = "read tracking intents of team:app: temporary catalog error"
	colonRepos := []daemon.TrackedRepoStatus{
		{Prefix: "team:app", Name: "team:app", Path: "/work/team:app"},
		{Prefix: "team", Name: "team", Path: "/work/team"},
	}
	legacyColonCtrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["` + colonReason + `"]}`),
		status:       daemon.StatusResponse{TrackedRepos: colonRepos},
	}
	err = runReloadWaitTest(t, legacyColonCtrl, time.Second, "team:app")
	require.ErrorContains(t, err, colonReason)

	err = runReloadWaitTest(t, legacyColonCtrl, time.Second, "/work/team:app")
	require.ErrorContains(t, err, colonReason)

	err = runReloadWaitTest(t, legacyColonCtrl, time.Second, "team")
	require.NoError(t, err)

	err = runReloadWaitTest(t, legacyColonCtrl, time.Second, "/work/team")
	require.NoError(t, err)

	structuredColonCtrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["` + colonReason + `"],"error_details":[{"repo":"team:app","message":"` + colonReason + `"}]}`),
		status:       daemon.StatusResponse{TrackedRepos: colonRepos},
	}
	err = runReloadWaitTest(t, structuredColonCtrl, time.Second, "team:app")
	require.ErrorContains(t, err, colonReason)

	err = runReloadWaitTest(t, structuredColonCtrl, time.Second, "/work/team:app")
	require.ErrorContains(t, err, colonReason)

	err = runReloadWaitTest(t, structuredColonCtrl, time.Second, "team")
	require.NoError(t, err)

	err = runReloadWaitTest(t, structuredColonCtrl, time.Second, "/work/team")
	require.NoError(t, err)
}

func TestDaemonReloadWaitBoundsDelayedStatusHandshake(t *testing.T) {
	prevWait, prevScope := daemonReloadWait, daemonReloadScope
	daemonReloadWait, daemonReloadScope = 40*time.Millisecond, ""
	t.Cleanup(func() {
		daemonReloadWait, daemonReloadScope = prevWait, prevScope
	})

	dir := testenv.ShortTempDir(t)
	socket := filepath.Join(dir, "s")
	t.Setenv("GORTEX_DAEMON_SOCKET", socket)
	t.Setenv("GORTEX_DAEMON_PIDFILE", filepath.Join(dir, "p"))
	t.Setenv("GORTEX_DAEMON_STATEFILE", filepath.Join(dir, "state.json"))

	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		// First connection: complete reload cleanly.
		reloadConn, err := ln.Accept()
		if err != nil {
			return
		}
		reader := bufio.NewReader(reloadConn)
		if _, err := reader.ReadBytes('\n'); err != nil {
			_ = reloadConn.Close()
			return
		}
		_ = daemon.WriteJSONLine(reloadConn, daemon.HandshakeAck{OK: true})
		if _, err := reader.ReadBytes('\n'); err != nil {
			_ = reloadConn.Close()
			return
		}
		_ = daemon.WriteJSONLine(reloadConn, daemon.ControlResponse{
			OK:     true,
			Result: json.RawMessage(`{}`),
		})
		_ = reloadConn.Close()

		// Second connection: accept status socket, then delay handshake past the wait deadline.
		statusConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer statusConn.Close()
		time.Sleep(200 * time.Millisecond)
	}()

	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	start := time.Now()
	err = runDaemonReload(cmd, nil)
	elapsed := time.Since(start)
	require.ErrorContains(t, err, "was not ready")
	require.Less(t, elapsed, 150*time.Millisecond)
	<-statusDone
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

func TestDaemonReloadWaitNestedCheckouts(t *testing.T) {
	// When a nested checkout is ready and its parent failed, waiting for the
	// nested checkout by name or by full path both succeed, while waiting for
	// the parent fails either way.
	nestedCtrl := &reloadStatusTestController{
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "parent", Name: "parent", Path: "/work/parent", LoadState: daemon.RepoStateFailed, LoadReason: "parent index failed"},
				{Prefix: "component", Name: "component", Path: "/work/parent/component"},
			},
		},
	}
	require.NoError(t, runReloadWaitTest(t, nestedCtrl, time.Second, "component"))
	require.NoError(t, runReloadWaitTest(t, nestedCtrl, time.Second, "/work/parent/component"))
	require.ErrorContains(t, runReloadWaitTest(t, nestedCtrl, time.Second, "parent"), "parent index failed")
	require.ErrorContains(t, runReloadWaitTest(t, nestedCtrl, time.Second, "/work/parent"), "parent index failed")

	// When a configured child checkout failed registration and has no status
	// row, waiting by name or by its full path both report the error instead of
	// accepting the ready parent ancestor.
	const childReason = "missing-child: checkout does not exist"
	missingChildCtrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["` + childReason + `"],"error_details":[{"repo":"missing-child","path":"/work/parent/missing-child","message":"` + childReason + `"}]}`),
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "parent", Name: "parent", Path: "/work/parent"},
			},
		},
	}
	require.ErrorContains(t, runReloadWaitTest(t, missingChildCtrl, time.Second, "missing-child"), childReason)
	require.ErrorContains(t, runReloadWaitTest(t, missingChildCtrl, time.Second, "/work/parent/missing-child"), childReason)
	require.NoError(t, runReloadWaitTest(t, missingChildCtrl, time.Second, "parent"))
	require.NoError(t, runReloadWaitTest(t, missingChildCtrl, time.Second, "/work/parent"))
}

func TestDaemonReloadWaitFromInsideTrackedRepo(t *testing.T) {
	cwd := testenv.ShortTempDir(t)
	t.Chdir(cwd)

	// Bare names must not match the current directory's tracked repository.
	currentReadyCtrl := &reloadStatusTestController{
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "current", Name: "current", Path: cwd},
			},
		},
	}
	require.ErrorContains(t, runReloadWaitTest(t, currentReadyCtrl, time.Second, "absent-label"), `no tracked repository matches "absent-label"`)
	require.NoError(t, runReloadWaitTest(t, currentReadyCtrl, time.Second, "."))

	// Waiting for a ready named repository must not pull in the failed current repo.
	targetCtrl := &reloadStatusTestController{
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "current", Name: "current", Path: cwd, LoadState: daemon.RepoStateFailed, LoadReason: "current failed"},
				{Prefix: "target", Name: "target", Path: filepath.Join(filepath.Dir(cwd), "target")},
			},
		},
	}
	require.NoError(t, runReloadWaitTest(t, targetCtrl, time.Second, "target"))
	require.ErrorContains(t, runReloadWaitTest(t, targetCtrl, time.Second, "."), "current failed")

	// A structured error naming an unrelated repo with no path must not fail a
	// wait for the current repository.
	unrelatedCtrl := &reloadStatusTestController{
		reloadResult: json.RawMessage(`{"errors":["unrelated: catalog error"],"error_details":[{"repo":"unrelated","message":"unrelated: catalog error"}]}`),
		status: daemon.StatusResponse{
			TrackedRepos: []daemon.TrackedRepoStatus{
				{Prefix: "current", Name: "current", Path: cwd},
			},
		},
	}
	require.NoError(t, runReloadWaitTest(t, unrelatedCtrl, time.Second, "current"))
	require.NoError(t, runReloadWaitTest(t, unrelatedCtrl, time.Second, "."))
	require.NoError(t, runReloadWaitTest(t, unrelatedCtrl, time.Second, cwd))
}
