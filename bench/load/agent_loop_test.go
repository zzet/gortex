package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func loopReply(t *testing.T, body any) json.RawMessage {
	t.Helper()
	text, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAgentLoopAttribution(t *testing.T) {
	a := loopAgent{target: loopTargetFor("shared", 1), checkout: "linked"}
	file := "quotes/pricing/quote01.go"
	row := map[string]any{"file_path": file, "id": file + "::Quote01", "name": "Quote01", "start_line": 3, "signature": "func Quote01(units int) int"}
	for _, tc := range []struct{ source, want string }{
		{a.target.declaration(1), "correct"},
		{a.target.declaration(0), "stale_source"},
		{`func Label01() string { return "Quote01" }`, "wrong_symbol"},
	} {
		row["source"] = tc.source
		diff := map[string]any{"files": []any{map[string]any{"file_path": file, "symbols": []any{row}}}}
		if got, _ := a.assess("review.diff_context", 1, loopReply(t, diff)); got != tc.want {
			t.Errorf("diff for %q: %s, want %s", tc.source, got, tc.want)
		}
		row["from_line"], row["end_line"] = 3, 3
		if tc.want == "correct" {
			row["end_line"] = 6
		}
		if got, _ := a.assess("read.source", 1, loopReply(t, row)); got != tc.want {
			t.Errorf("source for %q: %s, want %s", tc.source, got, tc.want)
		}
	}
	row["source"], row["end_line"] = a.target.declaration(1), 6
	row["freshness"] = map[string]any{"exact": true, "checkout_id": "other"}
	if got, _ := a.assess("read.source", 1, loopReply(t, row)); got != "wrong_view" {
		t.Fatalf("credited another checkout: %s", got)
	}
}

func TestAgentLoopDisjointPublication(t *testing.T) {
	a := loopAgent{target: loopTargetFor("independent", 0), repo: privateRepo{Prefix: "quotes"}}
	body := map[string]any{"graph_status": "pending", "complete": false, "changed_symbols": []any{}, "barrier_wait_ms": 4, "pending_file_count": 1}
	for _, tc := range []struct {
		files []string
		known bool
	}{
		{nil, false},
		{[]string{"quotes/lane01/quote01.go"}, true},
		{[]string{"lane00/quote00.go"}, false},
		{[]string{"lane01/quote01.go", "lane02/quote02.go"}, false},
		{[]string{"another/lane01/quote01.go"}, false},
	} {
		body["pending_files"] = tc.files
		outcome, fields := a.assess("change.detect", 1, loopReply(t, body))
		if outcome != "publication_pending" {
			t.Fatalf("pending detection classified as %s", outcome)
		}
		ms := a.unrelatedWait(fields, 3*time.Millisecond)
		if (ms != nil) != tc.known || ms != nil && *ms != 7 {
			t.Fatalf("files %v: got %v, known=%t", tc.files, ms, tc.known)
		}
	}
}

func TestAgentLoopSummaryRetainsFailuresAndFirstResponses(t *testing.T) {
	latency := 5.0
	rows := []loopResult{
		{Complete: true, GortexOnly: true, ACK: true, SemanticMS: &latency, Tokens: 120, attempts: []loopAttempt{
			{Try: 1, Outcome: "correct"}, {Try: 1, Outcome: "publication_pending"}, {Try: 2, Outcome: "correct"},
		}},
		{Complete: true, ACK: true, Tokens: 90, Fallbacks: []string{"read.source:wrong_symbol", "change.tests:missing_test"}, attempts: []loopAttempt{{Try: 1, Outcome: "wrong_symbol"}}},
		{Error: "unconfirmed edit", Fallbacks: []string{"edit.file:deadline"}, attempts: []loopAttempt{{Try: 1, Outcome: "deadline"}}},
		{Error: "no verified predecessor"},
	}
	s := summarizeLoops(rows)
	if s.Completed != 2 || *s.GortexOnlyPercent.Value != 25 || *s.FallbackPercent.Value != 50 || s.FallbackReasons["edit.file:deadline"] != 1 || s.WrongSymbols != 1 {
		t.Fatalf("incorrect loop denominator or fallback evidence: %+v", s)
	}
	if *s.TokensPerCompletedLoop.Value != 105 || *s.TokensPerGortexLoop.Value != 120 {
		t.Fatalf("recovered or failed loop put in wrong token denominator: %+v", s)
	}
	if *s.FirstCorrectPercent.Value != 25 || s.FirstPassLoops != 0 || s.Semantic.Count != 1 || s.ACKs != 2 || s.UnrelatedPublication.Value != nil {
		t.Fatalf("retry or missing evidence credited: %+v", s)
	}
	if s := summarizeLoops(rows[2:]); s.TokensPerGortexLoop.Value != nil || s.Semantic.P50.Value != nil {
		t.Fatalf("missing samples reported as measurements: %+v", s)
	}
}

func TestAgentLoopPublishingCheckout(t *testing.T) {
	a := loopAgent{checkout: "linked"}
	refusal := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"view_building: checkout \"linked\" is not fully routed yet"}]}`)
	if got, _ := a.assess("read.source", 1, refusal); got != "view_building" {
		t.Fatalf("missed pending publication: %s", got)
	}
	if got, _ := a.assess("edit.file", 1, refusal); got != "not_admitted:view_building" {
		t.Fatalf("failed to distinguish pre-admission refusal: %s", got)
	}
	fallback := json.RawMessage(`{"_meta":{"freshness":{"requested_view":"worktree:linked","actual_view":"base","exact":false,"fallback_reason":"view_building"}},"content":[{"type":"text","text":"{}"}]}`)
	if got, _ := a.assess("change.detect", 1, fallback); got != "publication_pending" {
		t.Fatalf("treated temporary base substitution as terminal: %s", got)
	}
	a.checkout = "other"
	if got, _ := a.assess("change.detect", 1, fallback); got != "wrong_view" {
		t.Fatalf("allowed another checkout's pending result: %s", got)
	}
}

func TestAgentLoopExactProjectionAndCappedDiff(t *testing.T) {
	a := loopAgent{target: loopTargetFor("shared", 1), checkout: "linked"}
	file := "quotes/pricing/quote01.go"
	row := map[string]any{"file_path": file, "id": file + "::Quote01", "name": "Quote01", "start_line": 3, "from_line": 3, "end_line": 6, "source": a.target.declaration(1)}
	for _, capped := range []bool{false, true} {
		diff := map[string]any{"complete": false, "truncated": capped, "files": []any{map[string]any{"file_path": file, "symbols": []any{row}}}}
		if got, _ := a.assess("review.diff_context", 1, loopReply(t, diff)); got != "correct" {
			t.Fatalf("partial risk walk hid exact source (capped=%t): %s", capped, got)
		}
		if got, _ := a.assess("review.diff_context", 2, loopReply(t, diff)); got != "stale_source" {
			t.Fatalf("stale revision credited (capped=%t): %s", capped, got)
		}
		diff["files"] = []any{}
		if got, _ := a.assess("review.diff_context", 1, loopReply(t, diff)); got != "missing_symbol" {
			t.Fatalf("missing declaration credited (capped=%t): %s", capped, got)
		}
	}
	fresh := map[string]any{"graph_freshness": "pending", "exact": true, "checkout_id": "linked", "file_view": "projected", "readback_exact": true}
	row["freshness"] = fresh
	if got, _ := a.assess("read.source", 1, loopReply(t, row)); got != "correct" {
		t.Fatalf("exact projected source rejected: %s", got)
	}
	fresh["readback_exact"] = false
	if got, _ := a.assess("read.source", 1, loopReply(t, row)); got != "publication_pending" {
		t.Fatalf("unverified projection credited: %s", got)
	}
}

func TestAgentLoopPeerGateWait(t *testing.T) {
	ack := time.Unix(100, 0)
	cell := loopCell{Root: t.TempDir(), Topology: "independent", Loops: []loopResult{
		{Agent: 0, Iteration: 1, pendingACK: ack},
		{Agent: 0, Iteration: 2, pendingACK: ack.Add(4 * time.Second)},
		{Agent: 1, Iteration: 1, attempts: []loopAttempt{
			{Step: "change.impact", Outcome: "view_building", Started: ack.Add(-time.Millisecond), RetryWaitMS: 3},
			{Step: "change.impact", Outcome: "view_building", Started: ack.Add(time.Millisecond), RetryWaitMS: 5},
			{Step: "edit.file", Outcome: "correct"},
			{Step: "read.source", Outcome: "view_building", Started: ack.Add(time.Second), RetryWaitMS: 7},
			{Step: "review.diff_context", Outcome: "correct", exactAt: ack.Add(2 * time.Second)},
		}},
		{Agent: 1, Iteration: 2, attempts: []loopAttempt{
			{Step: "read.editing_context", Outcome: "view_building", Started: ack.Add(3 * time.Second), RetryWaitMS: 11},
			{Step: "change.impact", Outcome: "view_building", Started: ack.Add(5 * time.Second), RetryWaitMS: 13},
		}},
	}}
	if err := cell.recordAttempts(); err != nil {
		t.Fatal(err)
	}
	s := summarizeLoops(cell.Loops)
	if s.UnrelatedPublication.Value == nil || *s.UnrelatedPublication.Value != 18 || s.UnattributedPending != 3 {
		t.Fatalf("misattributed gate delays: %+v", s)
	}
}

func TestAgentLoopDispatcherRefusal(t *testing.T) {
	err := &rpcError{Code: -32002, Data: map[string]any{"outcome": "server_busy"}}
	if loopRPCFailure(err) != "rpc_error" {
		t.Fatal("missing delivery evidence allowed a native edit")
	}
	err.Data["delivery_unknown"] = true
	if loopRPCFailure(err) != "rpc_error" {
		t.Fatal("ambiguous response allowed a native edit")
	}
	err.Data["delivery_unknown"] = false
	if loopRPCFailure(err) != "not_admitted:server_busy" {
		t.Fatal("explicit dispatch refusal did not allow recovery")
	}
}

func TestAgentLoopPrecommitRefusal(t *testing.T) {
	root := t.TempDir()
	repo := privateRepo{Path: filepath.Join(root, "linked")}
	a := loopAgent{repo: repo, target: loopTargetFor("independent", 0), run: &privateRun{Root: root, Repos: []privateRepo{repo}}}
	file := filepath.Join(repo.Path, a.target.file)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(a.target.source(0)), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"edit cancelled before the disk commit — nothing was written and the file is unchanged (disk_status=not_applied, receipt=commit-42): checkout mutation view is stale. Retrying is safe."}]}`)
	outcome, _ := a.assess("edit.file", 1, raw)
	if err := a.native(t.Context(), "edit.file", 1, outcome == "not_applied"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != a.target.source(1) {
		t.Fatalf("refused edit not recovered: %q, %v", got, err)
	}
}

func TestAgentLoopLostEditNeverReplays(t *testing.T) {
	root := t.TempDir()
	a := loopAgent{repo: privateRepo{Path: root}, target: loopTargetFor("independent", 2)}
	file := filepath.Join(root, a.target.file)
	if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rev := range []int{0, 1} {
		if err := os.WriteFile(file, []byte(a.target.source(rev)), 0o600); err != nil {
			t.Fatal(err)
		}
		err := a.native(t.Context(), "edit.file", 1, false)
		if (err == nil) != (rev == 1) {
			t.Fatalf("incorrect resolution of revision %d: %v", rev, err)
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != a.target.source(rev) {
			t.Fatalf("ambiguous write replayed: %q, %v", got, err)
		}
	}
}
