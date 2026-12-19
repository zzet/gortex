package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

type negativeQueryChannel struct {
	Present        bool `json:"present"`
	Null           bool `json:"null"`
	Valid          bool `json:"valid_results_shape"`
	Rows           int  `json:"rows"`
	Total          any  `json:"total"`
	Truncated      any  `json:"truncated"`
	BudgetCut      any  `json:"budget_cut"`
	LimitCut       any  `json:"limit_cut"`
	HasCursor      bool `json:"has_cursor"`
	FoundExact     bool `json:"found_exact_old_id_and_name"`
	HasOldIdentity bool `json:"has_old_id_or_name"`
	Complete       bool `json:"complete"`
	body           map[string]any
}

func negativeQueryScalar(v any) any {
	switch value := v.(type) {
	case nil, bool, float64:
		return value
	case string:
		if len(value) <= 128 {
			return value
		}
		return "oversize string field"
	default:
		return fmt.Sprintf("unexpected scalar type %T", v)
	}
}

func negativeQuerySummarize(raw json.RawMessage, oldID, oldName string) negativeQueryChannel {
	out := negativeQueryChannel{Present: len(raw) > 0, Null: bytes.Equal(raw, []byte("null"))}
	if !out.Present || out.Null || json.Unmarshal(raw, &out.body) != nil || out.body == nil {
		return out
	}
	rows, valid := out.body["results"].([]any)
	if !valid {
		return out
	}
	out.Valid = true
	out.Rows = len(rows)
	out.Total = negativeQueryScalar(out.body["total"])
	out.Truncated = negativeQueryScalar(out.body["truncated"])
	out.BudgetCut = negativeQueryScalar(out.body["_truncated_by_budget"])
	out.LimitCut = negativeQueryScalar(out.body["_truncated_by_limit"])
	cursor := out.body["next_cursor"]
	out.HasCursor = cursor != nil && cursor != ""
	total, countValid := out.Total.(float64)
	out.Complete = countValid && total == float64(len(rows)) && out.Truncated == false && !out.HasCursor
	for _, key := range []string{"_truncated_by_budget", "_truncated_by_limit"} {
		if v, present := out.body[key]; present && v != false {
			out.Complete = false
		}
	}
	if v, present := out.body["count_is_exact"]; present && v != true {
		out.Complete = false
	}
	for _, rawRow := range rows {
		row, ok := rawRow.(map[string]any)
		if !ok {
			out.Valid = false
			out.Complete = false
			continue
		}
		id, idOK := row["id"].(string)
		name, nameOK := row["name"].(string)
		if !idOK || id == "" || !nameOK || name == "" {
			out.Valid = false
			out.Complete = false
		}
		out.FoundExact = out.FoundExact || id == oldID && name == oldName
		out.HasOldIdentity = out.HasOldIdentity || id == oldID || name == oldName
	}
	return out
}

// The byte witnesses are registered in-process SDK JSON, not a reconstructed
// native socket frame. Diagnostics bound the printed prefix only; semantic
// checks inspect both actual returned channels in memory without trimming.
type negativeQueryObservation struct {
	Request           json.RawMessage      `json:"registered_request_json"`
	ReplyBytes        int                  `json:"registered_reply_json_bytes"`
	ReplySHA          string               `json:"registered_reply_json_sha256"`
	ReplyPrefixCut    bool                 `json:"diagnostic_prefix_cut"`
	ProtocolError     string               `json:"protocol_error"`
	IsError           json.RawMessage      `json:"actual_isError_field,omitempty"`
	IsErrorPresent    bool                 `json:"isError_present"`
	IsErrorValueValid bool                 `json:"isError_value_valid"`
	TextBlocks        int                  `json:"text_blocks"`
	ExpectedID        string               `json:"expected_target_id"`
	ExpectedName      string               `json:"expected_target_name"`
	Text              negativeQueryChannel `json:"content_json"`
	Structured        negativeQueryChannel `json:"structuredContent"`
	ChannelsAgree     bool                 `json:"channels_agree"`
	FullValueChecked  bool                 `json:"full_returned_value_checked_in_memory"`
	ReplyPrefix       string               `json:"registered_reply_prefix_base64"`
	result            *mcplib.CallToolResult
}

