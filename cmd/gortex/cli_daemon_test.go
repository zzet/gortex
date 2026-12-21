package main

import (
	"encoding/json"
	"errors"
	"testing"
)

// TestBuildToolCallFrame_PinsJSON asserts every relayed tools/call forces
// format:"json" so the per-tool decode is stable regardless of the
// daemon's client-based wire-format auto-selection.
func TestBuildToolCallFrame_PinsJSON(t *testing.T) {
	frame, err := buildToolCallFrame(1, "search_symbols", map[string]any{"query": "Foo"})
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Method string `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &m); err != nil {
		t.Fatal(err)
	}
	if m.Method != "tools/call" || m.Params.Name != "search_symbols" {
		t.Fatalf("unexpected frame: %s", frame)
	}
	if m.Params.Arguments["format"] != "json" {
		t.Fatalf("format must be pinned to json, got %v", m.Params.Arguments["format"])
	}
	if m.Params.Arguments["query"] != "Foo" {
		t.Fatalf("caller args must be preserved, got %v", m.Params.Arguments)
	}
}

// TestBuildToolCallFrame_NilArgs asserts a nil args map still pins json.
func TestBuildToolCallFrame_NilArgs(t *testing.T) {
	frame, err := buildToolCallFrame(2, "graph_stats", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(frame, `"format":"json"`) {
		t.Fatalf("nil args must still pin json: %s", frame)
	}
}

func TestBuildToolCallFrame_CompactKeepsPublicOutputShape(t *testing.T) {
	args := map[string]any{
		"operation": "symbols",
		"output":    map[string]any{"format": "json", "limit": 5},
	}
	frame, err := buildToolCallFrameWithDefault(3, "search", args, false)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Params struct {
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &m); err != nil {
		t.Fatal(err)
	}
	if _, leaked := m.Params.Arguments["format"]; leaked {
		t.Fatalf("compact frame leaked legacy top-level format: %v", m.Params.Arguments)
	}
	output, ok := m.Params.Arguments["output"].(map[string]any)
	if !ok || output["format"] != "json" || output["limit"] != float64(5) {
		t.Fatalf("compact output shaping was not preserved: %v", m.Params.Arguments)
	}
}

func contains(b []byte, sub string) bool {
	return len(b) >= len(sub) && (string(b) == sub || indexOf(string(b), sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestExtractToolResult_RepoNotTracked maps the daemon's typed refusal to
// the sentinel so the CLI falls back instead of erroring.
func TestExtractToolResult_RepoNotTracked(t *testing.T) {
	resp := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"repository not tracked","data":{"error_code":"repo_not_tracked"}}}`)
	_, err := extractToolResult(resp)
	if !errors.Is(err, ErrRepoNotTracked) {
		t.Fatalf("want ErrRepoNotTracked, got %v", err)
	}
}

// TestExtractToolResult_RealErrorSurfaced asserts a genuine tool error is
// surfaced verbatim (not swallowed as "not tracked").
func TestExtractToolResult_RealErrorSurfaced(t *testing.T) {
	resp := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad symbol id"}}`)
	_, err := extractToolResult(resp)
	if err == nil || errors.Is(err, ErrRepoNotTracked) {
		t.Fatalf("a real error must surface, got %v", err)
	}
	if err.Error() != "bad symbol id" {
		t.Fatalf("error message should be verbatim, got %q", err.Error())
	}
}

// TestExtractToolResult_Success returns the tool JSON payload from the
// result content block.
func TestExtractToolResult_Success(t *testing.T) {
	resp := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"total\":3}"}]}}`)
	out, err := extractToolResult(resp)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("payload should be the tool json: %v (%s)", err, out)
	}
	if payload.Total != 3 {
		t.Fatalf("want total 3, got %d", payload.Total)
	}
}

// TestSymbolNotFoundGuidanceError asserts the subgraph verbs fail on a
// symbol_not_found guidance payload and pass every other payload through.
func TestSymbolNotFoundGuidanceError(t *testing.T) {
	notFound := json.RawMessage(`{"recoverable":true,"condition":"symbol_not_found","message":"no symbol with id \"Nope\" is in the index"}`)
	if err := symbolNotFoundGuidanceError(notFound); err == nil || err.Error() != `no symbol with id "Nope" is in the index` {
		t.Fatalf("symbol_not_found guidance must become an error, got %v", err)
	}
	for _, raw := range []string{
		`{"nodes":[],"edges":[],"total_nodes":0}`,
		`{"recoverable":true,"condition":"repo_not_tracked","message":"x"}`,
		`{"ambiguous":true,"candidates":[{"id":"a.go::Dup"}]}`,
		`digraph {}`,
	} {
		if err := symbolNotFoundGuidanceError(json.RawMessage(raw)); err != nil {
			t.Fatalf("payload %s must pass through, got %v", raw, err)
		}
	}
}
