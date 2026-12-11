package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func absentSourceWire(message string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": message}}})
	return raw
}

func TestEditProbeExpectedAbsenceMatchesExactProducerRefusal(t *testing.T) {
	const id = "owned/file.go::Old"
	for _, test := range []struct {
		name string
		raw  json.RawMessage
		want bool
	}{
		{"exact", absentSourceWire("symbol not found: " + id), true},
		{"unrecognized_multiline_suggestion", absentSourceWire("symbol not found: " + id + "\nDid you mean another symbol?"), false},
		{"producer_same_line_suggestions", absentSourceWire("symbol not found: " + id + " — did you mean: owned/new.go::Old, owned/file.go::Other"), true},
		{"legacy_projected", absentSourceWire("file: projected (readback exact)\nsymbol not found: " + id), true},
		{"legacy_pending_suggestion", absentSourceWire("file: pending (1 files)\nsymbol not found: " + id + " — did you mean: owned/new.go::Old"), true},
		{"legacy_text_partial", absentSourceWire("text: partial (2 files)\nsymbol not found: " + id), true},
		{"legacy_declarations_failed", absentSourceWire("declarations: failed (3 files)\nsymbol not found: " + id), true},
		{"legacy_relations_unknown", absentSourceWire("relations: unknown (0 files)\nsymbol not found: " + id), true},
		{"legacy_derived_pending", absentSourceWire("derived: pending (12 files)\nsymbol not found: " + id), true},
		{"current_trailing_label", absentSourceWire("symbol not found: " + id + "\nfile: pending (1 files)"), true},
		{"current_trailing_projection_with_hint", absentSourceWire("symbol not found: " + id + " — did you mean: owned/new.go::Old\nfile: projected (readback exact)"), true},
		{"current_trailing_pending_then_refusal", absentSourceWire("symbol not found: " + id + "\nfile: pending (1 files)\nsource file view is pending for this read"), false},
		{"legacy_prefix_then_refusal", absentSourceWire("file: pending (1 files)\nsymbol not found: " + id + "\nsource file view is pending for this read"), false},
		{"legacy_suggestion_then_refusal", absentSourceWire("file: pending (1 files)\nsymbol not found: " + id + " — did you mean: owned/new.go::Old\nsource file view is pending for this read"), false},
		{"unlabelled_headline_then_refusal", absentSourceWire("symbol not found: " + id + "\nsource is pending after the projection budget expired"), false},
		{"legacy_prefix_then_partial_json", absentSourceWire("file: projected (readback exact)\nsymbol not found: " + id + "\n" + `{"condition":"file_view_pending"`), false},
		{"current_headline_then_partial_json", absentSourceWire("symbol not found: " + id + "\n" + `{"condition":"file_view_pending"`), false},
		{"mixed_tier_placement", absentSourceWire("file: pending (1 files)\nsymbol not found: " + id + "\nfile: projected (readback exact)"), false},
		{"current_duplicate_tiers", absentSourceWire("symbol not found: " + id + "\nfile: pending (1 files)\nfile: pending (1 files)"), false},
		{"current_contradictory_tiers", absentSourceWire("symbol not found: " + id + "\nfile: failed (1 files)\nfile: projected (readback exact)"), false},
		{"trailing_empty_line", absentSourceWire("symbol not found: " + id + "\n"), false},
		{"legacy_two_labels", absentSourceWire("file: pending (1 files)\nfile: projected (readback exact)\nsymbol not found: " + id), false},
		{"legacy_wrong_scope", absentSourceWire("workspace: pending (1 files)\nsymbol not found: " + id), false},
		{"legacy_wrong_state", absentSourceWire("file: fresh (1 files)\nsymbol not found: " + id), false},
		{"legacy_wrong_count", absentSourceWire("file: pending (-1 files)\nsymbol not found: " + id), false},
		{"legacy_wrong_spacing", absentSourceWire("file: pending (1 files) \nsymbol not found: " + id), false},
		{"legacy_wrong_id", absentSourceWire("file: pending (1 files)\nsymbol not found: " + id + "Extra"), false},
		{"legacy_transient", absentSourceWire("file: pending (1 files)\nsource file view is pending for this read"), false},
		{"legacy_json", absentSourceWire("file: projected (readback exact)\n" + `{"condition":"symbol_not_found","data":{"id":"owned/file.go::Old"}}`), false},
		{"same_line_empty_hint", absentSourceWire("symbol not found: " + id + " — did you mean: "), false},
		{"same_line_foreign_prefix", absentSourceWire("symbol not found: " + id + "Extra — did you mean: owned/new.go::Old"), false},
		{"same_line_unknown_suffix", absentSourceWire("symbol not found: " + id + "; permission denied"), false},
		{"foreign", absentSourceWire("symbol not found: other/file.go::Old"), false},
		{"prefix", absentSourceWire("symbol not found: " + id + "Extra"), false},
		{"freshness", absentSourceWire("repo is still loading"), false},
		{"denied", absentSourceWire("permission denied: " + id), false},
		{"empty", json.RawMessage(`{"isError":false,"content":[]}`), false},
		{"structured", json.RawMessage(`{"isError":true,"structuredContent":{"error":"not found"},"content":[{"type":"text","text":"symbol not found: owned/file.go::Old"}]}`), false},
		{"malformed", json.RawMessage(`{`), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			message, got := editProbeExactNotFound(test.raw, id)
			if got != test.want {
				t.Fatalf("matched=%v want=%v", got, test.want)
			}
			if got && !bytes.Equal(absentSourceWire(message), test.raw) {
				t.Fatal("matched error did not preserve the producer text")
			}
		})
	}
}

