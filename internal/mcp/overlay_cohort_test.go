//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"strings"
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

// Every store key splits back into exactly one (session, cohort) pair: a
// cohort name may not contain the separator (so ("a", "b/x") and ("a/b",
// "x") cannot share a key) and is bounded in length, and a session id
// containing the separator binds no overlay state at all.
func TestOverlayStoreKey_RejectsAmbiguousKeys(t *testing.T) {
	cases := []struct {
		session, cohort string
		want            string
		err             error
	}{
		{"a", "", "a", nil},
		{"a", "b", "a/b", nil},
		{"sess_0f", "ci-1.2_x", "sess_0f/ci-1.2_x", nil},
		{"a", strings.Repeat("c", 64), "a/" + strings.Repeat("c", 64), nil},
		{"a", "b/x", "", ErrOverlayCohortInvalid},
		{"a/b", "x", "", ErrOverlaySessionIDInvalid},
		{"a/b", "", "", ErrOverlaySessionIDInvalid},
		{"a", strings.Repeat("c", 65), "", ErrOverlayCohortInvalid},
		{"a", ".hidden", "", ErrOverlayCohortInvalid},
		{"a", "..", "", ErrOverlayCohortInvalid},
		{"a", "has space", "", ErrOverlayCohortInvalid},
		{"", "b/x", "", ErrOverlayCohortRequiresSession},
	}
	for _, tc := range cases {
		got, err := overlayStoreKey(tc.session, tc.cohort)
		if tc.err != nil {
			assert.ErrorIs(t, err, tc.err, "%q + %q", tc.session, tc.cohort)
			assert.Empty(t, got, "%q + %q", tc.session, tc.cohort)
			continue
		}
		require.NoError(t, err, "%q + %q", tc.session, tc.cohort)
		assert.Equal(t, tc.want, got)
	}

	// The context accessors agree, and report a code callers can surface.
	ctx := WithOverlayCohortID(WithSessionID(context.Background(), "a"), "b/x")
	assert.Equal(t, "", OverlayCohortIDFromContext(ctx))
	assert.Equal(t, ErrCodeOverlayCohortInvalid, OverlayCohortErrorCode(OverlayCohortError(ctx)))

	slashed := WithSessionID(context.Background(), "a/b")
	assert.Equal(t, "", OverlayCohortIDFromContext(slashed))
	assert.Equal(t, ErrCodeInvalidArgument, OverlayCohortErrorCode(OverlayCohortError(slashed)))
}

// The overlay tools refuse a session id containing the separator with a
// typed error instead of reaching `a/b`, which would be cohort b of
// session a.
func TestOverlayTools_SlashedSessionIDRefused(t *testing.T) {
	srv, _, _, _ := setupOverlayServer(t)
	require.NoError(t, srv.OverlayManager().RegisterWithID("a/b", ""))

	req := mcplib.CallToolRequest{}
	req.Params.Name = "overlay_push"
	req.Params.Arguments = map[string]any{"path": "x.go", "content": "package main\n"}
	res, err := srv.handleOverlayPush(WithSessionID(context.Background(), "a/b"), req)
	require.NoError(t, err)
	require.True(t, res.IsError)
	assert.Contains(t, toolText(res), string(ErrCodeInvalidArgument))
	files, err := srv.OverlayManager().Files("a/b")
	require.NoError(t, err)
	assert.Empty(t, files, "the push must not land in session a's cohort b")
}
