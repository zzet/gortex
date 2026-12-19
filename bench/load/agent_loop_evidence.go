package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Only these steps request an explicit worktree and read its graph. Source
// uses auto selection and can return an exact projection. Never poll a write.
func loopWorktreeRead(step string) bool {
	switch step {
	case "read.editing_context", "change.impact", "change.detect", "change.tests", "review.diff_context":
		return true
	}
	return false
}

// One logical step can see a refusal, a base fallback and several versions
// of its own worktree. Pin the first incarnation offered, not the generation:
// the latter is expected to change as publication catches up.
type loopReadRecovery struct {
	awaitingExact bool
	incarnation   string
}

func (r *loopReadRecovery) sameIncarnation(meta, fresh map[string]any, correct bool) bool {
	offered, hasMeta := meta["checkout_incarnation"]
	other, hasBody := fresh["checkout_incarnation"]
	if !hasMeta && !hasBody {
		// An intervening refusal may have no rider. Recovery must still
		// prove any incarnation observed before that refusal.
		return !correct || r.incarnation == ""
	}
	incarnation, ok := offered.(string)
	if !ok || strings.TrimSpace(incarnation) == "" || other != incarnation {
		return false
	}
	if r.incarnation == "" {
		r.incarnation = incarnation
	}
	return r.incarnation == incarnation
}

func loopWorktreeEvidence(f map[string]any, checkout string, exact bool) bool {
	want := "worktree:" + checkout
	if checkout == "" || f["requested_view"] != want || f["actual_view"] != want || f["checkout_id"] != checkout || f["exact"] != exact {
		return false
	}
	if !exact {
		return f["fallback_reason"] == "view_building" && f["graph_freshness"] == "pending" && f["complete"] == false
	}
	_, fallback := f["fallback_reason"]
	state, hasState := f["graph_freshness"]
	complete, hasComplete := f["complete"]
	return !fallback && (!hasState || state == "fresh") && (!hasComplete || complete == true)
}

// A read can finish after the checkout advances beyond its leased graph.
// This is not a substitution for another view (editProbeRiderPending).
func (a *loopAgent) worktreeRead(attempt *loopAttempt, body map[string]any, recovery *loopReadRecovery) (string, map[string]any) {
	pending := attempt.Outcome == "publication_pending" || attempt.Outcome == "view_building"
	correct := attempt.Outcome == "correct"
	// stale_source retries a content mismatch, not a publication refusal.
	if !pending && !correct && attempt.Outcome != "wrong_view" {
		return attempt.Outcome, body
	}
	var envelope struct {
		IsError bool `json:"isError"`
		Meta    struct {
			Freshness map[string]any `json:"freshness"`
		} `json:"_meta"`
	}
	if json.Unmarshal(attempt.Raw, &envelope) != nil {
		return "wrong_view", nil
	}
	if attempt.Outcome == "wrong_view" && body == nil {
		var err error
		body, err = decodeEditProbeOutput(attempt.Raw, "json", attempt.Step)
		if err != nil {
			return "wrong_view", nil
		}
	}
	riderBody := body
	if envelope.IsError {
		// assess returns nested data for refusal accounting. Only the top-level
		// JSON carries the view rider; plain-text refusals have none.
		riderBody, _ = decodeEditProbeResult(attempt.Raw)
	}
	meta := envelope.Meta.Freshness
	fresh, _ := riderBody["freshness"].(map[string]any)
	if !recovery.sameIncarnation(meta, fresh, correct) {
		return "wrong_view", nil
	}
	if pending {
		// Refusals and older pending replies may carry no identity at all.
		// They still require exact evidence before crediting recovery.
		recovery.awaitingExact = true
		return attempt.Outcome, body
	}
	if correct && !recovery.awaitingExact {
		return "correct", body
	}
	if !loopWorktreeEvidence(meta, a.checkout, correct) || !loopWorktreeEvidence(fresh, a.checkout, correct) {
		return "wrong_view", nil
	}
	if correct {
		return "correct", body
	}
	recovery.awaitingExact = true
	return "publication_pending", body
}