func TestEditProbeExpectedAbsenceRequiresPriorPresenceAndPostEditWire(t *testing.T) {
	const logical = "file.go::Old"
	now := time.Now()
	for _, name := range []string{"valid", "valid_legacy", "legacy_mixed_pending", "no_presence", "before_edit", "no_edit", "no_wire", "wrong_target", "wrong_role", "foreign_refusal"} {
		t.Run(name, func(t *testing.T) {
			state := &editProbeState{absenceBefore: map[string]bool{logical: true}, editWrite: now}
			caller := &editProbeCaller{runtime: &editProbeRuntime{p: &privateRun{Repos: []privateRepo{{Prefix: "owned"}}}}, state: state, role: "probe", request: request{Tool: "read", Operation: "source", ExpectedAbsentSymbol: logical, Arguments: map[string]any{"target": map[string]any{"symbol": logical}}}}
			identity := wireCallIdentity{WriteStarted: now.Add(time.Millisecond), Finished: now.Add(2 * time.Millisecond)}
			raw := absentSourceWire("symbol not found: owned/" + logical)
			switch name {
			case "valid_legacy":
				raw = absentSourceWire("file: projected (readback exact)\nsymbol not found: owned/" + logical)
			case "legacy_mixed_pending":
				raw = absentSourceWire("file: pending (1 files)\nsymbol not found: owned/" + logical + "\nsource file view is pending for this read")
			case "no_presence":
				state.absenceBefore = nil
			case "before_edit":
				identity.WriteStarted = now.Add(-time.Millisecond)
			case "no_edit":
				state.editWrite = time.Time{}
			case "no_wire":
				identity.WriteStarted = time.Time{}
			case "wrong_target":
				caller.request.Arguments["target"] = map[string]any{"symbol": "other.go::Old"}
			case "wrong_role":
				caller.role = "status"
			case "foreign_refusal":
				raw = absentSourceWire("symbol not found: foreign/" + logical)
			}
			err := caller.expectedAbsence(raw, identity)
			var absent *editProbeExpectedAbsence
			if got := errors.As(err, &absent); got != (name == "valid" || name == "valid_legacy") {
				t.Fatalf("expected refusal=%v err=%v", got, err)
			}
		})
	}
}

// typedRemovalWire is the product's typed not-found for a source read of a
// declaration that a pending edit removed.
func typedRemovalWire(t *testing.T, body map[string]any) json.RawMessage {
	t.Helper()
	text, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return absentSourceWire(string(text))
}

