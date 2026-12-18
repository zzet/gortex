package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math"
	"math/big"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type editProbeOracle struct {
	name string
	call request
}

func editProbeOracles(c Corpus, step editProbeStep) []editProbeOracle {
	if step.ExpectedRefusal {
		return nil // A refused relocation makes no change for any probe to observe.
	}
	if step.File != "" {
		return editProbeLifecycleOracles(c, step)
	}
	if step.Relocated {
		return editProbeOutputOracles(c, editProbeMoveOracles(c, step))
	}
	if step.TargetSymbol != "" {
		return editProbeOutputOracles(c, editProbeBodyOracles(c, step))
	}
	if step.Deleted {
		return editProbeOutputOracles(c, editProbeDeleteOracles(c, step))
	}
	marker := map[string]any{"symbol": c.File + "::" + step.Marker}
	file := map[string]any{"file": c.File}
	oracles := []editProbeOracle{
		{"source", request{Tool: "read", Operation: "source", Arguments: map[string]any{"operation": "source", "target": marker}}},
		{"summary", request{Tool: "read", Operation: "summary", Arguments: map[string]any{"operation": "summary", "target": file}}},
		{"editing_context", request{Tool: "read", Operation: "editing_context", Arguments: map[string]any{"operation": "editing_context", "target": file}}},
		{"search_visible", request{Tool: "search", Operation: "symbols", Arguments: map[string]any{"operation": "symbols", "query": step.Marker}}},
		{"text", request{Tool: "search", Operation: "text", Arguments: map[string]any{"operation": "text", "query": step.Marker}}},
		{"callers", request{Tool: "relations", Operation: "callers", Arguments: map[string]any{"operation": "callers", "target": map[string]any{"symbol": c.Symbol}, "options": map[string]any{"depth": 1, "limit": 1000}}}},
		{"call_chain", request{Tool: "trace", Operation: "call_chain", Arguments: map[string]any{"operation": "call_chain", "target": marker, "options": map[string]any{"depth": 1, "limit": 1000}}}},
	}
	if c.EditKind == "add_crossfile_call" {
		oracles[5].call.Arguments["target"] = map[string]any{"symbol": c.EditCallee}
	}
	if c.EditKind == "append_leaf" {
		oracles[5].call.Arguments["target"] = marker
	}
	if step.BeforeSymbol != "" {
		oracles = append(oracles, editProbeOracle{name: "old_source_absent", call: request{Tool: "read", Operation: "source", ExpectedAbsentSymbol: step.BeforeSymbol, Arguments: map[string]any{"operation": "source", "target": map[string]any{"symbol": step.BeforeSymbol}}}})
	}
	if step.ConsumerProbes {
		consumers := editConsumerOracles(c)
		oracles = append(oracles, consumers...)
		if step.ProbeMode == "json" {
			oracles = append(oracles, editConsumerGCXOracles(consumers)...)
		}
	}
	return editProbeOutputOracles(c, oracles)
}

func decodeEditProbeResult(raw json.RawMessage) (map[string]any, error) {
	payload, err := textPayload(raw, "content")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func editProbeSourceCall(source, marker, callee string) bool {
	file, err := parser.ParseFile(token.NewFileSet(), "probe.go", source, 0)
	if err != nil {
		file, err = parser.ParseFile(token.NewFileSet(), "probe.go", "package probe\n"+source, 0)
	}
	if err != nil {
		return false
	}
	found := false
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == marker && fn.Body != nil {
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					if target, ok := call.Fun.(*ast.Ident); ok && target.Name == callee {
						found = true
					}
				}
				return true
			})
		}
	}
	return found
}

func editProbeSourceID(id, file, name string) bool {
	return !strings.HasPrefix(id, "ext::") && (id == file+"::"+name || strings.HasSuffix(id, "/"+file+"::"+name))
}

// Source responses can start inside a surrounding declaration, such as the
// tail of an import block. Parse only the producer's advertised target span;
// context and neighboring declarations cannot supply the required call.
func editProbeSourceDeclaration(body map[string]any, file, marker string) (string, bool) {
	source, ok := body["source"].(string)
	if !ok || source == "" || body["complete"] == false || body["truncated"] == true ||
		body["bodies_elided"] == true || body["salience_truncated"] == true || body["_truncated_by_budget"] == true ||
		body["source_state"] == "pending" || body["source_state"] == "unavailable" {
		return "", false
	}
	_, hasFrom := body["from_line"]
	_, hasStart := body["start_line"]
	_, hasEnd := body["end_line"]
	if !hasFrom && !hasStart && !hasEnd {
		return source, true // Existing complete-source fixtures lack span metadata.
	}
	from, fromErr := strconvEditProbeUint(body["from_line"])
	start, startErr := strconvEditProbeUint(body["start_line"])
	end, endErr := strconvEditProbeUint(body["end_line"])
	id, _ := body["id"].(string)
	path, _ := body["file_path"].(string)
	if fromErr != nil || startErr != nil || endErr != nil || from == 0 || start < from || end < start ||
		body["name"] != marker || !editProbeSourceID(id, file, marker) || !editProbeFixturePath(path, file) {
		return "", false
	}
	lines := strings.SplitAfter(source, "\n")
	first, last := start-from, end-from
	if last >= uint64(len(lines)) {
		return "", false
	}
	declaration := strings.Join(lines[int(first):int(last)+1], "")
	parsed, err := parser.ParseFile(token.NewFileSet(), "target.go", "package probe\n"+declaration, 0)
	if err != nil || len(parsed.Decls) != 1 {
		return "", false
	}
	fn, ok := parsed.Decls[0].(*ast.FuncDecl)
	if !ok || fn.Name.Name != marker || fn.Body == nil {
		return "", false
	}
	return declaration, true
}

