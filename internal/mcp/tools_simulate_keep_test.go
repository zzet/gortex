//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

// Without inheritance the overlay key is first needed by keep, after the
// simulation has finished and passed its initial cancellation checks.
type cancelOnKeepLookup struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelOnKeepLookup) Value(key any) any {
	if _, ok := key.(overlayStoreKeyCtxKey); ok {
		c.cancel()
	}
	return c.Context.Value(key)
}

// Cache invalidation marks publication without an Err call count or a race
// with a goroutine watching the overlay. Any check after that sees cancellation.
type canceledAfterKeep struct {
	context.Context
	server  *Server
	session string
}

func (c canceledAfterKeep) Err() error {
	if _, ok := c.server.overlayLayerCache.Load(c.session); !ok {
		return context.Canceled
	}
	return c.Context.Err()
}

func TestSimulateChainKeepCancellationBoundary(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	s.SetOverlayManager(daemon.NewOverlayManager(0))
	const content = "package p\n\nfunc Target(n string) {}\n"
	req := makeReq("simulate_chain", map[string]any{
		"steps": "[" + buildSingleFileEdit("target.go", content) + "]", "diagnostics": false, "keep": true,
	})

	t.Run("before publication", func(t *testing.T) {
		const session = "keep-canceled"
		ctx, cancel := context.WithCancel(WithSessionID(t.Context(), session))
		defer cancel()
		res, err := s.handleSimulateChain(cancelOnKeepLookup{ctx, cancel}, req)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, res)
		require.False(t, s.overlays.Has(session), "cancellation must not even register an empty overlay")
	})

	t.Run("after publication", func(t *testing.T) {
		base := WithOverlayCohortID(WithSessionID(t.Context(), "keep-committed"), "draft")
		session := OverlayCohortIDFromContext(base)
		s.overlayLayerCache.Store(session, &overlayLayerCacheEntry{})
		ctx := canceledAfterKeep{base, s, session}
		res, err := s.handleSimulateChain(ctx, req)
		require.NoError(t, err)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.False(t, res.IsError, toolResultText(res))
		out := unmarshalResult(t, res)
		require.Equal(t, true, out["kept"])
		require.Equal(t, session, out["overlay_session_id"])
		require.NotContains(t, out, "keep_error")
		files, err := s.overlays.Files(session)
		require.NoError(t, err)
		require.Equal(t, content, files["target.go"].Content)
		require.False(t, s.overlays.Has("keep-committed"))
	})
}

func TestSimulateChainKeepWithoutPromotion(t *testing.T) {
	s := simulationSignatureServer(t, "n int", "1")
	req := makeReq("simulate_chain", map[string]any{
		"steps": "[" + buildSingleFileEdit("target.go", "package p\n") + "]", "diagnostics": false, "keep": true,
	})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		mgr  *daemon.OverlayManager
	}{
		{"no session", t.Context(), daemon.NewOverlayManager(0)},
		{"overlay disabled", WithSessionID(t.Context(), "disabled"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.SetOverlayManager(tc.mgr)
			res, err := s.handleSimulateChain(tc.ctx, req)
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(res))
			out := unmarshalResult(t, res)
			require.Equal(t, false, out["kept"])
			require.NotContains(t, out, "overlay_session_id")
			require.Len(t, out["steps"], 1)
			if tc.mgr == nil {
				require.Contains(t, out["keep_error"], "overlay support is not enabled")
			} else {
				require.NotContains(t, out, "keep_error")
			}
		})
	}
}
