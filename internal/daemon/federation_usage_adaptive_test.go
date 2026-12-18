package daemon

import (
	"context"
	"encoding/json"
	"testing"
)

func productionToolBody(tool, args string) []byte {
	return []byte(`{"name":"` + tool + `","arguments":` + args + `}`)
}

func TestFederator_UsageWeakPeerWithConfirmedPeerBothOrders(t *testing.T) {
	weak := `{
		"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"l/weak.go::Weak"}],
		"edges":[{"from":"l/weak.go::Weak","to":"pkg/hot.go::Hot","kind":"calls","file_path":"l/weak.go","line":5,"origin":"text_matched"}],
		"total_nodes":2,"total_edges":7,"truncated":true,
		"usage_summary":{"n_refs":7,"n_files":7,"n_test_refs":0}}`
	confirmed := `{
		"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"r/confirmed.go::Confirmed"}],
		"edges":[{"from":"r/confirmed.go::Confirmed","to":"pkg/hot.go::Hot","kind":"calls","file_path":"r/confirmed.go","line":9,"origin":"lsp_resolved","confidence_label":"EXTRACTED"}],
		"total_nodes":2,"total_edges":1,"truncated":false,
		"usage_summary":{"n_refs":1,"n_files":1,"n_test_refs":0}}`

	for _, order := range []string{"weak_local", "weak_remote"} {
		t.Run(order, func(t *testing.T) {
			localJSON, remoteJSON := weak, confirmed
			if order == "weak_remote" {
				localJSON, remoteJSON = confirmed, weak
			}
			remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
			out := testFederator().Augment(context.Background(), "find_usages",
				productionBody(`{"id":"pkg/hot.go::Hot","limit":50}`), envelope(localJSON),
				[]ServerEntry{{Slug: "r2", URL: remote.URL}})
			m := decodeFederated(t, out)
			edges, _ := m["edges"].([]any)
			if len(edges) != 1 {
				t.Fatalf("weak peer rows must not mix with confirmed rows, got edges=%v", edges)
			}
			row := edges[0].(map[string]any)
			if row["origin"] != "lsp_resolved" || row["from"] != "r/confirmed.go::Confirmed" {
				t.Fatalf("confirmed row must survive: %v", row)
			}
			if got, _ := m["heuristic_suppressed"].(float64); int(got) != 1 {
				t.Errorf("merge must observe the hidden weak row, got %v", m["heuristic_suppressed"])
			}
			if got, _ := m["text_matched_suppressed"].(float64); int(got) != 1 {
				t.Errorf("text subset must match the hidden weak row, got %v", m["text_matched_suppressed"])
			}
			if got, _ := m["total_edges"].(float64); int(got) != 1 {
				t.Errorf("weak-only peer's pre-selection total must not floor confirmed rows, got %v", m["total_edges"])
			}
			nodes, _ := m["nodes"].([]any)
			if len(nodes) != 2 {
				t.Fatalf("hidden weak caller node must be pruned, got nodes=%v", nodes)
			}
			summary, _ := m["usage_summary"].(map[string]any)
			if got, _ := summary["n_refs"].(float64); int(got) != 1 {
				t.Errorf("weak-only peer's n_refs must not floor the confirmed summary, got %v", summary)
			}
			origins, _ := m["origins"].(map[string]any)
			if _, stale := origins["l/weak.go::Weak"]; stale {
				t.Errorf("pruned weak node leaked into origins: %v", origins)
			}
			wantOrigin := "remote:r2"
			if order == "weak_remote" {
				wantOrigin = "local"
			}
			if origins["r/confirmed.go::Confirmed"] != wantOrigin {
				t.Errorf("confirmed caller origin = %v, want %q", origins["r/confirmed.go::Confirmed"], wantOrigin)
			}
		})
	}
}