func editProbeCorrect(oracle string, body map[string]any, c Corpus, step editProbeStep, callee string) bool {
	if isEditConsumer(oracle) {
		return editConsumerSubject(oracle, body, c, step, callee)
	}
	if step.File != "" {
		return editProbeLifecycleCorrect(oracle, body, c, step, callee)
	}
	if answer, ok := body[editProbeCompactKey].(editProbeCompactAnswer); ok {
		return !step.Relocated && step.BeforeSymbol == "" && editProbeCompactCorrect(oracle, answer, c, step, callee)
	}
	if step.Relocated {
		return editProbeMoveCorrect(oracle, body, c, step, callee)
	}
	if step.TargetSymbol != "" {
		return editProbeBodyCorrect(oracle, body, c, step, callee)
	}
	if step.Deleted {
		return editProbeDeleteCorrect(oracle, body, c, step, callee)
	}
	// Collections are producer-specific and top-level. Nested guidance/examples
	// must never become proof that the requested graph fact was returned.
	collection := func(key string, accept func(map[string]any) bool) bool {
		rows, _ := body[key].([]any)
		for _, value := range rows {
			if row, ok := value.(map[string]any); ok && accept(row) {
				return true
			}
		}
		return false
	}
	switch oracle {
	case "source":
		source, _ := body["source"].(string)
		if filepath.Ext(c.File) == ".go" {
			var valid bool
			source, valid = editProbeSourceDeclaration(body, c.File, step.Marker)
			if !valid {
				return false
			}
		}
		if filepath.Ext(c.File) == ".ts" || filepath.Ext(c.File) == ".py" || (c.EditTool == "edit.write" || c.EditTool == "edit.batch" || c.EditTool == "edit.symbol" || c.EditKind != "") {
			id, _ := body["id"].(string)
			path, _ := body["file_path"].(string)
			if !editProbeSourceID(id, c.File, step.Marker) || !editProbeFixturePath(path, c.File) {
				return false
			}
		}
		if c.EditKind == "append_leaf" {
			return body["name"] == step.Marker && editProbeLeafSource(c.File, source, step.Marker)
		}
		return body["name"] == step.Marker && editProbeFixtureSource(c.File, editProbeCrossFilePlain(c, source), step.Marker, callee)
	case "file":
		source, _ := body["content"].(string)
		if filepath.Ext(c.File) == ".ts" || filepath.Ext(c.File) == ".py" || (c.EditTool == "edit.write" || c.EditTool == "edit.batch" || c.EditTool == "edit.symbol" || c.EditKind != "") {
			path, _ := body["path"].(string)
			if !editProbeFixturePath(path, c.File) {
				return false
			}
		}
		if c.EditKind == "append_leaf" {
			return editProbeLeafSource(c.File, source, step.Marker)
		}
		return editProbeFixtureSource(c.File, editProbeCrossFilePlain(c, source), step.Marker, callee)
	case "text":
		return collection("matches", func(row map[string]any) bool {
			path, _ := row["path"].(string)
			text, _ := row["text"].(string)
			line, err := strconvEditProbeUint(row["line"])
			if filepath.Ext(c.File) == ".ts" {
				textCallee := callee
				if c.EditKind == "append_leaf" {
					textCallee = ""
				}
				valid, correct := editProbeTypeScriptFixture(text, step.Marker, textCallee)
				return err == nil && line > 0 && editProbeFixturePath(path, c.File) && valid && correct
			}
			if filepath.Ext(c.File) == ".py" {
				return err == nil && line > 0 && editProbeFixturePath(path, c.File) && strings.TrimSuffix(text, "\r") == "def "+step.Marker+"():"
			}
			return err == nil && line > 0 && (path == c.File || strings.HasSuffix(path, "/"+c.File)) && editProbeGoTextDeclares(text, step.Marker)
		})
	case "callers", "call_chain":
		if step.BeforeSymbol != "" && !editProbeRenameCensus(body, c, step) {
			return false
		}
		if c.EditKind == "append_leaf" {
			return editProbeLeafRelations(body, c, step)
		}
		return collection("edges", func(row map[string]any) bool {
			from, _ := row["from"].(string)
			to, _ := row["to"].(string)
			calleeFile := c.File
			if c.EditKind == "add_crossfile_call" {
				calleeFile, _, _ = editProbeCrossFileCallee(c)
			}
			return row["kind"] == "calls" && editProbeSourceID(from, c.File, step.Marker) && editProbeSourceID(to, calleeFile, callee)
		})
	case "summary", "editing_context", "search_visible":
		key := map[string]string{"summary": "nodes", "editing_context": "defines", "search_visible": "results"}[oracle]
		return collection(key, func(row map[string]any) bool {
			id, _ := row["id"].(string)
			return editProbeSourceID(id, c.File, step.Marker)
		})
	default:
		return false
	}
}

// editProbeGoTextDeclares reports whether one text-search line holds
// "func <marker>" with an identifier boundary on each side. A plain substring
// match also accepts any longer name that starts with the marker, such as the
// <marker>Before declaration a rename starts from, so the pre-edit line would
// count as the edit already being visible.
func editProbeGoTextDeclares(text, marker string) bool {
	needle := "func " + marker
	for from := 0; ; {
		at := strings.Index(text[from:], needle)
		if at < 0 {
			return false
		}
		start, end := from+at, from+at+len(needle)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if !editProbeGoIdentifierRune(before) && !editProbeGoIdentifierRune(after) {
			return true
		}
		from = start + 1
	}
}

func editProbeGoIdentifierRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// Compact rows prove presence only: the marker, or from the marker's call
// chain the callee, as a top-level function row at its owned fixture path.
// Relation answers must also report at least one edge; they still do not show
// which edge or its tier. Truncated rows prove presence, never absence.
func editProbeCompactCorrect(oracle string, answer editProbeCompactAnswer, c Corpus, step editProbeStep, callee string) bool {
	operation := map[string]string{"summary": "read.summary", "search_visible": "search.symbols", "callers": "relations.callers", "call_chain": "trace.call_chain"}[oracle]
	if operation == "" || answer.operation != operation {
		return false
	}
	name, file := step.Marker, c.File
	if oracle == "call_chain" {
		name = callee
		if c.EditKind == "add_crossfile_call" {
			file, _, _ = editProbeCrossFileCallee(c)
		}
	}
	if (oracle == "callers" || oracle == "call_chain") && answer.edges < 1 {
		return false
	}
	for _, row := range answer.rows {
		if row.Kind == "function" && row.Qualified == name && row.Owner == "" && editProbeFixturePath(row.Path, file) {
			return true
		}
	}
	return false
}

func editProbeClaimsFresh(body map[string]any) bool {
	reportedTier := false
	if labels, ok := body[editProbeTierLabelsKey].(editProbeTierLabels); ok {
		reportedTier = len(labels) > 0
		for _, label := range labels {
			if label.State == "fresh" {
				return true
			}
		}
	}
	freshness, _ := body["freshness"].(map[string]any)
	for _, row := range []map[string]any{body, freshness} {
		for _, field := range []string{"graph_freshness", "freshness_state"} {
			if state, ok := row[field].(string); ok && state != "" {
				if state == "fresh" {
					return true
				}
				reportedTier = true
			}
		}
	}
	// A successful watcher wait can accompany an explicitly pending graph.
	if reportedTier {
		return false
	}
	return body["freshness"] == "fresh" || body["state"] == "fresh" || body["fresh"] == true ||
		freshness["state"] == "fresh" || freshness["fresh"] == true
}

func strconvEditProbeUint(value any) (uint64, error) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, errors.New("missing integer identity")
	}
	var n uint64
	if _, err := fmt.Sscanf(number.String(), "%d", &n); err != nil {
		return 0, err
	}
	if fmt.Sprint(n) != number.String() {
		return 0, errors.New("noncanonical integer identity")
	}
	return n, nil
}

func editProbeNS(value any) (int64, error) {
	if value == nil {
		return 0, errors.New("missing duration")
	}
	ms, ok := new(big.Rat).SetString(fmt.Sprint(value))
	if !ok || ms.Sign() < 0 {
		return 0, errors.New("invalid nonnegative duration")
	}
	ns := new(big.Rat).Mul(ms, big.NewRat(1000000, 1))
	if !ns.IsInt() || !ns.Num().IsInt64() {
		return 0, errors.New("nonintegral/out-of-range nanoseconds")
	}
	return ns.Num().Int64(), nil
}

type editProbeWindow struct {
	WallNS            int64 `json:"wall_ns"`
	SumNS             int64 `json:"sum_ns"`
	ResidualNS        int64 `json:"residual_ns"`
	WithinFivePercent bool  `json:"within_five_percent"`
}

func checkEditProbeWindow(wall any, phases map[string]any) (editProbeWindow, error) {
	ns, err := editProbeNS(wall)
	if err != nil {
		return editProbeWindow{WallNS: ns}, err
	}
	return checkEditProbeWindowNS(ns, phases)
}

func checkEditProbeWindowNS(ns int64, phases map[string]any) (editProbeWindow, error) {
	out := editProbeWindow{WallNS: ns}
	if ns < 0 {
		return out, errors.New("negative window")
	}
	if len(phases) == 0 {
		return out, errors.New("no observed phase values")
	}
	for name, value := range phases {
		if value == nil {
			continue
		}
		n, err := editProbeNS(value)
		if err != nil {
			return out, fmt.Errorf("%s: %w", name, err)
		}
		if out.SumNS > math.MaxInt64-n {
			return out, errors.New("phase subtotal overflow")
		}
		out.SumNS += n
	}
	if out.SumNS > out.WallNS {
		return out, errors.New("phase subtotal exceeds its wall")
	}
	out.ResidualNS = out.WallNS - out.SumNS
	out.WithinFivePercent = out.ResidualNS <= out.WallNS/20
	if !out.WithinFivePercent {
		return out, errors.New("accounting residual exceeds five percent")
	}
	return out, nil
}

type editProbeAccounting struct {
	Shared    *editProbeSharedReference `json:"shared_owner,omitempty"`
	State     string                    `json:"state"`
	RPCID     string                    `json:"bound_rpc_id"`
	Requested uint64                    `json:"requested_generation"`
	Applied   uint64                    `json:"applied_generation"`
	A         *editProbeWindow          `json:"acknowledgement"`
	P         *editProbeWindow          `json:"physical"`
	B         *editProbeWindow          `json:"requested_background"`
	R         *editProbeWindow          `json:"read_assisted_publisher,omitempty"`
	Reasons   []string                  `json:"reasons"`
	// The receipt's own typed B refusal when the accounting ended
	// terminal_unavailable_background; reported in the summary census.
	BackgroundRefusal *editProbeBackgroundRefusal `json:"background_refusal,omitempty"`
}

