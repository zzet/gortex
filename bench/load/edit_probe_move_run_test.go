package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func completeMovePublicRecord() editProbeRecord {
	record := editProbeRecord{FirstCorrect: make(map[string]Metric)}
	for _, name := range []string{"source", "summary", "editing_context", "search_visible", "text", "callers", "call_chain", "old_source_absent"} {
		record.FirstCorrect[name] = measured(1, "ms")
	}
	for _, name := range []string{"file", "source", "old_source_absent", "source_file_after_move"} {
		record.Readbacks = append(record.Readbacks, editProbeReadback{Kind: name, Correct: true})
	}
	return record
}

func TestMoveCollectorQueriesOriginalFilesAndKeepsASeparate(t *testing.T) {
	refs, statuses := moveAccountingFixture(t)
	var mu sync.Mutex
	var queried []string
	socket := startStub(t, func(frame stubFrame) (any, *rpcError) {
		args, _ := frame.Params["arguments"].(map[string]any)
		options, _ := args["options"].(map[string]any)
		receipt, _ := options["receipt"].(string)
		mu.Lock()
		queried = append(queried, receipt)
		mu.Unlock()
		for _, file := range refs.Files {
			if file.Receipt == receipt {
				return stubContent(statuses[file.Role]), nil
			}
		}
		return stubContent(map[string]any{"found": false}), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	client, err := openMCP(ctx, socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sink, err := os.CreateTemp(t.TempDir(), "move-evidence-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	state := &editProbeState{client: client, sink: sink, record: completeMovePublicRecord()}
	state.startRaw()
	defer state.finishRaw()
	run := &editProbeRuntime{options: runOptions{Deadline: time.Second}, p: &privateRun{Repos: []privateRepo{{Prefix: "fixture"}}}, phase: &Phase{Metrics: map[string]Metric{}}, origin: time.Now(), requireAccounting: true}
	run.collectMoveEvidence(ctx, state, refs, 17)
	if ctx.Err() != nil || !state.record.GraphTerminal || state.record.MoveAccounting == nil || state.record.MoveAccounting.State != "observed_move_windows_checks_pass" || state.record.Receipt != "" || state.record.Accounting.A != nil {
		t.Fatalf("standalone collector borrowed physical timing or failed: %+v %v", state.record, ctx.Err())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(queried) != 2 || queried[0] != refs.Files[0].Receipt || queried[1] != refs.Files[1].Receipt {
		t.Fatal(queried)
	}
}

func TestMoveCollectorCannotBorrowForeignOrPendingRefusal(t *testing.T) {
	refs, statuses := moveAccountingFixture(t)
	file := refs.Files[0]
	row := statuses[file.Role]
	row["direct_reconcile_state"] = "pending_observer"
	if moveOwnedRefusal(row, refs, file) {
		t.Fatal("pending callback treated as terminal")
	}
	row["direct_reconcile_state"] = "unavailable_competing_commit"
	if moveOwnedRefusal(row, refs, file) {
		t.Fatal("missing late read-assisted route treated as irrevocable refusal")
	}
	row["read_assisted_reconcile_state"] = "unavailable_owner_bytes_or_acceptance"
	if !moveOwnedRefusal(row, refs, file) {
		t.Fatal("owned immutable refusal not retained")
	}
	row["operation_id"] = "move-999"
	if moveOwnedRefusal(row, refs, file) {
		t.Fatal("foreign refusal ended collection")
	}
}

func TestMoveBaselinePublicCompletionNeverInventsReceiptOrMeasuredPhases(t *testing.T) {
	refs, _ := moveAccountingFixture(t)
	refs.Files, refs.ReferenceError = nil, "standalone move observation references unavailable"
	state := &editProbeState{record: completeMovePublicRecord()}
	run := &editProbeRuntime{}
	run.collectMoveEvidence(t.Context(), state, refs, 17)
	if state.record.GraphTerminal || state.record.GraphTerminalBasis != "baseline_complete_public_move_facts_no_receipt_proof" || state.record.MoveAccounting == nil || state.record.MoveAccounting.State != "unavailable" || state.record.MoveAccounting.A != nil {
		t.Fatal(state.record)
	}
	state.record.Readbacks[0].Correct = false
	if movePublicFactsComplete(state.record) {
		t.Fatal("incorrect public readback qualified baseline")
	}
	if !moveProbesComplete(state.record) {
		t.Fatal("failed immutable readback erased later probe evidence")
	}
}

func TestMoveRestoreUsesOnePublicBatchForBothOwnedFiles(t *testing.T) {
	root := t.TempDir()
	source, target := filepath.Join(root, "source.go"), filepath.Join(root, "target.go")
	sourceNow, targetNow := "package fixture\nfunc Survives() {}\n", "package fixture\nfunc Moved() {}\n"
	sourceBefore, targetBefore := "package fixture\nfunc Moved() {}\nfunc Survives() {}\n", "package fixture\n"
	if err := os.WriteFile(source, []byte(sourceNow), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(targetNow), 0600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var received []any
	var handlerErr error
	socket := startStub(t, func(frame stubFrame) (any, *rpcError) {
		args, _ := frame.Params["arguments"].(map[string]any)
		changes, _ := args["changes"].([]any)
		mu.Lock()
		defer mu.Unlock()
		received = changes
		for _, raw := range changes {
			change, _ := raw.(map[string]any)
			path, _ := change["path"].(string)
			before, _ := change["old_string"].(string)
			after, _ := change["new_string"].(string)
			var absolute, want string
			switch path {
			case "fixture/source.go":
				absolute, want = source, sourceNow
			case "fixture/target.go":
				absolute, want = target, targetNow
			default:
				handlerErr = errors.New("unowned restore path")
				continue
			}
			if change["op"] != "edit_file" || before != want {
				handlerErr = errors.New("restore lost exact current bytes")
				continue
			}
			if err := os.WriteFile(absolute, []byte(after), 0600); err != nil {
				handlerErr = err
			}
		}
		return stubContent(map[string]any{"status": "committed"}), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	client, err := openMCP(ctx, socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	refs, _ := moveAccountingFixture(t)
	run := &editProbeRuntime{options: runOptions{Deadline: time.Second}, p: &privateRun{Repos: []privateRepo{{Path: root, Prefix: "fixture", Corpus: Corpus{EditDestination: "target.go"}}}}, editors: []*socketClient{client}, plan: editProbePlan{Tool: "refactor.move", File: "source.go"}, original: []byte(sourceBefore), moveOriginal: []byte(targetBefore), requireAccounting: true, phase: &Phase{EditProbe: &editProbeReport{Records: []editProbeRecord{{Move: &refs}}}}}
	if err := run.restore(ctx); err == nil {
		t.Fatal("unknown publication allowed cleanup mutation")
	}
	mu.Lock()
	called := len(received)
	mu.Unlock()
	if called != 0 {
		t.Fatal("pending outcome reached public restore")
	}
	run.phase.EditProbe.Records[0].GraphTerminal = true
	if err := run.restore(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if handlerErr != nil || len(received) != 2 {
		t.Fatal(received, handlerErr)
	}
	actualSource, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	actualTarget, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(actualSource) != sourceBefore || string(actualTarget) != targetBefore {
		t.Fatal("two-file restore lost bytes")
	}
}

// Exercise the public continuation, not just the status helper: no observation
// request may precede the four immediate own-ACK readbacks.
func TestMoveOwnACKReadbacksPrecedeBothOriginalOwnerQueries(t *testing.T) {
	t.Run("correct", func(t *testing.T) { checkMoveOwnACKContinuation(t, false, "direct") })
	t.Run("immutable_bad_readback", func(t *testing.T) { checkMoveOwnACKContinuation(t, true, "direct") })
	t.Run("queued", func(t *testing.T) { checkMoveOwnACKContinuation(t, false, "queued") })
	t.Run("queued_pending_child", func(t *testing.T) { checkMoveOwnACKContinuation(t, false, "pending") })
	t.Run("queued_in_flight_child", func(t *testing.T) { checkMoveOwnACKContinuation(t, false, "stale") })
	t.Run("queued_without_required_accounting", func(t *testing.T) { checkMoveOwnACKContinuation(t, false, "baseline") })
	t.Run("queued_checkout", func(t *testing.T) { checkMoveOwnACKContinuation(t, false, "checkout") })
	t.Run("queued_bad_readback", func(t *testing.T) { checkMoveOwnACKContinuation(t, true, "queued") })
}

func moveQueuedGraphFixture(t *testing.T) (editProbeMoveReferences, map[string]map[string]any) {
	t.Helper()
	refs, rows := moveQueuedFixture(t, "admitted_fast")
	for _, file := range refs.Files {
		row := rows[file.Role]
		receipt, sequence, path := "commit-11", json.Number("7"), "source.go"
		if file.Role == "target" {
			receipt, sequence, path = "commit-12", json.Number("8"), "target.go"
		}
		row["physical_commit_state"] = "observed"
		row["physical_commit_shared_acknowledgement"], row["physical_commit_additive_with_acknowledgement"] = true, false
		row["physical_commit"] = map[string]any{
			"found": true, "receipt": receipt, "commit_seq": sequence, "tool": "move_symbol", "path": path,
			"disk_status": "committed", "new_sha": row["new_sha"], "acknowledgement": row["acknowledgement"],
			"graph_status": "fresh", "graph_status_terminal": true,
		}
	}
	return refs, rows
}

func TestMoveQueuedGraphRequiresBothPhysicalCommits(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		value     any
		parent    bool
	}{
		{"missing child", "physical_commit", nil, true},
		{"unobserved", "physical_commit_state", "missing", true},
		{"foreign ACK", "acknowledgement", map[string]any{"rpc_id": "foreign"}, false},
		{"unshared ACK", "physical_commit_shared_acknowledgement", false, true},
		{"additive", "physical_commit_additive_with_acknowledgement", true, true},
		{"parent error", "error", "failed", true},
		{"truncated", "truncated", true, false},
		{"missing receipt", "receipt", "", false},
		{"duplicate receipt", "receipt", "commit-11", false},
		{"duplicate sequence", "commit_seq", json.Number("7"), false},
		{"foreign blob", "new_sha", "other", false},
		{"foreign path", "path", "other/target.go", false},
		{"unexpected incarnation", "checkout_incarnation", "foreign", false},
		{"foreign checkout", "checkout_id", "other", false},
		{"foreign mutation", "mutation_id", "other", false},
		{"safe to retry", "retry_safe", true, false},
		{"wrong tool", "tool", "edit_file", false},
		{"uncommitted", "disk_status", "failed", false},
		{"nonterminal", "graph_status_terminal", false, false},
		{"terminal stale", "graph_status", "stale", false},
		{"superseded graph", "graph_status", "superseded", false},
		{"failed graph", "graph_status", "failed", false},
		{"malformed proof", "shared_owner_accounting_v1", nil, false},
		{"pending proof", "shared_owner_accounting_v1_availability", map[string]any{"state": "pending"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, rows := moveQueuedGraphFixture(t)
			row := rows["target"]
			if !tc.parent {
				row = row["physical_commit"].(map[string]any)
			}
			row[tc.key] = tc.value
			run := &editProbeRuntime{p: &privateRun{Repos: []privateRepo{{Prefix: "fixture", Corpus: Corpus{EditDestination: "target.go"}}}}, plan: editProbePlan{File: "source.go"}}
			accounting := run.accountingForMoveStatuses(t.Context(), rows, refs, 17)
			if terminal, waiting := run.queuedMoveGraph(rows, accounting, ""); terminal || waiting || editProbeMoveAccountingComplete(accounting) {
				t.Fatalf("invalid evidence credited: %+v", accounting)
			}
		})
	}
}

func TestMoveQueuedGraphRequiresMatchingCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, expected  string
		id, incarnation any
	}{
		{"other pair", "expected", "linked", "first"},
		{"missing source scope", "linked", nil, nil},
		{"other checkout", "linked", "other", "first"},
		{"missing incarnation", "linked", "linked", nil},
		{"malformed incarnation", "linked", "linked", true},
		{"different incarnation", "linked", "linked", "second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, rows := moveQueuedGraphFixture(t)
			source := rows["source"]["physical_commit"].(map[string]any)
			target := rows["target"]["physical_commit"].(map[string]any)
			source["checkout_id"], source["checkout_incarnation"] = tc.id, tc.incarnation
			target["checkout_id"], target["checkout_incarnation"] = "linked", "first"
			run := &editProbeRuntime{p: &privateRun{Repos: []privateRepo{{Prefix: "fixture", Corpus: Corpus{EditDestination: "target.go"}}}}, plan: editProbePlan{File: "source.go"}}
			a := run.accountingForMoveStatuses(t.Context(), rows, refs, 17)
			if a.State != "qualified_queued_ack_write_only" {
				t.Fatalf("fixture failed before checking the checkout: %+v", a)
			}
			if terminal, pending := run.queuedMoveGraph(rows, a, tc.expected); terminal || pending {
				t.Fatal("accepted source from another checkout or incarnation")
			}
		})
	}
}

func TestMoveQueuedGraphRevokesCreditOnRepoll(t *testing.T) {
	refs, rows := moveQueuedGraphFixture(t)
	state := &editProbeState{record: completeMovePublicRecord()}
	// Keep the collector polling after it credits the first pair.
	delete(state.record.FirstCorrect, "source")
	seenSource := false
	socket := startStub(t, func(frame stubFrame) (any, *rpcError) {
		args, _ := frame.Params["arguments"].(map[string]any)
		options, _ := args["options"].(map[string]any)
		for _, file := range refs.Files {
			if options["receipt"] != file.Receipt {
				continue
			}
			if file.Role == "source" {
				state.mu.Lock()
				defer state.mu.Unlock()
				if seenSource {
					if !state.record.GraphTerminal || state.record.GraphTerminalBasis != queuedMoveGraphBasis {
						t.Error("first pair did not establish graph completion")
					}
					state.record.FirstCorrect["source"] = measured(1, "ms")
					rows["source"]["physical_commit"].(map[string]any)["graph_status"] = "superseded"
				}
				seenSource = true
			}
			return stubContent(rows[file.Role]), nil
		}
		return stubContent(map[string]any{"found": false}), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	client, err := openMCP(ctx, socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sink, err := os.CreateTemp(t.TempDir(), "repoll-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	state.client, state.sink = client, sink
	state.startRaw()
	defer state.finishRaw()
	run := &editProbeRuntime{options: runOptions{Deadline: time.Second}, p: &privateRun{Repos: []privateRepo{{Prefix: "fixture", Corpus: Corpus{EditDestination: "target.go"}}}}, plan: editProbePlan{File: "source.go"}, phase: &Phase{Metrics: map[string]Metric{}}, origin: time.Now(), requireAccounting: true}
	run.collectMoveEvidence(ctx, state, refs, 17)
	if ctx.Err() != nil || !moveProbesComplete(state.record) || state.record.GraphTerminal || state.record.GraphTerminalBasis != "" || moveAccountingSufficient(&state.record) {
		t.Fatalf("superseded source kept earlier graph credit: %+v %v", state.record, ctx.Err())
	}
}

func checkMoveOwnACKContinuation(t *testing.T, badReadback bool, route string) {
	t.Helper()
	refs, statuses := moveAccountingFixture(t)
	var pending map[string]any
	if route != "direct" {
		refs, statuses = moveQueuedGraphFixture(t)
	}
	if route == "checkout" {
		for _, row := range statuses {
			child := row["physical_commit"].(map[string]any)
			child["checkout_id"], child["checkout_incarnation"] = "linked", "first"
		}
	}
	if route == "pending" || route == "stale" {
		pending = cloneSharedOwnerModel(t, statuses["target"])
		child := pending["physical_commit"].(map[string]any)
		child["graph_status"], child["graph_status_terminal"] = route, false
	}
	ackBody, _ := moveAckFixture()
	var mu sync.Mutex
	var order []string
	socket := startStub(t, func(frame stubFrame) (any, *rpcError) {
		args, _ := frame.Params["arguments"].(map[string]any)
		operation, _ := args["operation"].(string)
		target, _ := args["target"].(map[string]any)
		options, _ := args["options"].(map[string]any)
		var body any
		key := operation
		if receipt, ok := options["receipt"].(string); ok {
			key = receipt
			for _, file := range refs.Files {
				if file.Receipt == receipt {
					body = stubContent(statuses[file.Role])
					if file.Role == "target" && pending != nil {
						body = stubContent(pending)
						pending = nil
					}
				}
			}
		} else if operation == "file" && target["file"] == "fixture/target.go" {
			key = "destination_file"
			body = stubContent(map[string]any{"path": "fixture/target.go", "content": "package main\nfunc Relocated() int { return Callee() }\n"})
			if badReadback {
				body = stubContent(map[string]any{"path": "fixture/target.go", "content": "package main\n// stale destination\n"})
			}
		} else if operation == "source" && target["symbol"] == "fixture/target.go::Relocated" {
			key = "new_source"
			body = stubContent(map[string]any{"id": "fixture/target.go::Relocated", "name": "Relocated", "file_path": "fixture/target.go", "source": "func Relocated() int { return Callee() }"})
		} else if operation == "source" && target["symbol"] == "fixture/source.go::Relocated" {
			key = "old_source_absent"
			body = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "symbol not found: fixture/source.go::Relocated — did you mean: fixture/target.go::Relocated, fixture/source.go::Callee"}}}
		} else if operation == "file" && target["file"] == "fixture/source.go" {
			key = "source_file"
			body = stubContent(map[string]any{"path": "fixture/source.go", "content": "package main\nfunc Callee() int { return 1 }\n"})
		}
		mu.Lock()
		order = append(order, key)
		mu.Unlock()
		return body, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	client, err := openMCP(ctx, socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sink, err := os.CreateTemp(t.TempDir(), "move-continuation-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	record := completeMovePublicRecord()
	record.Readbacks = nil
	if route == "checkout" {
		record.CheckoutID = "linked"
	}
	started := time.Now().Add(-time.Millisecond)
	step := editProbeStep{Relocated: true, BeforeSymbol: "source.go::Relocated", TargetSymbol: "target.go::Relocated", DestinationFile: "target.go"}
	state := &editProbeState{step: step, client: client, sink: sink, record: record, firstProbeWrite: started.Add(-time.Millisecond), editWrite: started, absenceBefore: map[string]bool{step.BeforeSymbol: true}}
	state.startRaw()
	defer state.finishRaw()
	run := &editProbeRuntime{options: runOptions{Deadline: time.Second}, p: &privateRun{Repos: []privateRepo{{Path: "/owned", Prefix: "fixture", Corpus: Corpus{File: "source.go", EditDestination: "target.go"}}}}, editors: []*socketClient{client}, plan: editProbePlan{Tool: "refactor.move", File: "source.go", Callee: "Callee"}, phase: &Phase{Metrics: map[string]Metric{}}, origin: started, requireAccounting: route != "baseline"}
	ack, err := json.Marshal(stubContent(ackBody))
	if err != nil {
		t.Fatal(err)
	}
	run.finishEditAfterACK(ctx, ctx, state, step, started, ack, wireCallIdentity{ID: 17, Finished: time.Now()}, nil)
	if route != "direct" {
		a := state.record.MoveAccounting
		if !state.record.GraphTerminal || state.record.GraphTerminalBasis != "original_move_files_terminal_physical_commits" || a == nil || a.State != "qualified_queued_ack_write_only" || a.A == nil || len(a.Files) != 2 || len(a.Reasons) == 0 {
			t.Fatalf("queued graph proof or timing limitation lost: terminal=%v basis=%q accounting=%+v errors=%v", state.record.GraphTerminal, state.record.GraphTerminalBasis, a, state.record.Errors)
		}
		for _, f := range a.Files {
			if f.WriteWindowNS == nil || f.Shared != nil || f.D != nil || f.R != nil {
				t.Fatalf("lost file write or borrowed publication window: %+v", f)
			}
		}
	} else if state.record.MoveAccounting == nil || state.record.MoveAccounting.State != "observed_move_windows_checks_pass" {
		t.Fatalf("direct move accounting lost: %+v", state.record.MoveAccounting)
	}
	if badReadback {
		if ctx.Err() != nil || state.record.Outcome != "diagnostic_failure" || len(state.record.Errors) != 1 || state.record.Errors[0] != "immediate file readback incorrect" || state.record.Readbacks[0].Correct || !state.record.GraphTerminal {
			t.Fatalf("immutable failed readback was lost or polled forever: %+v %v", state.record, ctx.Err())
		}
	} else if state.record.Outcome != "complete" || !state.record.GraphTerminal || len(state.record.Errors) != 0 {
		t.Fatalf("continuation: %+v", state.record)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"destination_file", "new_source", "old_source_absent", "source_file", refs.Files[0].Receipt, refs.Files[1].Receipt}
	if route == "pending" || route == "stale" {
		want = append(want, refs.Files[0].Receipt, refs.Files[1].Receipt)
	}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("own-ACK continuation order=%v want=%v", order, want)
	}
}
