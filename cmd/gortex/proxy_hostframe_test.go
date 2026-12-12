package main

import (
	"reflect"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

// The single host-frame parse reads the 2026-07-28 protocol version through a
// struct tag, which cannot name the mcp-go constant; this keeps the two equal.
func TestProxyHostEnvelopeProtocolVersionTag(t *testing.T) {
	meta, ok := reflect.TypeOf(proxyHostEnvelope{}.Params).FieldByName("Meta")
	if !ok {
		t.Fatal("proxyHostEnvelope.Params has no Meta field")
	}
	field, ok := meta.Type.FieldByName("ProtocolVersion")
	if !ok {
		t.Fatal("proxyHostEnvelope.Params.Meta has no ProtocolVersion field")
	}
	if tag := strings.Split(field.Tag.Get("json"), ",")[0]; tag != mcpgo.MetaKeyProtocolVersion {
		t.Fatalf("protocol version tag = %q, want %q", tag, mcpgo.MetaKeyProtocolVersion)
	}
}

// One parse serves every decision about a host frame. A field of an
// unexpected type must not hide the rest of the frame: a tools/call whose
// arguments are not an object is still a request the relay must answer.
func TestParseProxyHostFrameKeepsRequestWithMistypedFields(t *testing.T) {
	tests := []struct {
		name      string
		frame     string
		method    string
		tool      string
		operation string
		version   string
	}{
		{
			name:   "arguments not an object",
			frame:  `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read","arguments":"source"}}`,
			method: "tools/call", tool: "read",
		},
		{
			name:   "protocol version not a string",
			frame:  `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":7}}}`,
			method: "tools/list",
		},
		{
			name:   "facade operation and modern meta",
			frame:  `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"session","arguments":{"operation":"planning_mode","mode":"planning"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
			method: "tools/call", tool: "session", operation: "planning_mode", version: "2026-07-28",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := parseProxyHostFrame([]byte(tt.frame))
			if parsed.method != tt.method || parsed.tool != tt.tool || parsed.operation != tt.operation || parsed.protocolVersion != tt.version {
				t.Fatalf("parsed = %+v, want method %q tool %q operation %q version %q", parsed, tt.method, tt.tool, tt.operation, tt.version)
			}
			pending, ok := parsed.pending([]byte(tt.frame))
			if !ok || pending.key != "n:4" {
				t.Fatalf("pending = %+v, %v; want a request with id 4", pending, ok)
			}
		})
	}
	if parsed := parseProxyHostFrame([]byte(`{"jsonrpc":`)); parsed.method != "" || parsed.idOK {
		t.Fatalf("truncated frame parsed as %+v, want nothing", parsed)
	}
}
