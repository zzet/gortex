package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// The producer, facade normalization and semantic oracle all participate. A
// handwritten prose fixture or a rich JSON answer cannot certify compact mode.
func TestEditConsumerCompactActualProducers(t *testing.T) {
	root := t.TempDir()
	const before = "package p\n\nfunc helper() int { return 1 }\n"
	const marker = "CompactConsumerAddedCaller"
	after := before + "\nfunc " + marker + "() int { return helper() }\n"
	file := filepath.Join(root, "main.go")
	if err := os.WriteFile(file, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "baseline")
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := indexer.New(store, registry, config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	if _, err := idx.Index(root); err != nil {
		t.Fatal(err)
	}
	server := mcp.NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil)
	const session = "compact-consumer-producer"
	server.NoteSessionToolPolicy(session, mcp.FacadeSurfaceVersion, "full")
	t.Cleanup(func() { server.ReleaseSession(session) })
	ctx := mcp.WithSessionID(t.Context(), session)
	corpus := editProbeCorpus()
	corpus.File = "main.go"
	corpus.Symbol = "main.go::helper"
	corpus.Query = "helper"
	corpus.ProposedSignature = "func helper(probe int) int"
	call := func(t *testing.T, probe request, format string) json.RawMessage {
		t.Helper()
		tool := server.MCPServer().GetTool(probe.Tool)
		if tool == nil {
			t.Fatalf("registered facade %q missing", probe.Tool)
		}
		// A real single-indexer server owns unprefixed graph paths; benchmark
		// multi-repo dispatch prefixing is tested separately below.
		args := copyJSON(probe.Arguments)
		args["output"] = map[string]any{"format": format, "max_bytes": 0}
		if format == "compact" {
			args["output"] = map[string]any{"format": "json", "compact": true, "max_bytes": 0}
		}
		req := mcplib.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = probe.Tool, args
		result, err := tool.Handler(ctx, req)
		if err != nil || result == nil || result.IsError {
			t.Fatalf("real %s result=%+v err=%v", probe.name(), result, err)
		}
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	baseline, err := decodeEditProbeOutput(call(t, editConsumerDeadCodeRequest(), "json"), "json", "analyze.dead_code")
	if err != nil {
		t.Fatal(err)
	}
	dead, complete := editConsumerDeadRows(baseline, "dead_code", "total")
	if !complete || !editConsumerFresh(baseline) || !editConsumerDeadContains(dead, corpus.File, "helper") {
		t.Fatalf("real pre-edit dead-code membership not established: %v", baseline)
	}
	if err := os.WriteFile(file, []byte(after), 0600); err != nil {
		t.Fatal(err)
	}
	if err := idx.IndexFile(file); err != nil {
		t.Fatal(err)
	}
	step := editProbeStep{Marker: marker}
	runtime := &editProbeRuntime{plan: editProbePlan{Callee: "helper"}, phase: &Phase{EditProbe: &editProbeReport{ConsumerBaseline: &editConsumerBaseline{State: "OBSERVED_DEAD_BEFORE_EDIT", Symbol: "main.go::helper"}}}}
	for _, oracle := range editConsumerOracles(corpus) {
		t.Run(oracle.name, func(t *testing.T) {
			// Prove the actual JSON producer and semantic subject first, independently
			// of the compact parser under test. This is no fallback for compact credit.
			rich, err := decodeEditProbeOutput(call(t, oracle.call, "json"), "json", oracle.call.name())
			if err != nil {
				t.Fatal(err)
			}
			want := "subject_observed"
			if oracle.name == "consumer_dead_code" {
				want = "fresh_membership_transition"
			}
			if got := runtime.consumerVerdict(oracle.name, rich, corpus, step); got != want {
				t.Fatalf("real JSON positive prerequisite: got %q want %q body=%v", got, want, rich)
			}
			raw := call(t, oracle.call, "compact")
			text, err := editOutputPayload(raw, false)
			if err != nil {
				t.Fatal(err)
			}
			if json.Valid(text) {
				t.Fatalf("compact producer returned rich JSON; no compact coverage: %s", text)
			}
			body, err := decodeEditProbeOutput(raw, "compact", oracle.call.name())
			if err != nil {
				t.Fatalf("actual compact producer cannot be decoded: %v\n%s", err, text)
			}
			if got := runtime.consumerVerdict(oracle.name, body, corpus, step); got != want {
				t.Fatalf("actual compact semantic evidence: got %q want %q body=%v", got, want, body)
			}
			if oracle.name == "consumer_verify" && (rich["return_usage"] == nil || !reflect.DeepEqual(body["return_usage"], rich["return_usage"])) {
				t.Fatalf("compact lost actual JSON return-usage distribution: compact=%v JSON=%v", body["return_usage"], rich["return_usage"])
			}
			if oracle.name == "consumer_verify" {
				// Single-change compact output is unchanged: no item records.
				if rows, ok := editConsumerRows(body, "items"); !ok || len(rows) != 0 {
					t.Fatalf("single-change compact gained item records: %v", body["items"])
				}
				// A multi-change batch carries one item record per change,
				// matching the rich JSON items field for field (errors as
				// a count on the compact wire).
				multi := oracle.call
				multi.Arguments = copyJSON(oracle.call.Arguments)
				change := map[string]any{"symbol_id": corpus.Symbol, "new_signature": corpus.ProposedSignature}
				multi.Arguments["source"] = map[string]any{"changes": []map[string]any{change, change}}
				richMulti, err := decodeEditProbeOutput(call(t, multi, "json"), "json", multi.name())
				if err != nil {
					t.Fatal(err)
				}
				compactMulti, err := decodeEditProbeOutput(call(t, multi, "compact"), "compact", multi.name())
				if err != nil {
					t.Fatalf("multi-change compact cannot be decoded: %v", err)
				}
				richItems, _ := editConsumerRows(richMulti, "items")
				compactItems, _ := editConsumerRows(compactMulti, "items")
				if len(richItems) != 2 || len(compactItems) != 2 {
					t.Fatalf("multi items rich=%v compact=%v", richItems, compactItems)
				}
				for i := range richItems {
					richItem := richItems[i].(map[string]any)
					compactItem := compactItems[i].(map[string]any)
					for _, key := range []string{"index", "status", "symbol_id", "checked_callers", "checked_impls", "violations"} {
						if !reflect.DeepEqual(compactItem[key], richItem[key]) {
							t.Fatalf("item %d %s compact=%v JSON=%v", i, key, compactItem[key], richItem[key])
						}
					}
					richErrors, _ := richItem["errors"].([]any)
					if compactItem["errors"] == nil || fmt.Sprint(compactItem["errors"]) != fmt.Sprint(len(richErrors)) {
						t.Fatalf("item %d errors compact=%v JSON=%v", i, compactItem["errors"], richItem["errors"])
					}
				}
			}
			if oracle.name == "consumer_detect" {
				if !reflect.DeepEqual(body["impact_seed_ids"], []any{"main.go::" + marker}) || !reflect.DeepEqual(body["impact_seed_ids"], rich["impact_seed_ids"]) {
					t.Fatalf("unexpected impact seeds: compact=%v JSON=%v", body["impact_seed_ids"], rich["impact_seed_ids"])
				}
			} else {
				t.Run("gcx_request", func(t *testing.T) {
					raw := call(t, oracle.call, "gcx")
					gcx := oracle
					gcx.name += "_gcx"
					gcx.call.Arguments = copyJSON(gcx.call.Arguments)
					gcx.call.Arguments["output"] = map[string]any{"format": "gcx"}
					now := time.Now()
					sink := newEditProbeHeldSink(t)
					sink.unblock()
					s := startHeldEditProbeSpool(t, sink)
					s.step = step
					s.step.ProbeMode = "json"
					s.record.Consumers = make(map[string]editConsumerObservation)
					s.acknowledged = now
					runtime.origin, runtime.p = now, &privateRun{Repos: []privateRepo{{Corpus: corpus}}}
					identity := wireCallIdentity{ID: 1, WriteStarted: now.Add(time.Millisecond), Finished: now.Add(2 * time.Millisecond)}
					if err := runtime.observeConsumer(s, gcx, raw, identity, nil); err != nil {
						t.Fatal(err)
					}
					row := s.record.Consumers[gcx.name]
					if row.State != want || row.RequestedMode != "gcx" || row.Assessed != 1 {
						t.Fatalf("actual GCX request did not retain consumer proof: %+v (want %s)", row, want)
					}
					s.finishRaw()
					var event struct {
						Requested  string `json:"requested_mode"`
						Served     string `json:"output_mode"`
						RenameSite bool   `json:"rename_site_observed"`
					}
					if err := json.Unmarshal(sink.data.Bytes(), &event); err != nil {
						t.Fatal(err)
					}
					served := "toon"
					if oracle.name == "consumer_dead_code" {
						served = "gcx"
					}
					if event.Requested != "gcx" || event.Served != served || event.RenameSite != (oracle.name == "consumer_rename") {
						t.Fatalf("GCX request mode attribution or site lost: %+v, want served=%q", event, served)
					}
				})
			}
		})
	}
	actual, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, []byte(after)) {
		t.Fatal("consumer dry-run/read probes changed fixture bytes")
	}
}

