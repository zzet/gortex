package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	toon "github.com/toon-format/toon-go"
)

func editProbeCreateDeleteCorpus(t *testing.T) Corpus {
	t.Helper()
	c := editProbeWriteCorpus(t, "go")
	c.EditTool, c.EditSender = "edit.file", editProbeCreateDelete
	return c
}

func TestEditProbeCreateDeletePairsUseOwnedNewFilesAndExactAbsence(t *testing.T) {
	c := editProbeCreateDeleteCorpus(t)
	plan, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	reference, err := makeEditProbePlan(editProbeCorpus(), 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	for i, step := range plan.Steps {
		creator := plan.Steps[i-i%2]
		file := "gortex_edit_probe_" + creator.Marker + ".go"
		if step.DueNS != reference.Steps[i].DueNS || step.File != file || step.Request.Tool != "native" || step.Request.Arguments["path"] != file || step.MutationID != "" {
			t.Fatalf("lifecycle step does not own its new file: %+v", step)
		}
		names := map[string]bool{}
		for _, oracle := range editProbeOracles(c, step) {
			names[oracle.name] = true
		}
		if i%2 == 0 {
			if step.Sender != "create_file" || step.After != nil || step.Deleted || step.BeforeSymbol != "" || step.Request.Arguments["content"] != "package sample\n"+strings.ReplaceAll(c.EditTemplate, "{{marker}}", step.Marker) || len(names) != 7 {
				t.Fatalf("create step: %+v %v", step, names)
			}
			continue
		}
		if step.Sender != "delete_file" || step.After == nil || *step.After != i-1 || step.AfterEvent != "first_correct" || !step.Deleted || step.BeforeSymbol != file+"::"+creator.Marker || len(names) != 4 || !names["source"] || !names["search_visible"] || !names["text"] || !names["callers"] {
			t.Fatalf("delete step must prove exact absence of its own pair's file: %+v %v", step, names)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
		t.Fatal(err)
	}
	run := newEditProbeNativeRun(t, ctx, c, plan, dir, 2)
	created := filepath.Join(dir, plan.Steps[0].File)
	for i, step := range plan.Steps[:2] {
		run.activate(ctx, step)
		awaitEditProbeFirstProbe(t, run.states[i])
		run.doEdit(ctx, step)
		record := run.states[i].record
		if record.Outcome != "complete" || len(record.Errors) != 0 || record.Ack.Value != nil || record.Accounting.State != "not_applicable_native_write" || record.NativeWrite == nil || record.NativeWrite.Window.Value == nil {
			t.Fatalf("%s did not complete: %+v", step.Sender, record)
		}
		if _, err := os.Stat(created); (err == nil) != (i == 0) {
			t.Fatalf("%s left the created file in the wrong state: %v", step.Sender, err)
		}
	}
	create, remove := run.states[0].record, run.states[1].record
	if create.NativeWrite.Before != nil || create.NativeWrite.Written == nil || create.Readback.Value == nil {
		t.Fatalf("create window: %+v", create)
	}
	if remove.NativeWrite.Before == nil || remove.NativeWrite.Written != nil || remove.Readback.Value != nil || remove.Readback.Reason != "a deleted file has no readback to gate" || len(remove.Readbacks) != 1 || remove.Readbacks[0].ExpectedOutcome != "symbol_absent" || !remove.Readbacks[0].ObservationOnly || remove.ExpectedRefusals == 0 {
		t.Fatalf("delete was not proved by exact absence: %+v", remove)
	}
	if err := run.restore(ctx); err != nil || run.phase.EditProbe.RestoreMS.Value != nil || run.phase.EditProbe.RestoreMS.Reason != "every created file was deleted by its own pair" {
		t.Fatalf("restore after complete pairs: %v %+v", err, run.phase.EditProbe.RestoreMS)
	}
}

// A delete activates at its own due time, which can come before its create's
// file is visible. Its search, text and caller probes then answer "absent";
// those answers precede the delete's dependency and must not count as the
// marker seen before its own edit.
func TestEditProbeDeleteActivatedBeforeItsCreateCompletes(t *testing.T) {
	c := editProbeCreateDeleteCorpus(t)
	plan, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
		t.Fatal(err)
	}
	run := newEditProbeNativeRun(t, ctx, c, plan, dir, 2)
	run.activate(ctx, plan.Steps[0])
	run.activate(ctx, plan.Steps[1])
	awaitEditProbeFirstProbe(t, run.states[0])
	// Two source answers mean every delete oracle has answered at least once
	// while the created file did not exist yet.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		run.states[1].mu.Lock()
		answered := run.states[1].record.ProbeErrors >= 2
		run.states[1].mu.Unlock()
		if answered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("delete probes never answered before the create")
		}
	}
	for i, step := range plan.Steps[:2] {
		run.doEdit(ctx, step)
		if record := run.states[i].record; record.Outcome != "complete" || len(record.Errors) != 0 {
			t.Fatalf("%s did not complete: %+v", step.Sender, record)
		}
	}
}

