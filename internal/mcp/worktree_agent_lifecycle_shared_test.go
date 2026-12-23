package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
)

// Delay the real parser, not the receipt or coordinator. Only post-edit bytes
// contain the marker, so registration and the initial exact view build normally.
type lifecycleBlockingExtractor struct {
	parser.Extractor
	marker   []byte
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
	done     sync.Once
	diskPath atomic.Pointer[string]
}

func (e *lifecycleBlockingExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if path := e.diskPath.Load(); path != nil && bytes.Contains(src, e.marker) {
		// Edit preview parses proposed bytes too. Block only after the actual
		// file has committed, when the coordinator is publishing those bytes.
		current, err := os.ReadFile(*path)
		if err == nil && bytes.Contains(current, e.marker) {
			e.once.Do(func() { close(e.entered) })
			<-e.release
		}
	}
	return e.Extractor.Extract(path, src)
}

func (e *lifecycleBlockingExtractor) unblock() { e.done.Do(func() { close(e.release) }) }

func newBlockedLifecycleFixture(t testing.TB) (*realCheckoutMutationFixture, *lifecycleBlockingExtractor) {
	t.Helper()
	return newBlockedLifecycleFixtureWithSetup(t, nil)
}

// newBlockedLifecycleFixtureWithSetup runs beforeRegister on the linked
// worktree before the family registers, so files it writes there are part of
// the checkout's first published working tree.
func newBlockedLifecycleFixtureWithSetup(t testing.TB, beforeRegister func(*indexer.CheckoutLifecycle, string)) (*realCheckoutMutationFixture, *lifecycleBlockingExtractor) {
	t.Helper()
	e := &lifecycleBlockingExtractor{
		marker: []byte("LifecycleBlocked"), entered: make(chan struct{}), release: make(chan struct{}),
	}
	f := newRealCheckoutMutationFixtureWithSetup(t, func(registry *parser.Registry) {
		var found bool
		e.Extractor, found = registry.GetByLanguage("go")
		require.True(t, found)
		registry.Register(e)
	}, beforeRegister)
	path := filepath.Join(f.worktree, "edit.go")
	e.diskPath.Store(&path)
	// Unblock before the fixture's lifecycle cleanup waits for its real worker.
	t.Cleanup(e.unblock)
	f.srv.mutationReindexWait = 20 * time.Millisecond
	return f, e
}

func lifecycleResultPayload(t testing.TB, result *mcplib.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, "%+v", result.Content)
	for _, content := range result.Content {
		if text, ok := content.(mcplib.TextContent); ok {
			var payload map[string]any
			if json.Unmarshal([]byte(text.Text), &payload) == nil {
				return payload
			}
		}
	}
	t.Fatalf("no JSON object in result: %+v", result.Content)
	return nil
}

func (f *realCheckoutMutationFixture) facade(t testing.TB, cwd, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	tool := f.srv.mcpServer.GetTool(name)
	require.NotNil(t, tool, "registered facade %q is required", name)
	req := mcplib.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = name, args
	ctx := WithSessionCWD(WithSessionID(context.Background(), "real-checkout-lifecycle"), cwd)
	result, err := tool.Handler(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func (f *realCheckoutMutationFixture) mutationStatus(t testing.TB, cwd, root, receipt string) map[string]any {
	t.Helper()
	if os.Getenv("GORTEX_TOOLS") == "facade-v1" {
		return lifecycleResultPayload(t, f.facade(t, cwd, "change", map[string]any{
			"operation": "receipt", "options": map[string]any{"receipt": receipt},
			"view": map[string]any{"kind": "worktree", "path": root},
		}))
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "mutation_status"
	req.Params.Arguments = map[string]any{
		"receipt": receipt,
		"view":    map[string]any{"kind": "worktree", "path": root},
	}
	ctx := WithSessionCWD(WithSessionID(context.Background(), "real-checkout-lifecycle"), cwd)
	result, err := f.srv.wrapToolHandler(f.srv.handleMutationStatus)(ctx, req)
	require.NoError(t, err)
	return lifecycleResultPayload(t, result)
}

func (f *realCheckoutMutationFixture) awaitMutation(t testing.TB, cwd string, result *mcplib.CallToolResult) {
	t.Helper()
	f.awaitMutationInRoot(t, cwd, f.worktree, result)
}

func (f *realCheckoutMutationFixture) awaitMutationInRoot(t testing.TB, cwd, root string, result *mcplib.CallToolResult) {
	t.Helper()
	payload := lifecycleResultPayload(t, result)
	receipt, ok := payload["mutation_receipt"].(string)
	require.True(t, ok, "committed write needs a pollable receipt: %+v", payload)
	require.NotEmpty(t, receipt)
	var status map[string]any
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		status = f.mutationStatus(t, cwd, root, receipt)
		if status["graph_status"] == "fresh" {
			return
		}
		require.NotEqual(t, true, status["graph_status_terminal"], "unexpected terminal receipt: %+v", status)
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("mutation did not become fresh: %+v", status)
}

func awaitCheckoutAdmission(t testing.TB, srv *Server, ctx context.Context, root string, deadline time.Time) {
	t.Helper()
	for {
		started := time.Now()
		served, err := srv.CheckoutServesCWDChecked(ctx, root)
		require.Less(t, time.Since(started), time.Second, "each admission attempt must remain responsive")
		if err == nil {
			require.True(t, served, "a known checkout must not become untracked")
			return
		}
		require.False(t, served, "pending observation must not grant scope")
		require.ErrorIs(t, err, indexer.ErrCheckoutMutationBusy, "only explicit pending discovery is retryable")
		require.True(t, time.Now().Before(deadline), "checkout admission never completed: %v", err)
		time.Sleep(10 * time.Millisecond)
	}
}
