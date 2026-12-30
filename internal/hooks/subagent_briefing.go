package hooks

import (
	"encoding/json"
	"time"
)

type subagentBriefing struct {
	PromptID string `json:"prompt_id,omitempty"`
	Context  string `json:"context"`
}

// subagentLaunchWait bounds how long SubagentStart waits for PostToolUse, which
// Claude Code runs at the same moment.
var subagentLaunchWait = time.Second

// isClaudeSubagentTool also accepts Task, the tool's name before Claude Code
// 2.1.63.
func isClaudeSubagentTool(tool string) bool {
	return tool == "Agent" || tool == "Task"
}

// queueSubagentBriefing looks up the task's context and keeps it for the
// SubagentStart hook. PreToolUse can't deliver it: its additionalContext goes to
// the session that spawns the subagent, and in auto mode Claude Code can deny a
// call whose prompt a hook changed.
//
// It skips a foreground launch. PostToolUse names that subagent only once it has
// finished, so SubagentStart could not tell which launch it belongs to.
func queueSubagentBriefing(input HookInput, port int) {
	background, isSet := input.ToolInput["run_in_background"].(bool)
	task := subagentTask(input.ToolInput)
	if isSet && !background || task == "" || input.ToolUseID == "" {
		return
	}
	context := renderTaskContext(port, task)
	if context == "" {
		return
	}
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		// No subagent takes the briefing of a denied launch, so clear old ones here.
		for callID, briefing := range st.SubagentBriefings {
			if briefing.PromptID != input.PromptID {
				delete(st.SubagentBriefings, callID)
			}
		}
		if len(st.SubagentBriefings) == 0 {
			st.SubagentBriefings = make(map[string]subagentBriefing)
			st.SubagentLaunches = nil
		}
		st.SubagentBriefings[input.ToolUseID] = subagentBriefing{PromptID: input.PromptID, Context: context}
		return true
	})
}

func recordSubagentLaunch(input postHookInput) {
	response, _ := input.ToolResponse.(map[string]any)
	agentID, _ := response["agentId"].(string)
	if response["status"] != "async_launched" || agentID == "" ||
		len(loadSessionState(input.SessionID).SubagentBriefings) == 0 {
		return
	}
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		if st.SubagentLaunches == nil {
			st.SubagentLaunches = make(map[string]string)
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
