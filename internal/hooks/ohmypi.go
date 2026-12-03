package hooks

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"strings"
)

// ohmypi.go is the Go side of the Oh My Pi (OMP) integration.
//
// OMP's native extension (`<agentDir>/extensions/gortex.ts`) bridges
// session_start, before_agent_start, tool_call, and agent_end events to
// `gortex hook --agent=oh-my-pi` (legacy `omp` also accepted), sharing the
// BridgeEvent/BridgeDecision core in pi.go. This file is the single source
// of truth for OMP tool/input normalization and Gortex tool detection.

var ompToolNames = map[string]string{
	"read":     "Read",
	"write":    "Write",
	"edit":     "Edit",
	"bash":     "Bash",
	"shell":    "Bash",
	"grep":     "Grep",
	"glob":     "Glob",
	"find":     "Glob",
	"task":     "Task",
	"subagent": "Task",
}

// plainGortexTools lists unambiguous Gortex facade and legacy tool names
// that never collide with OMP built-in tools (read, write, edit, grep,
// glob, find, bash, shell, task, subagent, ask, recall).
var plainGortexTools = map[string]bool{
	// Compact facade domains (excluding "read"/"ask"/"recall" which collide with OMP built-ins)
	"analyze":         true,
	"capabilities":    true,
	"change":          true,
	"explore":         true,
	"overlay":         true,
	"pr":              true,
	"publish_review":  true,
	"refactor":        true,
	"relations":       true,
	"remember":        true,
	"response":        true,
	"review":          true,
	"search":          true,
	"session":         true,
	"trace":           true,
	"workspace":       true,
	"workspace_admin": true,
	// Legacy Gortex tool names
	"batch_edit":          true,
	"change_contract":     true,
	"check_guards":        true,
	"detect_changes":      true,
	"diff_context":        true,
	"distill_session":     true,
	"edit_symbol":         true,
	"find_usages":         true,
	"get_architecture":    true,
	"get_edit_plan":       true,
	"get_editing_context": true,
	"get_symbol_source":   true,
	"get_test_targets":    true,
	"graph_stats":         true,
	"index_health":        true,
	"index_repository":    true,
	"preview_edit":        true,
	"query_memories":      true,
	"query_notes":         true,
	"rename_symbol":       true,
	"save_note":           true,
	"search_ast":          true,
	"search_symbols":      true,
	"search_text":         true,
	"smart_context":       true,
	"store_memory":        true,
	"surface_memories":    true,
	"verify_change":       true,
}

// RunOhMyPi reads a single bridge envelope from stdin, dispatches on the
// event phase, and writes a BridgeDecision to stdout. Any read/parse error
// fails open with an empty decision.
func RunOhMyPi(port int, mode Mode) {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		emitBridgeDecision(BridgeDecision{})
		return
	}
	emitBridgeDecision(handleOhMyPi(data, port, mode))
}

// handleOhMyPi decodes a BridgeEvent, normalizes OMP tool names and input
// keys, detects Gortex MCP/facade/legacy tools, and delegates to handleBridgeEvent.
func handleOhMyPi(data []byte, port int, mode Mode) BridgeDecision {
	var ev BridgeEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return BridgeDecision{}
	}
	normalizeOMPEvent(&ev)
	return handleBridgeEvent(ev, port, mode)
}

func normalizeOMPEvent(ev *BridgeEvent) {
	if strings.HasPrefix(ev.ToolName, "mcp__gortex__") {
		ev.ToolName = strings.TrimPrefix(ev.ToolName, "mcp__gortex__")
		ev.IsGortexTool = true
		return
	}
	if strings.HasPrefix(ev.ToolName, "mcp_gortex_") {
		ev.ToolName = strings.TrimPrefix(ev.ToolName, "mcp_gortex_")
		ev.IsGortexTool = true
		return
	}
	lower := strings.ToLower(strings.TrimSpace(ev.ToolName))
	if plainGortexTools[lower] {
		ev.ToolName = lower
		ev.IsGortexTool = true
		return
	}
	if mapped, ok := ompToolNames[lower]; ok {
		ev.ToolName = mapped
	}
	switch ev.ToolName {
	case "Read", "Write", "Edit":
		ev.ToolInput = copyFirstAlias(ev.ToolInput, "file_path", "path", "filePath")
	case "Grep", "Glob":
		ev.ToolInput = copyFirstAlias(ev.ToolInput, "pattern", "query", "glob")
	case "Bash":
		ev.ToolInput = copyFirstAlias(ev.ToolInput, "command", "cmd", "script")
	}
}

func copyFirstAlias(input map[string]any, dst string, srcs ...string) map[string]any {
	if input == nil {
		return nil
	}
	if _, exists := input[dst]; exists {
		return input
	}
	for _, src := range srcs {
		if v := mapString(input, src); v != "" {
			cloned := maps.Clone(input)
			cloned[dst] = v
			return cloned
		}
	}
	return input
}