// Only the subject of this agent's task is scored. A sibling's change can
// legitimately appear first (or disappear) in the shared unstaged diff.
func (a *loopAgent) assess(step string, iteration int, raw json.RawMessage) (string, map[string]any) {
	if editProbeToolError(raw) {
		err := checkToolResult(raw)
		remote, ok := err.(*rpcError)
		if !ok {
			return "tool_error", nil
		}
		refusal := Attempt{Outcome: "error", Code: remote.Code, Error: remote.Error(), ErrorData: remote.Data}
		if loopEditStep(step) {
			switch editProbeTransientCheckoutRefusal(remote.Message) {
			case "view_read_only":
				return "not_admitted:route_moved", nil
			case "view_building":
				return "not_admitted:view_building", nil
			}
			if code := editProbeNoMutationRefusal(refusal); code != "" {
				return "not_admitted:" + code, nil
			}
		}
		if loopEditStep(step) && strings.HasPrefix(remote.Message, "edit cancelled before the disk commit — nothing was written and the file is unchanged (disk_status=not_applied, receipt=commit-") {
			return "not_applied", nil
		}
		code := editProbeRefusalCode(refusal)
		if remote.Message == checkoutNotRoutedPrefix+a.checkout+checkoutNotRoutedSuffix {
			return "view_building", nil
		}
		if readFreshnessCode(code) || code == "graph_pending" {
			return "publication_pending", remote.Data
		}
		if code == "" {
			return "tool_error", nil
		}
		return "tool_error:" + code, nil
	}
	var rider editProbeReadbackDisposition
	rider.withRider(raw)
	if step != "read.source" && editProbeRiderPending(&rider, a.checkout) {
		if loopWorktreeRead(step) && rider.ActualView != "base" {
			return "wrong_view", nil
		}
		body, _ := decodeEditProbeResult(raw)
		return "publication_pending", body
	}
	autoSource := step == "read.source" && rider.RequestedView == "auto" && rider.ActualView == "worktree:"+a.checkout && rider.Exact != nil && *rider.Exact
	if step != "read.source" && rider.Exact != nil && !autoSource && !editProbeRiderExact(&rider, a.checkout) {
		return "wrong_view", nil
	}
	t := a.target
	if step == "explore.task" {
		text, err := editOutputPayload(raw, false)
		if err != nil {
			return "invalid_payload", nil
		}
		if exploreTaskRanksID(text, a.repo.Prefix+"/"+t.file+"::"+t.name) {
			return "correct", nil
		}
		return "target_not_ranked", nil
	}
	body, err := decodeEditProbeOutput(raw, "json", step)
	if err != nil {
		return "invalid_payload", nil
	}
	fresh, _ := body["freshness"].(map[string]any)
	if step == "read.source" {
		routePending := editProbeRiderPending(&rider, a.checkout)
		if body["source_state"] == "pending" {
			requested := "worktree:" + a.checkout
			bodyPending := rider.Exact != nil && !*rider.Exact &&
				(rider.RequestedView == "auto" || rider.RequestedView == requested) &&
				rider.ActualView == requested && rider.FallbackReason == "source_body_pending"
			if (bodyPending || routePending) && body["complete"] == false &&
				fresh["exact"] == false && fresh["fallback_reason"] == rider.FallbackReason {
				return "publication_pending", body
			}
			return "wrong_view", body
		}
		if routePending {
			return "publication_pending", body
		}
		if rider.Exact != nil && !autoSource && !editProbeRiderExact(&rider, a.checkout) {
			return "wrong_view", body
		}
	}
	if fresh["exact"] == false || fresh["checkout_id"] != nil && fresh["checkout_id"] != a.checkout {
		return "wrong_view", body
	}
	if loopEditStep(step) {
		// edit.file reports the path and its one replacement; edit.symbol
		// reports the file and the symbol it replaced.
		path, _ := body["path"].(string)
		applied := body["replacements"] == json.Number("1")
		if step == "edit.symbol" {
			path, _ = body["file"].(string)
			symbol, _ := body["symbol"].(string)
			applied = strings.HasSuffix(symbol, t.file+"::"+t.name)
		}
		if body["status"] != "applied" || !applied || !editProbeFixturePath(path, t.file) ||
			fresh["checkout_id"] != a.checkout || fresh["exact"] != true || body["disk_status"] != "committed" {
			return "unconfirmed_edit", body
		}
		return "correct", body // graph publication is measured after physical ACK
	}
	if step == "read.source" && fresh["exact"] == true && fresh["checkout_id"] == a.checkout && fresh["file_view"] == "projected" && fresh["readback_exact"] == true {
		// Exact file-local source is usable while relationships are pending.
		// The fixture still has to prove identity, span and the new revision.
		return t.answer(step, iteration, body), body
	}
	state, _, complete := editProbeAnswerFreshness(body)
	if state == "pending" || state == "pending_unknown" || body["graph_status"] == "pending" {
		return "publication_pending", body
	}
	if state != "" && state != "fresh" || complete != nil && !*complete {
		return "incomplete", body
	}
	// diff_context.complete describes the risk walks, not source coverage.
	// Even a capped diff must prove the entire owned declaration below.
	review := step == "review.diff_context"
	if body["truncated"] == true && body["error"] == nil &&
		(review || step == "change.impact" && body["lower_bound"] == true) {
		return t.answer(step, iteration, body), body
	}
	if !review && body["complete"] == false || !editConsumerPayloadValid(body) {
		return "incomplete", body
	}
	return t.answer(step, iteration, body), body
}

