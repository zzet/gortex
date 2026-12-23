package mcp

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// overlayCtx is the shared seam for handler tests that need an
// overlay-active request. It returns the context a tool handler would
// receive when the calling session pushed `layer`: the context carries
// a view of the layer over the server's own base graph, so
// s.readerFor(ctx) / s.engineFor(ctx) resolve to the overlay while the
// base graph itself stays untouched.
func overlayCtx(t *testing.T, s *Server, layer *graph.OverlayLayer) context.Context {
	t.Helper()
	if s == nil || s.graph == nil {
		t.Fatal("overlayCtx needs a server with a base graph")
	}
	return WithOverlayView(context.Background(), graph.NewOverlaidView(s.graph, layer))
}