func TestEditProbeTOONNativeDeleteReservesPostWriteOracleBudget(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		name := "complete"
		if truncated {
			name = "truncated"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			var dispatch sync.WaitGroup
			defer func() { cancel(); dispatch.Wait() }()

			c := editProbeCreateDeleteCorpus(t)
			c.EditOutput = "toon"
			plan, err := makeEditProbePlan(c, 42, 100)
			if err != nil {
				t.Fatal(err)
			}
			create, remove := plan.Steps[0], plan.Steps[1]
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
				t.Fatal(err)
			}
			created := filepath.Join(dir, create.File)
			disk := editProbeDiskStub(t, c, dir)
			var creatorWaiting, allowCreate atomic.Bool
			var beforePolls, afterPolls atomic.Int64
			padding := strings.Repeat("x", 16<<10)
			run := newEditProbeStubRun(t, ctx, c, plan, dir, 2, func(frame stubFrame) (any, *rpcError) {
				reply, rpcErr := disk(frame)
				args, _ := frame.Params["arguments"].(map[string]any)
				output, _ := args["output"].(map[string]any)
				envelope := reply.(map[string]any)
				if rpcErr != nil || envelope["isError"] == true || output["format"] != "toon" {
					return reply, rpcErr
				}
				text := envelope["content"].([]any)[0].(map[string]any)["text"].(string)
				var body map[string]any
				if err := json.Unmarshal([]byte(text), &body); err != nil {
					t.Error(err)
					return reply, nil
				}
				if frame.Params["name"] == "search" && args["operation"] == "symbols" {
					_, err := os.Stat(created)
					switch {
					case frame.Connection == 2 && !allowCreate.Load():
						if err == nil {
							creatorWaiting.Store(true)
						}
						body["results"], body["total"] = []any{}, 0
					case frame.Connection == 3 && err == nil:
						// A stale pre-delete search can look like complete absence.
						beforePolls.Add(1)
						body["results"], body["total"], body["padding"] = []any{}, 0, padding
					case frame.Connection == 3:
						afterPolls.Add(1)
						if truncated {
							body["truncated"], body["padding"] = true, padding
						}
					}
				}
				wire, err := toon.Marshal(body)
				if err != nil {
					t.Error(err)
					return reply, nil
				}
				return outputWire(string(wire), nil), nil
			})
			state := run.states[1]
			state.rawLimit = 512 << 10
			run.activate(ctx, create)
			awaitEditProbeFirstProbe(t, run.states[0])
			dispatch.Go(func() { run.doEdit(ctx, create) })
			for !creatorWaiting.Load() {
				if waitContext(ctx, editProbePeriod) != nil {
					t.Fatal("create did not reach its held search witness")
				}
			}
			run.activate(ctx, remove)
			awaitEditProbeFirstProbe(t, state)
			dispatch.Go(func() { run.doEdit(ctx, remove) })

			// A paused search plateaus even while the predecessor still needs
			// its own search witness and the created file remains present.
			for last, steady := int64(0), 0; steady < 5; {
				if waitContext(ctx, editProbePeriod) != nil {
					t.Fatal("pre-delete search did not plateau")
				}
				current := beforePolls.Load()
				if current >= 2 && current == last {
					steady++
				} else {
					steady = 0
				}
				last = current
			}
			if _, err := os.Stat(created); err != nil {
				t.Fatalf("delete escaped the create dependency: %v", err)
			}
			state.mu.Lock()
			earlySearch := state.record.FirstCorrect["search_visible"]
			state.mu.Unlock()
			if earlySearch.Value != nil {
				t.Fatalf("pre-write absence was scored: %v", earlySearch)
			}
			allowCreate.Store(true)
			dispatch.Wait()
			state.finishRaw()

			if outcome := run.states[0].record.Outcome; outcome != "complete" {
				t.Fatalf("create outcome = %s, errors = %v", outcome, run.states[0].record.Errors)
			}
			search := state.record.FirstCorrect["search_visible"]
			if !truncated && (state.record.Outcome != "complete" || search.Value == nil) {
				t.Fatalf("post-write search was lost: %v, errors = %v", search, state.record.Errors)
			}
			if truncated && (state.record.Outcome != "diagnostic_failure" || search.Value != nil || search.Reason != editProbeOracleBudgetReason) {
				t.Fatalf("truncated post-write search gave wrong verdict: %v, outcome = %s", search, state.record.Outcome)
			}
			if !truncated {
				writeEnd := *state.record.NativeWrite.EndNS - *state.record.StartedNS
				if *search.Value < float64(writeEnd)/float64(time.Millisecond) {
					t.Fatalf("search first-correct %.3f ms preceded delete end %s", *search.Value, time.Duration(writeEnd))
				}
			}
			if state.record.FirstCorrect["source"].Value == nil || state.sinkErr != nil || state.rawBytes >= state.rawCap() || beforePolls.Load() < 2 || afterPolls.Load() == 0 {
				t.Fatalf("phase evidence failed: before=%d after=%d source=%v spool=%v", beforePolls.Load(), afterPolls.Load(), state.record.FirstCorrect["source"], state.sinkErr)
			}
			spool := state.sink.(*editProbeHeldSink).data.String()
			pause := strings.Index(spool, `"event":"oracle_budget_paused"`)
			write := strings.Index(spool, `"event":"native_write"`)
			stop := strings.Index(spool, `"event":"oracle_budget_reached"`)
			if pause < 0 || write <= pause || !strings.Contains(spool, `"phase":"pre_write"`) ||
				truncated && (stop <= write || !strings.Contains(spool, `"phase":"post_write"`)) || !truncated && stop >= 0 {
				t.Fatalf("expected pre-write pause and conditional post-write stop: pause=%d write=%d stop=%d", pause, write, stop)
			}
		})
	}
}

