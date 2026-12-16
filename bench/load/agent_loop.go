package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

type loopAgent struct {
	client   toolCaller
	opts     loopOptions
	run      *privateRun
	repo     privateRepo
	target   loopTarget
	checkout string
}

type loopResult struct {
	Agent        int      `json:"agent"`
	Iteration    int      `json:"iteration"`
	Complete     bool     `json:"complete"`
	GortexOnly   bool     `json:"gortex_only"`
	FirstPass    bool     `json:"first_pass"`
	ACK          bool     `json:"edit_ack"`
	SemanticMS   *float64 `json:"ack_to_semantic_ms"`
	SourceTries  int      `json:"post_ack_source_tries"`
	SourceRPCMS  float64  `json:"post_ack_source_rpc_ms"`
	SourceWaitMS float64  `json:"post_ack_source_wait_ms"`
	Tokens       int      `json:"context_tokens"`
	Fallbacks    []string `json:"native_fallbacks,omitempty"`
	Error        string   `json:"error,omitempty"`
	attempts     []loopAttempt
	pendingACK   time.Time
}

type loopAttempt struct {
	Agent           int             `json:"agent"`
	Iteration       int             `json:"iteration"`
	Step            string          `json:"step"`
	Try             int             `json:"try"`
	Started         time.Time       `json:"started"`
	DurationMS      float64         `json:"duration_ms"`
	Outcome         string          `json:"outcome"`
	Error           string          `json:"error,omitempty"`
	RPCError        *rpcError       `json:"rpc_error,omitempty"`
	ResendAfter     string          `json:"resend_after,omitempty"`
	ResendExhausted bool            `json:"resend_budget_exhausted,omitempty"`
	RetryWaitMS     float64         `json:"retry_wait_ms,omitempty"`
	UnrelatedMS     *float64        `json:"unrelated_publication_ms"`
	Tokens          int             `json:"context_tokens"`
	Raw             json.RawMessage `json:"result,omitempty"`
	exactAt         time.Time
}

func (a *loopAgent) plan(iteration int) []request {
	t := a.target
	file := map[string]any{"file": t.file}
	symbol := map[string]any{"symbol": t.file + "::" + t.name}
	diff := map[string]any{"scope": "unstaged"}
	var plan []request
	add := func(tool, op string, args map[string]any) {
		args["operation"] = op
		plan = append(plan, request{Tool: tool, Operation: op, Arguments: args})
	}
	if iteration == 1 {
		add("explore", "task", map[string]any{"task": "Adjust the fixed surcharge in " + t.name + " without changing the unit price"})
	}
	add("read", "editing_context", map[string]any{"target": file})
	add("change", "impact", map[string]any{"target": symbol})
	if a.opts.EditStep == "symbol" {
		add("edit", "symbol", map[string]any{"target": symbol, "match": t.declaration(iteration - 1), "replacement": t.declaration(iteration)})
	} else {
		add("edit", "file", map[string]any{"target": file, "match": t.declaration(iteration - 1), "replacement": t.declaration(iteration), "guard": map[string]any{"expected_occurrences": 1}})
	}
	add("read", "source", map[string]any{"target": symbol, "context": map[string]any{"context_lines": 0}})
	add("change", "detect", map[string]any{"source": diff})
	add("change", "tests", map[string]any{"target": symbol})
	add("review", "diff_context", map[string]any{"source": diff})
	return plan
}

