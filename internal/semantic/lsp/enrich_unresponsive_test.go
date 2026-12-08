package lsp

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// providerWithSilentServer wires a Provider to a server that reads every
// request and answers none: the shape of pyright 1.1.403 under Gortex's
// initialize, which starts and then never serves a textDocument request.
func providerWithSilentServer(t *testing.T, languages []string) *Provider {
	t.Helper()
	c, serverIn, _, cleanup := newPipedClient(t)
	t.Cleanup(cleanup)
	go func() { _, _ = io.Copy(io.Discard, serverIn) }()
	c.SetCallTimeout(20 * time.Millisecond)

	p := NewProvider("fake-lsp", nil, languages, false, 2, zap.NewNop())
	p.client = c
	p.caps = ServerCapabilities{CallHierarchyProvider: true, TypeHierarchyProvider: true}
	return p
}

func enrichResult(t *testing.T, p *Provider, g graph.Store, repoRoot string) *semantic.EnrichResult {
	t.Helper()
	type outcome struct {
		res *semantic.EnrichResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := p.Enrich(g, repoRoot)
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		require.NoError(t, o.err)
		require.NotNil(t, o.res)
		return o.res
	case <-time.After(30 * time.Second):
		t.Fatal("Enrich timed out")
		return nil
	}
}

// A server that answers no request makes a pass that lands nothing. With
// fewer requests than the failure-streak limit neither breaker trips, which
// is how such a pass used to come back as a clean completion. It must come
// back degraded and unresponsive, with a reason that says what happened.
func TestLSP_Enrich_SilentServerIsUnresponsive(t *testing.T) {
	repoRoot := t.TempDir()
	g := graph.New()
	breakerFixture(t, repoRoot, g, 3)

	p := providerWithSilentServer(t, []string{"go"})
	res := enrichResult(t, p, g, repoRoot)

	sent := p.reqStats.total()
	require.Positive(t, sent, "the pass must have sent requests for this test to mean anything")
	require.Less(t, sent, int64(defaultLSPPhaseFailureStreak),
		"the pass must stay under the breaker limit: the case the breakers cannot catch")
	assert.Zero(t, p.reqStats.answered.Load())
	assert.True(t, res.Degraded, "a pass the server never answered is degraded")
	assert.True(t, res.Unresponsive)
	assert.Equal(t,
		fmt.Sprintf("language server answered none of the %d requests sent for this workspace (every one timed out or failed)", sent),
		res.DegradedReason)
}

// The breaker switch must not change the verdict: it is drawn from request
// outcomes, not from the breakers.
func TestLSP_Enrich_SilentServerIsUnresponsiveWithBreakerOff(t *testing.T) {
	t.Setenv("GORTEX_LSP_BREAKER", "off")
	repoRoot := t.TempDir()
	g := graph.New()
	breakerFixture(t, repoRoot, g, 3)

	res := enrichResult(t, providerWithSilentServer(t, []string{"go"}), g, repoRoot)
	assert.True(t, res.Unresponsive)
}

// A server that answers every request, even with nothing, is working: an
// empty answer is a verdict, not silence.
func TestLSP_Enrich_EmptyAnswersAreNotUnresponsive(t *testing.T) {
	repoRoot := t.TempDir()
	g := graph.New()
	breakerFixture(t, repoRoot, g, 3)

	p, cleanup := providerWithFakeServerParallel(t, newFakeLSPServer(), []string{"go"}, 2)
	defer cleanup()
	res := enrichResult(t, p, g, repoRoot)

	require.Positive(t, p.reqStats.total())
	assert.Equal(t, p.reqStats.total(), p.reqStats.answered.Load(), "every request was answered")
	assert.False(t, res.Unresponsive)
	assert.False(t, res.Degraded)
	assert.Empty(t, res.DegradedReason)
}

// A pass that had nothing to ask sent no request; that is not silence.
func TestLSP_Enrich_NoRequestsIsNotUnresponsive(t *testing.T) {
	repoRoot := t.TempDir()
	res := enrichResult(t, providerWithSilentServer(t, []string{"go"}), graph.New(), repoRoot)
	assert.False(t, res.Unresponsive)
	assert.False(t, res.Degraded)
}

func TestRequestStatsCountAnswer(t *testing.T) {
	var s requestStats
	s.countAnswer(nil)
	s.countAnswer(&jsonRPCError{Code: -32603, Message: "boom"})
	s.countAnswer(fmt.Errorf("wrapped: %w", &jsonRPCError{Code: -32601, Message: "method not found"}))
	assert.Equal(t, int64(3), s.answered.Load(), "a result and a JSON-RPC error reply are both answers")

	s.countAnswer(errors.New("LSP call textDocument/references: timeout after 30s"))
	s.countAnswer(errors.New("LSP server exited"))
	s.countAnswer(errClientNotInitialized)
	assert.Equal(t, int64(3), s.answered.Load(), "a timeout, a dead server or no client is not an answer")

	s.reset()
	assert.Zero(t, s.answered.Load())
}
