package lsp

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// fastDeferredSettle shortens the deferred-references pauses for a test.
func fastDeferredSettle(t *testing.T) {
	t.Helper()
	prev := deferredRefSettle
	deferredRefSettle = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { deferredRefSettle = prev })
}

// contentModifiedFirst wraps a handler so its first n calls are answered
// ContentModified, the way ty answers a query it cancelled because another
// document changed. n < 0 answers ContentModified forever.
func contentModifiedFirst(n int64, calls *atomic.Int64, next func(json.RawMessage) (any, *jsonRPCError)) func(json.RawMessage) (any, *jsonRPCError) {
	return func(params json.RawMessage) (any, *jsonRPCError) {
		c := calls.Add(1)
		if n < 0 || c <= n {
			return nil, &jsonRPCError{Code: lspContentModified, Message: "content modified"}
		}
		return next(params)
	}
}

func enrichPassResult(t *testing.T, p *Provider, g graph.Store, repoRoot string) *semantic.EnrichResult {
	t.Helper()
	type out struct {
		r   *semantic.EnrichResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		r, err := p.Enrich(g, repoRoot)
		done <- out{r, err}
	}()
	select {
	case o := <-done:
		require.NoError(t, o.err)
		require.NotNil(t, o.r)
		return o.r
	case <-time.After(10 * time.Second):
		t.Fatal("Enrich timed out")
		return nil
	}
}

// A references request that is still answered ContentModified after the
// client's retries is asked again once the concurrent confirm phase has
// settled, and the edge behind it is confirmed then. Before, the request's
// targets were skipped and the pass reported a clean completion.
func TestLSP_Enrich_ReferencesContentModifiedRetriedLater(t *testing.T) {
	t.Setenv(SweepEnv, "full")
	fastDeferredSettle(t)
	repoRoot := t.TempDir()
	g := graph.New()
	server := newFakeLSPServer()
	edge, _, _ := defConfirmFixture(t, repoRoot, g, server)
	answer := server.handlers["textDocument/references"]
	var calls atomic.Int64
	// One more than Client.Call's own attempts, so the client gives up.
	server.handle("textDocument/references", contentModifiedFirst(contentModifiedRetries+1, &calls, answer))

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	r := enrichPassResult(t, p, g, repoRoot)

	assert.Equal(t, int64(contentModifiedRetries+2), calls.Load(), "the client's attempts, then one deferred request")
	assert.Equal(t, graph.OriginLSPResolved, edge.Origin, "the deferred answer must confirm the edge")
	assert.False(t, r.Partial, "every request was answered in the end: %s", r.AbortReason)
	assert.Zero(t, p.reqStats.contentModifiedUnanswered())
}

// A references request the server never stops cancelling leaves its edge
// unconfirmed, and the pass says so: it is partial, so no completion marker
// is written and the next pass asks again.
func TestLSP_Enrich_ReferencesContentModifiedForeverMarksPartial(t *testing.T) {
	t.Setenv(SweepEnv, "full")
	fastDeferredSettle(t)
	repoRoot := t.TempDir()
	g := graph.New()
	server := newFakeLSPServer()
	edge, _, _ := defConfirmFixture(t, repoRoot, g, server)
	var calls atomic.Int64
	server.handle("textDocument/references", contentModifiedFirst(-1, &calls, nil))

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	r := enrichPassResult(t, p, g, repoRoot)

	assert.Equal(t, int64((contentModifiedRetries+1)*(1+len(deferredRefSettle))), calls.Load(),
		"the first request and every deferred round, each with the client's retries")
	assert.Equal(t, graph.OriginTextMatched, edge.Origin, "an unanswered request confirms nothing")
	assert.True(t, r.Partial, "a lost request must not read as a complete pass")
	assert.Contains(t, r.AbortReason, "ContentModified")
	assert.Equal(t, semantic.EnrichBoundContentModified, r.BoundReason,
		"a pass that finished in time must not read as cut by its deadline")
	assert.Equal(t, int64(1), p.reqStats.contentModifiedUnanswered())
}

// The partial flag is not specific to references: any request of the pass
// that ends ContentModified after the client's retries, here every hover,
// marks the pass partial.
func TestLSP_Enrich_HoverContentModifiedMarksPartial(t *testing.T) {
	t.Setenv(SweepEnv, "full")
	fastDeferredSettle(t)
	repoRoot := t.TempDir()
	g := graph.New()
	server := newFakeLSPServer()
	defConfirmFixture(t, repoRoot, g, server)
	var calls atomic.Int64
	server.handle("textDocument/hover", contentModifiedFirst(-1, &calls, nil))

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	r := enrichPassResult(t, p, g, repoRoot)

	require.Positive(t, calls.Load(), "the sweep must have asked hover")
	assert.True(t, r.Partial)
	assert.Contains(t, r.AbortReason, "ContentModified")
	assert.Equal(t, semantic.EnrichBoundContentModified, r.BoundReason)
}

// A pass whose server never answers ContentModified is unchanged.
func TestLSP_Enrich_NoContentModifiedStaysComplete(t *testing.T) {
	t.Setenv(SweepEnv, "full")
	repoRoot := t.TempDir()
	g := graph.New()
	server := newFakeLSPServer()
	edge, refs, _ := defConfirmFixture(t, repoRoot, g, server)

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	r := enrichPassResult(t, p, g, repoRoot)

	assert.Equal(t, int64(1), refs.Load())
	assert.Equal(t, graph.OriginLSPResolved, edge.Origin)
	assert.False(t, r.Partial)
	assert.Empty(t, r.AbortReason)
}
