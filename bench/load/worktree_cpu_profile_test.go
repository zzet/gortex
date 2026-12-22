package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// --cpu-profile captures the daemon CPU profile during the worktrees phase at
// 4 and at 8 linked worktrees; other widths still take none.
func TestWorktreesPhaseCPUProfileAtFourAndEightWorktrees(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debug/pprof/profile" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("worktrees-profile-fixture"))
	}))
	defer server.Close()
	status, err := json.Marshal(map[string]any{"pprof_addr": strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)
	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)

	for _, tc := range []struct {
		worktrees int
		want      bool
	}{{4, true}, {8, true}, {2, false}, {16, false}} {
		t.Run(fmt.Sprintf("w%d", tc.worktrees), func(t *testing.T) {
			root := t.TempDir()
			p := &privateRun{Root: root, Store: filepath.Join(root, "store.db"), process: &exec.Cmd{Process: self}}
			o := runOptions{Scenario: "worktrees", Worktrees: tc.worktrees, CPUProfile: time.Second, Duration: time.Millisecond}
			phase := &Phase{Name: "worktrees", Gate: map[string]json.RawMessage{}, Metrics: map[string]Metric{}, Status: []json.RawMessage{status}}
			artifacts := map[string]string{}
			err := measureStandalone(context.Background(), o, p, nil, nil, nil, nil, phase, artifacts, nil, newProcessSampler(), "")
			require.NoError(t, err)
			path := filepath.Join(root, "worktrees.cpu.pprof")
			if !tc.want {
				require.NotContains(t, artifacts, "cpu_profile")
				require.NoFileExists(t, path)
				return
			}
			require.Equal(t, path, artifacts["cpu_profile"])
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "worktrees-profile-fixture", string(data))
		})
	}
}
