package hooks

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"strings"

	"github.com/zzet/gortex/internal/daemon"
)

// ohmypi.go is the Go side of the Oh My Pi (OMP) integration.
//
// The external `ohmypi-gortex` plugin bridges OMP lifecycle events
// (session_start, input/before_agent_start, tool_call, session_stop) to
// `gortex hook --agent=oh-my-pi`, sharing the BridgeEvent/BridgeDecision core
// in pi.go. Like opencode.go, the plugin normalizes names before sending, and
// the belt-and-braces normalization below ensures raw OMP tool names, input
// keys, event names, or `mcp__gortex_` prefixes still classify safely if any
// plugin build forwards them directly.

var ompToolNames = map[string]string{
	"read":       "Read",
	"write":      "Write",
	"edit":       "Edit",
	"bash":       "Bash",
	"shell":      "Bash",
	"powershell": "Bash",
	"grep":       "Grep",
	"glob":       "Glob",
	"find":       "Glob",
	"ls":         "Glob",
	"task":       "Task",
	"subagent":   "Task",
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

// handleOhMyPi decodes a BridgeEvent, applies belt-and-braces OMP event/tool
// normalization (preserving IsGortexTool calls untouched), and delegates to
// the shared bridge router.
func handleOhMyPi(data []byte, port int, mode Mode) BridgeDecision {
	var input struct {
		BridgeEvent
		GortexTool *bool `json:"is_gortex_tool"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return BridgeDecision{}
	}
	ev := input.BridgeEvent
	if normalizeBridgeEvent(ev.Event) == "status" {
		return ompStatusDecision(fetchDaemonProbeAsStatus())
	}
	if input.GortexTool != nil {
		ev.IsGortexTool = *input.GortexTool
	}
	normalizeOMPEvent(&ev, input.GortexTool == nil)
	return handleBridgeEvent(ev, port, mode)
}

// ompStatusDecision turns the cheap daemon probe into footer state.
func ompStatusDecision(status *daemon.StatusResponse, err error) BridgeDecision {
	switch {
	case err != nil:
		return BridgeDecision{DaemonState: "unreachable"}
	case !status.Ready:
		return BridgeDecision{DaemonState: "indexing"}
	default:
		return BridgeDecision{DaemonState: "ready"}
	}
}

func stripGortexMCPPrefix(name string) (string, bool) {
	for _, prefix := range []string{"mcp__gortex__", "mcp_gortex_", "mcp__gortex_"} {
		if bare, ok := strings.CutPrefix(name, prefix); ok {
			if bare == "" {
				return name, false
			}
			return bare, true
		}
	}
	return name, false
}

func normalizeOMPEvent(ev *BridgeEvent, inferGortex bool) {
	switch normalizeBridgeEvent(ev.Event) {
	case "input":
		ev.Event = "prompt"
	case "session_stop":
		ev.Event = "stop"
	}

	ev.ToolName = strings.TrimSpace(ev.ToolName)
	if bare, ok := stripGortexMCPPrefix(ev.ToolName); ok && (inferGortex || ev.IsGortexTool) {
		ev.ToolName = bare
		ev.IsGortexTool = true
		return
	}
	if ev.IsGortexTool {
		return
	}
	if mapped, ok := ompToolNames[strings.ToLower(ev.ToolName)]; ok {
		ev.ToolName = mapped
	}
	if len(ev.ToolInput) == 0 {
		return
	}
	switch ev.ToolName {
	case "Read", "Write", "Edit":
		ev.ToolInput = copyFirstOMPAlias(ev.ToolInput, "file_path", "path", "filePath", "file", "filepath", "absolute_path")
	case "Grep", "Glob":
		ev.ToolInput = copyFirstOMPAlias(ev.ToolInput, "pattern", "glob", "query", "regex", "search", "name")
		ev.ToolInput = copyFirstOMPAlias(ev.ToolInput, "path", "file_path", "filePath", "file", "filepath", "absolute_path", "dir", "directory")
		if ev.ToolName == "Glob" && mapString(ev.ToolInput, "pattern") == "" {
			if p := mapString(ev.ToolInput, "path"); p != "" {
				ev.ToolInput = copyFirstOMPAlias(ev.ToolInput, "pattern", "path")
			}
		}
	case "Bash":
		ev.ToolInput = copyFirstOMPAlias(ev.ToolInput, "command", "cmd", "script")
	}
}

func copyFirstOMPAlias(input map[string]any, dst string, srcs ...string) map[string]any {
	if mapString(input, dst) != "" {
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