func TestEditConsumerCompactRequestsActualFormat(t *testing.T) {
	for _, oracle := range editConsumerOracles(editProbeCorpus()) {
		t.Run(oracle.name, func(t *testing.T) {
			req := editProbeWithOutput(oracle.call, "compact")
			if got := editProbeRequestOutput(req); got != "compact" {
				t.Fatalf("requested compact silently uses %q", got)
			}
			output := editProbeDispatchOutput(req)
			if output["compact"] != true || output["format"] != "json" || output["max_bytes"] != 0 {
				t.Fatalf("wrong actual compact dispatch: %v", output)
			}
		})
	}
}

func TestEditConsumerCompactRejectsFallbackAndMissingEvidence(t *testing.T) {
	for _, oracle := range editConsumerOracles(editProbeCorpus()) {
		t.Run(oracle.name, func(t *testing.T) {
			for name, raw := range map[string]json.RawMessage{
				"rich_json_fallback":   outputWire(`{"clean":true,"total":0,"dead_code":[],"truncated":false}`, nil),
				"empty":                outputWire("", nil),
				"prose_claim":          outputWire("all consumers are clean\n", nil),
				"byte_budget_omission": outputWire("... trimmed to byte budget; pass max_bytes:0 for the full result\n", nil),
				"tool_error":           json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"clean"}]}`),
			} {
				t.Run(name, func(t *testing.T) {
					if body, err := decodeEditProbeOutput(raw, "compact", oracle.call.name()); err == nil {
						t.Fatalf("unproved/fallback compact evidence accepted: %v", body)
					}
				})
			}
		})
	}
}
