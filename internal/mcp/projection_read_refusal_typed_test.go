//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// A read whose selected pending file is superseded before the handler binds
// its selection refuses with the typed retriable result, never the plain
// "projection not published: superseded" error. Each case drives the real
// registered handler; only the superseded selection is injected.
func TestReadToolsTypeSupersededBindRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, tool, legacy string
		args               map[string]any
		facade             bool
	}{
		{"callers", "get_callers", "get_callers", map[string]any{"id": "main.go::Target", "format": "json"}, false},
		{"facade_callers", "relations", "get_callers", map[string]any{"operation": "callers", "target": map[string]any{"symbol": "main.go::Target"}, "output": map[string]any{"format": "json"}}, true},
		{"call_chain", "get_call_chain", "get_call_chain", map[string]any{"id": "main.go::Target", "format": "json"}, false},
		{"cfg", "get_cfg", "get_cfg", map[string]any{"id": "main.go::Target"}, false},
		{"symbol", "get_symbol", "get_symbol", map[string]any{"id": "main.go::Target"}, false},
		{"symbol_source", "get_symbol_source", "get_symbol_source", map[string]any{"id": "main.go::Target"}, false},
		{"search_symbols", "search_symbols", "search_symbols", map[string]any{"query": "Target"}, false},
		{"search_text", "search_text", "search_text", map[string]any{"query": "Target"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selectedProjectionRegistry(t)
			s, _, path := canonicalPromotionReadFixture(t)
			_, _, entry, _ := acknowledgedCanonicalFileOnFixture(t, s, path)
			retirement := s.canonicalProjectionRetirement(path)
			require.NotNil(t, retirement)
			const session = "superseded-bind-refusal"
			require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
			t.Cleanup(func() { s.DisconnectSession(session) })
			base := s.WithClientSession(WithSessionID(t.Context(), session), session)
			s.NoteSessionToolPolicy(session, "all", "defer")
			if tc.facade {
				s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
			}
			require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"superseded-bind","version":"1"}}}`)))
			captured, found := s.facades.legacy(tc.legacy)
			require.True(t, found)
			calls := 0
			s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				calls++
				// The request selected the live pending file, then a peer's
				// edit was published and the projection retired, before the
				// handler bound its selection.
				held, err := retainRequestProjection(ctx, entry)
				if err != nil {
					return nil, err
				}
				if err := s.indexer.IndexFile(path); err != nil {
					return nil, err
				}
				retirement.run()
				if liveEntry(pendingFileProjections, path) != nil || !entry.checkedRetired.Load() {
					return mcplib.NewToolResultError("fixture: projection did not retire"), nil
				}
				return captured.handler(held, req)
			})
			result, err := externalVersionRegisteredCall(s, base, 2, tc.tool, tc.args)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			t.Logf("tool=%s result=%s", tc.tool, resultText(result))
			requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
			var body StructuredError
			require.NoError(t, json.Unmarshal([]byte(resultText(result)), &body))
			require.Equal(t, projectionSuperseded.Error(), body.Message)
			require.NotContains(t, resultText(result), "main.go::Caller", "a refusal never carries the refused graph")
		})
	}
}

// The release smoke shape: a callers read answers, then a peer's edit is
// published and the selected projection retires after the read's projection
// allowance has run out, so the read cannot restart. The final ownership check
// refuses the answer; that refusal is the typed retriable result.
func TestCallersRetirementAfterAllowanceReportsTypedRefusal(t *testing.T) {
	for _, surface := range []string{"raw", "facade"} {
		t.Run(surface, func(t *testing.T) {
			selectedProjectionRegistry(t)
			s, store, path := canonicalPromotionReadFixture(t)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, append(raw, []byte("\nfunc Caller() int { return Target() }\n")...), 0600))
			require.NoError(t, s.indexer.IndexFile(path))
			require.NotNil(t, store.GetNode("main.go::Caller"))
			_, _, entry, _ := acknowledgedCanonicalFileOnFixture(t, s, path)
			retirement := s.canonicalProjectionRetirement(path)
			require.NotNil(t, retirement)
			const session = "callers-expired-retirement"
			require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
			t.Cleanup(func() { s.DisconnectSession(session) })
			base := s.WithClientSession(WithSessionID(t.Context(), session), session)
			s.NoteSessionToolPolicy(session, "all", "defer")
			if surface == "facade" {
				s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
			}
			require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"callers-expired","version":"1"}}}`)))
			captured, found := s.facades.legacy("get_callers")
			require.True(t, found)
			// A wider allowance only lets the fixture publish before it lapses;
			// the read still sees an expired allowance when the check runs.
			ctx := context.WithValue(base, projectedReadBudgetKey{}, 2*time.Second)
			calls := 0
			var served string
			s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				calls++
				result, err := captured.handler(ctx, req)
				if err != nil || result == nil || result.IsError {
					return result, err
				}
				served = resultText(result)
				if calls != 1 {
					return result, nil
				}
				if err := s.indexer.IndexFile(path); err != nil {
					return nil, err
				}
				retirement.run()
				if liveEntry(pendingFileProjections, path) != nil || !entry.checkedRetired.Load() {
					return nil, errors.New("fixture: projection did not retire")
				}
				deadline, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time)
				if !ok || !time.Now().Before(deadline) {
					return nil, errors.New("fixture: publication did not fit the allowance")
				}
				time.Sleep(time.Until(deadline) + time.Millisecond)
				return result, nil
			})
			tool, args := "get_callers", map[string]any{"id": "main.go::Target", "format": "json", "max_bytes": 0}
			if surface == "facade" {
				tool, args = "relations", map[string]any{"operation": "callers", "target": map[string]any{"symbol": "main.go::Target"}, "output": map[string]any{"format": "json", "max_bytes": 0}}
			}
			result, err := externalVersionRegisteredCall(s, ctx, 2, tool, args)
			require.NoError(t, err)
			require.Equal(t, 1, calls, "an expired allowance never restarts the read")
			require.Contains(t, served, "main.go::Caller", "the leaf answered before the retirement")
			t.Logf("surface=%s result=%s", surface, resultText(result))
			requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
			require.NotContains(t, resultText(result), "main.go::Caller", "a refusal never carries the refused graph")
		})
	}
}