func (a *loopAgent) develop(ctx context.Context, rows []loopResult) {
	for i := range rows {
		row := &rows[i]
		row.Agent, row.Iteration = a.target.id, i+1
		if ctx.Err() != nil {
			row.Error = ctx.Err().Error()
			continue
		}
		if i > 0 && !rows[i-1].Complete {
			row.Error = "previous loop incomplete; no verified predecessor"
			continue
		}
		var ack time.Time
		plan := a.plan(row.Iteration)
		for _, r := range plan {
			finished, outcome := a.step(ctx, row, r)
			if outcome != "correct" {
				if ctx.Err() != nil {
					row.Error = ctx.Err().Error()
					break
				}
				row.Fallbacks = append(row.Fallbacks, r.name()+":"+outcome)
				noWrite := strings.HasPrefix(outcome, "not_admitted:") || outcome == "not_applied"
				if err := a.native(ctx, r.name(), row.Iteration, noWrite); err != nil {
					row.Error = r.name() + ": " + err.Error()
					break
				}
				continue
			}
			switch r.name() {
			case "edit.file", "edit.symbol":
				ack, row.ACK = finished, true
			case "read.source":
				if row.ACK {
					ms := milliseconds(finished.Sub(ack))
					row.SemanticMS = &ms
				}
			}
		}
		row.Complete = row.Error == ""
		row.GortexOnly = row.Complete && len(row.Fallbacks) == 0
		row.FirstPass = row.GortexOnly && len(row.attempts) == len(plan)
	}
}

func (a *loopAgent) step(ctx context.Context, row *loopResult, r request) (time.Time, string) {
	args := dispatchArgs(r, a.repo)
	// The session CWD selects the checkout. Only auto selection can serve
	// this session's own projected symbol before relation publication.
	if r.name() != "read.source" {
		args["view"] = map[string]any{"kind": "worktree", "checkout_id": a.checkout}
	}
	params := map[string]any{"name": r.Tool, "arguments": args}
	stepCtx, cancel := context.WithTimeout(ctx, a.opts.Deadline)
	defer cancel()
	var resendAfter string
	var backoff func(context.Context, time.Duration) error
	resends := 0
	awaitingExact := false
	for n := 1; ; n++ {
		attempt := loopAttempt{Agent: row.Agent, Iteration: row.Iteration, Step: r.name(), Try: n, Started: time.Now(), ResendAfter: resendAfter}
		raw, err := a.client.call(stepCtx, "tools/call", params)
		finished := time.Now()
		attempt.DurationMS, attempt.Raw = milliseconds(finished.Sub(attempt.Started)), raw
		if deadline, _ := stepCtx.Deadline(); !finished.Before(deadline) {
			err = context.DeadlineExceeded
		} else if err == nil {
			err = stepCtx.Err()
		}
		var body map[string]any
		if err != nil {
			attempt.Outcome, attempt.Error = loopRPCFailure(err), err.Error()
			errors.As(err, &attempt.RPCError)
		} else {
			attempt.Outcome, body = a.assess(attempt.Step, row.Iteration, raw)
			if attempt.Outcome == "wrong_view" && loopWorktreeRead(attempt.Step) {
				if pending, ok := a.worktreeRead(raw, attempt.Step, body, false); ok {
					attempt.Outcome, body = "publication_pending", pending
					awaitingExact = true
				}
			}
			// An unlabelled answer cannot prove recovery, even when its
			// contents happen to pass the operation's correctness check.
			if awaitingExact && attempt.Outcome == "correct" {
				if _, ok := a.worktreeRead(raw, attempt.Step, body, true); !ok {
					attempt.Outcome = "wrong_view"
				}
			}
			if r.Tool == "edit" && attempt.Outcome == "correct" && body["graph_status"] == "pending" {
				row.pendingACK = finished
			}
			if attempt.Outcome == "correct" && (attempt.Step == "read.editing_context" || attempt.Step == "review.diff_context") {
				if fresh, _ := body["freshness"].(map[string]any); fresh["exact"] == true && fresh["checkout_id"] == a.checkout {
					attempt.exactAt = finished
				}
			}
		}
		// An admission refusal permits a resend. A pending read permits
		// polling. Neither is authority to replay an ambiguous write.
		resendAfter = ""
		retry := false
		switch attempt.Outcome {
		case "not_admitted:route_moved", "not_admitted:view_building", "not_admitted:server_busy":
			delay := busyBackoff(resends)
			if r.Tool != "edit" || editProbeResendFits(stepCtx, attempt.Started, finished, delay) {
				if backoff == nil {
					backoff = editProbeRetrySleep(int64(row.Iteration), row.Agent, len(row.attempts))
				}
				start := time.Now()
				retry = backoff(stepCtx, delay) == nil
				attempt.RetryWaitMS = milliseconds(time.Since(start))
			}
			if retry {
				resendAfter = attempt.Outcome
				resends++
			} else if ctx.Err() == nil {
				attempt.ResendExhausted = true
			}
		case "publication_pending", "view_building", "stale_source":
			if r.Tool != "edit" {
				start := time.Now()
				retry = waitContext(stepCtx, a.opts.Poll) == nil
				delayed := time.Since(start)
				attempt.RetryWaitMS = milliseconds(delayed)
				if attempt.Outcome == "publication_pending" {
					attempt.UnrelatedMS = a.unrelatedWait(body, delayed)
				}
			}
		}
		if row.ACK && attempt.Step == "read.source" {
			row.SourceTries++
			row.SourceRPCMS += attempt.DurationMS
			row.SourceWaitMS += attempt.RetryWaitMS
		}
		row.attempts = append(row.attempts, attempt)
		if !retry {
			return finished, attempt.Outcome
		}
	}
}