func TestFederator_UsageDuplicatePrefersStrongestAndBound(t *testing.T) {
	t.Run("stronger remote replaces local weak duplicate", func(t *testing.T) {
		local := envelope(`{
			"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"shared/c.go::Caller"}],
			"edges":[{"from":"shared/c.go::Caller","to":"pkg/hot.go::Hot","kind":"calls","file_path":"shared/c.go","line":5,"origin":"text_matched"}],
			"total_nodes":2,"total_edges":1,"truncated":false}`)
		remoteJSON := `{
			"nodes":[{"id":"shared/c.go::Caller"}],
			"edges":[{"from":"shared/c.go::Caller","to":"pkg/hot.go::Hot","kind":"calls","file_path":"shared/c.go","line":5,"origin":"lsp_resolved","confidence_label":"EXTRACTED"}],
			"total_nodes":1,"total_edges":1,"truncated":false}`
		remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
		out := testFederator().Augment(context.Background(), "find_usages",
			productionBody(`{"id":"pkg/hot.go::Hot","limit":50}`), local,
			[]ServerEntry{{Slug: "r2", URL: remote.URL}})
		m := decodeFederated(t, out)
		edges, _ := m["edges"].([]any)
		if len(edges) != 1 {
			t.Fatalf("duplicate site must merge to one row, got %v", edges)
		}
		row := edges[0].(map[string]any)
		if row["origin"] != "lsp_resolved" {
			t.Fatalf("stronger remote evidence must replace local weak row, got %v", row)
		}
		if _, hidden := m["heuristic_suppressed"]; hidden {
			t.Fatalf("duplicate replacement is not adaptive suppression, got %v", m["heuristic_suppressed"])
		}
	})

	t.Run("bound beats projected on tie", func(t *testing.T) {
		local := envelope(`{
			"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"shared/c.go::Caller"}],
			"edges":[{"from":"shared/c.go::Caller","to":"pkg/hot.go::Hot","kind":"calls","file_path":"shared/c.go","line":5,"origin":"text_matched","name_only":true}],
			"total_nodes":2,"total_edges":1,"truncated":false,"name_only_candidates":1}`)
		remoteJSON := `{
			"nodes":[{"id":"shared/c.go::Caller"}],
			"edges":[{"from":"shared/c.go::Caller","to":"pkg/hot.go::Hot","kind":"calls","file_path":"shared/c.go","line":5,"origin":"text_matched"}],
			"total_nodes":1,"total_edges":1,"truncated":false,"name_only_candidates":1}`
		remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
		out := testFederator().Augment(context.Background(), "find_usages",
			productionBody(`{"id":"pkg/hot.go::Hot","limit":50}`), local,
			[]ServerEntry{{Slug: "r2", URL: remote.URL}})
		m := decodeFederated(t, out)
		edges, _ := m["edges"].([]any)
		if len(edges) != 1 {
			t.Fatalf("duplicate site must merge to one row, got %v", edges)
		}
		row := edges[0].(map[string]any)
		if _, projected := row["name_only"]; projected {
			t.Fatalf("a real bound row must beat a projected candidate on tie, got %v", row)
		}
		if got, _ := m["name_only_candidates"].(float64); int(got) != 1 {
			t.Errorf("candidate count floor must survive, got %v", m["name_only_candidates"])
		}
	})
}

func TestFederator_UsageExplicitExpansionAndOlderSuppressionFloor(t *testing.T) {
	local := envelope(`{
		"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"l/weak.go::Weak"}],
		"edges":[{"from":"l/weak.go::Weak","to":"pkg/hot.go::Hot","kind":"calls","file_path":"l/weak.go","line":5,"origin":"text_matched"}],
		"total_nodes":2,"total_edges":1,"truncated":false,"text_matched_suppressed":4}`)
	remoteJSON := `{
		"nodes":[{"id":"r/confirmed.go::Confirmed"}],
		"edges":[{"from":"r/confirmed.go::Confirmed","to":"pkg/hot.go::Hot","kind":"calls","file_path":"r/confirmed.go","line":9,"origin":"lsp_resolved","confidence_label":"EXTRACTED"}],
		"total_nodes":1,"total_edges":1,"truncated":false}`
	remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
	out := testFederator().Augment(context.Background(), "find_usages",
		productionBody(`{"id":"pkg/hot.go::Hot","limit":50,"min_tier":"text_matched"}`), local,
		[]ServerEntry{{Slug: "r2", URL: remote.URL}})
	m := decodeFederated(t, out)
	edges, _ := m["edges"].([]any)
	if len(edges) != 2 {
		t.Fatalf("explicit text expansion bypasses adaptive selection, got %v", edges)
	}
	if got, _ := m["text_matched_suppressed"].(float64); int(got) != 4 {
		t.Errorf("older peer's text_matched_suppressed floor must survive, got %v", m["text_matched_suppressed"])
	}
	if got, _ := m["heuristic_suppressed"].(float64); int(got) < 4 {
		t.Errorf("older peer's text-only suppression count must floor total hidden evidence, got %v", m["heuristic_suppressed"])
	}
}

