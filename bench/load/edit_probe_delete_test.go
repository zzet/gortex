package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestEditProbeDeleteUsesRealEmptySpliceAndSeparateAbsence(t *testing.T) {
	for _, language := range []string{"go", "typescript", "python"} {
		t.Run(language, func(t *testing.T) {
			c := editProbeRenameCorpus(t, language, 100)
			c.EditKind = "delete"
			plan, err := makeEditProbePlan(c, 42, 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range plan.Steps {
				if !step.Deleted || step.Request.Arguments["replacement"] != "" || strings.Count(c.EditInitialContent, step.Request.Arguments["match"].(string)) != 1 {
					t.Fatal("delete did not use actual exact empty symbol splice")
				}
				oracles := editProbeOracles(c, step)
				if len(oracles) != 7 || oracles[0].call.ExpectedAbsentSymbol != step.BeforeSymbol {
					t.Fatal("delete source absence not explicit")
				}
				if oracles[6].call.Arguments["target"].(map[string]any)["symbol"] != step.BeforeSymbol {
					t.Fatal("deleted call-chain target changed")
				}
			}
		})
	}
}

func TestEditProbeDeleteRequiresCompleteSurvivorAndRelationEvidence(t *testing.T) {
	for _, language := range []string{"go", "typescript", "python"} {
		t.Run(language, func(t *testing.T) {
			c := editProbeRenameCorpus(t, language, 1)
			c.EditKind = "delete"
			plan, err := makeEditProbePlan(c, 42, 1)
			if err != nil {
				t.Fatal(err)
			}
			step := plan.Steps[0]
			old := step.Marker + "Before"
			after := strings.Replace(c.EditInitialContent, step.Request.Arguments["match"].(string), "", 1)
			nodes := []any{map[string]any{"id": "owned/" + c.Symbol}}
			for _, oracle := range []string{"file", "summary", "editing_context", "search_visible", "text", "callers", "call_chain"} {
				t.Run(oracle, func(t *testing.T) {
					body := map[string]any{"content": after, "path": "owned/" + c.File, "nodes": nodes, "edges": []any{}, "total_nodes": json.Number("1"), "total_edges": json.Number("0"), "truncated": false, "defines": nodes, "file": map[string]any{"id": "owned/" + c.File}, "results": []any{}, "total": json.Number("0"), "query_class": "symbol", "matches": []any{}, "count": json.Number("0"), "query": old}
					if oracle == "call_chain" {
						body["nodes"] = []any{}
						body["total_nodes"] = json.Number("0")
					}
					if !editProbeCorrect(oracle, body, c, step, plan.Callee) {
						t.Fatalf("complete deletion proof refused: %v", body)
					}
					for _, bad := range []string{"empty", "truncated", "stale_old", "missing_collection"} {
						t.Run(bad, func(t *testing.T) {
							raw, _ := json.Marshal(body)
							var invalid map[string]any
							decoder := json.NewDecoder(strings.NewReader(string(raw)))
							decoder.UseNumber()
							_ = decoder.Decode(&invalid)
							switch bad {
							case "empty":
								invalid = map[string]any{}
							case "truncated":
								invalid["truncated"] = true
								invalid["_truncated_by_limit"] = true
								if oracle == "file" {
									invalid["content"] = ""
								}
							case "stale_old":
								invalid["content"] = c.EditInitialContent
								invalid["nodes"] = append([]any{map[string]any{"id": "owned/" + step.BeforeSymbol}}, nodes...)
								invalid["total_nodes"] = json.Number("2")
								invalid["defines"] = invalid["nodes"]
								invalid["results"] = []any{map[string]any{"id": "owned/" + step.BeforeSymbol}}
								invalid["total"] = json.Number("1")
								invalid["matches"] = []any{map[string]any{"text": old}}
								invalid["count"] = json.Number("1")
							case "missing_collection":
								for _, key := range []string{"nodes", "defines", "results", "matches", "content"} {
									delete(invalid, key)
								}
							}
							if editProbeCorrect(oracle, invalid, c, step, plan.Callee) {
								t.Fatalf("%s falsely established deletion", bad)
							}
						})
					}
				})
			}
		})
	}
}

func TestEditProbeCompleteCountAllowsOnlyExplicitProducerNullWithExactZero(t *testing.T) {
	for _, test := range []struct {
		name string
		body map[string]any
		want bool
	}{
		{"explicit_null", map[string]any{"nodes": nil, "total_nodes": json.Number("0")}, true},
		{"empty_array", map[string]any{"nodes": []any{}, "total_nodes": json.Number("0")}, true},
		{"missing_collection", map[string]any{"total_nodes": json.Number("0")}, false},
		{"missing_total", map[string]any{"nodes": nil}, false},
		{"null_nonzero", map[string]any{"nodes": nil, "total_nodes": json.Number("1")}, false},
		{"wrong_type", map[string]any{"nodes": "", "total_nodes": json.Number("0")}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, got := editProbeCompleteCount(test.body, "nodes", "total_nodes")
			if got != test.want {
				t.Fatalf("complete=%v", got)
			}
		})
	}
}

func TestEditProbeTOONDeleteSearchUsesProducerCensus(t *testing.T) {
	golden, err := os.ReadFile("../../internal/mcp/testdata/search_golden/symbols_toon.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, native := range []bool{false, true} {
		c := Corpus{File: "server/server.go", EditOutput: "toon", EditKind: "delete"}
		step := editProbeStep{BeforeSymbol: c.File + "::Deleted", Deleted: true}
		if native {
			step.File, step.BeforeSymbol = "native.go", "native.go::Deleted"
		}
		for _, tc := range []struct {
			name, format, operation, payload string
			want                             bool
		}{
			{"complete", "toon", "search.symbols", string(golden), true},
			{"zero_rows", "toon", "search.symbols", "results[0]:\ntotal: 0\ntruncated: false", true},
			{"wrong_operation", "toon", "read.summary", string(golden), false},
			{"wrong_total", "toon", "search.symbols", strings.Replace(string(golden), "total: 2", "total: 3", 1), false},
			{"truncated", "toon", "search.symbols", strings.Replace(string(golden), "truncated: false", "truncated: true", 1), false},
			{"missing_results", "toon", "search.symbols", "total: 0\ntruncated: false", false},
			{"null_results", "toon", "search.symbols", "results: null\ntotal: 0\ntruncated: false", false},
			{"wrong_query_class", "toon", "search.symbols", string(golden) + "\nquery_class: concept", false},
			{"budget_clipped", "toon", "search.symbols", string(golden) + "\n_truncated_by_budget: true", false},
			{"cursor", "toon", "search.symbols", string(golden) + "\nnext_cursor: another-page", false},
			{"stale", "toon", "search.symbols", strings.Replace(string(golden), "server/server.go::Server.HandleRequest", step.BeforeSymbol, 1), false},
			{"json_missing_query_class", "json", "search.symbols", `{"results":[],"total":0,"truncated":false}`, false},
		} {
			mode := "tool"
			if native {
				mode = "native"
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				body, err := decodeEditProbeOutput(outputWire(tc.payload, nil), tc.format, tc.operation)
				if err != nil {
					t.Fatal(err)
				}
				if got := editProbeCorrect("search_visible", body, c, step, "Stable"); got != tc.want {
					t.Fatalf("correct = %v, want %v", got, tc.want)
				}
			})
		}
	}
}
