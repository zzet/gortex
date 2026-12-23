package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

const (
	// worktreeMarker is a body line only the worktree's copy of keep.go
	// carries — invisible to any door that elides bodies.
	worktreeMarker = "zephyr-worktree-content-marker"
	// worktreeDecl is a declaration only the worktree's copy carries, so a
	// body-eliding door still has something to disagree about.
	worktreeDecl = "ZephyrWorktreeOnly"
)

// divergeWorktree rewrites keep.go in the worktree so its bytes, its line
// count and its symbol range all differ from the primary's, then waits for the
// edit to reach a routed generation.
func (w *worktreeSearchStack) divergeWorktree(t *testing.T) {
	t.Helper()
	previous := w.dirtyGeneration(t)
	refWriteFiles(t, w.worktree, map[string]string{
		"keep.go": "package repo\n\nfunc Keeper() {\n\t// " + worktreeMarker +
			"\n\tprintln(\"worktree\")\n}\n\nfunc " + worktreeDecl + "() {}\n",
	})
	w.awaitDirtyGenerationAfter(t, previous)
}

// callFrom runs one tool through the request middleware with the session bound
// to cwd, which is what decides whether the routed view or the base answers.
func (w *worktreeSearchStack) callFrom(
	t *testing.T,
	cwd, tool string,
	args map[string]any,
	handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error),
) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	ctx := WithSessionCWD(WithSessionID(context.Background(), wtSearchSession), cwd)
	res, err := w.srv.wrapToolHandler(handler)(ctx, req)
	if err != nil {
		t.Fatalf("%s from %s: %v", tool, cwd, err)
	}
	if res.IsError {
		t.Fatalf("%s from %s was refused: %s", tool, cwd, viewResultText(t, res))
	}
	return res
}

// readFileContent reads the content field out of a read_file answer.
func readFileContent(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	var obj struct {
		Content string `json:"content"`
	}
	text := viewResultText(t, res)
	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		t.Fatalf("unmarshal read_file result: %v\n%s", err, text)
	}
	return obj.Content
}
