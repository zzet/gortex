package main

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	toon "github.com/toon-format/toon-go"
)

func outputWire(text string, structured any) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "structuredContent": structured})
	return raw
}
func TestEditProbeTOONEvaluatesActualTextAndPreservesMissingFields(t *testing.T) {
	producer := map[string]any{"nodes": []any{map[string]any{"id": "fixture/main.go::Added", "file_path": "fixture/main.go", "kind": "function", "name": "Added", "start_line": 7}}, "edges": []any{}, "total": 1, "truncated": false}
	encoded, err := toon.Marshal(producer)
	if err != nil {
		t.Fatal(err)
	}
	body, err := decodeEditProbeOutput(outputWire(string(encoded), map[string]any{"nodes": []any{}}), "toon", "read.summary")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := body["total_nodes"]; exists {
		t.Fatal("invented omitted JSON total_nodes")
	}
	if _, exists := body["total_edges"]; exists {
		t.Fatal("invented omitted edge count")
	}
	node := body["nodes"].([]any)[0].(map[string]any)
	if node["id"] != "fixture/main.go::Added" || node["start_line"] != json.Number("7") || body["total"] != json.Number("1") {
		t.Fatal(body)
	}
	if _, exists := node["meta"]; exists {
		t.Fatal("invented compact-row metadata")
	}
	if proof, ok := body[editProbeTOONWireKey].(editProbeTOONWire); !ok || proof.operation != "read.summary" {
		t.Fatal("requested decoder proof missing")
	}
}
func TestEditProbeTOONRefusesWrongFormatSiblingAndIncompleteWire(t *testing.T) {
	validJSON := map[string]any{"id": "fixture/main.go::Added"}
	for name, text := range map[string]string{"JSON_fallback": `{"id":"fixture/main.go::Added"}`, "scalar": "false", "empty": "", "truncated_table": "nodes[2]{id}:\n  one\n", "unsafe_integer": "owner: 9007199254740993", "malformed_indent": "a:\n   b: 1\n c: 2"} {
		t.Run(name, func(t *testing.T) {
			if body, err := decodeEditProbeOutput(outputWire(text, validJSON), "toon", "read.source"); err == nil {
				t.Fatal("wrong actual wire credited", body)
			}
		})
	}
	duplicate := json.RawMessage(`{"content":[{"type":"text","text":"id: first"},{"type":"text","text":"id: second"}]}`)
	if _, err := decodeEditProbeOutput(duplicate, "toon", "read.source"); err == nil {
		t.Fatal("ambiguous text content accepted")
	}
	failed := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"id: parseable"}]}`)
	if _, err := decodeEditProbeOutput(failed, "toon", "read.source"); err == nil {
		t.Fatal("tool failure counted as data")
	}
	if _, err := decodeEditProbeOutput(outputWire("id: added", nil), "json", "read.source"); err == nil {
		t.Fatal("TOON body credited to JSON mode")
	}
	if _, err := decodeEditProbeOutput(outputWire("id: added", nil), "gcx", "read.source"); err == nil {
		t.Fatal("unsupported mode accepted")
	}
}

func TestEditProbeOutputModePreservesDefaultPlanAndActualRequestIntent(t *testing.T) {
	c := editProbeCorpus()
	original, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	c.EditOutput = "json"
	explicitJSON, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, explicitJSON) {
		t.Fatal("explicit default JSON changed normalized offered plan")
	}
	c.EditOutput = "toon"
	compact, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	if compact.Mode != "toon" || len(compact.Steps) != 100 {
		t.Fatal(compact)
	}
	for i, step := range compact.Steps {
		baseline := original.Steps[i]
		if step.DueNS != baseline.DueNS || step.ActivateNS != baseline.ActivateNS || step.MutationID != baseline.MutationID || step.Marker != baseline.Marker || step.RequestHash == baseline.RequestHash || editProbeRequestOutput(step.Request) != "toon" {
			t.Fatalf("format altered offered schedule or failed to bind request: %+v", step)
		}
		args := dispatchArgs(step.Request, privateRepo{Prefix: "fixture"})
		if args["output"].(map[string]any)["format"] != "toon" {
			t.Fatal("actual dispatch erased requested output")
		}
		for _, oracle := range editProbeOracles(c, step) {
			if editProbeRequestOutput(oracle.call) != "toon" {
				t.Fatal("probe silently requested JSON", oracle.name)
			}
		}
	}
	if original.Mode != "json" || editProbeRequestOutput(original.Steps[0].Request) != "json" {
		t.Fatal("TOON setup mutated the original JSON plan")
	}
	// Measurement controls remain exact JSON even for a TOON corpus/session.
	control := request{Tool: "change", Operation: "receipt", Arguments: map[string]any{"operation": "receipt", "options": map[string]any{"receipt": "commit-1"}}}
	if dispatchArgs(control, privateRepo{Prefix: "fixture", Corpus: c})["output"].(map[string]any)["format"] != "json" {
		t.Fatal("format changed timing-status control")
	}
	for _, unsupported := range []string{"TOON", "text", "gcx", "invalid"} {
		c.EditOutput = unsupported
		if _, err := makeEditProbePlan(c, 42, 100); err == nil {
			t.Fatal("unsupported output mode admitted", unsupported)
		}
	}
}

func TestEditProbeTOONCensusKeepsOmittedCountsUnavailable(t *testing.T) {
	producer := map[string]any{"nodes": []any{map[string]any{"id": "fixture/main.go::Survivor"}}, "edges": nil, "total": 1, "truncated": false}
	raw, err := toon.Marshal(producer)
	if err != nil {
		t.Fatal(err)
	}
	body, err := decodeEditProbeOutput(outputWire(string(raw), nil), "toon", "relations.callers")
	if err != nil {
		t.Fatal(err)
	}
	if rows, ok := editProbeCompleteCount(body, "nodes", "total_nodes"); !ok || len(rows) != 1 {
		t.Fatal("explicit TOON node census not recognized", body)
	}
	if rows, ok := editProbeCompleteCount(body, "edges", "total_edges"); !ok || len(rows) != 0 {
		t.Fatal("explicit null untrimmed edge collection not recognized", body)
	}
	if _, present := body["total_nodes"]; present {
		t.Fatal("fabricated JSON node count")
	}
	if _, present := body["total_edges"]; present {
		t.Fatal("fabricated omitted full edge count")
	}
	for _, name := range []string{"missing_total", "mismatched_total", "truncated", "missing_truncation", "budget_clipped", "missing_edges", "explicit_wrong_edges", "wrong_operation", "summary_cannot_borrow_traversal_counts", "forged_JSON_proof"} {
		t.Run(name, func(t *testing.T) {
			candidate, err := decodeEditProbeOutput(outputWire(string(raw), nil), "toon", "relations.callers")
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "missing_total":
				delete(candidate, "total")
			case "mismatched_total":
				candidate["total"] = json.Number("2")
			case "truncated":
				candidate["truncated"] = true
			case "missing_truncation":
				delete(candidate, "truncated")
			case "budget_clipped":
				candidate["_truncated_by_budget"] = true
			case "missing_edges":
				delete(candidate, "edges")
			case "explicit_wrong_edges":
				candidate["total_edges"] = json.Number("1")
			case "wrong_operation":
				candidate[editProbeTOONWireKey] = editProbeTOONWire{operation: "search.symbols"}
			case "summary_cannot_borrow_traversal_counts":
				candidate[editProbeTOONWireKey] = editProbeTOONWire{operation: "read.summary"}
			case "forged_JSON_proof":
				candidate[editProbeTOONWireKey] = map[string]any{"operation": "relations.callers"}
			}
			if _, ok := editProbeCompleteCount(candidate, "edges", "total_edges"); ok {
				t.Fatal("incomplete/foreign census accepted", name, candidate)
			}
		})
	}
}

func TestEditProbeTOONSignatureUsesActualCompactRelativeWitness(t *testing.T) {
	for _, language := range []string{"go", "typescript", "python"} {
		t.Run(language, func(t *testing.T) {
			c := editProbeSignatureCorpus(t, language, 1)
			c.EditOutput = "toon"
			plan, err := makeEditProbePlan(c, 42, 1)
			if err != nil {
				t.Fatal(err)
			}
			step := plan.Steps[0]
			oracles := editProbeOracles(c, step)
			depth, depthOK := oracles[6].call.Arguments["options"].(map[string]any)["depth"].(float64)
			if oracles[5].call.Arguments["target"].(map[string]any)["symbol"] != step.TargetSymbol || oracles[6].call.Arguments["target"].(map[string]any)["symbol"] != step.FollowingSymbol || !depthOK || depth != 2 {
				t.Fatal("lost actual following-caller traversal")
			}
			// Captured from the MCP TOON producer on a three-function Go fixture:
			// Following calls Target, which calls Stable.
			for _, oracle := range []string{"callers", "call_chain"} {
				capture, err := os.ReadFile("testdata/edit_probe_signature_" + oracle + ".toon")
				if err != nil {
					t.Fatal(err)
				}
				for _, variant := range []string{"valid", "stale_gap", "wrong_proof", "truncated", "wrong_edge", "missing_total", "clipped_edges"} {
					operation := map[string]string{"callers": "relations.callers", "call_chain": "trace.call_chain"}[oracle]
					gap := step.ExpectedLineGap
					wire := string(capture)
					switch variant {
					case "stale_gap":
						gap--
					case "wrong_proof":
						operation = "read.summary"
					case "truncated":
						wire = strings.Replace(wire, "truncated: false", "truncated: true", 1)
					case "wrong_edge":
						from, to := "Following", "Target"
						if oracle == "call_chain" {
							from, to = "Target", "Stable"
						}
						edge := func(from, to string) string {
							return `"fixture/sample.go::` + from + `","fixture/sample.go::` + to + `",calls`
						}
						wire = strings.Replace(wire, edge(from, to), edge(to, from), 1)
					case "clipped_edges":
						wire += "\ntotal_edges: 3"
					case "missing_total":
						wire = strings.NewReplacer("total: 2\n", "", "total: 3\n", "").Replace(wire)
					}
					wire = strings.NewReplacer(
						"fixture/sample.go::Target", "fixture/"+step.TargetSymbol,
						"fixture/sample.go::Following", "fixture/"+step.FollowingSymbol,
						"fixture/sample.go::Stable", "fixture/"+c.Symbol,
						"fixture/sample.go,", "fixture/"+c.File+",",
						"9,false", strconv.Itoa(5+gap)+",false",
					).Replace(wire)
					body, err := decodeEditProbeOutput(outputWire(wire, nil), "toon", operation)
					if err != nil {
						t.Fatal(err)
					}
					correct := editProbeCorrect(oracle, body, c, step, plan.Callee)
					if correct != (variant == "valid") {
						t.Fatalf("%s/%s correct=%v", oracle, variant, correct)
					}
					if _, exists := body["total_nodes"]; exists {
						t.Fatal("fabricated full count")
					}
				}
			}
		})
	}
}

func TestEditProbeOutputSeparatesOnlyActualSessionNotes(t *testing.T) {
	nudge := "(Session note: graph read #6. Every location returned so far is real and citeable — if you are localizing or answering a question, consider writing your conclusion from what you already hold and fetching only what it still lacks. This note appears once.)"
	for _, format := range []string{"json", "toon"} {
		payload := `{"id":"owned"}`
		if format == "toon" {
			payload = "id: owned"
		}
		for name, extras := range map[string][]string{
			"known": {nudge}, "unknown": {"Session note: arbitrary"}, "second_payload": {payload},
			"duplicate": {nudge, nudge}, "changed": {nudge + " trailing"},
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				content := []any{map[string]any{"type": "text", "text": payload}}
				for _, extra := range extras {
					content = append(content, map[string]any{"type": "text", "text": extra})
				}
				raw, err := json.Marshal(map[string]any{"content": content})
				if err != nil {
					t.Fatal(err)
				}
				before := string(raw)
				body, err := decodeEditProbeOutput(raw, format, "relations.callers")
				if name == "known" {
					if err != nil || body["id"] != "owned" {
						t.Fatal(body, err)
					}
				} else if err == nil {
					t.Fatal("extra payload or unknown note accepted", body)
				}
				if string(raw) != before {
					t.Fatal("raw evidence changed")
				}
			})
		}
	}
}

func TestEditProbeGCXIsUnavailableNeverTOON(t *testing.T) {
	encoded, err := toon.Marshal(map[string]any{"id": "fixture/main.go::Added"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeEditProbeOutput(outputWire(string(encoded), nil), "gcx", "read.file"); !errors.Is(err, errEditOutputGCXUnavailable) {
		t.Fatalf("valid TOON text was not refused as GCX: %v", err)
	}
	c := editProbeCorpus()
	c.EditOutput = "gcx"
	if _, err := editProbeOutputMode(c); !errors.Is(err, errEditOutputGCXUnavailable) {
		t.Fatalf("gcx selection is not the explicit unavailable refusal: %v", err)
	}
	c.EditOutput = "invalid"
	if _, err := editProbeOutputMode(c); err == nil || errors.Is(err, errEditOutputGCXUnavailable) {
		t.Fatalf("unsupported mode reported as GCX: %v", err)
	}
	coverage := editProbeOutputCoverage("json", nil)
	if gcx := coverage["gcx"]; gcx.State != "unavailable" || !strings.Contains(gcx.Reason, "TOON") || gcx.StaleClaimedFresh.Value != nil {
		t.Fatalf("gcx coverage: %+v", gcx)
	}
	if len(coverage) != len(editProbeOutputModes) || coverage["json"].State != "selected" || coverage["toon"].State != "not_selected" {
		t.Fatalf("every mode must be accounted: %+v", coverage)
	}
}

func TestEditProbeModeCoverageCountsStaleClaimsPerActualMode(t *testing.T) {
	corpus := editProbeCorpus()
	corpus.EditOutput = "toon"
	plan, err := makeEditProbePlan(corpus, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	step := plan.Steps[0]
	sink := newEditProbeHeldSink(t)
	sink.unblock()
	state := startHeldEditProbeSpool(t, sink)
	state.step, state.record = step, newEditProbeRecord(corpus, step)
	origin := time.Now()
	state.started, state.acknowledged = origin.Add(time.Millisecond), origin.Add(2*time.Millisecond)
	run := &editProbeRuntime{origin: origin, plan: plan, p: &privateRun{Repos: []privateRepo{{Corpus: corpus}}}}
	oracle := editProbeOracles(corpus, step)[0]
	encoded, err := toon.Marshal(map[string]any{"name": "Unrelated", "freshness": "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	identity := wireCallIdentity{WriteStarted: origin.Add(3 * time.Millisecond), Finished: origin.Add(4 * time.Millisecond)}
	// A wrong answer claiming freshness after the ACK, then one JSON body sent
	// to a TOON request (a decode failure, never TOON credit).
	if err := run.observeProbe(state, oracle, identity.WriteStarted, outputWire(string(encoded), nil), identity, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := run.observeProbe(state, oracle, identity.WriteStarted, outputWire(`{"freshness":"fresh"}`, nil), identity, nil, false); err != nil {
		t.Fatal(err)
	}
	coverage := editProbeOutputCoverage(plan.Mode, run.modeCounts)
	toonMode := coverage["toon"]
	if toonMode.State != "selected" || toonMode.ProbeAnswers != 2 || toonMode.DecodeFailures != 1 || toonMode.ClaimsFresh != 1 || toonMode.StaleClaimedFresh.Value == nil || *toonMode.StaleClaimedFresh.Value != 1 {
		t.Fatalf("toon coverage: %+v", toonMode)
	}
	if json := coverage["json"]; json.ProbeAnswers != 0 || json.StaleClaimedFresh.Value != nil || json.StaleClaimedFresh.Reason != "no probe answers in this mode" {
		t.Fatalf("unselected JSON reported a measured zero: %+v", json)
	}
	if !state.record.StaleClaimedFresh {
		t.Fatal("record lost its stale claim")
	}
}
