//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/artifacts"
	"github.com/zzet/gortex/internal/graph"
)

func newArtifactsTestServer(t *testing.T) *Server {
	t.Helper()
	g := graph.New()
	g.AddNode(&graph.Node{ID: "models.go::User", Kind: graph.KindType, Name: "User", FilePath: "models.go"})
	g.AddNode(&graph.Node{ID: "artifact::db/schema.sql", Kind: graph.KindArtifact, Name: "schema.sql", FilePath: "db/schema.sql"})
	g.AddNode(&graph.Node{ID: "artifact::api/openapi.yaml", Kind: graph.KindArtifact, Name: "openapi.yaml", FilePath: "api/openapi.yaml"})

	s := &Server{
		graph:      g,
		session:    newSessionState(),
		tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)},
		sessions:   newSessionMap(),
		toolScopes: newScopeRegistry(),
	}
	s.artifactsMu.Lock()
	s.artifactList = []artifacts.Artifact{
		{
			ID: "artifact::db/schema.sql", Path: "db/schema.sql", Name: "schema.sql",
			Kind: "schema", ContentHash: "abc123", Size: 200,
			References: []string{"models.go::User"},
		},
		{
			ID: "artifact::api/openapi.yaml", Path: "api/openapi.yaml", Name: "openapi.yaml",
			Kind: "api", ContentHash: "def456", Size: 900,
		},
	}
	s.artifactsMu.Unlock()
	s.artifactsOnce.Do(func() {}) // consume — ensureArtifacts becomes a no-op
	return s
}

func callArtifactTool(t *testing.T, s *Server, tool string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	var (
		res *mcp.CallToolResult
		err error
	)
	switch tool {
	case "search":
		res, err = s.handleSearchArtifacts(context.Background(), req)
	case "get":
		res, err = s.handleGetArtifact(context.Background(), req)
	}
	require.NoError(t, err)
	require.NotNil(t, res)
	tc, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok)
	if res.IsError {
		return nil, true
	}
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(tc.Text), &m))
	return m, false
}

func TestSearchArtifacts_All(t *testing.T) {
	s := newArtifactsTestServer(t)
	out, isErr := callArtifactTool(t, s, "search", map[string]any{})
	require.False(t, isErr)
	rows, _ := out["artifacts"].([]any)
	require.Len(t, rows, 2)
}

func TestSearchArtifacts_KindFilter(t *testing.T) {
	s := newArtifactsTestServer(t)
	out, _ := callArtifactTool(t, s, "search", map[string]any{"kind": "schema"})
	rows, _ := out["artifacts"].([]any)
	require.Len(t, rows, 1)
	first, _ := rows[0].(map[string]any)
	require.Equal(t, "db/schema.sql", first["path"])
	require.Equal(t, float64(1), first["reference_count"])
}

func TestSearchArtifacts_QueryFilter(t *testing.T) {
	s := newArtifactsTestServer(t)
	out, _ := callArtifactTool(t, s, "search", map[string]any{"query": "openapi"})
	rows, _ := out["artifacts"].([]any)
	require.Len(t, rows, 1)
	first, _ := rows[0].(map[string]any)
	require.Equal(t, "api", first["kind"])
}

func TestGetArtifact_ByID(t *testing.T) {
	s := newArtifactsTestServer(t)
	out, isErr := callArtifactTool(t, s, "get", map[string]any{"id": "artifact::db/schema.sql"})
	require.False(t, isErr)
	require.Equal(t, "schema", out["kind"])
	require.Equal(t, "abc123", out["content_hash"])
	refs, _ := out["references"].([]any)
	require.Len(t, refs, 1)
	first, _ := refs[0].(map[string]any)
	require.Equal(t, "User", first["name"])
}

func TestGetArtifact_ByPath(t *testing.T) {
	s := newArtifactsTestServer(t)
	out, isErr := callArtifactTool(t, s, "get", map[string]any{"path": "api/openapi.yaml"})
	require.False(t, isErr)
	require.Equal(t, "artifact::api/openapi.yaml", out["id"])
}