// The fields of a terminal receipt's requested_background_unavailable that
// editProbeOwnedBackgroundRefusal validated.
type editProbeBackgroundRefusal struct {
	Reason                 string `json:"reason"`
	BindingPredicate       string `json:"binding_predicate"`
	BackgroundStage        string `json:"background_stage"`
	AcceptedAttemptStage   string `json:"accepted_attempt_stage"`
	RequestedGeneration    uint64 `json:"requested_generation"`
	LastObservedGeneration uint64 `json:"last_observed_generation"`
}

func editProbeBackgroundRefusalOf(status map[string]any, reason string) *editProbeBackgroundRefusal {
	diagnostic, _ := status["requested_background_unavailable"].(map[string]any)
	out := &editProbeBackgroundRefusal{Reason: reason}
	out.BindingPredicate, _ = diagnostic["binding_predicate"].(string)
	out.BackgroundStage, _ = diagnostic["background_stage"].(string)
	out.AcceptedAttemptStage, _ = diagnostic["accepted_attempt_stage"].(string)
	out.RequestedGeneration, _ = strconvEditProbeUint(diagnostic["requested_generation"])
	out.LastObservedGeneration, _ = strconvEditProbeUint(diagnostic["last_observed_generation"])
	return out
}

// editProbeCountedNoWait reports whether the original committed ACK never
// waited for its publication, so that its retained receipt may count that
// wait as not applicable: a local ACK, or a linked checkout's full ACK that
// returned before the checkout's queued publication. checkoutID is the run's
// own admitted linked view for the edit's route, empty for the primary.
func editProbeCountedNoWait(ack, status map[string]any, tool, mutationID, checkoutID string) bool {
	return localFileAcknowledgementMatches(ack, status, tool, mutationID) ||
		linkedFullAcknowledgementMatches(ack, status, tool, mutationID, checkoutID)
}

func localFileAcknowledgementMatches(ack, status map[string]any, tool, mutationID string) bool {
	return committedFileAcknowledgementMatches(ack, status, tool, mutationID, "local")
}

// A linked checkout's full ACK is served by the checkout's own queued
// publication, which it does not wait for. Only the run's admitted checkout,
// named by both the ACK's view and its receipt, with the ACK still reporting
// its publication pending, makes that ACK eligible. A full ACK that waited,
// a primary ACK and any other checkout's claim stay strict.
func linkedFullAcknowledgementMatches(ack, status map[string]any, tool, mutationID, checkoutID string) bool {
	view, _ := ack["freshness"].(map[string]any)
	if checkoutID == "" || ack["reindex_pending"] != true || view["checkout_id"] != checkoutID || status["checkout_id"] != checkoutID {
		return false
	}
	return committedFileAcknowledgementMatches(ack, status, tool, mutationID, "full")
}

// Bind the ACK to its exact single-file operation and retained receipt.
// Only edit.file also qualifies under the linked full ACK rule.
func committedFileAcknowledgementMatches(ack, status map[string]any, tool, mutationID, ackMode string) bool {
	var producer, outcome string
	switch {
	case tool == "edit.file":
		producer, outcome = "edit_file", "applied"
	case ackMode == "local" && tool == "edit.symbol":
		producer, outcome = "edit_symbol", "applied"
	case ackMode == "local" && tool == "edit.write":
		producer, outcome = "write_file", "overwritten"
	default:
		return false
	}
	if mutationID == "" || ack["status"] != outcome ||
		ack["ack_mode"] != ackMode || ack["disk_status"] != "committed" || ack["mutation_id"] != mutationID {
		return false
	}
	if replayed, present := ack["replayed"]; present && replayed != false {
		return false
	}
	if status["found"] != true || status["tool"] != producer || status["ack_mode"] != ackMode ||
		status["disk_status"] != "committed" || status["mutation_id"] != mutationID {
		return false
	}
	receipt, _ := ack["mutation_receipt"].(string)
	digest, _ := ack["content_sha256"].(string)
	commit, commitErr := strconvEditProbeUint(ack["commit_seq"])
	observedCommit, observedErr := strconvEditProbeUint(status["commit_seq"])
	return receipt != "" && status["receipt"] == receipt && digest != "" && status["content_sha256"] == digest &&
		commitErr == nil && observedErr == nil && commit > 0 && observedCommit == commit
}

func checkEditProbeAccounting(status map[string]any, receipt string) editProbeAccounting {
	return checkEditProbeAccountingWithAcknowledgement(status, receipt, "reindex_generation", nil, false)
}

// A symbol splice has no ACK parser gate, but only the actual offered tool
// and the retained status's matching producer identity can select that rule.
func checkEditProbeAccountingForTool(status map[string]any, receipt, tool string) editProbeAccounting {
	if tool == "edit.symbol" {
		if status["tool"] != "edit_symbol" {
			return editProbeAccounting{State: "unavailable", Reasons: []string{"status tool does not match offered edit.symbol"}}
		}
		return checkEditProbeAccountingWithAcknowledgement(status, receipt, "reindex_generation", nil, true)
	}
	return checkEditProbeAccounting(status, receipt)
}