func TestFederator_CallersWeakPeerWithConfirmedPeer(t *testing.T) {
	weak := `{
		"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"l/weak.go::Weak"}],
		"edges":[{"from":"l/weak.go::Weak","to":"pkg/hot.go::Hot","kind":"calls","file_path":"l/weak.go","line":5,"origin":"text_matched"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	confirmed := `{
		"nodes":[{"id":"pkg/hot.go::Hot"},{"id":"r/confirmed.go::Confirmed"}],
		"edges":[{"from":"r/confirmed.go::Confirmed","to":"pkg/hot.go::Hot","kind":"calls","file_path":"r/confirmed.go","line":9,"origin":"lsp_resolved","confidence_label":"EXTRACTED"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	for _, order := range []string{"weak_local", "weak_remote"} {
		t.Run(order, func(t *testing.T) {
			localJSON, remoteJSON := weak, confirmed
			if order == "weak_remote" {
				localJSON, remoteJSON = confirmed, weak
			}
			remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
			out := testFederator().Augment(context.Background(), "get_callers",
				productionToolBody("get_callers", `{"id":"pkg/hot.go::Hot","limit":50}`), envelope(localJSON),
				[]ServerEntry{{Slug: "r2", URL: remote.URL}})
			m := decodeFederated(t, out)
			edges, _ := m["edges"].([]any)
			if len(edges) != 1 || edges[0].(map[string]any)["from"] != "r/confirmed.go::Confirmed" {
				t.Fatalf("get_callers merge must reapply direct-seed adaptive selection, got %v", edges)
			}
			if got, _ := m["heuristic_suppressed"].(float64); int(got) != 1 {
				t.Errorf("weak direct caller must be counted as hidden, got %v", m["heuristic_suppressed"])
			}
			nodes, _ := m["nodes"].([]any)
			if len(nodes) != 2 {
				t.Fatalf("weak caller node must be pruned from callers merge, got %v", nodes)
			}
		})
	}
}

func TestFederator_GroupedGlobalRankingBeforeLimit(t *testing.T) {
	local := envelope(`{
		"grouped_by":"file","file_count":1,"total_uses":3,"truncated":false,
		"groups":[{"file":"a/a.go","count":3,"uses":[
			{"line":5,"edge_kind":"calls","symbol_id":"a/a.go::W1","symbol_name":"W1","origin":"text_matched"},
			{"line":6,"edge_kind":"calls","symbol_id":"a/a.go::W2","symbol_name":"W2","origin":"text_matched"},
			{"line":7,"edge_kind":"calls","symbol_id":"a/a.go::W3","symbol_name":"W3","origin":"text_matched"}]}]}`)
	remoteJSON := `{
		"grouped_by":"file","file_count":1,"total_uses":1,"truncated":false,
		"groups":[{"file":"z/z.go","count":1,"uses":[
			{"line":9,"edge_kind":"calls","symbol_id":"z/z.go::Strong","symbol_name":"Strong","origin":"lsp_resolved","confidence_label":"EXTRACTED"}]}]}`
	remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
	out := testFederator().Augment(context.Background(), "find_usages",
		groupedProductionBody(`,"limit":1`), local,
		[]ServerEntry{{Slug: "r2", URL: remote.URL}})
	m := decodeFederated(t, out)
	groups, _ := m["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("limit:1 must keep one file group, got %v", groups)
	}
	group := groups[0].(map[string]any)
	if group["file"] != "z/z.go" {
		t.Fatalf("global policy/rank must keep the confirmed small file over weak larger files, got %v", groups)
	}
	if got, _ := m["heuristic_suppressed"].(float64); int(got) < 3 {
		t.Errorf("hidden weak grouped rows must be counted, got %v", m["heuristic_suppressed"])
	}
	if got, _ := m["text_matched_suppressed"].(float64); int(got) < 3 {
		t.Errorf("text subset must be reported, got %v", m["text_matched_suppressed"])
	}
	origins, _ := m["origins"].(map[string]any)
	if origins["z/z.go::Strong"] != "remote:r2" {
		t.Errorf("surviving grouped row origin lost: %v", origins)
	}
	if _, stale := origins["a/a.go::W1"]; stale {
		t.Errorf("hidden grouped row leaked into origins: %v", origins)
	}
	// Grouped warnings/carries JSON encoding also decodes through the wire type.
	var wire groupedUsagesWire
	if err := json.Unmarshal([]byte(mustToolJSON(t, out)), &wire); err != nil {
		t.Fatalf("grouped wire did not round-trip: %v", err)
	}
	if wire.HeuristicSuppressed < 3 || wire.FileCount != 1 {
		t.Errorf("grouped wire fields lost: %+v", wire)
	}
}

func mustToolJSON(t *testing.T, out []byte) string {
	t.Helper()
	tool, ok := unwrapToolJSON(out)
	if !ok {
		t.Fatalf("missing tool JSON in %s", out)
	}
	return string(tool)
}
