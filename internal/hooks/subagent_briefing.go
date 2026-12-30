package hooks

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/textsafe"
)

type subagentBriefingQueue struct {
	PromptID        string             `json:"prompt_id,omitempty"`
	Pending         []subagentBriefing `json:"pending"`
	StartedAgentIDs []string           `json:"started_agent_ids,omitempty"`
}

type subagentBriefing struct {
	ToolUseID   string `json:"tool_use_id"`
	Description string `json:"description,omitempty"`
	Context     string `json:"context,omitempty"`
}

// isClaudeSubagentTool also accepts Task, the tool's name before Claude Code
// 2.1.63.
func isClaudeSubagentTool(tool string) bool {
	return tool == "Agent" || tool == "Task"
}

// queueSubagentBriefing looks up the task's context and keeps it for the
// SubagentStart hook. PreToolUse can't deliver it: its additionalContext goes to
// the session that spawns the subagent, and in auto mode Claude Code can deny a
// call whose prompt a hook changed.
func queueSubagentBriefing(input HookInput, port int) {
	agentType, _ := input.ToolInput["subagent_type"].(string)
	agentType = cmp.Or(agentType, "general-purpose")
	description, _ := input.ToolInput["description"].(string)
	briefing := subagentBriefing{
		ToolUseID:   input.ToolUseID,
		Description: textsafe.InlineLabel(description, 120),
	}
	if task := subagentTask(input.ToolInput); task != "" {
		briefing.Context = renderTaskContext(port, task)
	}
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		queue := st.SubagentBriefingsByType[agentType]
		if queue.PromptID != input.PromptID {
			queue = subagentBriefingQueue{PromptID: input.PromptID}
		}
		if slices.ContainsFunc(queue.Pending, func(b subagentBriefing) bool { return b.ToolUseID == briefing.ToolUseID }) {
			return false
		}
		queue.Pending = append(queue.Pending, briefing)
		if st.SubagentBriefingsByType == nil {
			st.SubagentBriefingsByType = make(map[string]subagentBriefingQueue)
		}
		st.SubagentBriefingsByType[agentType] = queue
		return true
	})
}

// takeSubagentBriefing returns the queued context for the subagent that starts.
// SubagentStart names its type but not the call that spawned it, so when several
// of one type start together, each gets all of their briefings, labelled.
func takeSubagentBriefing(data []byte) string {
	var input struct {
		SessionID string `json:"session_id"`
		PromptID  string `json:"prompt_id"`
		AgentID   string `json:"agent_id"`
		AgentType string `json:"agent_type"`
	}
	if json.Unmarshal(data, &input) != nil || input.AgentID == "" ||
		len(loadSessionState(input.SessionID).SubagentBriefingsByType) == 0 {
		return ""
	}
	var pending []subagentBriefing
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		queue, ok := st.SubagentBriefingsByType[input.AgentType]
		if !ok || queue.PromptID != input.PromptID || slices.Contains(queue.StartedAgentIDs, input.AgentID) {
			return false
		}
		pending = queue.Pending
		queue.StartedAgentIDs = append(queue.StartedAgentIDs, input.AgentID)
		if len(queue.StartedAgentIDs) < len(queue.Pending) {
			st.SubagentBriefingsByType[input.AgentType] = queue
		} else {
			delete(st.SubagentBriefingsByType, input.AgentType)
		}
		return true
	})
	return renderSubagentBriefings(pending)
}

func renderSubagentBriefings(pending []subagentBriefing) string {
	var sections strings.Builder
	for _, briefing := range pending {
		if briefing.Context != "" {
			sections.WriteString("\n### " + cmp.Or(briefing.Description, "Untitled task") + "\n\n" + briefing.Context)
		}
	}
	if sections.Len() == 0 {
		return ""
	}
	intro := "[Gortex] Symbols in the graph that match your task:\n"
	if len(pending) > 1 {
		intro = "[Gortex] Symbols in the graph that match each of the subagent tasks started together. Use only the section for your task:\n"
	}
	return intro + sections.String()
}
