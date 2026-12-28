package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testenv"
)

type loadingTrackDaemon struct {
	tracks     atomic.Int32
	configured atomic.Int32
}

func startLoadingTrackDaemon(t *testing.T, refusals int32, final daemon.ControlResponse, root string) *loadingTrackDaemon {
	t.Helper()
	socket := filepath.Join(testenv.ShortTempDir(t), "s")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Setenv("GORTEX_DAEMON_SOCKET", socket)
	t.Cleanup(func() { _ = listener.Close() })
	d := &loadingTrackDaemon{}
	serve := func(conn net.Conn) {
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if _, err := reader.ReadBytes('\n'); err != nil {
			return
		}
		if daemon.WriteJSONLine(conn, daemon.HandshakeAck{OK: true}) != nil {
			return
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(line, &req) != nil || req.Kind != daemon.ControlTrack {
			_ = daemon.WriteJSONLine(conn, daemon.ControlResponse{ErrorCode: "unsupported"})
			return
		}
		if gc, err := config.LoadGlobal(); err == nil && gc.FindRepoByPath(root) != nil {
			d.configured.Add(1)
		}
		resp := final
		if d.tracks.Add(1) <= refusals {
			resp = daemon.ControlResponse{ErrorCode: daemon.ErrRepoLoading, ErrorMsg: "identity pending", Retryable: true}
		}
		_ = daemon.WriteJSONLine(conn, resp)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return d
}

func runTrackWithLoadingWait(t *testing.T, root string, wait time.Duration) (string, error) {
	t.Helper()
	flag := rootCmd.PersistentFlags().Lookup("loading-wait")
	oldLoadingWait, oldChanged := loadingWait, flag.Changed
	oldWait, oldName, oldAsWorktree := trackWait, trackName, trackAsWorktree
	oldEnsure, oldOverview := trackEnsureDaemonReadyFn, trackFamilyOverviewFn
	t.Cleanup(func() {
		loadingWait, flag.Changed = oldLoadingWait, oldChanged
		trackWait, trackName, trackAsWorktree = oldWait, oldName, oldAsWorktree
		trackEnsureDaemonReadyFn, trackFamilyOverviewFn = oldEnsure, oldOverview
	})
	loadingWait, flag.Changed = wait, true
	trackWait, trackName, trackAsWorktree = false, "chosen", false
	trackEnsureDaemonReadyFn = func(bool) daemonDecision { return daemonReady }
	trackFamilyOverviewFn = func(string) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
	cmd := &cobra.Command{}
	output := &bytes.Buffer{}
	cmd.SetErr(output)
	err := runTrack(cmd, []string{root})
	return output.String(), err
}

func TestRunTrackWaitsForLoadingDaemon(t *testing.T) {
	accepted := daemon.ControlResponse{OK: true}
	collision := daemon.ControlResponse{ErrorCode: daemon.ErrPrefixCollision, ErrorMsg: "prefix collision"}
	for _, tc := range []struct {
		name         string
		refusals     int32
		final        daemon.ControlResponse
		wait         time.Duration
		wantTracks   int32
		wantTracked  bool
		wantLoading  bool
		wantWaited   bool
		wantRejected bool
	}{
		{name: "accepted after two refusals", refusals: 2, final: accepted, wait: time.Minute, wantTracks: 3, wantTracked: true},
		{name: "no wait fails fast", refusals: 2, final: accepted, wantTracks: 1, wantLoading: true},
		{name: "wait runs out", refusals: 1 << 30, final: accepted, wait: 200 * time.Millisecond, wantTracks: 2, wantLoading: true, wantWaited: true},
		{name: "another refusal ends the wait", refusals: 1, final: collision, wait: time.Minute, wantTracks: 2, wantRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root := pathkey.CanonicalExistingRoot(t.TempDir())
			d := startLoadingTrackDaemon(t, tc.refusals, tc.final, root)
			output, err := runTrackWithLoadingWait(t, root, tc.wait)

			assert.Equal(t, tc.wantTracks, d.tracks.Load())
			assert.Equal(t, tc.wantTracks, d.configured.Load(), "the config entry must be on disk for every attempt")
			gc, loadErr := config.LoadGlobal()
			require.NoError(t, loadErr)
			assert.Equal(t, tc.wantTracked, gc.FindRepoByPath(root) != nil)
			if tc.wait > 0 {
				assert.Contains(t, output, "waiting up to")
			}
			if tc.wantTracked {
				require.NoError(t, err)
				assert.Contains(t, output, "via daemon")
				return
			}
			var loading *repoLoadingError
			var rejected *trackPrefixCollisionError
			assert.Equal(t, tc.wantRejected, errors.As(err, &rejected))
			assert.Equal(t, tc.wantLoading, errors.As(err, &loading))
			if tc.wantLoading {
				assert.Equal(t, exitTempFail, loading.ExitCode())
				assert.Equal(t, tc.wantWaited, loading.waited > 0)
			}
		})
	}
}
