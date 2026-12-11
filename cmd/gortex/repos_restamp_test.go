package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

// startRestampStatusStubDaemon listens on a temporary Unix socket and answers
// daemon ControlStatus with the supplied TrackedRepos slice so `gortex repos`
// is tested end-to-end across the real control wire protocol.
func startRestampStatusStubDaemon(t *testing.T, tracked []daemon.TrackedRepoStatus) {
	t.Helper()
	dir, err := os.MkdirTemp("", "gxrs")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Setenv("GORTEX_DAEMON_SOCKET", sock)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				reader := bufio.NewReader(c)
				line, err := reader.ReadBytes('\n')
				if err != nil {
					return
				}
				var hs daemon.Handshake
				if json.Unmarshal(line, &hs) != nil {
					return
				}
				if daemon.WriteJSONLine(c, daemon.HandshakeAck{OK: true, DaemonVersion: "stub"}) != nil || hs.Mode != daemon.ModeControl {
					return
				}
				for {
					line, err := reader.ReadBytes('\n')
					if err != nil {
						return
					}
					var req daemon.ControlRequest
					if json.Unmarshal(line, &req) != nil {
						return
					}
					if req.Kind != daemon.ControlStatus {
						_ = daemon.WriteJSONLine(c, daemon.ControlResponse{OK: false, ErrorMsg: "unsupported"})
						return
					}
					payload, err := json.Marshal(daemon.StatusResponse{
						Ready:        true,
						TrackedRepos: tracked,
					})
					if err != nil {
						return
					}
					if daemon.WriteJSONLine(c, daemon.ControlResponse{OK: true, Result: payload}) != nil {
						return
					}
				}
			}(conn)
		}
	}()
}

// TestRunRepos_ShowsRestampStateInFreshnessAndJSON verifies that `gortex repos`
// reads tracked_repos[].restamp_state from daemon status and renders
// "restamping" / "restamp failed" in the FRESHNESS column even when the
// persisted repo_index_state SHA still matches HEAD.
func TestRunRepos_ShowsRestampStateInFreshnessAndJSON(t *testing.T) {
	base := t.TempDir()
	alphaDir := filepath.Join(base, "alpha")
	betaDir := filepath.Join(base, "beta")
	gammaDir := filepath.Join(base, "gamma")

	alphaHead := gitInitRepo(t, alphaDir)
	betaHead := gitInitRepo(t, betaDir)
	gammaHead := gitInitRepo(t, gammaDir)

	reposTestEnv(t, []config.RepoEntry{
		{Path: alphaDir, Name: "alpha"},
		{Path: betaDir, Name: "beta"},
		{Path: gammaDir, Name: "gamma"},
	})

	now := time.Now().Truncate(time.Second)
	// All three repositories have a fresh SQLite index matching HEAD.
	seedIndexState(t, "alpha", alphaHead, false, now)
	seedIndexState(t, "beta", betaHead, false, now)
	seedIndexState(t, "gamma", gammaHead, false, now)

	startRestampStatusStubDaemon(t, []daemon.TrackedRepoStatus{
		{Prefix: "alpha", Path: alphaDir, RestampState: indexer.SlugRestampPending},
		{Prefix: "beta", Path: betaDir, RestampState: indexer.SlugRestampFailed},
		{Prefix: "gamma", Path: gammaDir},
	})

	// 1. Table output: FRESHNESS shows restamping / restamp failed / fresh.
	reposJSON = false
	cmd, buf := newReposCmd()
	require.NoError(t, runRepos(cmd, nil))

	tableOut := buf.String()
	var alphaLine, betaLine, gammaLine string
	for _, line := range strings.Split(tableOut, "\n") {
		switch {
		case strings.Contains(line, alphaDir):
			alphaLine = line
		case strings.Contains(line, betaDir):
			betaLine = line
		case strings.Contains(line, gammaDir):
			gammaLine = line
		}
	}
	alphaRow := strings.ReplaceAll(alphaLine, alphaDir, "")
	betaRow := strings.ReplaceAll(betaLine, betaDir, "")
	gammaRow := strings.ReplaceAll(gammaLine, gammaDir, "")
	assert.Contains(t, alphaRow, "restamping", "alpha row should show restamping:\n%s", tableOut)
	assert.NotContains(t, alphaRow, "fresh", "alpha row must not show fresh while restamping:\n%s", tableOut)
	assert.Contains(t, betaRow, "restamp failed", "beta row should show restamp failed:\n%s", tableOut)
	assert.NotContains(t, betaRow, "fresh", "beta row must not show fresh after restamp failure:\n%s", tableOut)
	assert.Contains(t, gammaRow, "fresh", "gamma row should remain fresh:\n%s", tableOut)

	// 2. JSON output carries restamp_state only where active/failed.
	reposJSON = true
	t.Cleanup(func() { reposJSON = false })
	cmd, buf = newReposCmd()
	require.NoError(t, runRepos(cmd, nil))

	var got []repoStatus
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	require.Len(t, got, 3)

	byName := make(map[string]repoStatus, len(got))
	for _, e := range got {
		byName[e.Name] = e
	}
	assert.Equal(t, indexer.SlugRestampPending, byName["alpha"].RestampState)
	assert.Equal(t, indexer.SlugRestampFailed, byName["beta"].RestampState)
	assert.Empty(t, byName["gamma"].RestampState)

	// 3. Help documentation names the daemon status field it reads.
	assert.Contains(t, reposCmd.Long, "tracked_repos[].restamp_state")
}
