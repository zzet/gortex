package mcp

import (
	"context"
	"sync/atomic"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
)

// readBoundResource drives one resources/read through the production wrapper —
// the same wrapper addResource installs — and hands the leaf handler back what
// it read through.
func (v *viewStack) readBoundResource(
	t *testing.T,
	cwd, uri string,
	leaf func(ctx context.Context) ([]mcplib.ResourceContents, error),
) ([]mcplib.ResourceContents, error) {
	t.Helper()
	handler := v.srv.boundResourceHandler(uri, func(ctx context.Context, _ mcplib.ReadResourceRequest) ([]mcplib.ResourceContents, error) {
		return leaf(ctx)
	})
	req := mcplib.ReadResourceRequest{}
	req.Params.URI = uri
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), cwd)
	return handler(ctx, req)
}

// getBoundPrompt is readBoundResource for prompts/get.
func (v *viewStack) getBoundPrompt(
	t *testing.T,
	cwd, name string,
	leaf func(ctx context.Context) (*mcplib.GetPromptResult, error),
) (*mcplib.GetPromptResult, error) {
	t.Helper()
	handler := v.srv.boundPromptHandler(name, func(ctx context.Context, _ mcplib.GetPromptRequest) (*mcplib.GetPromptResult, error) {
		return leaf(ctx)
	})
	req := mcplib.GetPromptRequest{}
	req.Params.Name = name
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), cwd)
	return handler(ctx, req)
}

// countingReader counts the two whole-generation COUNT(*) reads a corpus
// identity would make, so the probe's cost is a pinned property and not a
// claim in a comment.
type countingReader struct {
	graph.Store
	n atomic.Int64
}

func (c *countingReader) NodeCount() int {
	c.n.Add(1)
	return c.Store.NodeCount()
}

func (c *countingReader) EdgeCount() int {
	c.n.Add(1)
	return c.Store.EdgeCount()
}

func (c *countingReader) counts() int64 { return c.n.Load() }
