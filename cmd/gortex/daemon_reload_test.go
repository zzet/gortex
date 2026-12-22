package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

func TestWriteReloadResult(t *testing.T) {
	const registrationError = "register separate: repository is unavailable"
	for _, tc := range []struct {
		name       string
		result     json.RawMessage
		wantOutput string
		wantError  string
	}{
		{
			name:       "pending only",
			result:     json.RawMessage(`{"pending":1}`),
			wantOutput: "[gortex daemon] reload applied but needs attention (pending: 1, repository errors: 0). Check `gortex status`.\n",
		},
		{
			name:       "registration error only",
			result:     json.RawMessage(`{"errors":["` + registrationError + `"]}`),
			wantOutput: "[gortex daemon] reload applied but needs attention (pending: 0, repository errors: 1). Check `gortex status`.\n[gortex daemon] " + registrationError + "\n",
		},
		{
			name:       "all applied",
			result:     json.RawMessage(`{"added":2,"removed":1,"pending":0,"refreshed":4}`),
			wantOutput: "[gortex daemon] reloaded\n",
		},
		{
			name:      "invalid outcome type",
			result:    json.RawMessage(`{"pending":"bad"}`),
			wantError: "decode reload result",
		},
		{
			name:       "legacy acknowledgment",
			wantOutput: "[gortex daemon] reloaded\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := writeReloadResult(&out, tc.result)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			require.Equal(t, tc.wantOutput, out.String())
		})
	}
}

func TestDaemonReloadReportsRepositoryOutcomes(t *testing.T) {
	const reason = "recover legacy: target checkout changed"
	const registrationError = "register separate: repository is unavailable"
	for _, tc := range []struct {
		name       string
		result     json.RawMessage
		controlErr error
		wantOutput string
		wantError  string
	}{
		{
			name:   "mapping conflict",
			result: json.RawMessage(`{"added":0,"removed":0,"pending":2,"refreshed":1,"errors":["` + reason + `","` + registrationError + `"]}`),
			wantOutput: "[gortex daemon] reload applied but needs attention (pending: 2, repository errors: 2). Check `gortex status`.\n" +
				"[gortex daemon] " + reason + "\n[gortex daemon] " + registrationError + "\n",
		},
		{
			name:       "control rejection",
			controlErr: errors.New("reload config: invalid configuration"),
			wantError:  "reload rejected: internal reload config: invalid configuration",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testenv.ShortTempDir(t)
			socket := filepath.Join(dir, "s")
			t.Setenv("GORTEX_DAEMON_SOCKET", socket)
			t.Setenv("GORTEX_DAEMON_PIDFILE", filepath.Join(dir, "p"))
			t.Setenv("GORTEX_DAEMON_STATEFILE", filepath.Join(dir, "state.json"))

			server := daemon.New(socket, "test", zap.NewNop())
			server.Controller = &reloadTestController{result: tc.result, err: tc.controlErr}
			require.NoError(t, server.Listen())
			done := make(chan error, 1)
			go func() { done <- server.Serve() }()
			t.Cleanup(func() { stopProxyRestartDaemon(t, server, done) })

			var stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&stderr)
			err := runDaemonReload(cmd, nil)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			require.Equal(t, tc.wantOutput, stderr.String())
		})
	}
}

type reloadTestController struct {
	daemon.Controller
	result json.RawMessage
	err    error
}

func (c *reloadTestController) Reload(context.Context) (json.RawMessage, error) {
	return c.result, c.err
}
