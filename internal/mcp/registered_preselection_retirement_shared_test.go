package mcp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Install the observer on an actual registered request, retaining the normal
// selected-store capabilities and the handler's original context/deadline.
func observeRegisteredCheckedRead(s *Server, name string, observe checkedProjectionReadObserver) {
	s.facades.mu.RLock()
	captured := s.facades.captured[name]
	s.facades.mu.RUnlock()
	leaf := captured.handler
	s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return leaf(context.WithValue(ctx, checkedProjectionReadObserverKey{}, observe), req)
	})
}

type preselectionRetirementStore struct {
	*store_sqlite.Store
	armed    atomic.Bool
	reads    atomic.Int32
	observed *projectionEntry
	publish  func()
}

func (s *preselectionRetirementStore) observe(_ context.Context, expected *projectionEntry) {
	if s.armed.CompareAndSwap(true, false) {
		s.reads.Add(1)
		s.observed = expected
		s.publish()
	}
}

// This is the production daemon's promote-on-demand and per-call authorization
// before registered MCP dispatch, not a direct leaf call.
func preselectionRegisteredCall(t *testing.T, s *Server, ctx context.Context, id int, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	started := time.Now()
	require.True(t, s.IsToolEnabledForSession(ctx, name), "the entire initialized connection uses all/defer")
	s.EnsureToolPromotedForSession(ctx, name)
	if deadline, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); ok {
		t.Logf("registered tool=%s stage=before_sdk_dispatch authorization_and_promotion=%s remaining_original_budget=%s", name, time.Since(started), time.Until(deadline))
	}
	return guardE2ECall(t, s, WithAuthorizedToolCall(ctx, name), id, name, args)
}
