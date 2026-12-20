//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestQueryLogFileIsPrivate: the retrieval query log holds every question
// asked, so it is created readable by the owner only.
func TestQueryLogFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	path := filepath.Join(t.TempDir(), "query-log.jsonl")
	t.Setenv("GORTEX_QUERY_LOG", path)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "")
	q := newQueryLogger()
	q.append([]byte(`{"tool":"search_symbols","question":"q"}`))
	q.Close()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// A log an older build created world-readable is tightened on open.
	require.NoError(t, os.Chmod(path, 0o644))
	q = newQueryLogger()
	q.append([]byte(`{"tool":"search_symbols","question":"q2"}`))
	q.Close()
	info, err = os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// TestRetrievalLogScopedToSessionWorkspace: analyze kind=retrieval_log shows
// an agent session only the records from its own workspace; the operator
// channel sees every record.
func TestRetrievalLogScopedToSessionWorkspace(t *testing.T) {
	s := newMemoryTestServer(t)
	path := filepath.Join(t.TempDir(), "query-log.jsonl")
	t.Setenv("GORTEX_QUERY_LOG", path)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "")
	s.queryLog = newQueryLogger()
	s.queryLog.append([]byte(`{"ts":"2026-01-01T00:00:00Z","tool":"search_symbols","question":"secret plan of a","workspace":"ws-a","ok":true}`))
	s.queryLog.append([]byte(`{"ts":"2026-01-01T00:00:01Z","tool":"search_symbols","question":"question of b","workspace":"ws-b","ok":true}`))
	s.queryLog.Close()

	total := func(res map[string]any) int { return int(res["total"].(float64)) }
	analyze := func(ctx context.Context) map[string]any {
		res := callInContext(t, ctx, s.handleAnalyzeRetrievalLog, map[string]any{"include_recent": true, "format": "json"})
		require.False(t, res.IsError, resultText(res))
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &out))
		return out
	}

	agent := analyze(workspaceBoundContext(s, "sess-b", "ws-b"))
	require.Equal(t, 1, total(agent), "an agent session sees only its workspace's queries")
	require.NotContains(t, resultTextOf(agent), "secret plan of a")
	require.NotContains(t, agent, "log_path", "the machine-wide log location is the operator's")
	require.EqualValues(t, 1, agent["scanned"], "an agent sees only its own records' line count")

	operator := analyze(WithOperatorRole(workspaceBoundContext(s, "sess-cli", "ws-b")))
	require.Equal(t, 2, total(operator), "the operator channel sees every query")
	require.Contains(t, operator, "log_path")
}

func resultTextOf(v map[string]any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
