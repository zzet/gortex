//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

func TestImpactDispatchThroughRuntime(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(fmt.Sprintf("runtime=%t", installed), func(t *testing.T) {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "dispatch.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			const path = "repo/impl.go"
			seed := func(name string) *graph.Node {
				return &graph.Node{ID: path + "::Impl." + name, Kind: graph.KindMethod, Name: name, FilePath: path, RepoPrefix: "repo"}
			}
			leaf, site, hidden, full, overflow := seed("Leaf"), seed("Site"), seed("Hidden"), seed("Full"), seed("Overflow")
			nodes := []*graph.Node{leaf, site, hidden, full, overflow}
			var edges []*graph.Edge
			add := func(from *graph.Node, to string, kind graph.EdgeKind) {
				edges = append(edges, &graph.Edge{From: from.ID, To: to, Kind: kind, FilePath: path, Line: len(edges) + 1, Confidence: 1})
			}
			for i := range 52 {
				id := fmt.Sprintf("repo/calls.go::Call%02d", i)
				nodes = append(nodes, newTestNode(id, id, graph.KindFunction, "repo/calls.go", i+1))
				add(leaf, id, graph.EdgeCalls)
				add(site, id, graph.EdgeCalls)
			}
			if installed {
				// Contract-owned sites cannot take a visible dispatch slot.
				for i := range 52 {
					id := fmt.Sprintf("repo/api.yaml::Endpoint%02d", i)
					nodes = append(nodes, newTestNode(id, id, graph.KindContract, "repo/api.yaml", i+1))
					add(site, id, graph.EdgeImplements)
				}
			}
			const target = "repo/service.go::Service.Site"
			nodes = append(nodes, newTestNode(target, "Site", graph.KindMethod, "repo/service.go", 1))
			add(site, target, graph.EdgeImplements)
			add(hidden, target, graph.EdgeImplements)
			edges[len(edges)-1].Meta = map[string]any{"via": "spring.Bean"}
			for i := range 51 {
				id := fmt.Sprintf("repo/interfaces.go::I%02d.Run", i)
				nodes = append(nodes, newTestNode(id, "Run", graph.KindMethod, "repo/interfaces.go", i+1))
				if i < 50 {
					add(full, id, graph.EdgeOverrides)
				}
				add(overflow, id, graph.EdgeOverrides)
			}
			store.AddBatch(nodes, edges)
			srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil)
			if installed {
				installContractCoreKindTestRuntime(t, srv)
			}
			check := func(ctx context.Context, n *graph.Node, count int, truncated bool) []graph.EpistemicBoundary {
				t.Helper()
				var result struct {
					Complete, Truncated bool
					Risk                string
					LowerBound          bool `json:"lower_bound"`
					Total               int  `json:"total_affected"`
					Boundaries          []graph.EpistemicBoundary
					Warning             string `json:"zero_impact_warning"`
				}
				text := impactSafetyResponse(t, ctx, srv, n.ID, "json", true, 0)
				require.NoError(t, json.Unmarshal([]byte(text), &result))
				require.Zero(t, result.Total)
				require.Equal(t, truncated, result.Truncated, n.Name)
				require.Equal(t, count != 0, result.LowerBound, n.Name)
				require.Equal(t, count == 0, result.Complete, n.Name)
				require.Len(t, result.Boundaries, count, n.Name)
				if count == 0 {
					require.Equal(t, "LOW", result.Risk)
				} else {
					require.Equal(t, "MEDIUM", result.Risk)
					require.Contains(t, result.Warning, "not proof of zero impact")
					require.NotContains(t, text, "likely_unused")
				}
				return result.Boundaries
			}
			check(t.Context(), leaf, 0, false)
			boundary := check(t.Context(), site, 1, false)[0]
			require.Equal(t, site.Name, boundary.SeedName)
			require.Equal(t, target, boundary.Target)
			if installed {
				check(t.Context(), hidden, 0, false)
			} else {
				check(t.Context(), hidden, 1, false)
			}
			exact := check(t.Context(), full, 50, false)
			prefix := check(t.Context(), overflow, 50, true)
			for i, b := range prefix {
				require.Equal(t, overflow.ID, b.SeedID)
				require.Equal(t, string(graph.EdgeOverrides), b.EdgeKind)
				require.Equal(t, exact[i].Target, b.Target)
			}
			layer := graph.NewOverlayLayer()
			layer.MarkFile(path, true)
			layer.AddNode(path, site)
			layer.AddEdge(&graph.Edge{From: site.ID, To: exact[0].Target, Kind: graph.EdgeOverrides, FilePath: path, Line: 5})
			ctx := WithOverlayView(t.Context(), graph.NewOverlaidView(store, layer))
			require.Equal(t, exact[0].Target, check(ctx, site, 1, false)[0].Target)
		})
	}
}