func negativeQueryRegisteredCall(s *Server, ctx context.Context, id int, name string, args map[string]any, oldID, oldName string) negativeQueryObservation {
	out := negativeQueryObservation{ExpectedID: oldID, ExpectedName: oldName}
	if !s.IsToolEnabledForSession(ctx, name) {
		out.ProtocolError = "disabled registered tool"
		return out
	}
	s.EnsureToolPromotedForSession(ctx, name)
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		out.ProtocolError = err.Error()
		return out
	}
	out.Request = frame
	reply := s.MCPServer().HandleMessage(WithAuthorizedToolCall(ctx, name), frame)
	raw, err := json.Marshal(reply)
	if err != nil {
		out.ProtocolError = err.Error()
		return out
	}
	out.ReplyBytes = len(raw)
	out.ReplySHA = fmt.Sprintf("%x", sha256.Sum256(raw))
	bound := min(len(raw), 64<<10)
	out.ReplyPrefix = base64.StdEncoding.EncodeToString(raw[:bound])
	out.ReplyPrefixCut = bound < len(raw)
	var env struct {
		Error  json.RawMessage `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &env) != nil {
		out.ProtocolError = "invalid registered reply JSON"
		return out
	}
	if len(env.Error) > 0 && !bytes.Equal(env.Error, []byte("null")) {
		out.ProtocolError = "registered protocol error; retained in bounded reply prefix"
		return out
	}
	if len(env.Result) == 0 {
		out.ProtocolError = "missing registered result"
		return out
	}
	if json.Unmarshal(env.Result, &out.result) != nil || out.result == nil {
		out.ProtocolError = "invalid registered result"
		return out
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(env.Result, &fields) != nil {
		out.ProtocolError = "invalid result fields"
		return out
	}
	out.IsError = fields["isError"]
	out.IsErrorPresent = len(out.IsError) > 0
	out.IsErrorValueValid = !out.IsErrorPresent || bytes.Equal(out.IsError, []byte("true")) || bytes.Equal(out.IsError, []byte("false"))
	var content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(fields["content"], &content) == nil {
		for _, block := range content {
			if block.Type == "text" {
				out.TextBlocks++
			}
		}
	}
	// Match the payload/known-note contract in bench/load/edit_output_decode.go.
	// The registered tool reply must use its declared JSON channel. Do not
	// choose structuredContent because a text payload looks inconvenient.
	payload, payloadErr := negativeQueryDeclaredPayload(env.Result, false)
	if payloadErr != nil {
		out.ProtocolError = "declared JSON payload contract: " + payloadErr.Error()
	} else {
		out.Text = negativeQuerySummarize(payload, oldID, oldName)
	}
	out.Structured = negativeQuerySummarize(fields["structuredContent"], oldID, oldName)
	out.ChannelsAgree = !out.Structured.Present || out.Text.Valid && out.Structured.Valid && reflect.DeepEqual(out.Text.body, out.Structured.body)
	out.FullValueChecked = true
	return out
}

func negativeQueryDeclaredPayload(raw json.RawMessage, allowEmpty bool) ([]byte, error) {
	var envelope struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.IsError || len(envelope.Content) < 1 || len(envelope.Content) > 3 || envelope.Content[0].Type != "text" || envelope.Content[0].Text == nil || *envelope.Content[0].Text == "" && !allowEmpty {
		return nil, errors.New("output requires one successful payload and only known auxiliary notes")
	}
	lastNoteKind := 0
	for _, item := range envelope.Content[1:] {
		kind := 0
		if item.Text != nil {
			kind = negativeQuerySessionNoteKind(*item.Text)
		}
		if item.Type != "text" || kind <= lastNoteKind {
			return nil, errors.New("unknown or duplicate auxiliary output content")
		}
		lastNoteKind = kind
	}
	return []byte(*envelope.Content[0].Text), nil
}

func negativeQuerySessionNoteKind(text string) int {
	const nudge = ". Every location returned so far is real and citeable — if you are localizing or answering a question, consider writing your conclusion from what you already hold and fetching only what it still lacks. This note appears once.)"
	const escalation = " granular reads in a row. You likely have enough — answer NOW with your current best candidate and its evidence: name the file and the symbol, citing the locations already returned. A confident partial answer beats an exhausted turn budget with no answer."
	const alternative = " If one more look is genuinely needed, a single explore call with the request in plain words returns the ranked neighborhood — symbols, source, call paths — in one response."
	for _, form := range []struct {
		prefix, suffix string
		minimum, kind  int
	}{
		{"(Session note: graph read #", nudge, 6, 1},
		{"(Session note: ", escalation + " This note will not repeat.)", 10, 2},
		{"(Session note: ", escalation + alternative + " This note will not repeat.)", 10, 2},
	} {
		if !strings.HasPrefix(text, form.prefix) || !strings.HasSuffix(text, form.suffix) {
			continue
		}
		digits := strings.TrimSuffix(strings.TrimPrefix(text, form.prefix), form.suffix)
		n, err := strconv.Atoi(digits)
		if err == nil && n >= form.minimum && strconv.Itoa(n) == digits {
			return form.kind
		}
	}
	return 0
}

func (o negativeQueryObservation) present() bool {
	return o.ProtocolError == "" && o.result != nil && !o.result.IsError && o.IsErrorValueValid && o.Text.Valid && o.Text.FoundExact && o.ChannelsAgree
}

func (o negativeQueryObservation) afterState() string {
	if o.ProtocolError != "" || o.result == nil || o.result.IsError || !o.IsErrorValueValid || !o.Text.Valid || !o.ChannelsAgree {
		return "UNKNOWN"
	}
	if o.Text.HasOldIdentity {
		return "OLD_ID_OR_NAME_RETURNED"
	}
	if o.Text.Complete {
		return "COMPLETE_ABSENCE"
	}
	return "UNKNOWN"
}
