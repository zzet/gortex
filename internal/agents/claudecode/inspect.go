package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
)

// inspect.go is the read-only counterpart to Apply, mirroring codex.Inspect so
// `gortex doctor` can report every agent the same way instead of singling one
// out. It reuses this package's own path helpers, so a file the adapter writes
// and a file the reporter looks for cannot drift apart.

// HookSource is one settings file carrying Gortex hook declarations for Claude
// Code. Keeping the per-file breakdown lets `gortex doctor` detect hooks
// declared in both user-level and project-level settings files.
type HookSource struct {
	Path  string         `json:"path"`
	Hooks map[string]int `json:"hooks"`
	Total int            `json:"total"`
}

// InstallState is the observed state of the Claude Code integration.
type InstallState struct {
	ConfigPath             string         `json:"config_path"`
	ConfigPresent          bool           `json:"config_present"`
	MCPServer              bool           `json:"mcp_server"`
	Hooks                  map[string]int `json:"hooks"`
	HookSources            []HookSource   `json:"hook_sources,omitempty"`
	PostToolUseDenyPosture bool           `json:"post_tool_use_deny_posture"`
	InstructionsPath       string         `json:"instructions_path,omitempty"`
	InstructionsWired      bool           `json:"instructions_wired"`
}

// HookEvents are the lifecycle events this adapter installs. SessionStart
// leads for the same reason it does everywhere: it is what states the Gortex
// rule for the session.
var HookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"}

// Inspect reads the user-level Claude Code config. Every failure degrades to
// "not configured" rather than an error — doctor's job is to describe a broken
// machine, not to fail on one.
func Inspect(home string) InstallState {
	return InspectWithProject(home, "")
}

// InspectWithProject reads the user-level Claude Code config and, when
// projectRoot is non-empty, also inspects project-level settings files
// (.claude/settings.local.json and .claude/settings.json) so `gortex doctor`
// can detect duplicate hook declarations across user and project layers.
func InspectWithProject(home, projectRoot string) InstallState {
	state := InstallState{Hooks: map[string]int{}}
	if home == "" && projectRoot == "" {
		return state
	}
	for _, event := range HookEvents {
		state.Hooks[event] = 0
	}

	if home != "" {
		// Hooks live in settings.json; the MCP server stanza lives in
		// ~/.claude.json. Report the hooks file as the config path, since that is
		// the one whose contents the runtime section is about.
		state.ConfigPath = userSettingsPath(home)
		present, fileHooks, total, denyPosture := inspectSettingsFile(state.ConfigPath)
		state.ConfigPresent = present
		if denyPosture {
			state.PostToolUseDenyPosture = true
		}
		if total > 0 {
			for event, count := range fileHooks {
				state.Hooks[event] += count
			}
			state.HookSources = append(state.HookSources, HookSource{
				Path:  state.ConfigPath,
				Hooks: fileHooks,
				Total: total,
			})
		}

		if data, err := os.ReadFile(userClaudeJSONPath(home)); err == nil {
			var root struct {
				MCPServers map[string]any `json:"mcpServers"`
			}
			if json.Unmarshal(data, &root) == nil {
				_, state.MCPServer = root.MCPServers["gortex"]
			}
		}

		state.InstructionsPath = UserClaudeMdPath(home)
		if body, err := os.ReadFile(state.InstructionsPath); err == nil {
			text := string(body)
			state.InstructionsWired = strings.Contains(text, agents.GlobalRulesStartMarker) ||
				strings.Contains(text, agents.InstructionsSentinel)
		}
	}

	if projectRoot != "" {
		for _, rel := range []string{"settings.local.json", "settings.json"} {
			projPath := filepath.Join(projectRoot, ".claude", rel)
			if sameSettingsFile(projPath, state.ConfigPath) {
				continue
			}
			_, fileHooks, total, denyPosture := inspectSettingsFile(projPath)
			if denyPosture {
				state.PostToolUseDenyPosture = true
			}
			if total > 0 {
				for event, count := range fileHooks {
					state.Hooks[event] += count
				}
				state.HookSources = append(state.HookSources, HookSource{
					Path:  projPath,
					Hooks: fileHooks,
					Total: total,
				})
			}
		}
	}

	return state
}

func inspectSettingsFile(path string) (present bool, hooks map[string]int, total int, postToolUseDeny bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, nil, 0, false
	}
	present = true
	hooks = make(map[string]int, len(HookEvents))
	for _, event := range HookEvents {
		hooks[event] = 0
	}
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return present, hooks, 0, false
	}
	for event, entries := range settings.Hooks {
		if _, tracked := hooks[event]; !tracked {
			continue
		}
		for _, entry := range entries {
			gortexOwned := false
			for _, h := range entry.Hooks {
				// Same recogniser the installer's idempotency check
				// uses: a gortex-invoking command, however it is
				// spelled or pathed.
				if strings.Contains(h.Command, "gortex") {
					hooks[event]++
					total++
					gortexOwned = true
					break
				}
			}
			// The PostToolUse matcher is the posture tell: enrich
			// mode joins the native read-shaped tools into it;
			// deny mode leaves it watching Gortex tool calls only.
			// An empty matcher matches every tool (native reads
			// included), so it is treated as enrichment-capable
			// rather than deny.
			if gortexOwned && event == "PostToolUse" && entry.Matcher != "" &&
				!postToolUseMatcherWatchesNativeTools(entry.Matcher) {
				postToolUseDeny = true
			}
		}
	}
	return present, hooks, total, postToolUseDeny
}

// postToolUseMatcherWatchesNativeTools reports whether a PostToolUse matcher
// includes the native read-shaped tools — the enrich posture, where
// InstallHookWithMode joins CurrentPostToolUseMatcher into the localization
// matcher. Under the deny posture the matcher names only the Gortex MCP
// tools. The alternatives are matched case-sensitively so the lowercase
// mcp__gortex__read alternative of the deny-posture matcher can never match.
func postToolUseMatcherWatchesNativeTools(matcher string) bool {
	return strings.Contains(matcher, "Read") ||
		strings.Contains(matcher, "Grep") ||
		strings.Contains(matcher, "Glob")
}