func (t loopTarget) answer(step string, iteration int, body map[string]any) string {
	switch step {
	case "read.editing_context":
		rows, _ := editConsumerRows(body, "defines")
		for _, v := range rows {
			row := v.(map[string]any)
			id, _ := row["id"].(string)
			if row["name"] == t.name || editProbeSourceID(id, t.file, t.name) {
				if row["name"] != t.name || !editProbeSourceID(id, t.file, t.name) || row["start_line"] != json.Number("3") {
					return "wrong_symbol"
				}
				return "correct"
			}
		}
	case "change.impact":
		depth, _ := body["by_depth"].(map[string]any)
		rows, _ := editConsumerRows(depth, "1")
		test, basket := false, t.packageDir != "pricing"
		for _, v := range rows {
			row := v.(map[string]any)
			test = test || editConsumerSymbol(row, "id", t.test, "Test"+t.name)
			basket = basket || editConsumerSymbol(row, "id", "pricing/basket.go", "Basket")
		}
		if test && basket {
			return "correct"
		}
		return "missing_caller"
	case "read.source":
		if !editConsumerSymbol(body, "id", t.file, t.name) || body["name"] != t.name {
			if body["id"] != nil || body["name"] != nil {
				return "wrong_symbol"
			}
			return "missing_symbol"
		}
		source, _ := body["source"].(string)
		if strings.HasPrefix(source, "func ") && !strings.HasPrefix(source, "func "+t.name+"(") {
			return "wrong_symbol"
		}
		decl, ok := editProbeSourceDeclaration(body, t.file, t.name)
		if !ok {
			return "invalid_span"
		}
		return t.checkSource(body, decl, iteration)
	case "change.detect":
		if editConsumerDetect(body, t.file, t.name) {
			return "correct"
		}
	case "change.tests":
		rows, _ := editConsumerRows(body, "test_targets")
		for _, v := range rows {
			row := v.(map[string]any)
			path, _ := row["file"].(string)
			if !editProbeFixturePath(path, t.test) {
				continue
			}
			functions, _ := row["functions"].([]any)
			for _, name := range functions {
				if name == "Test"+t.name {
					return "correct"
				}
			}
		}
		return "missing_test"
	case "review.diff_context":
		files, _ := editConsumerRows(body, "files")
		for _, v := range files {
			file := v.(map[string]any)
			path, _ := file["file_path"].(string)
			if !editProbeFixturePath(path, t.file) {
				continue
			}
			rows, _ := editConsumerRows(file, "symbols")
			for _, item := range rows {
				row := item.(map[string]any)
				id, _ := row["id"].(string)
				source, _ := row["source"].(string)
				if row["name"] == t.name || editProbeSourceID(id, t.file, t.name) || strings.HasPrefix(source, "func "+t.name+"(") {
					if row["name"] != t.name || !editProbeSourceID(id, t.file, t.name) {
						return "wrong_symbol"
					}
					return t.checkSource(row, source, iteration)
				}
			}
		}
	}
	return "missing_symbol"
}

