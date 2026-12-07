package ohmypi

import (
	"os"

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
	HooksDisabled     bool           `json:"hooks_disabled,omitempty"`
	HooksDisabledPath string         `json:"hooks_disabled_path,omitempty"`
}

// HookEvents are the telemetry events the external `ohmypi-gortex` plugin drives
// via `gortex hook --agent=oh-my-pi`.
var HookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "Stop"}

func hasGlobalMCPServer(home string) bool {
	return hasOwnedMCPServer(GlobalMCPPath(home), SidecarPath(home), agents.ModeGlobal)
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

	state.ExtensionPath = PluginLockPath(home)
	state.ExtensionPresent = HasPluginInstalled(home)
	state.HooksDisabled, state.HooksDisabledPath = hooksDisabledSource(home)
	if state.ExtensionPresent {
		for _, ev := range HookEvents {
			state.Hooks[ev] = 1
		}
	}

	return state
}
