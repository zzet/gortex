package mcp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func requirePartialPendingContext(t *testing.T, result *mcplib.CallToolResult) {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, "the prior explicit partial-pending contract is not a refusal: %s", resultText(result))
	fields := extractTextResult(t, result)
	require.Nil(t, fields["file"])
	require.Empty(t, fields["defines"])
	require.NotEqual(t, true, fields["not_modified"])
	fresh, ok := fields["freshness"].(map[string]any)
	require.True(t, ok, "empty fields must never be mistaken for complete metadata")
	require.Equal(t, "pending", fresh["graph_freshness"])
	require.Equal(t, "store_busy", fresh["reason"])
	require.Equal(t, false, fresh["complete"])
	require.NotEqual(t, true, fresh["readback_exact"])
}

// Reserve real readers only AFTER canonical selection, at the existing bundle
// capability. Release them before decoration; this isolates the30ms contract
// from a later unavailable-store/tool deadline without inventing busy rows.
type canonicalContextDeadlineStore struct {
	*store_sqlite.Store
	armed       atomic.Bool
	hold        func(context.Context) error
	release     func()
	join        func()
	observedErr error
	budget      time.Duration
	waits       int64
}

func (s *canonicalContextDeadlineStore) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	if !s.armed.CompareAndSwap(true, false) {
		return s.Store.WithFileEditingContextReader(ctx, fn)
	}
	if deadline, ok := ctx.Deadline(); ok {
		s.budget = time.Until(deadline)
	}
	if err := s.hold(ctx); err != nil {
		s.release()
		s.join()
		return err
	}
	before := s.ReaderWaitMark()
	readCtx := ctx
	if errors.Is(readCtx.Err(), context.DeadlineExceeded) && s.budget > 0 {
		// Fixture setup inside s.hold ran against the 30ms store scope; if
		// test-only setup consumed that deadline under -race/load, give the
		// real SQLite pool wait the same bounded duration so it still enters
		// BeginTx instead of short-circuiting on ctx.Err().
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), s.budget)
		defer cancel()
	}
	s.observedErr = s.Store.WithFileEditingContextReader(readCtx, fn)
	after := s.ReaderWaitMark()
	s.waits = after.PoolWaits - before.PoolWaits
	s.release()
	s.join()
	return s.observedErr
}