func (t loopTarget) checkSource(row map[string]any, source string, iteration int) string {
	decl := strings.TrimSpace(strings.ReplaceAll(source, "\r\n", "\n"))
	if decl == "" {
		return "missing_source"
	}
	sig, _ := row["signature"].(string)
	if !strings.HasPrefix(decl, "func "+t.name+"(") || sig != "" && !strings.Contains(sig, t.name+"(") || row["start_line"] != json.Number("3") {
		return "wrong_symbol"
	}
	if decl != t.declaration(iteration) {
		return "stale_source"
	}
	return "correct"
}

// A whole-checkout pending flag is not causal evidence. Attribute only an
// explicit, exhaustive list of other agents' independently edited files.
func (a *loopAgent) unrelatedWait(body map[string]any, delayed time.Duration) *float64 {
	if a.target.packageDir == "pricing" {
		return nil
	}
	fields := body
	if fresh, ok := body["freshness"].(map[string]any); ok && fresh["pending_files"] != nil {
		fields = fresh
	}
	files, _ := fields["pending_files"].([]any)
	count, err := strconvEditProbeUint(fields["pending_file_count"])
	if err != nil || count == 0 || count != uint64(len(files)) {
		return nil
	}
	for _, v := range files {
		path, _ := v.(string)
		path = strings.TrimPrefix(path, a.repo.Prefix+"/")
		var id int
		if _, err := fmt.Sscanf(path, "lane%d/", &id); err != nil || id < 0 || id >= loopLanes || id == a.target.id || path != loopTargetFor("independent", id).file {
			return nil
		}
	}
	barrier, err := strconvEditProbeUint(body["barrier_wait_ms"])
	if err != nil && delayed == 0 {
		return nil
	}
	ms := float64(barrier) + milliseconds(delayed)
	return &ms
}

// exploreTaskRanksID reports whether a task-mode explore answer ranks the
// symbol id among its likely targets. Only an exact ranked symbol ID counts,
// never the echo of the prompt, a neighbour, or the shorter answer draft. A
// JSON answer lists the ranked symbols in targets, each with its rank. Older
// builds answer in markdown, one ranked line per likely target ending in its
// id, such as "1. Quote00  function  ·  quotes/lane00/quote00.go:3  ·  id:
// quotes/lane00/quote00.go::Quote00".
func exploreTaskRanksID(text []byte, id string) bool {
	if trimmed := strings.TrimSpace(string(text)); strings.HasPrefix(trimmed, "{") {
		var answer struct {
			Targets []struct {
				Rank int    `json:"rank"`
				ID   string `json:"id"`
			} `json:"targets"`
		}
		if err := json.Unmarshal([]byte(trimmed), &answer); err != nil {
			return false
		}
		for _, row := range answer.Targets {
			if row.Rank >= 1 && row.ID == id {
				return true
			}
		}
		return false
	}
	for line := range strings.SplitSeq(string(text), "\n") {
		rank, rest, ok := strings.Cut(strings.TrimSpace(line), ".")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(rank); err != nil || n < 1 {
			continue
		}
		fields := strings.Fields(rest)
		for i := 1; i < len(fields); i++ {
			if strings.EqualFold(fields[i-1], "id:") && strings.Trim(fields[i], "`") == id {
				return true
			}
		}
	}
	return false
}
