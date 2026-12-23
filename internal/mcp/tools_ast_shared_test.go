package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
)

// callSearchAST is the test harness: build a request with the given
// args, invoke the MCP handler, decode the JSON result. Any tool
// error fails the test.
func callSearchAST(t *testing.T, srv *Server, args map[string]any) map[string]any {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_ast"
	req.Params.Arguments = args
	res, err := srv.handleSearchAST(context.Background(), req)
	if err != nil {
		t.Fatalf("handleSearchAST: %v", err)
	}
	if res.IsError {
		t.Fatalf("error result: %+v", res.Content)
	}
	textBlock := res.Content[0].(mcplib.TextContent)
	var out map[string]any
	if err := json.Unmarshal([]byte(textBlock.Text), &out); err != nil {
		t.Fatalf("json: %v\n%s", err, textBlock.Text)
	}
	return out
}

// fixtureDirInRepo returns a fresh directory inside srv's indexed root.
// Structural-search reads are confined to the indexed roots, so a fixture
// file the engine must parse has to live under one.
func fixtureDirInRepo(t *testing.T, srv *Server) string {
	t.Helper()
	dir, err := os.MkdirTemp(srv.indexer.RootPath(), "fixture-")
	if err != nil {
		t.Fatalf("fixture dir: %v", err)
	}
	return dir
}

// writeTempGoFile drops fixture content into a fresh directory under the
// server's indexed root and returns the absolute path. Tests register a
// KindFile node pointing at the returned path so the engine can find and
// parse it.
func writeTempGoFile(t *testing.T, srv *Server, name, src string) string {
	t.Helper()
	dir := fixtureDirInRepo(t, srv)
	abs := filepath.Join(dir, name)
	if err := os.WriteFile(abs, []byte(src), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	seedTestFileMeta(t, srv.graph, "", abs, src)
	return abs
}

func seedTestFileMeta(t *testing.T, store graph.Store, repoPrefix, filePath, src string) {
	t.Helper()
	fw, ok := store.(graph.FileMetaWriter)
	if !ok {
		return
	}
	sum := blake3.Sum256([]byte(src))
	if err := fw.SetFileMetas(repoPrefix, []graph.FileMetaRow{{
		FilePath:    filepath.ToSlash(filePath),
		ContentHash: hex.EncodeToString(sum[:]),
		Size:        len(src),
	}}); err != nil {
		t.Fatalf("seed file meta %q: %v", filePath, err)
	}
}
