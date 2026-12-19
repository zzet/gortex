//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/persistence"
)

func contractEnvelope(t *testing.T, srv *Server, args map[string]any) changeEnvelope {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = args
	res, err := srv.handleChangeContract(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "change_contract errored: %s", toolResultText(res))
	var env changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &env))
	return env
}

func hasErrorRiskGate(env changeEnvelope) bool {
	for _, r := range env.Reasons {
		if r.Family == "risk_gate" && r.Severity == "error" {
			return true
		}
	}
	return false
}

func ackRiskSymbols(t *testing.T, srv *Server, ids ...string) {
	t.Helper()
	res, err := srv.handleChangeContract(t.Context(), makeReq("change_contract", map[string]any{
		"source": "symbols", "symbols": strings.Join(ids, ","), "ack": true,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, "ack errored: %s", toolResultText(res))
	var resp struct {
		Acked []string `json:"acked"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &resp))
	require.ElementsMatch(t, ids, resp.Acked)
}

func requireRiskGateReason(t *testing.T, reasons []changeReason, id, severity string) string {
	t.Helper()
	for _, r := range reasons {
		if r.Family == "risk_gate" && r.Symbol == id {
			require.Equal(t, severity, r.Severity, r.Message)
			return r.Message
		}
	}
	t.Fatalf("no risk gate reason for %q in %+v", id, reasons)
	return ""
}

func TestRiskGateAckLifecycle(t *testing.T) {
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1") // Foo has 1 caller (Bar) -> gated
	srv, g := setupAPIServer(t)
	srv.memories = newMemoryManager("", "")

	var fooID string
	for _, n := range g.AllNodes() {
		if n.Name == "Foo" && n.Kind == graph.KindFunction {
			fooID = n.ID
		}
	}
	require.NotEmpty(t, fooID)

	// 1. Gated, no ack yet -> refuse.
	env := contractEnvelope(t, srv, map[string]any{"source": "symbols", "symbols": fooID, "risk_gate": true})
	require.True(t, hasErrorRiskGate(env), "ungated symbol should produce a risk_gate error, got %+v", env.Reasons)
	require.Equal(t, verdictRefuse, env.Verdict)

	// 2. Record an ack.
	ackRiskSymbols(t, srv, fooID)

	// 3. Gated run now clears — no risk_gate error.
	env = contractEnvelope(t, srv, map[string]any{"source": "symbols", "symbols": fooID, "risk_gate": true})
	require.False(t, hasErrorRiskGate(env), "a fresh ack should clear the gate, got %+v", env.Reasons)
}

// Each line is a separate physical site, not necessarily a distinct caller.
func addRiskGateRows(store graph.Store, id string, kind graph.EdgeKind, rows, sources int) {
	nodes := make([]*graph.Node, 1, sources+1)
	nodes[0] = &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "src/target.ts"}
	for i := range sources {
		from := fmt.Sprintf("%sSource%d", id, i)
		nodes = append(nodes, &graph.Node{ID: from, Name: from, Kind: graph.KindFunction, FilePath: "src/use.ts"})
	}
	edges := make([]*graph.Edge, rows)
	for i := range edges {
		edges[i] = &graph.Edge{From: nodes[1+i%sources].ID, To: id, Kind: kind, FilePath: "src/use.ts", Line: i + 1, Confidence: 1}
	}
	store.AddBatch(nodes, edges)
}

func TestRiskGateAckLifecycleScanLimits(t *testing.T) {
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "2")
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	const limit = analysis.ImpactNeighborLimit
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var srv *Server
			if backend == "sqlite" {
				srv, _ = newEmptySQLiteBackedServer(t)
			} else {
				srv = gateServer(t, graph.New())
			}
			srv.memories = newMemoryManager("", "")
			for _, tc := range []struct {
				id                      string
				kind                    graph.EdgeKind
				rows, sources           int
				incomplete, loadBearing bool
			}{
				{"RepeatedBelow", graph.EdgeCalls, limit - 1, 1, false, false},
				// SQLite cannot prove EOF without another physical row.
				{"RepeatedExact", graph.EdgeCalls, limit, 1, backend == "sqlite", false},
				{"Irrelevant", graph.EdgeValueFlow, limit + 1, 1, true, false},
				{"Callers", graph.EdgeCalls, limit + 1, limit + 1, true, true},
			} {
				t.Run(tc.id, func(t *testing.T) {
					addRiskGateRows(srv.graph, tc.id, tc.kind, tc.rows, tc.sources)
					args := map[string]any{"source": "symbols", "symbols": tc.id, "risk_gate": true}
					env := contractEnvelope(t, srv, args)
					if !tc.incomplete {
						require.False(t, hasErrorRiskGate(env), "repeated sites are only one caller: %+v", env.Reasons)
						require.NotEqual(t, verdictRefuse, env.Verdict)
						return
					}
					require.Equal(t, verdictRefuse, env.Verdict)
					msg := requireRiskGateReason(t, env.Reasons, tc.id, "error")
					require.Contains(t, msg, "incomplete")
					require.Contains(t, msg, "ack:true")
					require.Equal(t, tc.loadBearing, strings.Contains(msg, "load-bearing"), msg)

					ackRiskSymbols(t, srv, tc.id)
					env = contractEnvelope(t, srv, args)
					require.Equal(t, verdictWarn, env.Verdict)
					require.Contains(t, requireRiskGateReason(t, env.Reasons, tc.id, "warn"), "lower bound")
				})
			}
		})
	}
}

func TestRiskGateAckLifecycleSharedBudget(t *testing.T) {
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "2")
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	g := graph.New()
	addRiskGateRows(g, "First", graph.EdgeCalls, analysis.ImpactNeighborLimit, 2)
	addRiskGateRows(g, "Second", graph.EdgeCalls, 1, 1)
	srv := gateServer(t, g)
	srv.memories = newMemoryManager("", "")
	// A stale review of Second and a fresh review merely mentioning Gone
	// must not clear either target when the first target exhausts the scan.
	srv.memories.store.Entries = []persistence.MemoryEntry{
		{Tags: []string{riskAckTag}, SymbolIDs: []string{"Second"}, UpdatedAt: time.Now().Add(-2 * time.Hour)},
		{Tags: []string{riskAckTag}, SymbolIDs: []string{"Other"}, AutoLinks: []string{"Gone"}, UpdatedAt: time.Now()},
	}
	args := map[string]any{"source": "symbols", "symbols": "First,Second,Gone", "risk_gate": true}
	env := contractEnvelope(t, srv, args)
	require.Equal(t, verdictRefuse, env.Verdict)
	require.Contains(t, requireRiskGateReason(t, env.Reasons, "First", "error"), "load-bearing")
	ackRiskSymbols(t, srv, "First")
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictRefuse, env.Verdict)
	requireRiskGateReason(t, env.Reasons, "First", "warn")
	for _, id := range []string{"Second", "Gone"} {
		msg := requireRiskGateReason(t, env.Reasons, id, "error")
		require.Contains(t, msg, "incomplete")
		require.NotContains(t, msg, "load-bearing")
	}

	ackRiskSymbols(t, srv, "Second", "Gone")
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictWarn, env.Verdict)
	for _, id := range []string{"First", "Second", "Gone"} {
		require.Contains(t, requireRiskGateReason(t, env.Reasons, id, "warn"), "lower bound")
	}

	srv.guardRules = []config.GuardRule{{Kind: "co-change", Source: "src", Target: "tests", Severity: "error", Message: "tests required"}}
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictRefuse, env.Verdict)
	require.False(t, hasErrorRiskGate(env))
	require.True(t, slices.ContainsFunc(env.Reasons, func(r changeReason) bool {
		return r.Family == "co_change" && r.Severity == "error" && r.Message == "tests required"
	}), "missing blocking guard: %+v", env.Reasons)
}

func TestRiskGatePageRankProvesRiskOnPartialScan(t *testing.T) {
	store, _ := buildAnalysisCacheTestGraph(t, 16)
	t.Cleanup(func() { _ = store.Close() })
	srv, metrics := populateAnalysisForTest(store)
	require.NoError(t, metrics.cacheSaveErr)
	top, _, err := srv.topAnalysisNodeMetrics(graph.AnalysisMetricPageRank, 1, nil)
	require.NoError(t, err)
	require.Len(t, top, 1)
	id := top[0].NodeID
	selected := graph.New()
	addRiskGateRows(selected, id, graph.EdgeValueFlow, analysis.ImpactNeighborLimit+1, 1)
	ctx := withRequestView(t.Context(), &requestView{reader: selected})
	p := &prediction{impactIDs: []string{id}, nodes: []*graph.Node{selected.GetNode(id)}}
	msg := requireRiskGateReason(t, srv.riskGateReasons(ctx, p, changeRisk{}), id, "error")
	require.Contains(t, msg, "load-bearing")
	require.Contains(t, msg, "lower bound")
}

// Fail only optional reads. Keep the published generation, adjacency, and
// visibility behavior of the real store for the rest of the contract.
type riskGateMetricsStore struct {
	*store_sqlite.Store
	topErr      error
	failPageFor string
	onTop       func()
}

func (s *riskGateMetricsStore) TopAnalysisNodeMetrics(generationID int64, metric graph.AnalysisMetric, limit int, cursor *graph.AnalysisMetricCursor) ([]graph.AnalysisNodeMetric, *graph.AnalysisMetricCursor, error) {
	if s.onTop != nil {
		s.onTop()
	}
	if s.topErr != nil {
		return nil, nil, s.topErr
	}
	return s.Store.TopAnalysisNodeMetrics(generationID, metric, limit, cursor)
}

func (s *riskGateMetricsStore) AnalysisNodeMetrics(generationID int64, ids []string) ([]graph.AnalysisNodeMetric, error) {
	if slices.Contains(ids, s.failPageFor) {
		return nil, errors.New("failed metrics page")
	}
	return s.Store.AnalysisNodeMetrics(generationID, ids)
}

func riskGateMetricsServer(t *testing.T) (*Server, *riskGateMetricsStore, string) {
	t.Helper()
	t.Setenv("GORTEX_RISK_GATE", "")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "2")
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	srv, store := newEmptySQLiteBackedServer(t)
	srv.memories = newMemoryManager("", "")
	addRiskGateRows(store, "Hub", graph.EdgeCalls, 2, 2)
	addRiskGateRows(store, "Low", graph.EdgeCalls, 1, 1)
	srv.analysisMu.Lock()
	metrics := srv.populateAnalysisLocked()
	srv.analysisMu.Unlock()
	require.NoError(t, metrics.cacheSaveErr)
	wrapped := &riskGateMetricsStore{Store: store.ViewScopedAnalysis()}
	srv.indexer = nil
	srv.graph = wrapped
	top, _, err := srv.topAnalysisNodeMetrics(graph.AnalysisMetricPageRank, 1, nil)
	require.NoError(t, err)
	require.Len(t, top, 1)
	require.Positive(t, top[0].PageRank)
	return srv, wrapped, top[0].NodeID
}

func TestRiskGatePageRankTopFailureAckLifecycle(t *testing.T) {
	srv, store, _ := riskGateMetricsServer(t)
	// Even this sentinel is a failed query once a receipt was obtained.
	store.topErr = fmt.Errorf("private backend detail: %w", errAnalysisGenerationUnavailable)
	srv.memories.store.Entries = []persistence.MemoryEntry{
		{Tags: []string{riskAckTag}, SymbolIDs: []string{"Low"}, UpdatedAt: time.Now().Add(-2 * time.Hour)},
		{Tags: []string{riskAckTag}, SymbolIDs: []string{"Other"}, AutoLinks: []string{"Gone"}, UpdatedAt: time.Now()},
	}
	args := map[string]any{"source": "symbols", "symbols": "Hub,Low,Gone"}
	env := contractEnvelope(t, srv, args)
	require.Positive(t, env.Risk.PageRank, "an unavailable maximum does not erase raw scores")
	require.False(t, hasErrorRiskGate(env))

	args["risk_gate"] = true
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictRefuse, env.Verdict)
	require.False(t, env.Risk.LowerBound)
	for _, id := range []string{"Hub", "Low", "Gone"} {
		msg := requireRiskGateReason(t, env.Reasons, id, "error")
		require.Contains(t, msg, "PageRank")
		require.Contains(t, msg, "ack:true")
		require.NotContains(t, msg, "private backend detail")
		require.NotContains(t, msg, "caller scan")
		require.Equal(t, id == "Hub", strings.Contains(msg, "load-bearing"), msg)
	}

	ackRiskSymbols(t, srv, "Hub")
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictRefuse, env.Verdict)
	requireRiskGateReason(t, env.Reasons, "Hub", "warn")
	requireRiskGateReason(t, env.Reasons, "Low", "error")
	requireRiskGateReason(t, env.Reasons, "Gone", "error")

	ackRiskSymbols(t, srv, "Low", "Gone")
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictWarn, env.Verdict)
	for _, id := range []string{"Hub", "Low", "Gone"} {
		msg := requireRiskGateReason(t, env.Reasons, id, "warn")
		require.Contains(t, msg, "PageRank")
		require.NotContains(t, msg, "lower bound")
	}

	srv.guardRules = []config.GuardRule{{Kind: "co-change", Source: "src", Target: "tests", Severity: "error", Message: "tests required"}}
	env = contractEnvelope(t, srv, args)
	require.Equal(t, verdictRefuse, env.Verdict)
	require.False(t, hasErrorRiskGate(env))
	require.True(t, slices.ContainsFunc(env.Reasons, func(r changeReason) bool {
		return r.Family == "co_change" && r.Severity == "error"
	}), "missing blocking guard: %+v", env.Reasons)
}

func TestRiskGatePageRankLaterPageFailure(t *testing.T) {
	srv, store, topID := riskGateMetricsServer(t)
	store.failPageFor = "Unresolved"
	ids := make([]string, analysisGenerationQueryMax)
	ids[0] = topID
	for i := 1; i < len(ids); i++ {
		ids[i] = fmt.Sprintf("Other%d", i)
	}
	ids = append(ids, "Unresolved", "Gone")
	p := &prediction{impactIDs: ids, riskGate: true}
	selected := graph.New()
	addRiskGateRows(selected, "Unresolved", graph.EdgeCalls, 2, 2)
	ctx := withRequestView(t.Context(), &requestView{reader: selected})
	reasons := srv.riskGateReasons(ctx, p, changeRisk{})
	require.Len(t, reasons, 3, "a failed second page must not gate a completed first page")
	require.Contains(t, requireRiskGateReason(t, reasons, topID, "error"), "load-bearing")
	for _, id := range []string{"Unresolved", "Gone"} {
		msg := requireRiskGateReason(t, reasons, id, "error")
		require.Contains(t, msg, "PageRank")
		require.Equal(t, id == "Unresolved", strings.Contains(msg, "load-bearing"), msg)
		require.NotContains(t, msg, "lower bound")
	}
	ackRiskSymbols(t, srv, topID, "Unresolved", "Gone")
	reasons = srv.riskGateReasons(ctx, p, changeRisk{})
	requireRiskGateReason(t, reasons, topID, "info")
	for _, id := range []string{"Unresolved", "Gone"} {
		require.Contains(t, requireRiskGateReason(t, reasons, id, "warn"), "PageRank")
	}
}

func TestRiskGatePageRankFailureAndScanOverflow(t *testing.T) {
	srv, store, topID := riskGateMetricsServer(t)
	store.failPageFor = topID
	selected := graph.New()
	addRiskGateRows(selected, topID, graph.EdgeValueFlow, analysis.ImpactNeighborLimit+1, 1)
	ctx := withRequestView(t.Context(), &requestView{reader: selected})
	p := &prediction{impactIDs: []string{topID}, riskGate: true}
	for _, severity := range []string{"error", "warn"} {
		if severity == "warn" {
			ackRiskSymbols(t, srv, topID)
		}
		msg := requireRiskGateReason(t, srv.riskGateReasons(ctx, p, changeRisk{}), topID, severity)
		require.Contains(t, msg, "load-bearing", "the top row proved the threshold independently")
		require.Contains(t, msg, "lower bound")
		require.Contains(t, msg, "PageRank")
	}
}

func TestRiskGatePageRankSingleGeneration(t *testing.T) {
	srv, store, topID := riskGateMetricsServer(t)
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "3")
	// Withdraw the receipt while the captured generation is still readable.
	store.onTop = func() {
		srv.analysisMu.Lock()
		srv.analysisGenerationReady = false
		srv.analysisMu.Unlock()
	}
	args := map[string]any{"source": "symbols", "symbols": topID, "risk_gate": true}
	env := contractEnvelope(t, srv, args)
	require.Positive(t, env.Risk.PageRank)
	require.Contains(t, requireRiskGateReason(t, env.Reasons, topID, "error"), "load-bearing")
	env = contractEnvelope(t, srv, args)
	require.Zero(t, env.Risk.PageRank)
	require.False(t, hasErrorRiskGate(env), "a missing generation is optional on the next request")
}

func TestRiskGatePageRankCancellationRefusesFreshAck(t *testing.T) {
	srv, store, topID := riskGateMetricsServer(t)
	ackRiskSymbols(t, srv, topID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.onTop = cancel
	store.topErr = context.Canceled
	p := &prediction{impactIDs: []string{topID}, riskGate: true}
	msg := requireRiskGateReason(t, srv.riskGateReasons(ctx, p, changeRisk{}), "", "error")
	require.Contains(t, msg, context.Canceled.Error())
	require.NotContains(t, msg, "ack:true")
}

type failingRiskGateMask struct {
	*graph.Graph
	err error
}

func (r failingRiskGateMask) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	return r.Graph.ReadImpactEdges(ctx, ids, q.WithVisibility(func(context.Context, []*graph.Edge) ([]*graph.Edge, error) {
		return nil, r.err
	}))
}

func TestRiskGateReadFailuresRefuseFreshAck(t *testing.T) {
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	t.Setenv("GORTEX_RISK_ACK_TTL", "1h")
	g := graph.New()
	addRiskGateRows(g, "Hub", graph.EdgeCalls, 1, 1)
	srv := gateServer(t, g)
	srv.memories = newMemoryManager("", "")
	ackRiskSymbols(t, srv, "Hub")
	p := &prediction{impactIDs: []string{"Hub"}, nodes: []*graph.Node{g.GetNode("Hub")}}
	requireRiskGateReason(t, srv.riskGateReasons(t.Context(), p, changeRisk{}), "Hub", "info")

	closed, err := store_sqlite.Open(filepath.Join(t.TempDir(), "closed.sqlite"))
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	maskErr := errors.New("impact neighbor scan incomplete") // A failed mask is not overflow, even with the old error text.
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		reader  graph.Reader
		wantErr error
	}{
		{"storage", t.Context(), closed, nil},
		{"canceled", canceled, g, context.Canceled},
		{"unsupported", t.Context(), struct{ graph.Reader }{g}, graph.ErrImpactEdgesUnsupported},
		{"visibility", t.Context(), failingRiskGateMask{g, maskErr}, maskErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withRequestView(tc.ctx, &requestView{reader: tc.reader})
			_, err := analysis.ImpactFanIn(ctx, tc.reader, p.impactIDs)
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			reasons := srv.riskGateReasons(ctx, p, changeRisk{})
			msg := requireRiskGateReason(t, reasons, "", "error")
			require.Contains(t, msg, err.Error())
			require.NotContains(t, msg, "ack:true")
		})
	}
}

func TestRiskGateOffByDefault(t *testing.T) {
	t.Setenv("GORTEX_RISK_GATE", "")
	t.Setenv("GORTEX_RISK_GATE_MIN_CALLERS", "1")
	srv, g := setupAPIServer(t)
	srv.memories = newMemoryManager("", "")

	var fooID string
	for _, n := range g.AllNodes() {
		if n.Name == "Foo" && n.Kind == graph.KindFunction {
			fooID = n.ID
		}
	}
	// Without risk_gate the gate never engages.
	env := contractEnvelope(t, srv, map[string]any{"source": "symbols", "symbols": fooID})
	require.False(t, hasErrorRiskGate(env), "risk gate must be opt-in")
}
