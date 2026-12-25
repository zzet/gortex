//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

func TestHTTPTokenDaemonHelper(t *testing.T) {
	root := os.Getenv("GORTEX_TEST_HTTP_TOKEN_ROOT")
	if root == "" {
		t.Skip("child of TestDaemonStartWithHTTPTokenFile only")
	}
	for key, value := range migrationProxyOwnedEnv(root) {
		t.Setenv(key, value)
	}
	for _, key := range []string{"GORTEX_DAEMON_HTTP_TOKEN", "GORTEX_DAEMON_PPROF_ADDR", "GORTEX_TOOLS", "GORTEX_TOOLS_MODE"} {
		t.Setenv(key, "")
	}
	cfgFile, daemonBackendPath, daemonBackend = filepath.Join(root, "repo.yaml"), filepath.Join(root, "store.sqlite"), "sqlite"
	daemonDetach = false
	daemonHTTPAddr, daemonHTTPAuthToken, daemonHTTPCORSOrigin = os.Getenv("GORTEX_TEST_HTTP_TOKEN_ADDR"), "", ""
	command := &cobra.Command{}
	command.SetContext(t.Context())
	require.NoError(t, runDaemonStart(command, nil))
}

// A daemon started on a loopback address without a configured token accepts the
// token of its file and no request without it. A refused file closes HTTP, and
// status says why, while the socket keeps working.
func TestDaemonStartWithHTTPTokenFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refused bool
	}{{"created file", false}, {"refused file", true}} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(testenv.ShortTempDir(t))
			require.NoError(t, err)
			tokenFile := filepath.Join(root, "config", "gortex", "http-token")
			require.NoError(t, os.MkdirAll(filepath.Dir(tokenFile), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(tokenFile), "config.yaml"), []byte("repos: []\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "repo.yaml"), []byte("semantic:\n  enabled: false\n"), 0o600))
			if tc.refused {
				require.NoError(t, os.WriteFile(tokenFile, []byte(strings.Repeat("ab", 32)+"\n"), 0o600))
				require.NoError(t, os.Chmod(tokenFile, 0o644))
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			addr := listener.Addr().String()
			require.NoError(t, listener.Close())

			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			// Its own time limit ends the child when this process is killed.
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHTTPTokenDaemonHelper$", "-test.count=1", "-test.timeout=2m")
			child.Env = append(os.Environ(), "GORTEX_TEST_HTTP_TOKEN_ROOT="+root, "GORTEX_TEST_HTTP_TOKEN_ADDR="+addr, "GORTEX_TELEMETRY=0")
			child.WaitDelay = 5 * time.Second
			var output bytes.Buffer
			child.Stdout, child.Stderr = &output, &output
			require.NoError(t, child.Start())
			finished := make(chan struct{})
			var exitErr error
			go func() { exitErr = child.Wait(); close(finished) }()
			t.Cleanup(func() {
				cancel()
				<-finished
				if t.Failed() {
					t.Logf("daemon output:\n%s", output.String())
				}
			})

			get := func(token string) int {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/tools", nil)
				if err != nil {
					return 0
				}
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return 0
				}
				_ = resp.Body.Close()
				return resp.StatusCode
			}
			control := func(kind string) daemon.ControlResponse {
				client, err := daemon.DialToWithDeadline(filepath.Join(root, "s"), daemon.Handshake{Mode: daemon.ModeControl}, time.Now().Add(5*time.Second))
				require.NoError(t, err)
				defer func() { _ = client.Close() }()
				resp, err := client.ControlWithTimeout(kind, nil, 20*time.Second)
				require.NoError(t, err)
				require.True(t, resp.OK, "%s: %s", resp.ErrorCode, resp.ErrorMsg)
				return resp
			}

			// 503 until the store is open, then 401 without a token.
			require.Eventually(t, func() bool { return get("") == http.StatusUnauthorized }, 60*time.Second, 50*time.Millisecond)
			data, err := os.ReadFile(tokenFile)
			require.NoError(t, err)
			token := strings.TrimSpace(string(data))
			require.Len(t, token, 64)
			var st daemon.StatusResponse
			require.NoError(t, json.Unmarshal(control(daemon.ControlStatus).Result, &st))
			require.Equal(t, addr, st.HTTPAddr)
			if tc.refused {
				require.Equal(t, http.StatusUnauthorized, get(token))
				require.Empty(t, st.HTTPTokenFile)
				require.Contains(t, st.HTTPTokenError, "accessible to other users")
			} else {
				require.Equal(t, http.StatusOK, get(token))
				require.Equal(t, tokenFile, st.HTTPTokenFile)
				require.Empty(t, st.HTTPTokenError)
			}

			control(daemon.ControlShutdown)
			<-finished
			require.NoError(t, exitErr)
			log, err := os.ReadFile(filepath.Join(root, "daemon.log"))
			if !os.IsNotExist(err) {
				require.NoError(t, err)
			}
			require.NotContains(t, output.String()+string(log), token)
		})
	}
}
