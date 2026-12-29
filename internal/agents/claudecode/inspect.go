package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/agents"
)

// inspect.go is the read-only counterpart to Apply, mirroring codex.Inspect so
// `gortex doctor` can report every agent the same way instead of singling one
// out. It reuses this package's own path helpers, so a file the adapter writes
// and a file the reporter looks for cannot drift apart.

// InstallState is the observed state of the Claude Code integration.
type InstallState struct {
	ConfigPath             string         `json:"config_path"`
	ConfigPresent          bool           `json:"config_present"`
	MCPServer              bool           `json:"mcp_server"`
	Hooks                  map[string]int `json:"hooks"`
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
	state := InstallState{Hooks: map[string]int{}}
	if home == "" {
		return state
	}
	for _, event := range HookEvents {
		state.Hooks[event] = 0
	}

	// Hooks live in settings.json; the MCP server stanza lives in
	// ~/.claude.json. Report the hooks file as the config path, since that is
	// the one whose contents the runtime section is about.
	state.ConfigPath = userSettingsPath(home)
	counts, deny, present := countSettingsHooks(state.ConfigPath)
	state.ConfigPresent = present
	state.PostToolUseDenyPosture = deny
	for event, n := range counts {
		state.Hooks[event] = n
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
	return state
}

// UserSettingsEnv looks up a string value in user-level settings.json's env
// block. The boolean distinguishes an explicitly empty value from an unset
// or invalid setting.
func UserSettingsEnv(home, name string) (string, bool) {
	data, err := os.ReadFile(userSettingsPath(home))
	if err != nil {
		return "", false
	}
	var settings struct {
		Env map[string]any `json:"env"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return "", false
	}
	value, ok := settings.Env[name].(string)
	return value, ok
}

// postToolUseMatcherWatchesNativeTools reports whether a PostToolUse matcher
// includes the native read-shaped tools — the enrich posture, where
// InstallHookWithMode joins CurrentPostToolUseMatcher into the localization
// matcher. Under the deny posture the matcher names only the Gortex MCP
// tools and the native edit tools. The alternatives are matched case-sensitively so the lowercase
// mcp__gortex__read alternative of the deny-posture matcher can never match.
func postToolUseMatcherWatchesNativeTools(matcher string) bool {
	return strings.Contains(matcher, "Read") ||
		strings.Contains(matcher, "Grep") ||
		strings.Contains(matcher, "Glob")
}

// SettingsHookSource is one Claude Code settings file and the Gortex hooks it
// declares. Claude Code merges user and project settings, so an event declared
// in two of them runs twice.
type SettingsHookSource struct {
	Path  string         `json:"path"`
	Hooks map[string]int `json:"hooks"`
	Total int            `json:"total"`
}

// HookSources reports the Gortex hooks declared in each existing settings file
// of the user scope and, when projectRoot is set, the project scope.
func HookSources(home, projectRoot string) []SettingsHookSource {
	// Claude Code loads settings.local.json at project scope only, so the
	// user scope is settings.json alone.
	var paths []string
	if home != "" {
		paths = append(paths, userSettingsPath(home))
	}
	if projectRoot != "" {
		paths = append(paths, projectSettingsPaths(projectRoot)...)
	}
	var out []SettingsHookSource
	seen := map[string]bool{}
	for _, path := range paths {
		// From $HOME the project and user scopes name the same file.
		key := canonicalPath(path)
		if seen[key] {
			continue
		}
		seen[key] = true
		counts, _, present := countSettingsHooks(path)
		if !present {
			continue
		}
		src := SettingsHookSource{Path: path, Hooks: counts}
		for _, n := range counts {
			src.Total += n
		}
		out = append(out, src)
	}
	return out
}

// canonicalPath resolves symlinks when the file exists, so two spellings of
// one settings file compare equal.
func canonicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func projectSettingsPaths(root string) []string {
	return []string{
		filepath.Join(root, ".claude", "settings.json"),
		filepath.Join(root, ".claude", "settings.local.json"),
	}
}

// countSettingsHooks counts the Gortex-owned entries per tracked event in one
// settings file. Failures degrade to "not present".
func countSettingsHooks(path string) (counts map[string]int, denyPosture, present bool) {
	scan := scanSettingsHooks(path)
	return scan.counts, scan.denyPosture, scan.present
}

// settingsScan is what one settings file declares. liveStop counts the Gortex
// Stop entries whose command can still run: a stale or missing binary is
// counted in counts but not here, so it is never reported as a duplicate.
type settingsScan struct {
	counts      map[string]int
	liveStop    int
	denyPosture bool
	present     bool
}

func scanSettingsHooks(path string) (scan settingsScan) {
	counts := map[string]int{}
	scan.counts = counts
	data, err := os.ReadFile(path)
	if err != nil {
		return scan
	}
	scan.present = true
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return scan
	}
	for event, entries := range settings.Hooks {
		if !slices.Contains(HookEvents, event) {
			continue
		}
		for _, entry := range entries {
			gortexOwned, live := false, false
			for _, h := range entry.Hooks {
				// Same recogniser the installer's idempotency check uses.
				if commandInvokesGortexHook(h.Command) {
					gortexOwned = true
					if !HookCommandPathIsEphemeral(h.Command) {
						live = true
					}
				}
			}
			// An entry counts once; it is live if any Gortex command in it is.
			if gortexOwned {
				counts[event]++
				if event == "Stop" && live {
					scan.liveStop++
				}
			}
			// The PostToolUse matcher is the posture tell: enrich mode joins
			// the native read-shaped tools into it; deny mode leaves it
			// watching Gortex tool calls only. An empty matcher matches every
			// tool, so it is treated as enrichment-capable.
			if gortexOwned && event == "PostToolUse" && entry.Matcher != "" &&
				!postToolUseMatcherWatchesNativeTools(entry.Matcher) {
				scan.denyPosture = true
			}
		}
	}
	return scan
}

// stopHookElsewhere returns the first of paths that declares a live Gortex Stop
// hook. Paths naming the same file as except are ignored.
func stopHookElsewhere(except string, paths []string) string {
	self := ""
	if except != "" {
		self = canonicalPath(except)
	}
	for _, path := range paths {
		if self != "" && canonicalPath(path) == self {
			continue
		}
		if scanSettingsHooks(path).liveStop > 0 {
			return path
		}
	}
	return ""
}

// StopScopes returns the settings files that declare a live Gortex Stop hook,
// split by the scope Claude Code loads them from: user is ~/.claude/settings.json,
// project is the shared and local settings of projectRoot. A Stop command that
// is not a Gortex hook, or whose binary no longer exists, is not a declaration.
func StopScopes(home, projectRoot string) (user, project []string) {
	seen := map[string]bool{}
	add := func(dst *[]string, path string) {
		key := canonicalPath(path)
		if seen[key] {
			return
		}
		seen[key] = true
		if scanSettingsHooks(path).liveStop > 0 {
			*dst = append(*dst, path)
		}
	}
	if home != "" {
		add(&user, userSettingsPath(home))
	}
	if projectRoot != "" {
		for _, p := range projectSettingsPaths(projectRoot) {
			add(&project, p)
		}
	}
	return user, project
}
