package daemon

import (
	"context"
	"encoding/json"
	"fmt"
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
			if got := m["suppression_caveat"]; got != `1 weaker match left out; min_tier:"text_matched" shows it` {
				t.Errorf("the answer must say how to get the hidden row, got %v", got)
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
	if got := m["suppression_caveat"]; got != `3 weaker matches left out; min_tier:"text_matched" shows them` {
		t.Errorf("the answer must say how to get the hidden rows, got %v", got)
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

func TestFederator_CallerSeedIdentityAcrossRequestForms(t *testing.T) {
	const canonical = "repo/pkg/target.go::Target"
	localPayload := `{
		"seed_id":"` + canonical + `",
		"nodes":[{"id":"` + canonical + `"},{"id":"repo/local.go::Local"}],
		"edges":[{"from":"repo/local.go::Local","to":"` + canonical + `","kind":"calls","file_path":"repo/local.go","line":3,"origin":"lsp_resolved"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	remotePayload := `{
		"seed_id":"` + canonical + `",
		"nodes":[{"id":"` + canonical + `"},{"id":"repo/remote.go::Remote"}],
		"edges":[{"from":"repo/remote.go::Remote","to":"` + canonical + `","kind":"calls","file_path":"repo/remote.go","line":5,"origin":"ast_inferred"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	for _, requestID := range []string{
		canonical,
		"Target",
		"pkg/target.go::Target",
		"/abs/checkout/repo/pkg/target.go::Target",
	} {
		t.Run(requestID, func(t *testing.T) {
			remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remotePayload})
			body := productionToolBody("get_callers", fmt.Sprintf(`{"id":%q,"limit":50}`, requestID))
			out := testFederator().Augment(context.Background(), "get_callers", body, envelope(localPayload),
				[]ServerEntry{{Slug: "r2", URL: remote.URL}})
			m := decodeFederated(t, out)
			if m["seed_id"] != canonical {
				t.Fatalf("seed_id = %v, want %q", m["seed_id"], canonical)
			}
			edges, _ := m["edges"].([]any)
			if len(edges) != 2 {
				t.Fatalf("both callers must merge under the resolved seed, got %v", edges)
			}
			origins, _ := m["origins"].(map[string]any)
			if origins["repo/local.go::Local"] != "local" || origins["repo/remote.go::Remote"] != "remote:r2" {
				t.Fatalf("origins lost: %v", origins)
			}
		})
	}
}

func TestFederator_CallerEmptyLocalWithRemoteEvidence(t *testing.T) {
	const canonical = "repo/pkg/target.go::Target"
	remotePayload := `{
		"seed_id":"` + canonical + `",
		"nodes":[{"id":"` + canonical + `"},{"id":"repo/remote.go::Remote"}],
		"edges":[{"from":"repo/remote.go::Remote","to":"` + canonical + `","kind":"calls","file_path":"repo/remote.go","line":5,"origin":"lsp_resolved"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	for _, tc := range []struct {
		name  string
		local string
	}{
		{name: "explicit empty seed", local: `{"seed_id":"` + canonical + `","nodes":[],"edges":[],"total_nodes":0,"total_edges":0,"truncated":false}`},
		{name: "legacy empty payload", local: `{"nodes":[],"edges":[],"total_nodes":0,"total_edges":0,"truncated":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remotePayload})
			out := testFederator().Augment(context.Background(), "get_callers",
				productionToolBody("get_callers", `{"id":"Target","limit":50}`), envelope(tc.local),
				[]ServerEntry{{Slug: "r2", URL: remote.URL}})
			m := decodeFederated(t, out)
			if m["seed_id"] != canonical {
				t.Fatalf("seed_id = %v, want %q", m["seed_id"], canonical)
			}
			edges, _ := m["edges"].([]any)
			if len(edges) != 1 || edges[0].(map[string]any)["from"] != "repo/remote.go::Remote" {
				t.Fatalf("remote evidence must survive an empty local result, got %v", edges)
			}
			nodes, _ := m["nodes"].([]any)
			if len(nodes) != 2 {
				t.Fatalf("merged nodes = %v, want seed + remote caller", nodes)
			}
		})
	}
}