// A probe can enumerate the created file just before the native delete
// removes it. Its later read must observe absence, not invent a fixture IO
// failure. Prove presence first and force that exact ordering without sleeps.
func TestEditProbeDiskSnapshotFollowsCreateThenConcurrentDelete(t *testing.T) {
	c := editProbeCreateDeleteCorpus(t)
	plan, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(dir, plan.Steps[0].File)
	removeOnRead := false
	var reported []error
	handle := editProbeDiskRepliesWithReadFile(c, dir, func(err error) { reported = append(reported, err) }, func(path string) ([]byte, error) {
		if path == created && removeOnRead {
			removeOnRead = false
			if err := os.Remove(path); err != nil {
				return nil, err
			}
		}
		return os.ReadFile(path)
	})
	invoke := func(oracle editProbeOracle) json.RawMessage {
		t.Helper()
		answer, rpcErr := handle(stubFrame{Method: "tools/call", Params: map[string]any{"name": oracle.call.Tool, "arguments": oracle.call.Arguments}})
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		raw, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if _, found := editProbeExactNotFound(invoke(editProbeOracles(c, plan.Steps[0])[0]), "fixture/"+plan.Steps[1].BeforeSymbol); !found {
		t.Fatal("not-yet-created file was not exactly absent")
	}
	content := plan.Steps[0].Request.Arguments["content"].(string)
	if err := os.WriteFile(created, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	callee := c.Symbol[strings.LastIndex(c.Symbol, "::")+2:]
	for _, oracle := range editProbeOracles(c, plan.Steps[0]) {
		body, err := decodeEditProbeResult(invoke(oracle))
		if err != nil || !editProbeCorrect(oracle.name, body, c, plan.Steps[0], callee) {
			t.Fatalf("create presence was not proved by %s: %v %+v", oracle.name, err, body)
		}
	}
	removeOnRead = true
	for _, oracle := range editProbeOracles(c, plan.Steps[1]) {
		raw := invoke(oracle)
		if oracle.name == "source" {
			if _, found := editProbeExactNotFound(raw, "fixture/"+plan.Steps[1].BeforeSymbol); !found {
				t.Fatal("deleted file lacks its exact not-found identity")
			}
			continue
		}
		body, err := decodeEditProbeResult(raw)
		if err != nil || !editProbeCorrect(oracle.name, body, c, plan.Steps[1], callee) {
			t.Fatalf("delete absence was not proved by %s: %v %+v", oracle.name, err, body)
		}
	}
	if removeOnRead {
		t.Fatal("delete did not occur between enumeration and read")
	}
	if _, err := os.Stat(created); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created file remains after causal delete: %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("causal disappearance was reported as a fixture failure: %v", reported)
	}
}

func TestEditProbeDiskSnapshotKeepsOtherReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		err             error
	}{
		{"snapshot_permission", "summary", os.ErrPermission},
		{"direct_file_missing", "file", os.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := editProbeCreateDeleteCorpus(t)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
				t.Fatal(err)
			}
			var reported []error
			handle := editProbeDiskRepliesWithReadFile(c, dir, func(err error) { reported = append(reported, err) }, func(path string) ([]byte, error) {
				return nil, &os.PathError{Op: "open", Path: path, Err: tc.err}
			})
			_, rpcErr := handle(stubFrame{Method: "tools/call", Params: map[string]any{"name": "read", "arguments": map[string]any{"operation": tc.operation, "target": map[string]any{"file": c.File}}}})
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
			if len(reported) == 0 {
				t.Fatal("fixture read failure was silently accepted")
			}
			for _, err := range reported {
				if !errors.Is(err, tc.err) {
					t.Fatalf("wrong retained read failure: %v", err)
				}
			}
		})
	}
}

