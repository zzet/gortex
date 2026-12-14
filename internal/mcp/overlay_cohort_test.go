package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The overlay store key is derived in one place: the bare session id
// without a cohort (byte-identical to before cohorts existed), and
// `<session-id>/<cohort>` with one.
func TestOverlayCohortIDFromContext_Derivation(t *testing.T) {
	assert.Equal(t, "", OverlayCohortIDFromContext(context.Background()))
	assert.NoError(t, OverlayCohortError(context.Background()))

	plain := WithSessionID(context.Background(), "sess-1")
	assert.Equal(t, "sess-1", OverlayCohortIDFromContext(plain))
	assert.NoError(t, OverlayCohortError(plain))

	cohort := WithOverlayCohortID(plain, "ci")
	assert.Equal(t, "sess-1/ci", OverlayCohortIDFromContext(cohort))
	assert.Equal(t, "sess-1", SessionIDFromContext(cohort), "the cohort never replaces the real session id")
	assert.NoError(t, OverlayCohortError(cohort))

	orphan := WithOverlayCohortID(context.Background(), "ci")
	assert.Equal(t, "", OverlayCohortIDFromContext(orphan), "a cohort without a session binds no overlay state")
	assert.ErrorIs(t, OverlayCohortError(orphan), ErrOverlayCohortRequiresSession)

	// A handler re-threading an already-resolved key must not namespace it
	// a second time.
	resolved := withOverlayStoreKey(cohort, OverlayCohortIDFromContext(cohort))
	assert.Equal(t, "sess-1/ci", OverlayCohortIDFromContext(resolved))
}

// An overlay tool reached with a cohort but no session is refused with a
// typed error and leaves no overlay state behind.
func TestOverlayTools_CohortWithoutSessionRefused(t *testing.T) {
	srv, _, _, _ := setupOverlayServer(t)

	req := mcplib.CallToolRequest{}
	req.Params.Name = "overlay_push"
	req.Params.Arguments = map[string]any{"path": "x.go", "content": "package main\n"}
	res, err := srv.handleOverlayPush(WithOverlayCohortID(context.Background(), "ci"), req)
	require.NoError(t, err)
	require.True(t, res.IsError)
	assert.Contains(t, toolText(res), string(ErrCodeOverlayCohortRequiresSession))
	assert.False(t, srv.OverlayManager().Has("ci"))
	assert.False(t, srv.OverlayManager().Has("/ci"))
}

// ReleaseSession drops the session's cohorts and their memoised overlay
// layers, and leaves a session whose id merely shares a prefix alone.
func TestReleaseSession_DropsNamespacedCohorts(t *testing.T) {
	srv, _, _, _ := setupOverlayServer(t)
	om := srv.OverlayManager()
	for _, id := range []string{"sess-1", "sess-1/a", "sess-1/b", "sess-10/a"} {
		require.NoError(t, om.RegisterWithID(id, ""))
		srv.overlayLayerCache.Store(id, &overlayLayerCacheEntry{})
	}

	srv.ReleaseSession("sess-1")

	for _, id := range []string{"sess-1", "sess-1/a", "sess-1/b"} {
		assert.False(t, om.Has(id), "%s must end with its session", id)
		_, cached := srv.overlayLayerCache.Load(id)
		assert.False(t, cached, "%s overlay layer cache must be dropped", id)
	}
	assert.True(t, om.Has("sess-10/a"), "another session's cohort must survive")
	_, cached := srv.overlayLayerCache.Load("sess-10/a")
	assert.True(t, cached)
}
