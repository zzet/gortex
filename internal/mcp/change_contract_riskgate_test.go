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
