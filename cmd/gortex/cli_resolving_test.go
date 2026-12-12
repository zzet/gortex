package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resolvingFrame is the daemon's answer to an edge tool in the searchable
// stage: a tools/call result whose isError text is the structured refusal.
func resolvingFrame(t *testing.T, tool string) []byte {
	t.Helper()
	refusal, err := json.Marshal(map[string]any{
		"error_code": "resolving",
		"message":    tool + " follows calls or references, which the daemon is still resolving after a restart",
		"retriable":  true,
		"data":       map[string]any{"phase": "parallel_parse_done", "percent": 55, "readiness": "searchable", "retryable": true, "tool": tool},
	})
	require.NoError(t, err)
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1,
		"result": map[string]any{
			"isError": true,
			"content": []any{map[string]any{"type": "text", "text": string(refusal)}},
		},
	})
	require.NoError(t, err)
	return frame
}

// A resolving refusal is the same typed, exit-75 error as repo_loading, so a
// script or hook branches on the code instead of reading a failure.
func TestExtractToolResult_ResolvingIsTypedAndTempFail(t *testing.T) {
	_, err := extractToolResult(resolvingFrame(t, "find_usages"))
	var loading *repoLoadingError
	require.ErrorAs(t, err, &loading)
	assert.True(t, loading.resolving)
	assert.Equal(t, exitTempFail, loading.ExitCode())
	assert.Contains(t, err.Error(), "still resolving")
	assert.Contains(t, err.Error(), "parallel_parse_done, 55%")
	assert.Contains(t, err.Error(), "error_code=resolving retryable=true")
	assert.NotContains(t, err.Error(), "gortex track")
	assert.NotErrorIs(t, err, ErrRepoNotTracked)

	// Any other tool error stays a plain error.
	other, marshalErr := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1,
		"result": map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": `{"error_code":"symbol_not_found","message":"no such symbol"}`}}},
	})
	require.NoError(t, marshalErr)
	_, err = extractToolResult(other)
	require.Error(t, err)
	assert.False(t, errorsAsLoading(err), "only resolving joins the loading path")
}

func errorsAsLoading(err error) bool {
	var loading *repoLoadingError
	return errors.As(err, &loading)
}

// fakeResolvingExecutor answers resolving a fixed number of times through the
// real frame decoder, then succeeds.
type fakeResolvingExecutor struct {
	t              *testing.T
	resolvingCalls int
	calls          int
}

func (f *fakeResolvingExecutor) CallTool(_ context.Context, tool string, _ map[string]any) (json.RawMessage, error) {
	f.calls++
	if f.calls <= f.resolvingCalls {
		return extractToolResult(resolvingFrame(f.t, tool))
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (f *fakeResolvingExecutor) Close() error { return nil }

// The CLI waits for a resolving daemon exactly as it waits for a loading
// repository: no wait fails fast with exit 75, a wait retries until the tool
// answers, and running out reports "still resolving".
func TestCallToolWaitingForResolving(t *testing.T) {
	t.Run("no wait fails fast with exit 75", func(t *testing.T) {
		exec := &fakeResolvingExecutor{t: t, resolvingCalls: 1}
		_, err := callToolWaitingForLoad(exec, "find_usages", nil, 0, &bytes.Buffer{})
		var loading *repoLoadingError
		require.ErrorAs(t, err, &loading)
		assert.Equal(t, exitTempFail, loading.ExitCode())
		assert.Equal(t, 1, exec.calls)
	})
	t.Run("a wait retries until the daemon is ready", func(t *testing.T) {
		exec := &fakeResolvingExecutor{t: t, resolvingCalls: 2}
		var diagnostics bytes.Buffer
		out, err := callToolWaitingForLoad(exec, "find_usages", nil, 10*time.Second, &diagnostics)
		require.NoError(t, err)
		assert.JSONEq(t, `{"ok":true}`, string(out))
		assert.Equal(t, 3, exec.calls)
		assert.Contains(t, diagnostics.String(), "still resolving references")
	})
	t.Run("running out of wait reports still resolving", func(t *testing.T) {
		exec := &fakeResolvingExecutor{t: t, resolvingCalls: 1 << 30}
		_, err := callToolWaitingForLoad(exec, "find_usages", nil, 1500*time.Millisecond, &bytes.Buffer{})
		var loading *repoLoadingError
		require.ErrorAs(t, err, &loading)
		assert.Positive(t, loading.waited)
		assert.Contains(t, err.Error(), "still resolving after waiting")
	})
}