func TestFederator_CallerLegacyCyclesInferRootWithoutSeedID(t *testing.T) {
	// No seed_id in either payload: A<->B is a caller cycle, B->Target and
	// C->Target point at the unique sink. Choosing the first edge's To would
	// pick B and prune the real rows.
	localPayload := `{
		"nodes":[{"id":"repo/a.go::A"},{"id":"repo/b.go::B"},{"id":"repo/target.go::Target"}],
		"edges":[
			{"from":"repo/a.go::A","to":"repo/b.go::B","kind":"calls","file_path":"repo/a.go","line":3,"origin":"lsp_resolved"},
			{"from":"repo/b.go::B","to":"repo/a.go::A","kind":"calls","file_path":"repo/b.go","line":3,"origin":"lsp_resolved"},
			{"from":"repo/b.go::B","to":"repo/target.go::Target","kind":"calls","file_path":"repo/b.go","line":7,"origin":"lsp_resolved"}
		],
		"total_nodes":3,"total_edges":3,"truncated":false}`
	remotePayload := `{
		"nodes":[{"id":"repo/target.go::Target"},{"id":"repo/c.go::C"}],
		"edges":[{"from":"repo/c.go::C","to":"repo/target.go::Target","kind":"calls","file_path":"repo/c.go","line":4,"origin":"lsp_resolved"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remotePayload})
	out := testFederator().Augment(context.Background(), "get_callers",
		productionToolBody("get_callers", `{"id":"Target","limit":50}`), envelope(localPayload),
		[]ServerEntry{{Slug: "r2", URL: remote.URL}})
	m := decodeFederated(t, out)
	if m["seed_id"] != "repo/target.go::Target" {
		t.Fatalf("inferred seed_id = %v", m["seed_id"])
	}
	edges, _ := m["edges"].([]any)
	if len(edges) != 4 {
		t.Fatalf("cycle + remote callers must survive, got %v", edges)
	}
}

func TestFederator_AmbiguousLocalResponsePreserved(t *testing.T) {
	localJSON := `{"ambiguous":true,"tool":"get_callers","name":"Target","candidates":[{"id":"a.go::Target"},{"id":"b.go::Target"}],"hint":"re-call"}`
	remotePayload := `{
		"seed_id":"a.go::Target",
		"nodes":[{"id":"a.go::Target"},{"id":"r.go::Remote"}],
		"edges":[{"from":"r.go::Remote","to":"a.go::Target","kind":"calls","file_path":"r.go","line":5,"origin":"lsp_resolved"}],
		"total_nodes":2,"total_edges":1,"truncated":false}`
	remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remotePayload})
	out := testFederator().Augment(context.Background(), "get_callers",
		productionToolBody("get_callers", `{"id":"Target"}`), envelope(localJSON),
		[]ServerEntry{{Slug: "r2", URL: remote.URL}})
	var m map[string]any
	if err := json.Unmarshal([]byte(mustToolJSON(t, out)), &m); err != nil {
		t.Fatalf("ambiguous payload did not round-trip: %v", err)
	}
	if m["ambiguous"] != true {
		t.Fatalf("ambiguous local response was not preserved: %v", m)
	}
	candidates, _ := m["candidates"].([]any)
	if len(candidates) != 2 {
		t.Fatalf("candidates lost: %v", m)
	}
	if _, mixed := m["edges"]; mixed {
		t.Fatalf("remote rows must not be merged into an ambiguous response: %v", m)
	}
}

func TestFederator_IncompatibleCallerSeedsNotMerged(t *testing.T) {
	t.Run("local and remote resolve different canonical symbols", func(t *testing.T) {
		localPayload := `{
			"seed_id":"repoA/target.go::Validate",
			"nodes":[{"id":"repoA/target.go::Validate"},{"id":"repoA/use.go::Local"}],
			"edges":[{"from":"repoA/use.go::Local","to":"repoA/target.go::Validate","kind":"calls","file_path":"repoA/use.go","line":3,"origin":"lsp_resolved"}],
			"total_nodes":2,"total_edges":1,"truncated":false}`
		remotePayload := `{
			"seed_id":"repoB/target.go::Validate",
			"nodes":[{"id":"repoB/target.go::Validate"},{"id":"repoB/use.go::Remote"}],
			"edges":[{"from":"repoB/use.go::Remote","to":"repoB/target.go::Validate","kind":"calls","file_path":"repoB/use.go","line":5,"origin":"lsp_resolved"}],
			"total_nodes":2,"total_edges":1,"truncated":false}`
		remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remotePayload})
		out := testFederator().Augment(context.Background(), "get_callers",
			productionToolBody("get_callers", `{"id":"Validate","limit":50}`), envelope(localPayload),
			[]ServerEntry{{Slug: "r2", URL: remote.URL}})
		m := decodeFederated(t, out)
		if m["seed_id"] != "repoA/target.go::Validate" {
			t.Fatalf("seed_id = %v", m["seed_id"])
		}
		edges, _ := m["edges"].([]any)
		if len(edges) != 1 || edges[0].(map[string]any)["from"] != "repoA/use.go::Local" {
			t.Fatalf("incompatible peer rows were merged: %v", edges)
		}
		if _, leaked := m["origins"].(map[string]any)["repoB/use.go::Remote"]; leaked {
			t.Fatalf("incompatible peer node leaked into origins: %v", m["origins"])
		}
	})

	t.Run("empty local and conflicting remotes", func(t *testing.T) {
		r1 := `{"seed_id":"repoA/target.go::Validate","nodes":[{"id":"repoA/target.go::Validate"},{"id":"repoA/use.go::A"}],"edges":[{"from":"repoA/use.go::A","to":"repoA/target.go::Validate","kind":"calls","file_path":"repoA/use.go","line":3,"origin":"lsp_resolved"}],"total_nodes":2,"total_edges":1,"truncated":false}`
		r2 := `{"seed_id":"repoB/target.go::Validate","nodes":[{"id":"repoB/target.go::Validate"},{"id":"repoB/use.go::B"}],"edges":[{"from":"repoB/use.go::B","to":"repoB/target.go::Validate","kind":"calls","file_path":"repoB/use.go","line":5,"origin":"lsp_resolved"}],"total_nodes":2,"total_edges":1,"truncated":false}`
		remote1 := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: r1})
		remote2 := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: r2})
		local := envelope(`{"nodes":[],"edges":[],"total_nodes":0,"total_edges":0,"truncated":false}`)
		out := testFederator().Augment(context.Background(), "get_callers",
			productionToolBody("get_callers", `{"id":"Validate","limit":50}`), local,
			[]ServerEntry{{Slug: "r1", URL: remote1.URL}, {Slug: "r2", URL: remote2.URL}})
		m := decodeFederated(t, out)
		if edges, _ := m["edges"].([]any); len(edges) != 0 {
			t.Fatalf("conflicting remote symbols must not be combined, got %v", edges)
		}
	})
}

func TestFederator_GroupedMixedVersionUnknownRows(t *testing.T) {
	oldLocal := `{
		"grouped_by":"file","file_count":1,"total_uses":3,"truncated":false,
		"groups":[{"file":"old/u.go","count":3,"uses":[
			{"line":3,"edge_kind":"calls","symbol_id":"old/u.go::U1","symbol_name":"U1"},
			{"line":4,"edge_kind":"calls","symbol_id":"old/u.go::U2","symbol_name":"U2"},
			{"line":5,"edge_kind":"calls","symbol_id":"shared/d.go::Dup","symbol_name":"Dup"}]}]}`
	newRemote := `{
		"grouped_by":"file","file_count":1,"total_uses":3,"truncated":false,
		"groups":[{"file":"new/n.go","count":3,"uses":[
			{"line":7,"edge_kind":"calls","symbol_id":"new/n.go::Strong","symbol_name":"Strong","origin":"lsp_resolved","confidence_label":"EXTRACTED"},
			{"line":8,"edge_kind":"calls","symbol_id":"new/n.go::Text","symbol_name":"Text","origin":"text_matched"},
			{"line":9,"edge_kind":"calls","symbol_id":"shared/d.go::Dup","symbol_name":"Dup","origin":"lsp_resolved","confidence_label":"EXTRACTED"}]}]}`

	for _, order := range []string{"old_local_new_remote", "new_local_old_remote"} {
		t.Run(order, func(t *testing.T) {
			localJSON, remoteJSON := oldLocal, newRemote
			if order == "new_local_old_remote" {
				localJSON, remoteJSON = newRemote, oldLocal
			}
			remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
			out := testFederator().Augment(context.Background(), "find_usages",
				groupedProductionBody(`,"limit":50`), envelope(localJSON),
				[]ServerEntry{{Slug: "r2", URL: remote.URL}})
			var wire groupedUsagesWire
			if err := json.Unmarshal([]byte(mustToolJSON(t, out)), &wire); err != nil {
				t.Fatalf("grouped wire did not decode: %v", err)
			}
			ids := map[string]string{}
			for _, g := range wire.Groups {
				for _, u := range g.Uses {
					ids[u.SymbolID] = u.Origin
				}
			}
			if ids["old/u.go::U1"] != "" || ids["old/u.go::U2"] != "" {
				t.Fatalf("old unknown rows must survive without invented provenance: %v", ids)
			}
			if ids["new/n.go::Strong"] != "lsp_resolved" {
				t.Fatalf("known row lost: %v", ids)
			}
			if ids["shared/d.go::Dup"] != "lsp_resolved" {
				t.Fatalf("known evidence must win duplicate-site dedupe: %v", ids)
			}
			if _, hidden := ids["new/n.go::Text"]; hidden {
				t.Fatalf("known text match should be suppressed beside lsp evidence: %v", ids)
			}
			if wire.HeuristicSuppressed != 1 || wire.TextMatchedSuppressed != 1 {
				t.Fatalf("suppression counts = (%d,%d), want (1,1)", wire.HeuristicSuppressed, wire.TextMatchedSuppressed)
			}
		})
	}

	t.Run("old unknown-only rows do not trigger weak warning or suppression", func(t *testing.T) {
		old := `{"grouped_by":"file","file_count":1,"total_uses":1,"truncated":false,
			"groups":[{"file":"old/u.go","count":1,"uses":[{"line":3,"edge_kind":"calls","symbol_id":"old/u.go::U","symbol_name":"U"}]}]}`
		remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: old})
		out := testFederator().Augment(context.Background(), "find_usages",
			groupedProductionBody(`,"limit":50`), envelope(old),
			[]ServerEntry{{Slug: "r2", URL: remote.URL}})
		var wire groupedUsagesWire
		if err := json.Unmarshal([]byte(mustToolJSON(t, out)), &wire); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if wire.Caveat != nil {
			t.Fatalf("unknown rows must not establish an all-name-match warning: %+v", wire.Caveat)
		}
		if wire.HeuristicSuppressed != 0 || wire.TextMatchedSuppressed != 0 {
			t.Fatalf("unknown rows must not be suppressed: %+v", wire)
		}
		if len(wire.Groups) != 1 || len(wire.Groups[0].Uses) != 1 {
			t.Fatalf("unknown row lost: %+v", wire.Groups)
		}
	})

	t.Run("explicit ast_resolved respects old peer filtering", func(t *testing.T) {
		old := `{"grouped_by":"file","file_count":1,"total_uses":1,"truncated":false,
			"groups":[{"file":"old/u.go","count":1,"uses":[{"line":3,"edge_kind":"calls","symbol_id":"old/u.go::U","symbol_name":"U"}]}]}`
		newPayload := `{"grouped_by":"file","file_count":1,"total_uses":1,"truncated":false,
			"groups":[{"file":"new/n.go","count":1,"uses":[{"line":7,"edge_kind":"calls","symbol_id":"new/n.go::Strong","symbol_name":"Strong","origin":"lsp_resolved"}]}]}`
		remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: newPayload})
		out := testFederator().Augment(context.Background(), "find_usages",
			groupedProductionBody(`,"min_tier":"ast_resolved","limit":50`), envelope(old),
			[]ServerEntry{{Slug: "r2", URL: remote.URL}})
		var wire groupedUsagesWire
		if err := json.Unmarshal([]byte(mustToolJSON(t, out)), &wire); err != nil {
			t.Fatalf("decode: %v", err)
		}
		seen := map[string]bool{}
		for _, g := range wire.Groups {
			for _, u := range g.Uses {
				seen[u.SymbolID] = true
			}
		}
		if !seen["old/u.go::U"] || !seen["new/n.go::Strong"] {
			t.Fatalf("explicit merge must keep old filtered rows and known strong rows: %v", seen)
		}
	})
}

func TestFederator_CountsLowerBoundFlag(t *testing.T) {
	body := productionBody(`{"id":"pkg/hot.go::Hot","limit":50}`)
	cases := []struct {
		name       string
		local      string
		remote     string
		wantBound  bool
		wantHeur   int
		wantText   int
		wantNameOn int
	}{
		{
			name:       "single peer counts exact",
			local:      `{"nodes":[],"edges":[],"text_matched_suppressed":2,"name_only_candidates":4}`,
			remote:     `{"nodes":[],"edges":[]}`,
			wantBound:  false,
			wantHeur:   2,
			wantText:   2,
			wantNameOn: 4,
		},
		{
			name:       "overlapping peer counts",
			local:      `{"nodes":[],"edges":[],"text_matched_suppressed":2,"name_only_candidates":4}`,
			remote:     `{"nodes":[],"edges":[],"text_matched_suppressed":2,"name_only_candidates":4}`,
			wantBound:  true,
			wantHeur:   2,
			wantText:   2,
			wantNameOn: 4,
		},
		{
			name:       "disjoint peer counts",
			local:      `{"nodes":[],"edges":[],"heuristic_suppressed":3,"text_matched_suppressed":1,"name_only_candidates":4}`,
			remote:     `{"nodes":[],"edges":[],"heuristic_suppressed":5,"text_matched_suppressed":4,"name_only_candidates":7}`,
			wantBound:  true,
			wantHeur:   5,
			wantText:   4,
			wantNameOn: 7,
		},
		{
			name: "identical peer responses without source truncation",
			local: `{"nodes":[{"id":"pkg/hot.go::Hot"}],"edges":[],"truncated":false,
				"heuristic_suppressed":2,"text_matched_suppressed":2,"name_only_candidates":3}`,
			remote: `{"nodes":[{"id":"pkg/hot.go::Hot"}],"edges":[],"truncated":false,
				"heuristic_suppressed":2,"text_matched_suppressed":2,"name_only_candidates":3}`,
			wantBound:  true,
			wantHeur:   2,
			wantText:   2,
			wantNameOn: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: tc.remote})
			out := testFederator().Augment(context.Background(), "find_usages", body, envelope(tc.local),
				[]ServerEntry{{Slug: "r2", URL: remote.URL}})
			m := decodeFederated(t, out)
			gotBound, _ := m["counts_lower_bound"].(bool)
			if gotBound != tc.wantBound {
				t.Fatalf("counts_lower_bound = %v, want %v (payload=%v)", gotBound, tc.wantBound, m)
			}
			if int(m["heuristic_suppressed"].(float64)) != tc.wantHeur {
				t.Fatalf("heuristic_suppressed = %v, want %d", m["heuristic_suppressed"], tc.wantHeur)
			}
			if int(m["text_matched_suppressed"].(float64)) != tc.wantText {
				t.Fatalf("text_matched_suppressed = %v, want %d", m["text_matched_suppressed"], tc.wantText)
			}
			if int(m["name_only_candidates"].(float64)) != tc.wantNameOn {
				t.Fatalf("name_only_candidates = %v, want %d", m["name_only_candidates"], tc.wantNameOn)
			}
			if _, lower := m["lower_bound"]; lower {
				t.Fatalf("count uncertainty must be separate from traversal lower_bound: %v", m)
			}
		})
	}

	t.Run("grouped counts carry the same flag", func(t *testing.T) {
		localJSON := `{"grouped_by":"file","file_count":1,"total_uses":1,"truncated":false,"heuristic_suppressed":2,"text_matched_suppressed":2,"name_only_candidates":4,
			"groups":[{"file":"a/a.go","count":1,"uses":[{"line":1,"edge_kind":"calls","symbol_id":"a/a.go::F","symbol_name":"F","origin":"lsp_resolved"}]}]}`
		remoteJSON := `{"grouped_by":"file","file_count":1,"total_uses":1,"truncated":false,"heuristic_suppressed":3,"text_matched_suppressed":3,"name_only_candidates":5,
			"groups":[{"file":"b/b.go","count":1,"uses":[{"line":2,"edge_kind":"calls","symbol_id":"b/b.go::G","symbol_name":"G","origin":"lsp_resolved"}]}]}`
		remote := fakeRemote(t, fakeRemoteOpts{indexed: true, toolJSON: remoteJSON})
		out := testFederator().Augment(context.Background(), "find_usages",
			groupedProductionBody(`,"limit":50`), envelope(localJSON),
			[]ServerEntry{{Slug: "r2", URL: remote.URL}})
		var wire groupedUsagesWire
		if err := json.Unmarshal([]byte(mustToolJSON(t, out)), &wire); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !wire.CountsLowerBound {
			t.Fatalf("grouped counts_lower_bound missing: %+v", wire)
		}
		if wire.HeuristicSuppressed != 3 || wire.NameOnlyCandidates != 5 {
			t.Fatalf("grouped max counts wrong: %+v", wire)
		}
	})
}
