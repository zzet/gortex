package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func relationBarrierRegisteredSession(t *testing.T, s *Server, surface string) context.Context {
	t.Helper()
	id := "relation-barrier-" + surface
	require.NoError(t, s.ConnectSession(id, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(id) })
	ctx := s.WithClientSession(WithSessionID(t.Context(), id), id)
	if surface == "facade" {
		s.NoteSessionToolPolicy(id, FacadeSurfaceVersion, "hide")
	} else {
		s.NoteSessionToolPolicy(id, "all", "defer")
	}
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"relation-barrier","version":"1"}}}`)))
	return ctx
}