func loopRPCFailure(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	var remote *rpcError
	if errors.As(err, &remote) && remote.Code == -32002 && remote.Data["outcome"] == "server_busy" && remote.Data["delivery_unknown"] == false {
		return "not_admitted:server_busy"
	}
	return "rpc_error"
}

// Native operations are recovery only. In particular a lost edit response
// may hide a committed write. Never issue a second write to settle it.
func (a *loopAgent) native(ctx context.Context, step string, iteration int, refused bool) error {
	t := a.target
	read := func(file string) (string, error) {
		path, err := ownedFile(a.repo.Path, file)
		if err != nil {
			return "", err
		}
		data, err := os.ReadFile(path)
		return strings.ReplaceAll(string(data), "\r\n", "\n"), err
	}
	switch step {
	case "change.tests", "change.impact":
		test, err := read(t.test)
		if err != nil {
			return err
		}
		if !strings.Contains(test, "func Test"+t.name+"(") || !strings.Contains(test, t.name+"(2)") {
			return errors.New("test caller absent")
		}
		if step == "change.impact" && t.packageDir == "pricing" {
			caller, err := read("pricing/basket.go")
			if err != nil {
				return err
			}
			if !strings.Contains(caller, t.name+"(units)") {
				return errors.New("shared caller absent")
			}
		}
		return nil
	case "change.detect", "review.diff_context":
		deadline, cancel := context.WithTimeout(ctx, a.opts.Deadline)
		defer cancel()
		diff, err := a.run.git(deadline, a.repo.Path, "diff", "--no-ext-diff", "--", t.file)
		if err != nil {
			return err
		}
		if !strings.Contains(string(diff), "+func "+t.name+"(") {
			return errors.New("expected declaration absent from Git diff")
		}
	case "explore.task", "read.editing_context":
		iteration--
	}
	text, err := read(t.file)
	if err != nil {
		return err
	}
	if loopEditStep(step) && refused && text == t.source(iteration-1) {
		// The refusal explicitly guaranteed no mutation. This agent is
		// the only writer of this file, in the registered private worktree.
		repo := a.repo
		repo.Corpus.File = t.file
		return a.run.writeFile(repo, []byte(t.source(iteration)))
	}
	if text != t.source(iteration) {
		return fmt.Errorf("checkout does not contain expected revision %d", iteration)
	}
	return nil
}

// loopEditStep reports whether step is the loop's one logical edit, made
// through edit.file or edit.symbol.
func loopEditStep(step string) bool {
	return step == "edit.file" || step == "edit.symbol"
}
