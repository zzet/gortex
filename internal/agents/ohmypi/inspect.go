package ohmypi

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/agents"
)

// InstallState is the observed user-level OMP integration state for `gortex doctor`.
type InstallState struct {
	ConfigPath        string         `json:"config_path"`
	ConfigPresent     bool           `json:"config_present"`
	MCPServer         bool           `json:"mcp_server"`
	Hooks             map[string]int `json:"hooks"`
	ExtensionPath     string         `json:"extension_path"`
	ExtensionPresent  bool           `json:"extension_present"`
	InstructionsPath  string         `json:"instructions_path"`
	InstructionsWired bool           `json:"instructions_wired"`
	SkillsDir         string         `json:"skills_dir"`
	Skills            int            `json:"skills"`
	CommandsDir       string         `json:"commands_dir"`
	Commands          int            `json:"commands"`
	AgentsDir         string         `json:"agents_dir"`
	Agents            int            `json:"agents"`
}

// HookEvents are the telemetry events the OMP extension drives via `gortex hook --agent=oh-my-pi`.
var HookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "Stop"}

func hasGlobalMCPServer(home string) bool {
	p := GlobalMCPPath(home)
	if p == "" {
		return false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	root := map[string]any{}
	if json.Unmarshal(agents.StripJSONComments(data), &root) != nil {
		return false
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return false
	}
	_, exists := servers["gortex"]
	return exists
}

// Inspect reads the user-level OMP install under home. Failures degrade to
// "not configured" so doctor can report on broken state without erroring.
func Inspect(home string) InstallState {
	state := InstallState{Hooks: map[string]int{}}
	for _, ev := range HookEvents {
		state.Hooks[ev] = 0
	}
	if home == "" {
		return state
	}

	state.ConfigPath = GlobalMCPPath(home)
	if _, err := os.Stat(state.ConfigPath); err == nil {
		state.ConfigPresent = true
		state.MCPServer = hasGlobalMCPServer(home)
	}

	state.ExtensionPath = ExtensionPath(home)
	if data, err := os.ReadFile(state.ExtensionPath); err == nil {
		state.ExtensionPresent = hasExtensionMarker(data)
	}
	if state.ExtensionPresent {
		for _, ev := range HookEvents {
			state.Hooks[ev] = 1
		}
	}

	state.InstructionsPath = RulePath(home)
	if data, err := os.ReadFile(state.InstructionsPath); err == nil {
		_, state.InstructionsWired = locateManagedRuleBlock(string(data))
	}

	state.SkillsDir = globalSkillsDir(home)
	for _, id := range curatedSkillIDs() {
		if _, err := os.Stat(filepath.Join(state.SkillsDir, id, skillFileName)); err == nil {
			state.Skills++
		}
	}

	state.CommandsDir = globalCommandsDir(home)
	if commands, err := Commands(); err == nil {
		for _, c := range commands {
			if _, err := os.Stat(filepath.Join(state.CommandsDir, c.ID+commandFileExt)); err == nil {
				state.Commands++
			}
		}
	}

	state.AgentsDir = globalAgentsDir(home)
	for _, id := range SubAgentNames() {
		if _, err := os.Stat(filepath.Join(state.AgentsDir, id+".md")); err == nil {
			state.Agents++
		}
	}

	return state
}
