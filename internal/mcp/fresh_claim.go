package mcp

import (
	"strings"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	// freshReasonGraphPending: the wait before the handler ended fresh, and
	// the answer's own tier label, read after the handler, says its relations
	// are pending or incomplete. The label is the later observation, so the
	// answer is not fresh.
	freshReasonGraphPending = "graph_pending"
	// freshReasonGraphFailed: as above, with a failed publication in scope.
	freshReasonGraphFailed = "graph_failed"
)

// reconcileFreshClaim keeps one freshness block from contradicting itself:
// fresh:true never stands beside graph_freshness pending or failed, or
// complete:false.
func reconcileFreshClaim(fields map[string]any) {
	reconcileFreshAgainst(fields, fields)
}

// reconcileFreshAgainst withdraws fields' fresh:true claim when label, the
// answer's tier label, says the answer is pending, failed or incomplete.
// fresh_reason names why, unless a reason is already set.
func reconcileFreshAgainst(fields, label map[string]any) {
	if fields == nil || label == nil {
		return
	}
	if fresh, _ := fields["fresh"].(bool); !fresh {
		return
	}
	reason := ""
	state, _ := label["graph_freshness"].(string)
	switch state {
	case "pending":
		reason = freshReasonGraphPending
	case "failed":
		reason = freshReasonGraphFailed
	default:
		if complete, present := label["complete"].(bool); present && !complete {
			reason = freshReasonGraphPending
		}
	}
	if reason == "" {
		return
	}
	fields["fresh"] = false
	if _, present := fields["fresh_reason"]; !present {
		fields["fresh_reason"] = reason
	}
}

// answerFreshnessLabel is the tier label an answer already carries, in
// whichever channel its format put it: the response meta, the JSON
// freshness block, a GCX header, or the leading line of a text answer. Only
// the label fields are returned. asObj is the decoded JSON body, if any.
func answerFreshnessLabel(res *mcp.CallToolResult, text string, asObj map[string]any) map[string]any {
	label := make(map[string]any, 2)
	copyLabel := func(from map[string]any) {
		if state, ok := from["graph_freshness"].(string); ok {
			label["graph_freshness"] = state
		}
		if complete, ok := from["complete"].(bool); ok {
			label["complete"] = complete
		}
	}
	if res != nil && res.Meta != nil {
		if previous, ok := res.Meta.AdditionalFields["freshness"].(map[string]any); ok {
			copyLabel(previous)
		}
	}
	if block, ok := asObj["freshness"].(map[string]any); ok {
		copyLabel(block)
	}
	if text == "" {
		return label
	}
	if strings.HasPrefix(text, wire.Tag) {
		head, _, _ := strings.Cut(text, wire.RowSep)
		for _, state := range []string{"pending", "failed"} {
			if strings.Contains(head, " graph_freshness="+state) {
				label["graph_freshness"] = state
			}
		}
		return label
	}
	// renderFreshnessLine's "<scope>: <state> (<n> files)".
	line, _, _ := strings.Cut(text, "\n")
	for _, scope := range []string{"relations", "derived"} {
		for _, state := range []string{"pending", "failed"} {
			if strings.HasPrefix(line, scope+": "+state+" (") {
				label["graph_freshness"] = state
			}
		}
	}
	return label
}
