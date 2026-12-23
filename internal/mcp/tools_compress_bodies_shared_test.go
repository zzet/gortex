package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// setupCompressTestServer wires a fresh test server, then drops a
// service.go fixture into the indexer's existing root and re-indexes
// it so the file is present in the graph alongside the harness's
// default main.go.
func setupCompressTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	srv, dir := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "service.go"), []byte(`package service

import (
	"errors"
	"strings"
)

// MaxParts is the maximum JWT segment count.
const MaxParts = 3

var ErrMalformed = errors.New("malformed")

// Claims captures the parsed JWT body.
type Claims struct {
	Subject string
	Issuer  string
}

// ValidateToken splits the token, validates the segment count, and
// returns a Claims pointer on success.
func ValidateToken(t string) (*Claims, error) {
	parts := strings.Split(t, ".")
	if len(parts) != MaxParts {
		return nil, ErrMalformed
	}
	return &Claims{Subject: parts[0], Issuer: parts[1]}, nil
}

func (c *Claims) String() string {
	return c.Subject + "@" + c.Issuer
}
`), 0o644))
	require.NoError(t, srv.indexer.IndexFile(filepath.Join(dir, "service.go")))
	srv.RunAnalysis()
	return srv, dir
}

// extractTextResult pulls the JSON-encoded body out of a tool result.
func extractTextResult(t *testing.T, r *mcplib.CallToolResult) map[string]any {
	t.Helper()
	require.False(t, r.IsError, "unexpected tool error: %+v", r.Content)
	require.NotEmpty(t, r.Content)
	tc, ok := r.Content[0].(mcplib.TextContent)
	require.True(t, ok, "expected TextContent, got %T", r.Content[0])
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(tc.Text), &out))
	return out
}

// itoaInt is a tiny stdlib-free int-to-string for fixture builders.
func itoaInt(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
