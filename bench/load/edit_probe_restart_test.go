package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type editProbeFakeRestarter struct {
	mu       sync.Mutex
	calls    []string
	startErr error
	onKill   func()
	onStart  func()
}

func (f *editProbeFakeRestarter) kill() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "kill")
	if f.onKill != nil {
		f.onKill()
	}
	return nil
}

func (f *editProbeFakeRestarter) start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "start")
	if f.onStart != nil {
		f.onStart()
	}
	return f.startErr
}

// The edit splices the fixture on disk and, unless its receipt is already
// terminal, holds its ACK until the restart, as a daemon waiting on the
// receipt would. Status by mutation_id reads committed and pending (or
// terminal) before the kill and is unknown to the restarted daemon. The stub
// does not check which session a frame came on: a frame sent before the kill
// can be handled after the restart, and a closed pre-kill client refuses calls
// (client.go). requireFreshSessions checks the sessions the probe holds.
func editProbeRestartStub(t *testing.T, c Corpus, dir string, terminal bool, restarted *atomic.Bool) func(stubFrame) (any, *rpcError) {
	disk := editProbeDiskStub(t, c, dir)
	var committed atomic.Bool
	return func(frame stubFrame) (any, *rpcError) {
		args, _ := frame.Params["arguments"].(map[string]any)
		switch {
		case frame.Method == "resources/read":
			return map[string]any{"contents": []any{map[string]any{"type": "text", "text": `{"total_nodes":1}`}}}, nil
		case frame.Params["name"] == "edit" && args["operation"] == "file":
			path := filepath.Join(dir, c.File)
			data, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(path, []byte(strings.Replace(string(data), args["match"].(string), args["replacement"].(string), 1)), 0o600)
			}
			if err != nil {
				t.Error(err)
			}
			committed.Store(true)
			for deadline := time.Now().Add(2 * time.Second); !terminal && !restarted.Load() && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			return stubContent(map[string]any{"mutation_receipt": "receipt-1", "graph_status": "fresh"}), nil
		case frame.Params["name"] == "change":
			options, _ := args["options"].(map[string]any)
			id, _ := options["mutation_id"].(string)
			if restarted.Load() || !committed.Load() || id == "" {
				return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "no mutation recorded for mutation_id " + id}}}, nil
			}
			graph := "pending"
			if terminal {
				graph = "fresh"
			}
			return stubContent(map[string]any{"found": true, "receipt": "receipt-1", "mutation_id": id, "disk_status": "committed", "graph_status": graph, "graph_status_terminal": terminal}), nil
		}
		return disk(frame)
	}
}

