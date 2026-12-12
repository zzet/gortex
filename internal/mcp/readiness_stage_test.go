package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// searchableStageServer is a server whose warmup has reached the end of the
// cold bulk load: parallel_parse_done published, not ready, and the
// searchable commit recorded.
func searchableStageServer(t *testing.T, srv *Server) *Server {
	t.Helper()
	srv.PublishReadiness("parallel_parse_done", false, nil)
	require.True(t, srv.MarkSearchable(85*time.Second))
	require.Equal(t, ReadinessSearchable, srv.AdmissionStage())
	return srv
}

func callRegisteredWrapped(t *testing.T, srv *Server, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	tool := srv.MCPServer().GetTool(name)
	require.NotNilf(t, tool, "tool %q must be registered", name)
	res, err := tool.Handler(context.Background(), makeReq(name, args))
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// payloadText is a result's first text block: the tool's payload. Session
// notes (the read-count nudges) ride as later blocks and are not payload.
func payloadText(res *mcplib.CallToolResult) string {
	text, _ := singleTextContent(res)
	return text
}

func resultObject(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(payloadText(res)), &obj), "result must be a JSON object: %s", toolResultText(res))
	return obj
}

func resultErrorCode(res *mcplib.CallToolResult) string {
	var obj struct {
		ErrorCode string `json:"error_code"`
	}
	if res == nil || !res.IsError || json.Unmarshal([]byte(payloadText(res)), &obj) != nil {
		return ""
	}
	return obj.ErrorCode
}

// In the searchable stage, tools that read only symbols, files and source
// answer in full, with no warming block; tools that follow calls answer
// resolving; a mixed tool says what is pending. Once ready, everything answers
// as before. Calls run concurrently with the transitions so -race sees the
// stage read against its writers.
func TestMCPGatingInSearchableStage(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "full"})
	srv.PublishReadiness("parallel_parse", false, nil)

	nodeCalls := []struct {
		name string
		args map[string]any
	}{
		{"search_symbols", map[string]any{"query": "Main", "format": "json"}},
		{"find_files", map[string]any{"query": "main.go", "format": "json"}},
		{"read_file", map[string]any{"path": "main.go", "format": "json"}},
		{"get_symbol_source", map[string]any{"id": "main.go::Main", "format": "json"}},
	}

	// Before the commit every graph tool keeps the partial-results envelope.
	for _, call := range nodeCalls {
		obj := resultObject(t, callRegisteredWrapped(t, srv, call.name, call.args))
		assert.Contains(t, obj, "warming", "%s before the searchable commit", call.name)
		assert.NotContains(t, obj, "readiness", "%s before the searchable commit", call.name)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				res, err := srv.MCPServer().GetTool("search_symbols").Handler(context.Background(),
					makeReq("search_symbols", map[string]any{"query": "Main", "format": "json"}))
				if err != nil || res == nil {
					t.Errorf("search_symbols: %v", err)
					return
				}
				var obj map[string]any
				if json.Unmarshal([]byte(payloadText(res)), &obj) != nil {
					continue
				}
				_, warming := obj["warming"]
				_, readiness := obj["readiness"]
				if warming && readiness {
					t.Errorf("a node answer is either partial or searchable, never both: %s", toolResultText(res))
					return
				}
			}
		}()
	}

	searchableStageServer(t, srv)

	for _, call := range nodeCalls {
		res := callRegisteredWrapped(t, srv, call.name, call.args)
		require.False(t, res.IsError, "%s in the searchable stage: %s", call.name, toolResultText(res))
		obj := resultObject(t, res)
		assert.NotContains(t, obj, "warming", "%s answers complete in the searchable stage", call.name)
		assert.Equal(t, "searchable", obj["readiness"], "%s", call.name)
	}
	assert.Contains(t, toolResultText(callRegisteredWrapped(t, srv, "search_symbols", nodeCalls[0].args)), "Main",
		"search_symbols answers a non-empty result set in the searchable stage")

	for _, name := range []string{"find_usages", "get_callers"} {
		res := callRegisteredWrapped(t, srv, name, map[string]any{"id": "main.go::Main", "format": "json"})
		require.True(t, res.IsError, "%s must be refused in the searchable stage: %s", name, toolResultText(res))
		assert.Equal(t, string(ErrCodeResolving), resultErrorCode(res))
		obj := resultObject(t, res)
		assert.Equal(t, true, obj["retriable"])
		data, _ := obj["data"].(map[string]any)
		assert.Equal(t, "parallel_parse_done", data["phase"])
		assert.Equal(t, "searchable", data["readiness"])
	}

	summary := resultObject(t, callRegisteredWrapped(t, srv, "get_file_summary", map[string]any{"path": "main.go", "format": "json"}))
	assert.Equal(t, false, summary["complete"], "get_file_summary is mixed: complete:false while searchable")
	assert.ElementsMatch(t, []any{"edges", "dependents"}, summary["pending"])
	assert.Contains(t, summary, "warming", "a mixed answer keeps the partial-results envelope")

	srv.PublishReadiness("ready", true, nil)
	stop.Store(true)
	wg.Wait()

	assert.Equal(t, ReadinessReady, srv.AdmissionStage())
	res := callRegisteredWrapped(t, srv, "find_usages", map[string]any{"id": "main.go::Main", "format": "json"})
	assert.Empty(t, resultErrorCode(res), "find_usages answers once ready: %s", toolResultText(res))
	for _, call := range nodeCalls {
		obj := resultObject(t, callRegisteredWrapped(t, srv, call.name, call.args))
		assert.NotContains(t, obj, "warming", "%s once ready", call.name)
		assert.NotContains(t, obj, "readiness", "%s once ready: no stage marker", call.name)
	}
}