// checkEditProbeAcknowledgement validates A and receipt/generation identities only.
// Callers retain every reason before validating their distinct execution owner.
func checkEditProbeAcknowledgement(status map[string]any, receipt, requestedField string, sharedAcknowledgement map[string]any, parseMayBeInapplicable bool) editProbeAccounting {
	return checkEditProbeAcknowledgementWithWaitDisposition(status, receipt, requestedField, sharedAcknowledgement, parseMayBeInapplicable, false)
}

// Callers stay strict unless the original committed ACK and receipt establish
// no-wait eligibility: editProbeCountedNoWait for a single-file receipt, and
// for batch members the batch rule in edit_probe_batch.go (a local ACK whose
// request did not require fresh, matched by batchAcknowledgementMatches). The
// producer must still attest the skipped phase.
func checkEditProbeAcknowledgementWithWaitDisposition(status map[string]any, receipt, requestedField string, sharedAcknowledgement map[string]any, parseMayBeInapplicable, countedNoWait bool) editProbeAccounting {
	out := editProbeAccounting{State: "unavailable"}
	fail := func(reason string) { out.Reasons = append(out.Reasons, reason) }
	if status["receipt"] != receipt {
		fail("receipt identity mismatch")
	}
	requested, err := strconvEditProbeUint(status[requestedField])
	if err != nil || requested == 0 {
		fail("requested generation unavailable")
	}
	out.Requested = requested
	applied, err := strconvEditProbeUint(status["applied_generation"])
	if err != nil || applied < requested {
		fail("applied generation unavailable")
	}
	out.Applied = applied
	ack, _ := status["acknowledgement"].(map[string]any)
	if sharedAcknowledgement != nil {
		ack = sharedAcknowledgement
	}
	out.RPCID, _ = ack["rpc_id"].(string)
	if out.RPCID == "" || ack["disjoint_observed_intervals"] != true {
		fail("bound disjoint A identity unavailable")
	}
	aPhases, _ := ack["observed_execution_ms"].(map[string]any)
	aStates, _ := ack["phase_states"].(map[string]any)
	for _, name := range []string{"caller_result", "disk_write", "edit_control", "middleware", "parse", "publish", "reindex_wait", "reply_prepare"} {
		if name == "reindex_wait" && countedNoWait {
			counts, _ := ack["counts"].(map[string]any)
			count, _ := counts[name].(map[string]any)
			started, se := strconvEditProbeUint(count["started"])
			completed, ce := strconvEditProbeUint(count["completed"])
			na, ne := strconvEditProbeUint(count["not_applicable"])
			_, present := aPhases[name]
			ackPhases, _ := ack["phases_ms"].(map[string]any)
			_, ackPresent := ackPhases[name]
			if present && ackPresent && ackPhases[name] == nil && aPhases[name] == nil && aStates[name] == "not_applicable" && se == nil && ce == nil && ne == nil && started > 0 && completed == started && na == started {
				continue
			}
		}
		// The actual batch text-splice handler explicitly records that it
		// performs no parser gate. Preserve that null applicability state;
		// missing/unknown work and an applicable parse never get this escape.
		_, phasePresent := aPhases[name]
		if name == "parse" && phasePresent && parseMayBeInapplicable && ack["parse_scope"] == "not_applicable_text_splice" && aStates[name] == "not_applicable" && aPhases[name] == nil {
			continue
		}
		if aPhases[name] == nil || aStates[name] != "measured" {
			fail("missing applicable A phase " + name)
		}
	}
	a, e := checkEditProbeWindow(ack["caller_response_ready_ms"], aPhases)
	if e != nil {
		fail("A: " + e.Error())
	} else {
		out.A = &a
	}
	return out
}

// A batch's shared RPC owner is supplied separately from its per-file P/B/R
// owner. The windows remain independent; no map is merged into a synthetic
// physical mutation_status reply and A is never added to background work.
func checkEditProbeAccountingWithAcknowledgement(status map[string]any, receipt, requestedField string, sharedAcknowledgement map[string]any, parseMayBeInapplicable bool) editProbeAccounting {
	return checkEditProbeAccountingWithWaitDisposition(status, receipt, requestedField, sharedAcknowledgement, parseMayBeInapplicable, false)
}

