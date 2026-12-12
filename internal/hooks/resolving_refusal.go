package hooks

import (
	"encoding/json"
	"sync"
)

// toolErrorResolving is the daemon's error_code for a tool that follows calls
// or references while warmup has made symbols searchable but has not resolved
// references yet. internal/hooks does not link internal/mcp, so the literal is
// repeated here (mcp.ErrCodeResolving).
const toolErrorResolving = "resolving"

// resolvingRefusals names the tools whose latest answer in this hook process
// was a resolving refusal, over the daemon socket or the HTTP surface. Such a
// refusal is an answer, not an unreachable bridge: callServerTool still
// returns "", and a caller that would otherwise report a dead or slow bridge
// checks toolRefusedResolving and stays quiet or says the graph is still
// resolving. Every answer overwrites the record.
var resolvingRefusals sync.Map

// noteToolOutcome records whether name's latest answer was a resolving refusal.
func noteToolOutcome(name, errorCode string) {
	if errorCode == toolErrorResolving {
		resolvingRefusals.Store(name, true)
		return
	}
	resolvingRefusals.Delete(name)
}

// toolRefusedResolving reports that name's latest answer in this hook process
// was a resolving refusal.
func toolRefusedResolving(name string) bool {
	_, refused := resolvingRefusals.Load(name)
	return refused
}

// daemonToolCallText records the outcome of one tools/call response frame and
// returns its text, "" on any tool error.
func daemonToolCallText(name string, resp []byte) string {
	noteToolOutcome(name, toolCallErrorCode(resp))
	return parseToolCallText(resp)
}

// toolCallErrorCode is the error_code of a tools/call response whose result is
// a structured tool error, or "".
func toolCallErrorCode(resp []byte) string {
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if json.Unmarshal(resp, &rpc) != nil || !rpc.Result.IsError || len(rpc.Result.Content) == 0 {
		return ""
	}
	return structuredToolErrorCode(rpc.Result.Content[0].Text)
}

// structuredToolErrorCode reads the error_code of a structured tool error's
// text, or "" when the text is not one.
func structuredToolErrorCode(text string) string {
	var refusal struct {
		ErrorCode string `json:"error_code"`
	}
	if json.Unmarshal([]byte(text), &refusal) != nil {
		return ""
	}
	return refusal.ErrorCode
}