// Every tool the server can register, and every implementation a facade
// operation lowers to, has an explicit graph need. A missing row would read as
// edge, which refuses; this keeps that a decision, not an accident.
func TestEveryRegisteredToolHasGraphNeed(t *testing.T) {
	for _, config := range []ToolPolicyConfig{{Preset: "full"}, {Preset: "core", Mode: "defer"}} {
		srv := setupPresetServer(t, config)
		for _, name := range srv.registeredToolNames() {
			if _, known := toolGraphNeed(name); !known {
				t.Errorf("registered tool %q has no graph need in toolGraphNeeds", name)
			}
		}
	}
	for _, spec := range facadeOperationSpecs() {
		if _, known := toolGraphNeed(spec.Legacy); !known {
			t.Errorf("facade %s.%s implementation %q has no graph need", spec.Facade, spec.Operation, spec.Legacy)
		}
	}
	for _, name := range facadeToolNames() {
		if _, known := toolGraphNeed(name); !known {
			t.Errorf("facade %q has no graph need", name)
		}
	}
	for name := range warmupExemptTools {
		if need, _ := toolGraphNeed(name); need != graphNeedNone {
			t.Errorf("warmup-exempt tool %q must be classed none, got %s", name, need)
		}
	}
	for name, sections := range toolPendingSections {
		if need, _ := toolGraphNeed(name); need != graphNeedMixed || len(sections) == 0 {
			t.Errorf("%q has pending sections but is classed %s", name, need)
		}
	}
	for name, need := range toolGraphNeeds {
		if need == graphNeedMixed && len(toolPendingSections[name]) == 0 {
			t.Errorf("mixed tool %q names no pending sections", name)
		}
	}
	if need, known := toolGraphNeed("a_tool_nobody_registered"); known || need != graphNeedEdge {
		t.Errorf("an unknown tool must read as edge, got %s (known %v)", need, known)
	}
}

// Every registered edge tool called in the searchable window answers resolving,
// and every mixed tool answers with an explicit partial flag. The refusal runs
// before the handler, so no edge tool's arguments matter.
func TestEdgeToolsResolvingInSearchableWindow(t *testing.T) {
	srv := searchableStageServer(t, setupPresetServer(t, ToolPolicyConfig{Preset: "full"}))
	called := map[graphNeed]int{}
	for _, name := range srv.registeredToolNames() {
		need, _ := toolGraphNeed(name)
		if need != graphNeedEdge && need != graphNeedMixed {
			continue
		}
		tool := srv.MCPServer().GetTool(name)
		if tool == nil {
			continue
		}
		res, err := tool.Handler(context.Background(), makeReq(name, map[string]any{}))
		require.NoError(t, err, name)
		require.NotNil(t, res, name)
		called[need]++
		text := payloadText(res)
		switch need {
		case graphNeedEdge:
			if resultErrorCode(res) == string(ErrCodeToolBlockedByMode) {
				// The session gate answers first for a tool this surface
				// cannot call at all; that refusal is not a partial answer.
				break
			}
			assert.Equal(t, string(ErrCodeResolving), resultErrorCode(res), "edge tool %q in the searchable window: %s", name, text)
		case graphNeedMixed:
			var obj map[string]any
			require.NoError(t, json.Unmarshal([]byte(text), &obj), "mixed tool %q must answer a JSON object: %s", name, text)
			assert.Equal(t, false, obj["complete"], "mixed tool %q must set complete:false: %s", name, text)
			assert.NotEmpty(t, obj["pending"], "mixed tool %q must name its pending sections: %s", name, text)
			assert.Contains(t, obj, "warming", "mixed tool %q keeps the partial-results envelope: %s", name, text)
		}
	}
	assert.Greater(t, called[graphNeedEdge], 50, "the full surface registers the edge tools")
	assert.Equal(t, len(toolPendingSections), called[graphNeedMixed], "every mixed tool is registered on the full surface")

	// A facade call is judged by the operation it lowers to.
	for _, call := range []struct {
		name, op, lowered string
		refused           bool
	}{
		{"relations", "callers", "get_callers", true},
		{"trace", "call_chain", "get_call_chain", true},
		{"read", "source", "get_symbol_source", false},
	} {
		args := map[string]any{"operation": call.op, "target": map[string]any{"symbol": "main.go::Main"}}
		require.Equal(t, call.lowered, srv.LegacyToolForCall(call.name, args), "%s.%s", call.name, call.op)
		refusal := srv.resolvingRefusal(makeReq(call.name, args))
		assert.Equal(t, call.refused, refusal != nil, "facade %s.%s lowered to %s", call.name, call.op, call.lowered)
	}
}