func TestEditProbeCreatedFilesRestoredByOneTimedBatch(t *testing.T) {
	c := editProbeCreateDeleteCorpus(t)
	plan, err := makeEditProbePlan(c, 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
		t.Fatal(err)
	}
	run := newEditProbeNativeRun(t, ctx, c, plan, dir, 2)
	run.activate(ctx, plan.Steps[0])
	awaitEditProbeFirstProbe(t, run.states[0])
	run.doEdit(ctx, plan.Steps[0])
	// A create whose probes did not all become first-correct never admits
	// its delete; the created file stays for the restore batch.
	run.states[0].mu.Lock()
	run.states[0].record.Outcome = "product_deadline"
	run.states[0].mu.Unlock()
	run.activate(ctx, plan.Steps[1])
	run.doEdit(ctx, plan.Steps[1])
	remove := run.states[1].record
	created := filepath.Join(dir, plan.Steps[0].File)
	if remove.Outcome != "diagnostic_failure" || !slices.Contains(remove.Errors, "native write dependency failed: ordinal 0 did not complete every first-correct probe") || remove.NativeWrite.StartNS != nil {
		t.Fatalf("delete ran without its create: %+v", remove)
	}
	if _, err := os.Stat(created); err != nil {
		t.Fatal("delete removed a file whose create was unproved")
	}
	if err := run.restore(ctx); err != nil || run.phase.EditProbe.RestoreMS.Value == nil {
		t.Fatalf("restore did not remove the created file in one timed batch: %v", err)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatal("created file remains after restore")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, c.File)); string(data) != c.EditInitialContent {
		t.Fatal("restore changed the fixture")
	}

	for name, mutate := range map[string]func(*Corpus){
		"typescript": func(c *Corpus) {
			*c = editProbeWriteCorpus(t, "typescript")
			c.EditTool, c.EditSender = "edit.file", editProbeCreateDelete
		},
		"nested_fixture": func(c *Corpus) { c.File, c.Symbol = "pkg/sample.go", "pkg/sample.go::Example" },
		"compact":        func(c *Corpus) { c.EditOutput = "compact" },
		"no_fixture":     func(c *Corpus) { c.EditInitialContent = "" },
	} {
		bad := editProbeCreateDeleteCorpus(t)
		mutate(&bad)
		if _, err := makeEditProbePlan(bad, 42, 100); err == nil {
			t.Errorf("%s: create/delete planned", name)
		} else if name == "typescript" && !strings.Contains(err.Error(), "not implemented") {
			t.Errorf("TypeScript create/delete is a gap, not inapplicable: %v", err)
		}
	}
	if _, err := makeEditProbePlan(c, 42, 1); err == nil {
		t.Error("create/delete one-edit diagnostic planned")
	}
}