func checkEditProbeAccountingWithWaitDisposition(status map[string]any, receipt, requestedField string, sharedAcknowledgement map[string]any, parseMayBeInapplicable, countedNoWait bool) editProbeAccounting {
	out := checkEditProbeAcknowledgementWithWaitDisposition(status, receipt, requestedField, sharedAcknowledgement, parseMayBeInapplicable, countedNoWait)
	fail := func(reason string) { out.Reasons = append(out.Reasons, reason) }
	requested, applied := out.Requested, out.Applied
	// Shared execution has a distinct owner/domain proof. Even malformed or
	// unknown versions cannot fall through to valid-looking per-file numbers.
	// Preserve the independently validated A window without borrowing P/B.
	// In name order: a frozen proof carries several such fields, and the
	// reason must name the same one for identical status replies.
	for _, name := range slices.Sorted(maps.Keys(status)) {
		if strings.HasPrefix(name, "shared_owner_accounting_v") {
			fail("shared-owner claim requires explicit bound owner validation: " + name)
			return out
		}
	}
	original, _ := status["phase_timing"].(map[string]any)
	publication, _ := status["publication_phases"].(map[string]any)
	ownerKnown := status["receipt"] == receipt && requested > 0 && applied >= requested
	physical := original
	if applied > requested {
		if original["patch_wall_ms"] != nil || original["patch_accounting"] != nil {
			fail("coalesced receipt borrowed accepted P")
		}
		winner, _ := status["coalesced_publication"].(map[string]any)
		wReq, _ := strconvEditProbeUint(winner["requested_generation"])
		wApplied, _ := strconvEditProbeUint(winner["applied_generation"])
		pub, _ := winner["publication_phases"].(map[string]any)
		ticket, _ := strconvEditProbeUint(pub["ticket"])
		originalPublication, _ := status["publication_phases"].(map[string]any)
		if wReq != requested || wApplied != applied || ticket != applied || winner["scope"] != "independent_physical_winner_serving_coalesced_receipt" || pub["source"] != "canonical_coalesced_attempt" || pub["key"] == originalPublication["key"] {
			ownerKnown = false
			fail("independent serving identity mismatch")
		}
		publication = pub
		timings, _ := winner["timings"].(map[string]any)
		physical, _ = timings["phase_timing"].(map[string]any)
	}
	pAccounting, _ := physical["patch_accounting"].(map[string]any)
	pTicket, _ := strconvEditProbeUint(pAccounting["attempt_ticket"])
	pRetry, retryErr := strconvEditProbeUint(pAccounting["attempt_retry"])
	if pAccounting["observed_partition_complete"] != true || pTicket != applied || retryErr != nil || pRetry != 0 {
		fail("applicable physical P unavailable")
	}
	pPhases, _ := pAccounting["phases_ms"].(map[string]any)
	pStates, _ := pAccounting["phase_states"].(map[string]any)
	duplicate := ownerKnown && editProbeObservedDuplicatePhysical(physical, publication, applied)
	if repair, present := status["read_assisted_publication"]; present {
		r, repairErr := checkEditProbeReadRepair(repair, status, receipt, requested)
		if repairErr != nil {
			fail("R: " + repairErr.Error())
		} else {
			out.R = &r
		}
	}
	if duplicate && out.R == nil {
		// A matching native receipt identifies an unexecuted P, not the
		// earlier publisher. Canonical work can publish before a newer
		// generation reaches this gate; a reader is only one possible cause.
		fail("actual publisher deep coverage unavailable")
	}
	for _, name := range []string{"gate_wait", "patch_parse", "apply", "search_lap", "resolve", "mtimes", "derived", "attempt_setup", "patch_inspection", "executor_control", "attempt_finalize", "cohort_admission", "lane_wait"} {
		if duplicate && out.R != nil && (name == "executor_control" || isEditProbeRepairDeepPhase(name)) {
			continue // explicitly unexecuted in P; validated independently in R
		}
		if pPhases[name] == nil || pStates[name] != "measured" {
			fail("missing applicable P phase " + name)
		}
	}
	p, e := checkEditProbeWindow(physical["patch_wall_ms"], pPhases)
	if e != nil {
		fail("P: " + e.Error())
	} else {
		out.P = &p
	}
	background, _ := status["requested_background"].(map[string]any)
	bReq, _ := strconvEditProbeUint(background["requested_generation"])
	bApplied, _ := strconvEditProbeUint(background["applied_generation"])
	if background["observed_partition_complete"] != true || background["scope"] != "accepted_scheduling_call_entry_to_serving_attempt_return" || !editProbeSupportedBackgroundCoverage(background) || background["sum_state"] != "partial" || bReq != requested || bApplied != applied {
		fail("requested B unavailable for actual topology/identity")
	}
	refusal, backgroundUnavailable := editProbeOwnedBackgroundRefusal(status, receipt, requested)
	if backgroundUnavailable {
		fail("requested B observed unavailable: " + refusal)
	}
	bPhases, _ := background["phases_ms"].(map[string]any)
	if _, duplicate := bPhases["debounce"]; duplicate {
		fail("whole debounce double-counted in B")
	}
	for _, name := range requestedBackgroundLapNamesForProbe {
		if bPhases[name] == nil {
			fail("missing B phase " + name)
		}
	}
	// In name order, so identical status replies give identical reasons.
	for _, name := range slices.Sorted(maps.Keys(pPhases)) {
		if value := pPhases[name]; value != nil && fmt.Sprint(value) != fmt.Sprint(bPhases[name]) {
			fail("B/P phase mismatch: " + name)
		}
	}
	b, e := checkEditProbeWindow(background["background_wall_ms"], bPhases)
	if e != nil {
		fail("B: " + e.Error())
	} else {
		out.B = &b
	}
	if len(out.Reasons) == 0 {
		out.State = "observed_single_window_checks_pass"
	} else if ownerKnown && backgroundUnavailable {
		out.State = "terminal_unavailable_background"
		out.BackgroundRefusal = editProbeBackgroundRefusalOf(status, refusal)
	} else if ownerKnown && (editProbeImmutablePartialPhysical(physical, publication, applied) ||
		duplicate && editProbeImmutablePartialReadRepair(status["read_assisted_publication"], status, receipt, requested)) {
		out.State = "terminal_partial_physical"
	}
	return out
}

// Receipt terminality can precede the actual serving return. Only the immutable
// late window proves that missing deep laps cannot arrive. A complete P with
// absent B must still wait: background publication follows physical publication.
// A complete duplicate P may precede R retention and B publication, so it
// cannot itself make absent publisher/background evidence terminal.
func editProbeImmutablePartialPhysical(physical, publication map[string]any, applied uint64) bool {
	accounting, ok := editProbePhysicalAccounting(physical, publication, applied)
	return ok && accounting["observed_partition_complete"] == false &&
		(accounting["sum_state"] == "missing_laps" || accounting["sum_state"] == "invalid_order")
}