func runEditProbeRestartCell(t *testing.T, terminal bool, startErr error) (*editProbeRuntime, *editProbeFakeRestarter, []*socketClient) {
	t.Helper()
	c := editProbeCorpus()
	c.EditSender = editProbeRestart
	plan, err := makeEditProbePlan(c, 42, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, c.File), []byte("package sample\n\nfunc Example() int { return 1 }\n\n"+c.EditAnchor+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var restarted atomic.Bool
	run := newEditProbeStubRun(t, ctx, c, plan, dir, 1, editProbeRestartStub(t, c, dir, terminal, &restarted))
	// The kill takes every session opened before it down with the daemon.
	before := []*socketClient{run.editors[0], run.states[0].client}
	fake := &editProbeFakeRestarter{startErr: startErr, onStart: func() { restarted.Store(true) }, onKill: func() {
		for _, client := range before {
			_ = client.Close()
		}
	}}
	run.restarter = fake
	run.activate(ctx, plan.Steps[0])
	awaitEditProbeFirstProbe(t, run.states[0])
	run.doEdit(ctx, plan.Steps[0])
	t.Cleanup(func() {
		for _, client := range run.restarted {
			_ = client.Close()
		}
	})
	return run, fake, before
}

// requireFreshSessions checks that after a successful restart the probe's
// editor and prober are sessions opened after the kill, none of before.
func requireFreshSessions(t *testing.T, run *editProbeRuntime, before []*socketClient) {
	t.Helper()
	if slices.Contains(before, run.editors[0]) || slices.Contains(before, run.states[0].client) {
		t.Fatal("a session opened before the kill is still in use after the restart")
	}
}

func TestEditProbeRestartReopensSessionsAndNeverReusesPreKillAnswers(t *testing.T) {
	run, fake, before := runEditProbeRestartCell(t, false, nil)
	record := run.states[0].record
	restart := record.Restart
	if record.Outcome != "complete" || len(record.Errors) != 0 || restart == nil || !restart.PendingBeforeKill || restart.Qualification != "" || !reflect.DeepEqual(fake.calls, []string{"kill", "start"}) {
		t.Fatalf("restart cell did not complete after a pending kill: %+v %+v %v", record, restart, fake.calls)
	}
	beforeStatus, err := decodeEditProbeResult(restart.StatusBeforeKill)
	if err != nil || beforeStatus["disk_status"] != "committed" || beforeStatus["receipt"] != record.Receipt {
		t.Fatalf("restart did not retain its committed receipt status: %s (%v)", restart.StatusBeforeKill, err)
	}
	if restart.KillNS == nil || restart.ReadyNS == nil || *restart.ReadyNS < *restart.KillNS || restart.Downtime.Value == nil || !strings.Contains(restart.StatusAfterError, "no mutation recorded") || len(restart.StatusAfterRestart) == 0 || !restart.DiskHasMarker {
		t.Fatalf("restart evidence missing: %+v", restart)
	}
	// The daemon was killed while the edit's ACK was outstanding: no ACK time,
	// the receipt comes from the committed status, and the abandoned call is
	// censored rather than a workload error.
	if record.Ack.Value != nil || record.Ack.Reason != "the daemon was killed while this edit's ACK was outstanding" || record.Receipt != "receipt-1" || record.Readback.Value == nil || record.Accounting.State != "not_applicable_restart" || record.Derived.Value != nil {
		t.Fatalf("restart record timings: %+v", record)
	}
	var edits []string
	for _, attempt := range run.phase.Attempts {
		if attempt.Role == "workload" {
			edits = append(edits, attempt.Outcome)
		}
	}
	if !reflect.DeepEqual(edits, []string{"phase_censored"}) {
		t.Fatalf("abandoned edit call reported as %v", edits)
	}
	for name, lap := range record.PhasesMS {
		if lap.Value != nil {
			t.Fatal("restart invented a phase for the interrupted receipt", name)
		}
	}
	for name, value := range record.FirstCorrect {
		fromReady := restart.FromReady[name]
		if _, kept := restart.BeforeKill[name]; !kept || value.Value == nil || fromReady.Value == nil || *fromReady.Value < 0 {
			t.Fatalf("%s first-correct is not a post-restart answer: %+v %+v", name, value, fromReady)
		}
	}
	requireFreshSessions(t, run, before)
	if len(run.restarted) != 2 {
		t.Fatal("restart did not reopen the editor and prober sessions")
	}
	// The killed daemon's committed write is on disk, so restore proceeds.
	run.phase.EditProbe.Records = []editProbeRecord{record}
	if err := run.restore(t.Context()); err != nil || run.phase.EditProbe.RestoreMS.Value == nil {
		t.Fatalf("restore after restart: %v", err)
	}
}

// After the workload the run-level receipt is taken on the reopened editor:
// the scenario's first session died with the killed daemon.
func TestEditProbeRestartClosingReceiptUsesTheReopenedEditor(t *testing.T) {
	run, _, before := runEditProbeRestartCell(t, false, nil)
	requireFreshSessions(t, run, before)
	dead := &Phase{}
	captureReceipt(t.Context(), run.p, before[0], dead)
	if len(dead.Stats) != 0 || len(dead.Errors) != 1 || !strings.HasPrefix(dead.Errors[0], "stats receipt: ") {
		t.Fatalf("the pre-kill editor still answered: %v", dead.Errors)
	}
	run.phase.editProbeRuntime = run
	captureReceipt(t.Context(), run.p, editProbeReceiptClient(run.phase, before[:1]), run.phase)
	if len(run.phase.Errors) != 0 || len(run.phase.Stats) != 1 || len(run.phase.Status) != 1 {
		t.Fatalf("closing receipt after the restart: %v", run.phase.Errors)
	}
}

func TestEditProbeRestartRequiresObservedPendingReceipt(t *testing.T) {
	run, fake, before := runEditProbeRestartCell(t, true, nil)
	record := run.states[0].record
	if record.Outcome != "diagnostic_failure" || record.Restart.Qualification != "receipt terminal before kill" || !slices.Contains(record.Errors, "receipt terminal before kill") || len(fake.calls) != 2 {
		t.Fatalf("terminal receipt passed as a restart: %+v", record)
	}
	requireFreshSessions(t, run, before) // the daemon restarted; only the receipt was terminal

	run, _, before = runEditProbeRestartCell(t, false, errors.New("socket never came back"))
	record = run.states[0].record
	if record.Outcome != "diagnostic_failure" || record.Restart.ReadyNS != nil || record.Restart.Downtime.Value != nil || run.editors[0] != before[0] || len(run.restarted) != 0 {
		t.Fatalf("failed restart reported as measured: %+v", record.Restart)
	}
	for name, value := range record.Restart.FromReady {
		if value.Value != nil || value.Reason != "daemon not restarted" {
			t.Fatalf("%s invented a time from a restart that never became ready", name)
		}
	}

	c := editProbeCorpus()
	c.EditSender = editProbeRestart
	toon, write, rename := c, editProbeWriteCorpus(t, "go"), editProbeRenameCorpus(t, "go", 1)
	toon.EditOutput = "toon"
	write.EditSender = editProbeRestart
	rename.EditTool, rename.EditSender = "edit.file", editProbeRestart
	for name, build := range map[string]func() (editProbePlan, error){
		"hundred_edits": func() (editProbePlan, error) { return makeEditProbePlan(c, 42, 100) },
		"readers": func() (editProbePlan, error) {
			return planEditProbe(c, runOptions{Seed: 42, EditCount: 1, Editors: 1, Agents: 1})
		},
		"toon":       func() (editProbePlan, error) { return makeEditProbePlan(toon, 42, 1) },
		"write_tool": func() (editProbePlan, error) { return makeEditProbePlan(write, 42, 1) },
		"rename":     func() (editProbePlan, error) { return makeEditProbePlan(rename, 42, 1) },
	} {
		if _, err := build(); err == nil {
			t.Errorf("%s: restart cell planned", name)
		}
	}
}

// A typed checkout refusal that LOAD does not re-send, because no re-send
// could be answered before the deadline, ends the restart cell's record as it
// ends any edit's: on the product's refusal, as a product deadline named by
// the refusal code. Nothing was committed, so the daemon is never killed.
func TestEditProbeRestartEndsOnADeclinedCheckoutRefusal(t *testing.T) {
	c := editProbeCorpus()
	c.EditSender = editProbeRestart
	plan, err := makeEditProbePlan(c, 42, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, c.File), []byte("package sample\n\nfunc Example() int { return 1 }\n\n"+c.EditAnchor+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var restarted atomic.Bool
	base := editProbeRestartStub(t, c, dir, false, &restarted)
	refusal := `view_building: checkout "primary" is not fully routed yet`
	run := newEditProbeStubRun(t, ctx, c, plan, dir, 1, func(frame stubFrame) (any, *rpcError) {
		if args, _ := frame.Params["arguments"].(map[string]any); frame.Params["name"] == "edit" && args["operation"] == "file" {
			return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": refusal}}}, nil
		}
		return base(frame)
	})
	fake := &editProbeFakeRestarter{onStart: func() { restarted.Store(true) }}
	run.restarter = fake
	run.activate(ctx, plan.Steps[0])
	awaitEditProbeFirstProbe(t, run.states[0])
	run.doEdit(ctx, plan.Steps[0])
	record := run.states[0].record
	if record.Outcome != "product_deadline" || record.DeadlineReason != "view_building" || !slices.Equal(record.Errors, []string{"RPC -32000: " + refusal}) {
		t.Fatalf("restart record did not end on the declined refusal: %q %q %q", record.Outcome, record.DeadlineReason, record.Errors)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("daemon restarted without a committed edit: %v", fake.calls)
	}
}