func TestEditProbeHotFilePairsShareDueAndFixedEditors(t *testing.T) {
	single, err := makeEditProbePlan(editProbeCorpus(), 42, 100)
	if err != nil {
		t.Fatal(err)
	}
	hot := editProbeCorpus()
	hot.EditSender = editProbeHotFile
	plan, err := makeEditProbeTrafficPlan(hot, 42, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Editors != 2 || plan.Sender != editProbeHotFile || plan.SessionModel != editProbeFixedEditorModel || len(plan.Steps) != 100 {
		t.Fatalf("hot-file plan identity: %+v", plan)
	}
	for k := range 50 {
		a, b := plan.Steps[2*k], plan.Steps[2*k+1]
		if a.DueNS != b.DueNS || a.DueNS != single.Steps[k].DueNS || a.Editor != 0 || b.Editor != 1 || a.Sender != "" || b.Sender != "" || a.MutationID == "" || b.MutationID == "" || a.Marker == b.Marker {
			t.Fatalf("hot-file pair %d is not two MCP edits at one due time: %+v %+v", k, a, b)
		}
	}
	write := editProbeWriteCorpus(t, "go")
	write.EditSender = editProbeHotFile
	symbol := editProbeSymbolCorpus(t, "go")
	symbol.EditSender = editProbeHotFile
	rename := editProbeRenameCorpus(t, "go", 100)
	rename.EditTool, rename.EditSender = "edit.file", editProbeHotFile
	for name, build := range map[string]func() (editProbePlan, error){
		"one_editor":    func() (editProbePlan, error) { return makeEditProbePlan(hot, 42, 100) },
		"three_editors": func() (editProbePlan, error) { return makeEditProbeTrafficPlan(hot, 42, 100, 3) },
		"symbol_tool":   func() (editProbePlan, error) { return makeEditProbeTrafficPlan(symbol, 42, 100, 2) },
		"rename":        func() (editProbePlan, error) { return makeEditProbeTrafficPlan(rename, 42, 100, 2) },
		"write_tool":    func() (editProbePlan, error) { return makeEditProbeTrafficPlan(write, 42, 100, 2) },
	} {
		if _, err := build(); err == nil {
			t.Errorf("%s: hot file planned", name)
		}
	}
}
