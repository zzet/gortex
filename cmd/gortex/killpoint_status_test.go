package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/killpoint"
)

// An armed crash-recovery test seam is visible in daemon status, in the
// table and as kill_at_armed in JSON; an unarmed daemon shows neither.
func TestKillPointStatusShowsArmedPhase(t *testing.T) {
	st := sampleStatus()
	var plain bytes.Buffer
	renderDaemonHeader(&plain, st)
	require.NotContains(t, plain.String(), "kill_at")
	raw, err := json.Marshal(st)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "kill_at_armed")

	st.KillAtArmed = "node_loop"
	var armed bytes.Buffer
	renderDaemonHeader(&armed, st)
	require.Contains(t, armed.String(), "kill_at")
	require.Contains(t, armed.String(), `"node_loop"`)
	require.Contains(t, armed.String(), killpoint.EnvVar)
	raw, err = json.Marshal(st)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"kill_at_armed":"node_loop"`)
}