// The delete oracle accepts the typed removal and nothing looser. The
// recoverable-guidance shape older daemons send (no error_code, no id in the
// message) stays incorrect here by design, so a delete cell against such a
// daemon scores red.
func TestEditProbeExpectedAbsenceAcceptsOnlyTypedRemoval(t *testing.T) {
	const logical = "file.go::Old"
	const scoped = "owned/" + logical
	typed := func(mutate func(body, data map[string]any)) map[string]any {
		data := map[string]any{"id": scoped, "reason": "removed by pending edit"}
		body := map[string]any{"error_code": "symbol_not_found", "message": "symbol not found: " + scoped, "data": data}
		if mutate != nil {
			mutate(body, data)
		}
		return body
	}
	typedText, _ := json.Marshal(typed(nil))
	now := time.Now()
	for _, test := range []struct {
		name string
		raw  json.RawMessage
		want bool
	}{
		{"typed", typedRemovalWire(t, typed(nil)), true},
		{"typed_with_freshness", typedRemovalWire(t, typed(func(body, _ map[string]any) {
			body["freshness"] = map[string]any{"graph_freshness": "pending", "freshness_scope": "file"}
		})), true},
		{"typed_with_recovery_hints", typedRemovalWire(t, typed(func(_, data map[string]any) {
			data["suggested_tools"] = []any{"get_file_summary", "search_symbols"}
			data["did_you_mean"] = []any{"owned/file.go::New"}
		})), true},
		{"older_daemon_guidance", typedRemovalWire(t, map[string]any{"recoverable": true, "condition": "symbol_not_found", "message": "symbol not found: removed by pending edit", "suggested_tools": []any{"get_file_summary", "search_symbols"}, "data": map[string]any{"id": scoped, "reason": "removed by pending edit"}}), false},
		{"guidance_with_error_code", typedRemovalWire(t, typed(func(body, _ map[string]any) { body["condition"] = "symbol_not_found" })), false},
		{"foreign_id", typedRemovalWire(t, typed(func(_, data map[string]any) { data["id"] = "foreign/" + logical })), false},
		{"prefix_id", typedRemovalWire(t, typed(func(_, data map[string]any) { data["id"] = scoped + "Extra" })), false},
		{"message_without_id", typedRemovalWire(t, typed(func(body, _ map[string]any) { body["message"] = "symbol not found: removed by pending edit" })), false},
		{"message_foreign_id", typedRemovalWire(t, typed(func(body, _ map[string]any) { body["message"] = "symbol not found: foreign/" + logical })), false},
		{"other_reason", typedRemovalWire(t, typed(func(_, data map[string]any) { data["reason"] = "renamed" })), false},
		{"no_reason", typedRemovalWire(t, typed(func(_, data map[string]any) { delete(data, "reason") })), false},
		{"no_data", typedRemovalWire(t, typed(func(body, _ map[string]any) { delete(body, "data") })), false},
		{"other_code", typedRemovalWire(t, typed(func(body, _ map[string]any) { body["error_code"] = "file_view_pending" })), false},
		{"retriable", typedRemovalWire(t, typed(func(body, _ map[string]any) { body["retriable"] = true })), false},
		{"tier_line_then_typed", absentSourceWire("file: projected (readback exact)\n" + string(typedText)), false},
		{"not_error", json.RawMessage(`{"isError":false,"content":[{"type":"text","text":` + strconvQuoteJSON(t, string(typedText)) + `}]}`), false},
		{"two_blocks", json.RawMessage(`{"isError":true,"content":[{"type":"text","text":` + strconvQuoteJSON(t, string(typedText)) + `},{"type":"text","text":"more"}]}`), false},
		{"structured_content", json.RawMessage(`{"isError":true,"structuredContent":{"error":"not found"},"content":[{"type":"text","text":` + strconvQuoteJSON(t, string(typedText)) + `}]}`), false},
		{"malformed_body", absentSourceWire(`{"error_code":"symbol_not_found"`), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := &editProbeState{absenceBefore: map[string]bool{logical: true}, editWrite: now}
			caller := &editProbeCaller{runtime: &editProbeRuntime{p: &privateRun{Repos: []privateRepo{{Prefix: "owned"}}}}, state: state, role: "readback", request: request{Tool: "read", Operation: "source", ExpectedAbsentSymbol: logical, Arguments: map[string]any{"target": map[string]any{"symbol": logical}}}}
			identity := wireCallIdentity{WriteStarted: now.Add(time.Millisecond), Finished: now.Add(2 * time.Millisecond)}
			err := caller.expectedAbsence(test.raw, identity)
			var absent *editProbeExpectedAbsence
			if got := errors.As(err, &absent); got != test.want {
				t.Fatalf("expected absence=%v want=%v err=%v", got, test.want, err)
			}
			if test.want && absent.symbol != scoped {
				t.Fatalf("absence symbol=%q", absent.symbol)
			}
		})
	}
}

