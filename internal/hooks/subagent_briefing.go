package hooks

import (
	"encoding/json"
	"maps"
	"time"
)

type (
	toolCallID = string
	subagentID = string
)

type subagentBriefing struct {
	PromptID string `json:"prompt_id,omitempty"`
	Context  string `json:"context"`
}

// subagentLaunchWait bounds how long SubagentStart waits for PostToolUse, which
// Claude Code runs at almost the same moment. A foreground launch that PreToolUse
// could not recognize takes the whole wait.
var subagentLaunchWait = 250 * time.Millisecond

// isClaudeSubagentTool also accepts Task, the tool's name before Claude Code
// 2.1.63.
func isClaudeSubagentTool(tool string) bool {
	return tool == "Agent" || tool == "Task"
}

// queueSubagentBriefing keeps the task's context for SubagentStart. PreToolUse
// can't deliver it: its additionalContext reaches the parent, and auto mode can
// deny a call whose prompt a hook changed. Foreground launches are skipped, because
// PostToolUse names their subagent only once it has finished.
func queueSubagentBriefing(input HookInput, port int) {
	background, isSet := input.ToolInput["run_in_background"].(bool)
	task := subagentTask(input.ToolInput)
	foreground := isSet && !background || envGateEnabled("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS")
	if foreground || task == "" || input.ToolUseID == "" {
		return
	}
	context := renderTaskContext(port, task)
	if context == "" {
		return
	}
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		fromAnotherPrompt := func(_ toolCallID, briefing subagentBriefing) bool {
			return briefing.PromptID != input.PromptID
		}
		maps.DeleteFunc(st.SubagentBriefings, fromAnotherPrompt)
		if len(st.SubagentBriefings) == 0 {
			st.SubagentBriefings = make(map[toolCallID]subagentBriefing)
			st.SubagentLaunches = nil
		}
		st.SubagentBriefings[input.ToolUseID] = subagentBriefing{PromptID: input.PromptID, Context: context}
		return true
	})
}

func recordSubagentLaunch(input postHookInput) {
	response, _ := input.ToolResponse.(map[string]any)
	agentID, _ := response["agentId"].(string)
	if _, queued := loadSessionState(input.SessionID).SubagentBriefings[input.ToolUseID]; !queued {
		return
	}
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		if response["status"] != "async_launched" || agentID == "" {
			delete(st.SubagentBriefings, input.ToolUseID)
			return true
		}
		if st.SubagentLaunches == nil {
			st.SubagentLaunches = make(map[subagentID]toolCallID)
		}
		st.SubagentLaunches[agentID] = input.ToolUseID
		return true
	})
}

func takeSubagentBriefing(data []byte) string {
	var input struct {
		SessionID string `json:"session_id"`
		AgentID   string `json:"agent_id"`
	}
	if json.Unmarshal(data, &input) != nil || input.AgentID == "" {
		return ""
	}
	for deadline := time.Now().Add(subagentLaunchWait); ; time.Sleep(20 * time.Millisecond) {
		st := loadSessionState(input.SessionID)
		if len(st.SubagentBriefings) == 0 {
			return ""
		}
		if _, launched := st.SubagentLaunches[input.AgentID]; launched {
			break
		}
		if time.Now().After(deadline) {
			return ""
		}
	}
	context := ""
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		callID := st.SubagentLaunches[input.AgentID]
		context = st.SubagentBriefings[callID].Context
		delete(st.SubagentLaunches, input.AgentID)
		delete(st.SubagentBriefings, callID)
		return true
	})
	if context == "" {
		return ""
	}
	return "[Gortex] Symbols in the graph that match your task:\n\n" + context
}
