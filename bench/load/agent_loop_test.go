package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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

func loopRefusal(t *testing.T, message string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": message}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAgentLoopRecoversWithoutHidingFirstResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := loopTargetFor("independent", 0)
		file, test := "quotes/"+target.file, "quotes/"+target.test
		id := file + "::Quote00"
		caller := map[string]any{"file_path": test, "id": test + "::TestQuote00"}
		symbol := map[string]any{"id": id, "name": target.name, "file_path": file, "start_line": 3, "from_line": 3, "end_line": 6, "source": target.declaration(1)}
		stale := map[string]any{"id": id, "name": target.name, "file_path": file, "start_line": 3, "from_line": 3, "end_line": 3, "source": target.declaration(0)}
		replies := []json.RawMessage{
			json.RawMessage(`{"content":[{"type":"text","text":"1. Quote00  function | ID:   quotes/lane00/quote00.go::Quote00"}]}`),
			nil, // busy read
			loopReply(t, map[string]any{"defines": []any{symbol}}),
			loopReply(t, map[string]any{"by_depth": map[string]any{"1": []any{caller}}}),
			loopRefusal(t, refusalRetryRouteMoved),
			loopRefusal(t, refusalRetryNotRouted),
			nil, // busy edit
			loopReply(t, map[string]any{"path": file, "status": "applied", "replacements": 1, "disk_status": "committed", "freshness": map[string]any{"exact": true, "checkout_id": refusalRetryCheckout}}),
			loopReply(t, stale),
			loopReply(t, symbol),
			loopReply(t, map[string]any{"scope": "unstaged", "changed_files": []string{target.file}, "changed_symbols": []any{symbol}}),
			loopReply(t, map[string]any{"test_targets": []any{map[string]any{"file": test, "functions": []string{"TestQuote00"}}}}),
			loopReply(t, map[string]any{"files": []any{map[string]any{"file_path": file, "symbols": []any{symbol}}}}),
		}
		client := &scriptedEditCaller{reply: func(ctx context.Context, n int) (json.RawMessage, error) {
			time.Sleep(10 * time.Millisecond)
			if replies[n] == nil {
				return nil, &rpcError{Code: -32002, Data: map[string]any{"outcome": "server_busy", "delivery_unknown": false}}
			}
			return replies[n], nil
		}}
		a := loopAgent{client: client, target: target, checkout: refusalRetryCheckout, repo: privateRepo{Prefix: "quotes"}, opts: loopOptions{Deadline: 2 * time.Second, Poll: 50 * time.Millisecond}}
		rows := make([]loopResult, 1)
		a.develop(t.Context(), rows)
		r, s := rows[0], summarizeLoops(rows)
		if !r.GortexOnly || r.FirstPass || s.Steps != 8 || s.FirstCorrect != 5 || s.EditResends != 3 || s.ReadResends != 1 || s.OnlyAfterResend != 1 || s.ResendRecoveries != 1 {
			t.Fatalf("recovered steps incorrectly scored: %+v, %+v", r, s)
		}
		if s.RouteRefusals != 1 || s.RouteEdits != 1 || s.RouteResent != 1 || s.RouteRecovered != 1 || s.ResendExhausted != 0 {
			t.Fatalf("lost route recovery: %+v", s)
		}
		if r.SourceTries != 2 || r.SourceRPCMS != 20 || r.SourceWaitMS != 50 || r.SemanticMS == nil || *r.SemanticMS != 70 || s.Censored != 0 {
			t.Fatalf("stale source or resend delay credited: %+v", r)
		}
	})
}

func TestAgentLoopRefusalBudgetAndUnknownDelivery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hold    time.Duration
		unknown bool
		want    string
	}{
		{"slow_refusal", 600 * time.Millisecond, false, "not_admitted:route_moved"},
		{"unknown_after_refusal", 0, true, "rpc_error"},
		{"deadline_after_refusal", 0, false, "deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &scriptedEditCaller{reply: func(ctx context.Context, n int) (json.RawMessage, error) {
					if n == 0 {
						time.Sleep(tc.hold)
						return loopRefusal(t, refusalRetryRouteMoved), nil
					}
					if tc.unknown {
						return nil, &rpcError{Code: -32002, Data: map[string]any{"outcome": "server_busy", "delivery_unknown": true}}
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}}
				a := loopAgent{client: client, opts: loopOptions{Deadline: time.Second}}
				start := time.Now()
				var row loopResult
				_, got := a.step(t.Context(), &row, request{Tool: "edit", Operation: "file", Arguments: map[string]any{"operation": "file"}})
				if got != tc.want || time.Since(start) > time.Second {
					t.Fatalf("refusal replay or deadline reset: %s after %v", got, time.Since(start))
				}
				s := summarizeLoops([]loopResult{row})
				if tc.hold > 0 && (s.ResendExhausted != 1 || client.calls != 1) || tc.hold == 0 && (s.ResendExhausted != 0 || client.calls != 2) {
					t.Fatalf("wrong budget accounting: %+v, calls=%d", s, client.calls)
				}
			})
		})
	}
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