func TestGetArtifact_NotFound(t *testing.T) {
	s := newArtifactsTestServer(t)
	_, isErr := callArtifactTool(t, s, "get", map[string]any{"id": "artifact::nope"})
	require.True(t, isErr)
}

func TestGetArtifact_MissingArgs(t *testing.T) {
	s := newArtifactsTestServer(t)
	_, isErr := callArtifactTool(t, s, "get", map[string]any{})
	require.True(t, isErr)
}

// The size limit of get_artifact can cut a private key in two.
func TestGetArtifact_WithholdsPrivateKeyAtTheCut(t *testing.T) {
	s, dir := setupTestServer(t)
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("inertFixtureKeyLine\n", 40) + "-----END RSA PRIVATE KEY-----\n"
	body := strings.Repeat("0123456789abcde\n", (maxArtifactContentBytes-400)/16) + key + strings.Repeat("after the key\n", 400)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(body), 0o600))
	s.artifactsMu.Lock()
	s.artifactList = []artifacts.Artifact{{ID: "artifact::notes.txt", Path: "notes.txt", Name: "notes.txt"}}
	s.artifactsMu.Unlock()
	s.artifactsOnce.Do(func() {})

	m, isErr := callArtifactTool(t, s, "get", map[string]any{"id": "artifact::notes.txt"})
	require.False(t, isErr)
	content, _ := m["content"].(string)
	require.Contains(t, content, "0123456789abcde")
	require.NotContains(t, content, "inertFixture")
	require.Equal(t, true, m["content_truncated"])
	require.LessOrEqual(t, len(content), maxArtifactContentBytes)
}

func TestGetArtifact_CutsLargeText(t *testing.T) {
	previous := maxReadFileWholeFileRedactionBytes
	maxReadFileWholeFileRedactionBytes = 2 * maxArtifactContentBytes
	t.Cleanup(func() { maxReadFileWholeFileRedactionBytes = previous })
	s, dir := setupTestServer(t)
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("inertFixtureKeyLine\n", 40) + "-----END RSA PRIVATE KEY-----\n"
	for name, body := range map[string]string{
		"line.txt":  "title\n" + strings.Repeat("ä", maxArtifactContentBytes),
		"large.txt": strings.Repeat("0123456789abcde\n", (maxArtifactContentBytes-400)/16) + key + strings.Repeat("after the key\n", 3*maxArtifactContentBytes/14),
		"token.txt": strings.Repeat("a ", maxArtifactContentBytes/2-10) + "ghp_" + strings.Repeat("A", 36) + strings.Repeat(" b", maxArtifactContentBytes),
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	s.artifactsMu.Lock()
	s.artifactList = []artifacts.Artifact{{ID: "artifact::line.txt", Path: "line.txt"}, {ID: "artifact::large.txt", Path: "large.txt"}, {ID: "artifact::token.txt", Path: "token.txt"}}
	s.artifactsMu.Unlock()
	s.artifactsOnce.Do(func() {})

	m, isErr := callArtifactTool(t, s, "get", map[string]any{"id": "artifact::line.txt"})
	require.False(t, isErr)
	content, _ := m["content"].(string)
	require.Greater(t, len(content), maxArtifactContentBytes-4, "one long line is cut, not dropped")
	require.True(t, strings.HasSuffix(content, "ä"))

	m, isErr = callArtifactTool(t, s, "get", map[string]any{"id": "artifact::large.txt"})
	require.False(t, isErr)
	require.Empty(t, m["content"])
	require.Contains(t, m["content_withheld"], "read_file")

	m, isErr = callArtifactTool(t, s, "get", map[string]any{"id": "artifact::token.txt"})
	require.False(t, isErr)
	content, _ = m["content"].(string)
	require.Greater(t, len(content), maxArtifactContentBytes-100)
	require.NotContains(t, content, "ghp_", "the cut must not split a token")
}
