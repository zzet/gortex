package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// setupRepoWithHTTPProvider creates a tiny Go repo with Gin route declarations.
// Produces http provider contracts on index.
func setupRepoWithHTTPProvider(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte(`package main

import "github.com/gin-gonic/gin"

func setupRoutes(r *gin.Engine) {
	r.GET("/api/users", listUsers)
	r.POST("/api/users", createUser)
}

func listUsers()  {}
func createUser() {}
`),
		0o644,
	))
	return dir
}

// setupRepoWithHTTPConsumer creates a tiny Go repo with http.Get calls.
// Produces http consumer contracts on index.
func setupRepoWithHTTPConsumer(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "client.go"),
		[]byte(`package main

import "net/http"

func fetchUsers() {
	http.Get("http://api.example.com/api/users")
}
`),
		0o644,
	))
	return dir
}

// contractsTotal calls handleContracts (action defaults to list) and extracts
// the integer "total" from the JSON payload. Fails the test on any error or
// malformed response.
func contractsTotal(t *testing.T, srv *Server, args map[string]any) int {
	t.Helper()
	req := mcplib.CallToolRequest{}
	if args == nil {
		req.Params.Arguments = map[string]any{}
	} else {
		req.Params.Arguments = args
	}
	res, err := srv.handleContracts(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError, "contracts list returned error: %+v", res.Content)

	payload := extractTextFromContent(t, res.Content)
	var parsed struct {
		Total int `json:"total"`
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &parsed),
		"contracts list payload is not JSON: %s", payload)
	return parsed.Total
}

// extractTextFromContent pulls the serialized text body out of an MCP tool
// result. NewToolResultJSON wraps the JSON in a single TextContent block.
func extractTextFromContent(t *testing.T, content []mcplib.Content) string {
	t.Helper()
	require.NotEmpty(t, content, "tool result has no content blocks")
	var b strings.Builder
	for _, c := range content {
		if tc, ok := c.(mcplib.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	out := b.String()
	require.NotEmpty(t, out, "no text content in tool result")
	return out
}