func editProbePhysicalAccounting(physical, publication map[string]any, applied uint64) (map[string]any, bool) {
	if _, err := editProbeNS(physical["patch_wall_ms"]); err != nil || physical["clock"] != "monotonic" || publication["clock"] != "monotonic" || publication["terminal"] != true {
		return nil, false
	}
	key, _ := publication["key"].(string)
	ticket, err := strconvEditProbeUint(publication["ticket"])
	if key == "" || err != nil || ticket != applied || (publication["source"] != "mcp_edit" && publication["source"] != "canonical_coalesced_attempt") {
		return nil, false
	}
	accounting, _ := physical["patch_accounting"].(map[string]any)
	owner, err := strconvEditProbeUint(accounting["attempt_ticket"])
	_, retryErr := strconvEditProbeUint(accounting["attempt_retry"])
	if err != nil || owner != applied || retryErr != nil || accounting["scope"] != "accepted_winning_physical_attempt" {
		return nil, false
	}
	return accounting, true
}

func editProbeObservedDuplicatePhysical(physical, publication map[string]any, applied uint64) bool {
	accounting, ok := editProbePhysicalAccounting(physical, publication, applied)
	if !ok {
		return false
	}
	retry, retryErr := strconvEditProbeUint(accounting["attempt_retry"])
	if retryErr != nil || accounting["observed_partition_complete"] != true || accounting["execution_disposition"] != "native_mtime_duplicate" || accounting["sum_state"] != "partial" || retry != 0 {
		return false
	}
	phases, _ := accounting["phases_ms"].(map[string]any)
	states, _ := accounting["phase_states"].(map[string]any)
	for _, name := range []string{"gate_wait", "patch_parse", "apply", "search_lap", "resolve", "mtimes", "derived", "patch_analysis", "executor_control"} {
		if phases[name] != nil || states[name] != "not_applicable" {
			return false
		}
	}
	for _, name := range []string{"attempt_setup", "patch_inspection", "attempt_finalize", "cohort_admission", "lane_wait"} {
		if phases[name] == nil || states[name] != "measured" {
			return false
		}
	}
	window, err := checkEditProbeWindow(physical["patch_wall_ms"], phases)
	return err == nil && window.ResidualNS == 0
}

func editProbeFinished(graphTerminal, allCorrect, requireAccounting bool, accounting editProbeAccounting) bool {
	return graphTerminal && allCorrect && (!requireAccounting || editProbeAccountingTerminal(accounting))
}

func editProbeAccountingComplete(accounting editProbeAccounting) bool {
	return accounting.State == "observed_single_window_checks_pass" || accounting.State == "observed_shared_owner_windows_checks_pass"
}

// The typed terminal accounting states: the receipt says the missing window
// cannot arrive, and why. Collection ends on them, and a record that ends on
// one is not failed for its accounting; the state is reported in the summary
// censuses instead.
var editProbeTypedTerminalAccountingStates = map[string]bool{
	"terminal_unavailable_background":   true,
	"terminal_partial_physical":         true,
	"terminal_unavailable_shared_owner": true,
}

// One terminality predicate for the receipt loop's exit and the record rule,
// so the two cannot drift: accounting observed complete, or a typed terminal
// state.
func editProbeAccountingTerminal(accounting editProbeAccounting) bool {
	return editProbeAccountingComplete(accounting) || editProbeTypedTerminalAccountingStates[accounting.State]
}

// The record error for required accounting that never became terminal (the
// status-cycle bound, a deadline or a malformed receipt).
func editProbeAccountingNotTerminalError(accounting editProbeAccounting) string {
	return "A/P/B accounting not terminal: " + strings.Join(accounting.Reasons, "; ")
}

// The record rule under required accounting: an error only when the
// accounting is not terminal. A typed terminal state appends nothing.
func editProbeAccountingRecordError(accounting editProbeAccounting) (string, bool) {
	if editProbeAccountingTerminal(accounting) {
		return "", false
	}
	return editProbeAccountingNotTerminalError(accounting), true
}

// The accounting gap a receipt proof retains as its original accounting error.
func editProbeAccountingGap(accounting editProbeAccounting) string {
	return "A/P/B accounting unavailable: " + strings.Join(accounting.Reasons, "; ")
}

// A qualifier rewrites a record whose only shortfall is its accounting: a
// complete record with no error under a typed terminal state, or a record
// whose one error is that its accounting never became terminal. Any other
// failure blocks it.
func editProbeOnlyAccountingShortfall(record *editProbeRecord) bool {
	if editProbeAccountingTerminal(record.Accounting) {
		return record.Outcome == "complete" && len(record.Errors) == 0
	}
	return record.Outcome == "diagnostic_failure" && len(record.Errors) == 1 && record.Errors[0] == editProbeAccountingNotTerminalError(record.Accounting)
}

// Once a status loop awaits nothing but terminal accounting (the graph is
// fresh, every first-correct time is measured, and any assigned post-ACK
// coverage is in), the accounting gets this many consecutive unchanged status
// cycles to become terminal. A native-duplicate physical attempt whose
// earlier publisher is never reported stays unavailable indefinitely, and
// repeating identical status reads would only fill the per-edit raw evidence
// cap. The bound applies to any accounting that is not yet terminal, so late
// P or B evidence and unknown diagnostics that arrive after it leave an
// accounting gap.
const editProbeAccountingSettlePolls = 8

var editProbeAccountingUnsettledReason = fmt.Sprintf("accounting not terminal after %d unchanged status cycles with the graph fresh and every first-correct time measured", editProbeAccountingSettlePolls)