func strconvQuoteJSON(t *testing.T, text string) string {
	t.Helper()
	quoted, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(quoted)
}

func TestEditProbeExpectedRefusalIsNotAnOrdinarySuccess(t *testing.T) {
	metrics := summarize([]Attempt{{Tool: "read.source", Role: "probe", Outcome: "expected_refusal", ExpectedOutcome: "symbol_absent", LogicalMS: 12}}, 1, "probe")["read.source"]
	if metrics.ExpectedRefusals != 1 || metrics.Successes != 0 || len(metrics.Errors) != 0 {
		t.Fatalf("absence became ordinary success/error: %+v", metrics)
	}
}

func TestEditProbeAbsenceRequiresActualOwnedDeclarationBeforeEdit(t *testing.T) {
	for _, language := range []string{"go", "typescript", "python"} {
		t.Run(language, func(t *testing.T) {
			c := editProbeSymbolCorpus(t, language)
			logical := c.Symbol
			name := logical[strings.LastIndex(logical, "::")+2:]
			source := c.EditAnchor
			for _, variant := range []string{"actual", "comment_only", "wrong_id", "wrong_file", "wrong_name", "empty", "not_found", "is_error_json"} {
				t.Run(variant, func(t *testing.T) {
					body := map[string]any{"id": "owned/" + logical, "file_path": "owned/" + c.File, "name": name, "source": source}
					switch variant {
					case "comment_only":
						body["source"] = "// " + source
						if language == "python" {
							body["source"] = "# " + strings.ReplaceAll(source, "\n", "\n# ")
						}
					case "wrong_id":
						body["id"] = "owned/other.go::" + name
					case "wrong_file":
						body["file_path"] = "owned/other.go"
					case "wrong_name":
						body["name"] = "Other"
					case "empty":
						body["source"] = ""
					}
					payload, _ := json.Marshal(body)
					raw, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(payload)}}})
					if variant == "not_found" {
						raw = absentSourceWire("symbol not found: owned/" + logical)
					}
					if variant == "is_error_json" {
						raw, _ = json.Marshal(map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": string(payload)}}})
					}
					if got := editProbePresenceProof(raw, c, logical); got != (variant == "actual") {
						t.Fatalf("presence proof=%v", got)
					}
				})
			}
		})
	}
}

func TestEditProbeExpectedAbsenceSurvivesPerformWithoutEvidenceFailure(t *testing.T) {
	const logical = "file.go::Old"
	socket := startStub(t, func(frame stubFrame) (any, *rpcError) {
		return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "symbol not found: owned/" + logical}}}, nil
	})
	client, err := openMCP(t.Context(), socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sink := newEditProbeHeldSink(t)
	sink.unblock()
	state := startHeldEditProbeSpool(t, sink)
	state.absenceBefore = map[string]bool{logical: true}
	state.editWrite = time.Now().Add(-time.Millisecond)
	run := &editProbeRuntime{p: &privateRun{Repos: []privateRepo{{Prefix: "owned"}}}, phase: &Phase{}, origin: time.Now(), options: runOptions{Deadline: time.Second}}
	req := request{Tool: "read", Operation: "source", ExpectedAbsentSymbol: logical, Arguments: map[string]any{"operation": "source", "target": map[string]any{"symbol": logical}}}
	_, _, attempts, err := run.performObserved(t.Context(), state, client, req, "oracle:old_source_absent", "probe", 0)
	if _, ok := err.(*editProbeExpectedAbsence); !ok {
		t.Fatalf("clean expected refusal wrapped/lost: %T %v", err, err)
	}
	if len(attempts) != 1 || attempts[0].Outcome != "expected_refusal" {
		t.Fatalf("attempts=%+v", attempts)
	}
}