// Given the explore task answer for Quote01 in the JSON shape current builds
// return and in the markdown shape older builds return, when the likely
// targets rank the exact symbol id it is correct, and when only the prompt
// echo, the answer draft or a neighbour names it, it is not.
func TestAgentLoopExploreTaskRankedID(t *testing.T) {
	a := loopAgent{repo: privateRepo{Prefix: "shared"}, target: loopTargetFor("shared", 1), checkout: "linked"}
	idOf := func(t loopTarget) string { return a.repo.Prefix + "/" + t.file + "::" + t.name }
	id, neighbour := idOf(a.target), idOf(loopTargetFor("shared", 0))
	answer := func(draft []string, ranked ...string) map[string]any {
		draftRows, targetRows := []any{}, []any{}
		for _, id := range draft {
			draftRows = append(draftRows, map[string]any{"id": id, "symbol": id[strings.LastIndex(id, ":")+1:], "evidence": "direct match"})
		}
		for i, id := range ranked {
			targetRows = append(targetRows, map[string]any{"rank": i + 1, "id": id, "name": id[strings.LastIndex(id, ":")+1:], "kind": "function"})
		}
		return map[string]any{"task": "Adjust the fixed surcharge in Quote01 (" + id + ")", "answer_draft": draftRows, "targets": targetRows, "terminal": true}
	}
	markdown := func(lines ...string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Join(lines, "\n")}}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, tc := range map[string]struct {
		reply json.RawMessage
		want  string
	}{
		"json ranks the target":         {loopReply(t, answer(nil, neighbour, id)), "correct"},
		"json ranks a neighbour":        {loopReply(t, answer(nil, neighbour)), "target_not_ranked"},
		"json drafts but does not rank": {loopReply(t, answer([]string{id}, neighbour)), "target_not_ranked"},
		"json with no rows":             {loopReply(t, answer(nil)), "target_not_ranked"},
		"markdown ranks the target": {markdown("Task: adjust Quote01 id: "+id,
			"1. Quote00  function  ·  pricing/quote00.go:3  ·  id: "+neighbour,
			"2. Quote01  function  ·  pricing/quote01.go:3  ·  id: `"+id+"`"), "correct"},
		"markdown echo only": {markdown("Task: adjust Quote01 id: "+id,
			"1. Quote00  function  ·  pricing/quote00.go:3  ·  id: "+neighbour), "target_not_ranked"},
	} {
		if got, _ := a.assess("explore.task", 1, tc.reply); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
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
	if *s.FirstCorrectPercent.Value != 25 || s.FirstPassLoops != 0 || s.Semantic.Count != 1 || s.ACKs != 2 || s.Censored != 1 || s.UnrelatedPublication.Value != nil {
		t.Fatalf("retry or missing evidence credited: %+v", s)
	}
	if s := summarizeLoops(rows[2:]); s.TokensPerGortexLoop.Value != nil || s.Semantic.P50.Value != nil {
		t.Fatalf("missing samples reported as measurements: %+v", s)
	}
}