// editProbeAccountingSettle counts one status loop's consecutive evaluated
// cycles that await only terminal accounting and see it unchanged.
type editProbeAccountingSettle struct {
	last      []any
	unchanged int
}

// unsettled records one evaluated status cycle and reports whether the loop
// should stop with its accounting still unavailable. ready says that every
// exit condition other than terminal accounting held on this cycle;
// accounting is all the accounting the cycle observed. A cycle that is not
// ready, or whose accounting differs from the last counted one, restarts the
// count. Callers do not call it for a cycle in which a transaction, receipt
// or acknowledgement status read failed, so such a cycle neither counts nor
// resets: the bound counts successful observations, possibly with failed
// reads between them.
func (w *editProbeAccountingSettle) unsettled(ready bool, accounting ...any) bool {
	switch {
	case !ready:
		w.unchanged = 0
	case w.unchanged == 0 || !reflect.DeepEqual(w.last, accounting):
		w.last, w.unchanged = accounting, 1
	default:
		w.unchanged++
	}
	return w.unchanged >= editProbeAccountingSettlePolls
}

func editProbeSupportedBackgroundCoverage(background map[string]any) bool {
	if _, generationPresent := background["admission_predecessor_generation"]; generationPresent || background["admission_predecessor_stopped"] != nil {
		predecessor, e1 := strconvEditProbeUint(background["admission_predecessor_generation"])
		requested, e2 := strconvEditProbeUint(background["requested_generation"])
		if e1 != nil || e2 != nil || predecessor == 0 || predecessor >= requested || background["admission_predecessor_stopped"] != true {
			return false
		}
	}
	if background["coverage"] != "direct_requested_attempt" {
		if phases, ok := background["phases_ms"].(map[string]any); ok {
			if quiet, present := phases["requested_quiet_wait"]; present {
				ns, e := editProbeNS(quiet)
				if quiet == nil || e != nil || ns != 0 {
					return false
				}
			}
		}
	}
	count, present := background["observed_native_handoffs"]
	handoffs, err := strconvEditProbeUint(count)
	switch background["coverage"] {
	case "one_canceled_timer_one_native_successor":
		return !present || err == nil && handoffs == 1 // Historical single-handoff wire shape.
	case "successful_pre_callback_native_handoffs":
		return present && err == nil && handoffs >= 2
	case "direct_requested_attempt":
		requested, e1 := strconvEditProbeUint(background["requested_generation"])
		applied, e2 := strconvEditProbeUint(background["applied_generation"])
		phases, _ := background["phases_ms"].(map[string]any)
		quiet, observed := phases["requested_quiet_wait"]
		for _, name := range []string{"canceled_quiet_wait", "timer_stop", "coalescing_control", "successor_timer_arm", "successor_quiet_wait"} {
			value, exists := phases[name]
			ns, e := editProbeNS(value)
			if !exists || value == nil || e != nil || ns != 0 {
				return false
			}
		}
		return present && err == nil && handoffs == 0 && e1 == nil && e2 == nil && requested > 0 && applied == requested && observed && quiet != nil
	default:
		return false
	}
}

// Only an actual frozen refusal for this original publication can stop late-B
// collection. Missing B, unknown/malformed diagnostics and foreign owners wait.
// This is terminal failed coverage, never measured work or a successful edit.
func editProbeOwnedBackgroundRefusal(status map[string]any, receipt string, requested uint64) (string, bool) {
	if receipt == "" || status["receipt"] != receipt || requested == 0 || status["requested_background"] != nil {
		return "", false
	}
	original, _ := status["publication_phases"].(map[string]any)
	key, _ := original["key"].(string)
	ticket, ticketErr := strconvEditProbeUint(original["ticket"])
	if key == "" || ticketErr != nil || ticket != requested || original["source"] != "mcp_edit" || original["clock"] != "monotonic" {
		return "", false
	}
	diagnostic, _ := status["requested_background_unavailable"].(map[string]any)
	dReq, reqErr := strconvEditProbeUint(diagnostic["requested_generation"])
	last, lastErr := strconvEditProbeUint(diagnostic["last_observed_generation"])
	applied, appliedErr := strconvEditProbeUint(status["applied_generation"])
	handoffs, countErr := strconvEditProbeUint(diagnostic["observed_native_handoffs"])
	if diagnostic["scope"] != "requested_background_observation" || diagnostic["publication_key"] != key || reqErr != nil || dReq != requested || lastErr != nil || last < requested || appliedErr != nil || last > applied || countErr != nil || handoffs > 0 && last == requested {
		return "", false
	}
	reason, _ := diagnostic["reason"].(string)
	switch reason {
	case "foreign_timer_identity", "invalid_timing_order", "timing_overflow", "handoff_count_overflow", "unobserved_timer_handoff", "repeated_timer_arm", "missing_timer_arm", "observed_successor", "preexisting_path_work", "preexisting_timer_stop_not_successful", "timer_stop_not_successful", "timer_callback_already_started", "requested_callback_started", "timer_claim_superseded", "retry_or_backoff", "serving_attempt_unavailable", "serving_attempt_binding_mismatch", "physical_evidence_incomplete":
		return reason, true
	default:
		return "", false
	}
}

var requestedBackgroundLapNamesForProbe = []string{"scheduling_admission_setup", "initial_timer_arm", "canceled_quiet_wait", "timer_stop", "coalescing_control", "successor_timer_arm", "successor_quiet_wait"}