func TestImpactDetectKeepsBindingsInInventoryOnly(t *testing.T) {
	srv, root := newRelationFixture(t)
	target := targetID(t, srv)
	local, param := target+"#local:x", target+"#param:y"
	srv.graph.AddBatch([]*graph.Node{
		{ID: local, Kind: graph.KindLocal, Name: "x", FilePath: "target.go", StartLine: 3, EndLine: 3},
		{ID: param, Kind: graph.KindParam, Name: "y", FilePath: "target.go", StartLine: 3, EndLine: 3},
		newTestNode("tied-only-to-bindings", "BindingReader", graph.KindFunction, "helper.go", 1),
	}, []*graph.Edge{
		{From: "tied-only-to-bindings", To: local, Kind: graph.EdgeReferences, Confidence: 1},
		{From: "tied-only-to-bindings", To: param, Kind: graph.EdgeReferences, Confidence: 1},
	})
	writeUnindexed(t, root, "target.go", "package p\n\nfunc Target(y int) { x := y; println(x) }\n")
	result := decodeJSONResult(t, changeFileCall(t, srv, "detect", "target.go", map[string]any{"scope": "unstaged"}))
	var changed []string
	for _, row := range result["changed_symbols"].([]any) {
		changed = append(changed, row.(map[string]any)["id"].(string))
	}
	require.ElementsMatch(t, []string{target, local, param}, changed)
	require.Equal(t, []any{target}, result["impact_seed_ids"])
	require.EqualValues(t, 1, result["total_affected"])
	require.Contains(t, fmt.Sprint(result["by_depth"]), "Caller")
	require.NotContains(t, fmt.Sprint(result["by_depth"]), "BindingReader")

	impact, err := srv.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
		"operation": "impact",
		"target":    map[string]any{"symbols": result["impact_seed_ids"]},
		"output":    map[string]any{"format": "json"},
	}))
	require.NoError(t, err)
	require.False(t, impact.IsError, toolResultText(impact))
	require.Equal(t, result["total_affected"], decodeJSONResult(t, impact)["total_affected"])
}

func TestImpactContractSummaryBeforePaging(t *testing.T) {
	const provider, consumer = "repo/types.go::Payload", "client/types.go::Response"
	g := graph.New()
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	registry := contracts.NewRegistry()
	registry.Add(contracts.Contract{ID: "GET /payload", Role: contracts.RoleProvider, RepoPrefix: "repo", Meta: map[string]any{"response_type": provider}})
	registry.Add(contracts.Contract{ID: "GET /payload", Role: contracts.RoleConsumer, RepoPrefix: "client", Meta: map[string]any{"response_type": consumer}})
	srv.SetContractRegistry(registry)
	g.AddBatch([]*graph.Node{
		{ID: provider, Kind: graph.KindType, Name: "Payload", FilePath: "repo/types.go", Meta: map[string]any{"shape": &contracts.Shape{Kind: "struct"}}},
		{ID: consumer, Kind: graph.KindType, Name: "Response", FilePath: "client/types.go", Meta: map[string]any{"shape": &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: "missing", Type: "string", Required: true}}}}},
		newTestNode("direct", "Direct", graph.KindFunction, "repo/service.go", 10),
		newTestNode("middle", "Middle", graph.KindFunction, "repo/service.go", 20),
		newTestNode("outer", "TestOuter", graph.KindFunction, "repo/service_test.go", 1),
	}, []*graph.Edge{
		{From: "direct", To: provider, Kind: graph.EdgeReferences, Confidence: 1},
		{From: "middle", To: "direct", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "outer", To: "middle", Kind: graph.EdgeCalls, Confidence: 1},
	})
	const summary = "1 direct dependent, 2 indirect dependents, 3 total affected, 1 test file, risk: HIGH"
	for _, page := range []struct {
		name             string
		summaryOnly      bool
		offset, returned int
		more             bool
	}{
		{"summary", true, 0, 0, false},
		{"middle", false, 1, 1, true},
		{"empty", false, 3, 0, false},
	} {
		t.Run(page.name, func(t *testing.T) {
			for _, format := range []string{"json", "toon", "gcx"} {
				text := impactSafetyResponse(t, t.Context(), srv, provider, format, page.summaryOnly, page.offset)
				require.Contains(t, text, summary, format)
				require.Contains(t, text, "risk raised to HIGH", format)
				switch format {
				case "json":
					var payload map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &payload))
					require.Equal(t, "HIGH", payload["risk"])
					require.EqualValues(t, 3, payload["total_affected"])
					require.Equal(t, map[string]any{"1": 1.0, "2": 1.0, "3": 1.0}, payload["by_depth_counts"])
					if page.summaryOnly {
						require.NotContains(t, payload, "by_depth")
					} else {
						require.Equal(t, page.more, payload["by_depth_truncated"])
						require.EqualValues(t, page.returned, payload["by_depth_returned"])
					}
				case "toon":
					require.Contains(t, text, "total_affected: 3")
					require.Contains(t, text, "by_depth_counts:")
				case "gcx":
					dec := wire.NewDecoder(strings.NewReader(text))
					header, err := dec.Header()
					require.NoError(t, err)
					rows, err := dec.All()
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Equal(t, "HIGH", rows[0]["risk"])
					require.Equal(t, "3", rows[0]["total_affected"])
					require.JSONEq(t, `{"1":1,"2":1,"3":1}`, rows[0]["by_depth_counts"])
					require.Equal(t, "true", rows[0]["complete"])
					require.Equal(t, "false", rows[0]["truncated"])
					if !page.summaryOnly {
						require.Equal(t, strconv.FormatBool(page.more), header.Meta["by_depth_truncated"])
						require.Equal(t, strconv.Itoa(page.offset), header.Meta["by_depth_offset"])
					}
					_, err = dec.NextSection()
					require.NoError(t, err)
					entries, err := dec.All()
					require.NoError(t, err)
					require.Len(t, entries, page.returned)
					if page.returned == 1 {
						require.Equal(t, "middle", entries[0]["id"])
					}
				}
			}
		})
	}
}