// Given --edit-step symbol, each loop edits its target through edit.symbol
// with the same before and after declarations, and the reply counts only when
// it applied that symbol's file in the agent's checkout.
func TestAgentLoopEditSymbolStep(t *testing.T) {
	a := loopAgent{repo: privateRepo{Prefix: "quotes"}, target: loopTargetFor("independent", 0), checkout: "linked"}
	edit := func(plan []request) request {
		for _, r := range plan {
			if r.Tool == "edit" {
				return r
			}
		}
		t.Fatal("plan has no edit step")
		return request{}
	}
	if r := edit(a.plan(2)); r.name() != "edit.file" {
		t.Fatalf("default edit step = %s, want edit.file", r.name())
	}
	a.opts.EditStep = "symbol"
	r := edit(a.plan(2))
	if target, _ := r.Arguments["target"].(map[string]any); r.name() != "edit.symbol" || target["symbol"] != a.target.file+"::"+a.target.name ||
		r.Arguments["match"] != a.target.declaration(1) || r.Arguments["replacement"] != a.target.declaration(2) {
		t.Fatalf("symbol edit step = %s %v", r.name(), r.Arguments)
	}
	applied := func(symbol string) json.RawMessage {
		return loopReply(t, map[string]any{"file": "quotes/" + a.target.file, "symbol": symbol, "status": "applied", "disk_status": "committed",
			"freshness": map[string]any{"checkout_id": "linked", "exact": true}})
	}
	if got, _ := a.assess("edit.symbol", 2, applied("quotes/"+a.target.file+"::"+a.target.name)); got != "correct" {
		t.Fatalf("applied symbol edit: %s", got)
	}
	if got, _ := a.assess("edit.symbol", 2, applied("quotes/"+a.target.file+"::Other")); got != "unconfirmed_edit" {
		t.Fatalf("edit of another symbol: %s", got)
	}
	refusal := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"view_building: checkout \"linked\" is not fully routed yet"}]}`)
	if got, _ := a.assess("edit.symbol", 2, refusal); got != "not_admitted:view_building" {
		t.Fatalf("symbol edit pre-admission refusal: %s", got)
	}
}

func loopGraphReply(t *testing.T, meta, fresh map[string]any, body map[string]any) json.RawMessage {
	t.Helper()
	body["freshness"] = fresh
	return loopWithRider(t, meta, loopReply(t, body))
}

func loopWithRider(t *testing.T, meta map[string]any, result json.RawMessage) json.RawMessage {
	t.Helper()
	var reply map[string]any
	if err := json.Unmarshal(result, &reply); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(withLinkedReadbackRider(reply, meta))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func loopBehindRider() map[string]any {
	r := linkedReadbackExactRider()
	r["exact"], r["fallback_reason"] = false, "view_building"
	r["graph_freshness"], r["complete"] = "pending", false
	return r
}

// Run one logical graph step. Unexpected polls are failures, not extra
// scripted successes. The last pending response can exhaust the deadline.
func runLoopGraphRead(t *testing.T, step string, replies ...json.RawMessage) (loopResult, string, time.Duration) {
	t.Helper()
	var row loopResult
	var outcome string
	var elapsed time.Duration
	synctest.Test(t, func(t *testing.T) {
		client := &scriptedEditCaller{reply: func(_ context.Context, n int) (json.RawMessage, error) {
			if n >= len(replies) {
				t.Fatalf("unexpected poll %d for %s", n, step)
			}
			return replies[n], nil
		}}
		a := loopAgent{client: client, checkout: linkedReadbackCheckout, repo: privateRepo{Prefix: "quotes"}, target: loopTargetFor("independent", 0), opts: loopOptions{Deadline: 125 * time.Millisecond, Poll: 50 * time.Millisecond}}
		row.Iteration = 1
		for _, r := range a.plan(1) {
			if r.name() == step {
				start := time.Now()
				_, outcome = a.step(t.Context(), &row, r)
				elapsed = time.Since(start)
				return
			}
		}
		t.Fatalf("no such step: %s", step)
	})
	return row, outcome, elapsed
}

func loopGraphBodies() map[string]map[string]any {
	target := loopTargetFor("independent", 0)
	file, test := "quotes/"+target.file, "quotes/"+target.test
	symbol := map[string]any{"name": target.name, "id": file + "::" + target.name, "file_path": file, "start_line": 3, "source": target.declaration(1)}
	caller := map[string]any{"file_path": test, "id": test + "::TestQuote00"}
	return map[string]map[string]any{
		"read.editing_context": {"defines": []any{symbol}},
		"change.impact":        {"by_depth": map[string]any{"1": []any{caller}}},
		"change.detect":        {"scope": "unstaged", "changed_files": []string{target.file}, "changed_symbols": []any{symbol}},
		"change.tests":         {"test_targets": []any{map[string]any{"file": test, "functions": []string{"TestQuote00"}}}},
		"review.diff_context":  {"files": []any{map[string]any{"file_path": file, "symbols": []any{symbol}}}},
	}
}

func TestAgentLoopWaitsForExactWorktreeRead(t *testing.T) {
	behind, exact := loopBehindRider(), linkedReadbackExactRider()
	behind["checkout_incarnation"], behind["dirty_generation_id"] = "old", 7
	exact["checkout_incarnation"], exact["dirty_generation_id"] = "old", 8
	for step, body := range loopGraphBodies() {
		t.Run(step, func(t *testing.T) {
			// Even the first, pending response contains the expected content.
			pending := loopGraphReply(t, behind, behind, maps.Clone(body))
			answer := loopGraphReply(t, exact, exact, maps.Clone(body))
			row, got, elapsed := runLoopGraphRead(t, step, pending, answer)
			if got != "correct" || len(row.attempts) != 2 || elapsed != 50*time.Millisecond {
				t.Fatalf("got %s, %d calls in %v", got, len(row.attempts), elapsed)
			}
			summary := summarizeLoops([]loopResult{row})
			if row.attempts[0].Outcome != "publication_pending" || row.attempts[0].RetryWaitMS != 50 || summary.FirstCorrect != 0 || summary.Steps != 1 || summary.UnrelatedPublication.Value != nil {
				t.Fatalf("lost first miss or misattributed wait: %+v", summary)
			}
			_, got, _ = runLoopGraphRead(t, step, pending, loopReply(t, body))
			if got != "wrong_view" {
				t.Fatalf("unlabelled answer credited: %s", got)
			}
		})
	}
	const step = "review.diff_context"
	pending := loopGraphReply(t, behind, behind, loopGraphBodies()[step])
	_, got, _ := runLoopGraphRead(t, step, pending, loopGraphReply(t, exact, exact, map[string]any{"files": []any{}}))
	if got != "missing_symbol" {
		t.Fatalf("wrong exact content: %s", got)
	}
	row, got, elapsed := runLoopGraphRead(t, step, pending, pending, pending)
	if got != "publication_pending" || len(row.attempts) != 3 || elapsed != 125*time.Millisecond {
		t.Fatalf("deadline reset: %s after %v (%d calls)", got, elapsed, len(row.attempts))
	}
}

func TestAgentLoopGraphReadDoesNotPollSourceState(t *testing.T) {
	const step = "change.detect"
	body := loopGraphBodies()[step]
	body["source_state"] = "pending"
	_, got, _ := runLoopGraphRead(t, step, loopReply(t, body))
	if got != "correct" {
		t.Fatalf("valid graph answer with pending source: %s", got)
	}
	_, got, _ = runLoopGraphRead(t, step, loopReply(t, map[string]any{"source_state": "pending"}))
	if got != "missing_symbol" {
		t.Fatalf("source state without a graph answer: %s", got)
	}
}

func TestAgentLoopPendingPathsRequireExactRecovery(t *testing.T) {
	const step = "change.detect"
	exact := linkedReadbackExactRider()
	base := linkedReadbackPendingRider()
	body := loopGraphBodies()[step]
	answer := loopGraphReply(t, exact, exact, maps.Clone(body))
	unlabelled := loopReply(t, body)
	for name, pending := range map[string]json.RawMessage{
		"unrouted":          loopRefusal(t, checkoutNotRoutedPrefix+linkedReadbackCheckout+checkoutNotRoutedSuffix),
		"freshness refusal": loopRefusal(t, `{"error_code":"file_view_pending","message":"busy"}`),
		"graph refusal":     loopRefusal(t, `{"error_code":"graph_pending","message":"busy"}`),
		"base fallback":     loopGraphReply(t, base, base, map[string]any{}),
		"answer freshness":  loopReply(t, map[string]any{"freshness": map[string]any{"graph_freshness": "pending"}}),
		"graph status":      loopReply(t, map[string]any{"graph_status": "pending"}),
	} {
		t.Run(name, func(t *testing.T) {
			row, got, _ := runLoopGraphRead(t, step, pending, unlabelled)
			if got != "wrong_view" || len(row.attempts) != 2 {
				t.Fatalf("unlabelled recovery: %s (%d calls)", got, len(row.attempts))
			}
			_, got, _ = runLoopGraphRead(t, step, pending, answer)
			if got != "correct" {
				t.Fatalf("exact recovery refused: %s", got)
			}
		})
	}
}

func TestAgentLoopTypedPendingWithRider(t *testing.T) {
	const step = "change.detect"
	pending, exact := loopBehindRider(), linkedReadbackExactRider()
	pending["checkout_incarnation"], exact["checkout_incarnation"] = "old", "old"
	// The rider lists another lane. Only the nested refusal data describes
	// the files blocking this request, so do not charge a peer wait.
	pending["pending_files"], pending["pending_file_count"] = []string{"quotes/lane01/quote01.go"}, 1
	message, err := json.Marshal(map[string]any{
		"error_code": "file_view_pending", "message": "busy", "retriable": true,
		"freshness": pending,
		"data":      map[string]any{"pending_files": []string{"quotes/lane00/quote00.go"}, "pending_file_count": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	refusal := loopRefusal(t, string(message))
	raw := loopWithRider(t, pending, refusal)
	answer := loopGraphReply(t, exact, exact, loopGraphBodies()[step])
	row, got, _ := runLoopGraphRead(t, step, raw, answer)
	if got != "correct" || len(row.attempts) != 2 {
		t.Fatalf("typed pending recovery: %s (%d calls)", got, len(row.attempts))
	}
	if first := row.attempts[0]; first.Outcome != "publication_pending" || first.RetryWaitMS != 50 || first.UnrelatedMS != nil {
		t.Fatalf("pending refusal: %s, wait %v ms, unrelated %v", first.Outcome, first.RetryWaitMS, first.UnrelatedMS)
	}

	other := maps.Clone(pending)
	other["checkout_incarnation"] = "new"
	_, got, _ = runLoopGraphRead(t, step, loopWithRider(t, other, refusal))
	if got != "wrong_view" {
		t.Fatalf("contradictory refusal: %s", got)
	}
	exact["checkout_incarnation"] = "new"
	_, got, _ = runLoopGraphRead(t, step, raw, loopGraphReply(t, exact, exact, loopGraphBodies()[step]))
	if got != "wrong_view" {
		t.Fatalf("recreated checkout: %s", got)
	}
}

func TestAgentLoopWorktreeReadPinsIncarnation(t *testing.T) {
	const step = "change.detect"
	old, newer, missing := loopBehindRider(), loopBehindRider(), linkedReadbackExactRider()
	old["checkout_incarnation"], newer["checkout_incarnation"] = "old", "new"
	exact := linkedReadbackExactRider()
	exact["checkout_incarnation"] = "new"
	reply := func(r map[string]any) json.RawMessage { return loopGraphReply(t, r, r, loopGraphBodies()[step]) }
	pending := reply(old)
	refusal := loopRefusal(t, checkoutNotRoutedPrefix+linkedReadbackCheckout+checkoutNotRoutedSuffix)
	legacy := linkedReadbackExactRider()
	legacy["checkout_incarnation"] = "old"
	for name, replies := range map[string][]json.RawMessage{
		"recreated":             {pending, reply(exact)},
		"pending changed":       {pending, reply(newer)},
		"lost identity":         {pending, reply(missing)},
		"refusal cannot reset":  {pending, refusal, reply(exact)},
		"graph status pins too": {loopGraphReply(t, legacy, legacy, map[string]any{"graph_status": "pending"}), reply(exact)},
	} {
		t.Run(name, func(t *testing.T) {
			row, got, _ := runLoopGraphRead(t, step, replies...)
			if got != "wrong_view" || len(row.attempts) != len(replies) {
				t.Fatalf("changed checkout: %s (%d calls)", got, len(row.attempts))
			}
		})
	}
}

func TestAgentLoopWorktreeReadRejectsMalformedEvidence(t *testing.T) {
	const step = "change.detect"
	for _, phase := range []string{"pending", "recovery"} {
		for _, side := range []string{"body", "envelope"} {
			for name, change := range map[string]func(map[string]any) map[string]any{
				"missing record":            func(_ map[string]any) map[string]any { return nil },
				"missing incarnation":       func(f map[string]any) map[string]any { delete(f, "checkout_incarnation"); return f },
				"contradictory incarnation": func(f map[string]any) map[string]any { f["checkout_incarnation"] = "other"; return f },
				"invalid incarnation":       func(f map[string]any) map[string]any { f["checkout_incarnation"] = 1; return f },
				"invalid complete":          func(f map[string]any) map[string]any { f["complete"] = "true"; return f },
				"invalid freshness":         func(f map[string]any) map[string]any { f["graph_freshness"] = nil; return f },
			} {
				t.Run(phase+"/"+side+"/"+name, func(t *testing.T) {
					behind := loopBehindRider()
					behind["checkout_incarnation"] = "old"
					var replies []json.RawMessage
					record := behind
					if phase == "recovery" {
						replies = append(replies, loopGraphReply(t, behind, behind, map[string]any{}))
						record = linkedReadbackExactRider()
						record["checkout_incarnation"] = "old"
					}
					meta, body := record, record
					if side == "body" {
						body = change(maps.Clone(record))
					} else {
						meta = change(maps.Clone(record))
					}
					replies = append(replies, loopGraphReply(t, meta, body, loopGraphBodies()[step]))
					_, got, _ := runLoopGraphRead(t, step, replies...)
					if got != "wrong_view" {
						t.Fatalf("inconsistent evidence: %s", got)
					}
				})
			}
		}
	}
}

func TestAgentLoopWorktreeReadRequiresConsistentEvidence(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"requested_view", "worktree:other"}, {"actual_view", "worktree:other"}, {"checkout_id", "other"}, {"fallback_reason", "route_moved"}, {"exact", true}, {"graph_freshness", "fresh"}, {"complete", true}, {"graph_freshness", nil},
	} {
		for _, side := range []string{"body", "envelope"} {
			t.Run(side+"/"+tc.key, func(t *testing.T) {
				fresh, meta := loopBehindRider(), loopBehindRider()
				if side == "body" {
					fresh[tc.key] = tc.value
				} else {
					meta[tc.key] = tc.value
				}
				raw := loopGraphReply(t, meta, fresh, map[string]any{})
				client := &scriptedEditCaller{reply: func(ctx context.Context, n int) (json.RawMessage, error) {
					if n > 0 {
						t.Fatal("retried a contradictory answer")
					}
					return raw, nil
				}}
				a := loopAgent{client: client, checkout: linkedReadbackCheckout, opts: loopOptions{Deadline: time.Second, Poll: time.Millisecond}}
				_, got := a.step(t.Context(), &loopResult{}, request{Tool: "change", Operation: "detect", Arguments: map[string]any{"operation": "detect"}})
				if got != "wrong_view" {
					t.Fatalf("got %s", got)
				}
			})
		}
	}
}

func TestAgentLoopBehindRiderDoesNotResendEdits(t *testing.T) {
	for _, op := range []string{"file", "symbol"} {
		pending := loopBehindRider()
		raw := loopGraphReply(t, pending, pending, map[string]any{"status": "applied", "disk_status": "committed"})
		client := &scriptedEditCaller{reply: func(ctx context.Context, n int) (json.RawMessage, error) { return raw, nil }}
		a := loopAgent{client: client, checkout: linkedReadbackCheckout, opts: loopOptions{Deadline: time.Second, Poll: time.Millisecond}}
		_, got := a.step(t.Context(), &loopResult{}, request{Tool: "edit", Operation: op, Arguments: map[string]any{"operation": op}})
		if got != "wrong_view" || client.calls != 1 {
			t.Fatalf("edit.%s: %s, calls=%d", op, got, client.calls)
		}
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
	pending := map[string]any{"id": row["id"], "freshness": fresh, "complete": false, "source_state": "pending", "source_reason": "external_write"}
	for _, exact := range []bool{true, false} {
		fallback := ""
		want := "wrong_view"
		if !exact {
			fallback, want = "source_body_pending", "publication_pending"
		}
		pendingFresh := map[string]any{
			"requested_view": "auto", "actual_view": "worktree:linked",
			"exact": exact, "fallback_reason": fallback, "graph_freshness": "pending", "checkout_id": "linked",
		}
		pending["freshness"] = pendingFresh
		var pendingEnvelope map[string]any
		if err := json.Unmarshal(loopReply(t, pending), &pendingEnvelope); err != nil {
			t.Fatal(err)
		}
		pendingEnvelope["_meta"] = map[string]any{"freshness": pendingFresh}
		raw, err := json.Marshal(pendingEnvelope)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := a.assess("read.source", 1, raw); got != want {
			t.Fatalf("exact=%t: pending source response scored as %s, want %s", exact, got, want)
		}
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
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
