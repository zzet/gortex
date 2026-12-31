package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

func TestReloadScopeReady(t *testing.T) {
	loading := daemon.TrackedRepoStatus{Prefix: "app", Name: "app", Path: "/work/app", Loading: true, RebuildPhase: "resolving"}
	ready := daemon.TrackedRepoStatus{Prefix: "lib", Name: "lib", Path: "/work/lib"}
	failed := daemon.TrackedRepoStatus{Prefix: "app", Name: "app", Path: "/work/app", LoadState: daemon.RepoStateFailed, LoadReason: "checkout changed"}

	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{ready}}, ""))

	pending := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{loading, ready}}, "")
	require.NotNil(t, pending)
	require.False(t, pending.failed)
	require.Equal(t, "app: resolving", pending.reason)

	// A named scope ignores repositories outside it.
	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{loading, ready}}, "lib"))
	require.Nil(t, reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{ready}}, "/work/lib/pkg"))

	broken := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{failed}}, "app")
	require.NotNil(t, broken)
	require.True(t, broken.failed)
	require.Equal(t, "app: checkout changed", broken.reason)

	missing := reloadScopeReady(daemon.StatusResponse{TrackedRepos: []daemon.TrackedRepoStatus{ready}}, "nowhere")
	require.NotNil(t, missing)
	require.True(t, missing.failed)
}

func TestReloadWaitFlagsDefaultToOff(t *testing.T) {
	require.Equal(t, time.Duration(0), daemonReloadCmd.Flags().Lookup("wait").DefValue)
	require.Equal(t, "", daemonReloadCmd.Flags().Lookup("repo").DefValue)
}