type canceledExpectedAbsenceCaller struct{ cancel context.CancelFunc }

func (c canceledExpectedAbsenceCaller) call(context.Context, string, any) (json.RawMessage, error) {
	c.cancel()
	return absentSourceWire("symbol not found: owned/file.go::Old"), &editProbeExpectedAbsence{symbol: "owned/file.go::Old", message: "symbol not found: owned/file.go::Old"}
}
func TestEditProbeCensoredExpectedAbsenceCannotBeCorrect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, attempts, err := callEditProbeTool(ctx, canceledExpectedAbsenceCaller{cancel}, request{Tool: "read", Operation: "source"}, nil, "probe", 0, 0, 0, time.Second, waitContext)
	if _, ok := err.(*editProbeExpectedAbsence); ok {
		t.Fatal("censored result retained eligible absence type")
	}
	if !errors.Is(err, context.Canceled) || len(attempts) != 1 || attempts[0].Outcome != "phase_censored" {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
}

func TestEditProbeDisappearanceBeforeAckRetainsActualFirstCorrect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	const logical = "file.go::Old"
	socket := startStub(t, func(frame stubFrame) (any, *rpcError) {
		if frame.Params["name"] == "edit" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return stubContent(map[string]any{"mutation_receipt": "committed"}), nil
		}
		return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "symbol not found: owned/" + logical}}}, nil
	})
	editor, err := openMCP(ctx, socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer editor.Close()
	prober, err := openMCP(ctx, socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer prober.Close()
	sink := newEditProbeHeldSink(t)
	sink.unblock()
	state := startHeldEditProbeSpool(t, sink)
	state.absenceBefore = map[string]bool{logical: true}
	state.started = time.Now()
	state.record.FirstCorrect = map[string]Metric{"old_source_absent": unavailable("ms", "not observed")}
	run := &editProbeRuntime{p: &privateRun{Repos: []privateRepo{{Prefix: "owned"}}}, phase: &Phase{}, origin: state.started, options: runOptions{Deadline: time.Second}}
	done := make(chan error, 1)
	go func() {
		_, _, err := run.perform(ctx, state, editor, request{Tool: "edit", Operation: "symbol", Arguments: map[string]any{"operation": "symbol", "target": map[string]any{"symbol": logical}, "match": "old", "replacement": ""}}, "edit", "edit", 0)
		done <- err
	}()
	defer func() {
		unblock()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("edit was not sent")
	}
	req := request{Tool: "read", Operation: "source", ExpectedAbsentSymbol: logical, Arguments: map[string]any{"operation": "source", "target": map[string]any{"symbol": logical}}}
	raw, identity, err := run.perform(ctx, state, prober, req, "oracle:old_source_absent", "probe", 1)
	if _, ok := err.(*editProbeExpectedAbsence); !ok {
		t.Fatalf("pre-ACK disappearance lost: %v", err)
	}
	if err := run.observeProbe(state, editProbeOracle{name: "old_source_absent", call: req}, identity.WriteStarted, raw, identity, err, true); err != nil {
		t.Fatal(err)
	}
	if state.record.FirstCorrect["old_source_absent"].Value == nil {
		t.Fatal("actual early disappearance was gated behind ACK")
	}
	select {
	case <-done:
		t.Fatal("ACK was not held")
	default:
	}
}
