package mcp

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestLocalizationInProgressAllowsANextCall(t *testing.T) {
	result := localizationInProgressResult()
	text, ok := result.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("content = %T, want text", result.Content[0])
	}
	var refusal StructuredError
	if err := json.Unmarshal([]byte(text.Text), &refusal); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	completion, _ := refusal.Data["completion"].(map[string]any)
	_, hasRetryAfter := completion["retry_after_seconds"]
	if !refusal.Retriable || !hasRetryAfter {
		t.Fatalf("in-progress refusal = %s; want retriable with retry_after_seconds so a waiting caller has a next call", text.Text)
	}
}