// A warmup that ends incomplete, or stops short with no later phase, leaves
// the stage: an edge tool returns to the partial-results envelope rather than
// answering resolving until a restart. Query indexes going down leave it too.
func TestSearchableStageEndsAtWarmupIncomplete(t *testing.T) {
	newServer := func(g graph.Store) *Server {
		return &Server{graph: g, readinessBroadcaster: newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())}
	}
	findUsages := makeReq("find_usages", map[string]any{"id": "x.go::F"})

	t.Run("warmup_incomplete", func(t *testing.T) {
		s := searchableStageServer(t, newServer(nil))
		require.NotNil(t, s.resolvingRefusal(findUsages))
		s.PublishReadiness("warmup_incomplete", true, map[string]any{"enriched": false, "error": "resolve failed"})
		assert.NotEqual(t, ReadinessSearchable, s.AdmissionStage())
		assert.Nil(t, s.resolvingRefusal(findUsages), "a terminal warmup_incomplete ends the stage")
	})

	t.Run("incomplete_before_ready", func(t *testing.T) {
		s := searchableStageServer(t, newServer(nil))
		s.PublishReadiness("warmup_incomplete", false, nil)
		assert.Equal(t, ReadinessWarming, s.AdmissionStage())
		assert.Nil(t, s.resolvingRefusal(findUsages))
	})

	t.Run("ended", func(t *testing.T) {
		s := searchableStageServer(t, newServer(nil))
		s.EndSearchableStage()
		assert.Equal(t, ReadinessWarming, s.AdmissionStage())
		assert.Nil(t, s.resolvingRefusal(findUsages))
		gate := s.warmupGateFor("find_usages", "find_usages")
		assert.True(t, gate.warming, "an edge tool returns to the partial-results envelope")
		assert.False(t, gate.searchable)
		node := s.warmupGateFor("search_symbols", "search_symbols")
		assert.True(t, node.warming, "a node tool returns to the partial-results envelope too")
	})

	t.Run("query_indexes_down", func(t *testing.T) {
		store := &bulkHintStore{Store: graph.New()}
		s := searchableStageServer(t, newServer(store))
		store.down.Store(true)
		assert.Equal(t, ReadinessWarming, s.AdmissionStage(), "never searchable while the query indexes are down")
		assert.Nil(t, s.resolvingRefusal(findUsages))
		store.down.Store(false)
		assert.Equal(t, ReadinessSearchable, s.AdmissionStage())
	})
}

type bulkHintStore struct {
	graph.Store
	down atomic.Bool
}

func (s *bulkHintStore) BulkQueryIndexesUnavailable() bool { return s.down.Load() }

// The workspace_readiness payload carries searchable and searchable_seconds on
// every publish from the commit until ready, and not after.
func TestReadinessPayloadCarriesSearchableUntilReady(t *testing.T) {
	s := &Server{readinessBroadcaster: newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())}
	s.PublishReadiness("parallel_parse", false, nil)
	assert.NotContains(t, s.readinessBroadcaster.snapshot(), "searchable")

	require.True(t, s.MarkSearchable(85250*time.Millisecond))
	require.False(t, s.MarkSearchable(time.Second), "only the first commit counts")
	assert.Equal(t, 85.25, s.SearchableSeconds())
	for _, phase := range []string{"parallel_parse_done", "resolve", "resolve_done"} {
		s.PublishReadiness(phase, false, nil)
		snap := s.readinessBroadcaster.snapshot()
		assert.Equal(t, true, snap["searchable"], phase)
		assert.Equal(t, 85.25, snap["searchable_seconds"], phase)
	}
	s.PublishReadiness("ready", true, nil)
	snap := s.readinessBroadcaster.snapshot()
	assert.NotContains(t, snap, "searchable")
	assert.NotContains(t, snap, "searchable_seconds")
	assert.Equal(t, 85.25, s.SearchableSeconds(), "the commit time outlives the stage")
}
