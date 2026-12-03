package ohmypi

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
	"github.com/zzet/gortex/internal/agents/skillpack"
)

func globalAgentsDir(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "agents")
}

// SubAgentNames returns stable, deterministic IDs so install, inspect, refresh,
// and uninstall process OMP subagents in the same order.
func SubAgentNames() []string {
	names := make([]string, 0, len(agents.SubAgents))
	for file := range agents.SubAgents {
		names = append(names, strings.TrimSuffix(file, ".md"))
	}
	sort.Strings(names)
	return names
}

// extractFrontmatterTools extracts the comma-separated `tools:` value from the
// YAML frontmatter of a shared subagent definition so OMP subagents uphold the
// graph-only tool invariant in internal/agents/commands_bodies.go.
func extractFrontmatterTools(raw string) string {
	lines := strings.Split(raw, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	for _, line := range lines[1:] {
		t := strings.TrimSpace(line)
		if t == "---" {
			break
		}
		if strings.HasPrefix(t, "tools:") {
			return strings.TrimSpace(strings.TrimPrefix(t, "tools:"))
		}
	}
	return ""
}

// SubAgents renders agents.SubAgents into OMP's agent markdown format with
// explicit graph-only `tools` frontmatter copied from the shared definition,
// keeping delegated subagents off native Read/Grep/Glob/Bash tools.
func SubAgents() map[string]string {
	out := make(map[string]string, len(agents.SubAgents))
	for file, sharedBody := range agents.SubAgents {
		id := strings.TrimSuffix(file, ".md")
		parsed, err := skillpack.Parse(id, sharedBody)
		if err != nil {
			continue
		}
		fields := [][2]string{
			{"name", parsed.ID},
			{"description", parsed.Description},
		}
		if mcpTools := extractFrontmatterTools(sharedBody); mcpTools != "" {
			fields = append(fields, [2]string{"tools", mcpTools})
		}
		out[id] = skillpack.RenderFrontmatter(fields) + parsed.Body
	}
	return out
}

func subAgentPath(home, id string) string {
	dir := globalAgentsDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, id+".md")
}

func planSubAgents(env agents.Env) []agents.FileAction {
	if env.Mode != agents.ModeGlobal || env.Home == "" {
		return nil
	}
	var actions []agents.FileAction
	for _, id := range SubAgentNames() {
		if p := subAgentPath(env.Home, id); p != "" {
			actions = append(actions, agents.FileAction{Path: p, Action: agents.ActionWouldCreate})
		}
	}
	return actions
}

func applySubAgents(env agents.Env, opts agents.ApplyOpts) []agents.FileAction {
	defs := SubAgents()
	out := make([]agents.FileAction, 0, len(defs))
	for _, id := range SubAgentNames() {
		body, ok := defs[id]
		if !ok {
			continue
		}
		p := subAgentPath(env.Home, id)
		if p == "" {
			continue
		}
		action, err := agents.WriteIfNotExists(env.Stderr, p, body, opts)
		if err != nil {
			internalutil.Warnf(env.Stderr, "oh-my-pi subagent %s: %v", id, err)
			continue
		}
		out = append(out, action)
	}
	return out
}
