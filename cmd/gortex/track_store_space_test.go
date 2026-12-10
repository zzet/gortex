package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testenv"
)

type exhaustedStoreTrackController struct {
	daemon.Controller
	tracks atomic.Int32
}

func (c *exhaustedStoreTrackController) Track(context.Context, daemon.TrackParams) (json.RawMessage, error) {
	c.tracks.Add(1)
	return nil, fmt.Errorf("new index: %w", indexer.ErrTrackStoreSpace)
}

func TestTrackCommandReportsExhaustedStoreAndKeepsIntent(t *testing.T) {
	dir := testenv.ShortTempDir(t)
	socket := filepath.Join(dir, "s")
	t.Setenv("GORTEX_DAEMON_SOCKET", socket)
	t.Setenv("GORTEX_DAEMON_PIDFILE", filepath.Join(dir, "p"))
	t.Setenv("GORTEX_AUTOSTART", "off")

	controller := &exhaustedStoreTrackController{}
	d := daemon.New(socket, "test", zap.NewNop())
	d.Controller = controller
	require.NoError(t, d.Listen())
	served := make(chan error, 1)
	go func() { served <- d.Serve() }()
	t.Cleanup(func() {
		assert.NoError(t, d.Shutdown())
		select {
		case err := <-served:
			assert.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Error("test control server did not stop")
		}
	})

	probe, err := daemon.DialTo(socket, daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"})
	require.NoError(t, err)
	resp, err := probe.ControlWithTimeout(daemon.ControlTrack, daemon.TrackParams{Path: t.TempDir()}, 2*time.Second)
	require.NoError(t, probe.Close())
	require.NoError(t, err)
	require.False(t, resp.OK)
	assert.Equal(t, "track_store_space", resp.ErrorCode)
	assert.True(t, resp.Retryable)
	assert.Contains(t, resp.ErrorMsg, "no space available on graph database volume")

	oldEnsure, oldNotify := trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn
	oldName, oldWait, oldWorktree, oldForce := trackName, trackWait, trackAsWorktree, trackForce
	trackEnsureDaemonReadyFn = func(bool) daemonDecision { return daemonReady }
	trackNotifyDaemonTrackFn = notifyDaemonTrack
	trackName, trackWait, trackAsWorktree, trackForce = "candidate", false, false, false
	t.Cleanup(func() {
		trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn = oldEnsure, oldNotify
		trackName, trackWait, trackAsWorktree, trackForce = oldName, oldWait, oldWorktree, oldForce
	})

	for _, test := range []struct {
		name        string
		preexisting bool
	}{{name: "new_intent"}, {name: "previous_intent", preexisting: true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			kept := config.RepoEntry{Path: pathkey.CanonicalExistingRoot(t.TempDir()), Name: "kept"}
			entry := config.RepoEntry{Path: filepath.Join(t.TempDir(), "candidate"), Name: "candidate"}
			require.NoError(t, os.Mkdir(entry.Path, 0o755))
			entry.Path = pathkey.CanonicalExistingRoot(entry.Path)
			gc, err := config.LoadGlobal()
			require.NoError(t, err)
			require.NoError(t, gc.AddRepo(kept))
			if test.preexisting {
				entry.Ref = "retained-ref"
				require.NoError(t, gc.AddRepo(entry))
			}
			require.NoError(t, gc.Save())

			var output bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&output)
			before := controller.tracks.Load()
			err = runTrack(cmd, []string{entry.Path})
			require.Equal(t, before+1, controller.tracks.Load(), "CLI must reach the actual control server")
			assert.ErrorContains(t, err, "no space available on graph database volume")
			assert.Empty(t, output.String(), "refused indexing must not emit config-only success")

			saved, err := config.LoadGlobal()
			require.NoError(t, err)
			assert.Equal(t, &kept, saved.FindRepoByPath(kept.Path))
			assert.Equal(t, &entry, saved.FindRepoByPath(entry.Path), "preserve durable track intent")
		})
	}
}
