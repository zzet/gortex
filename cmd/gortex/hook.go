package main

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/hooks"
)

var (
	hookPort  int
	hookMode  string
	hookAgent string
	hookEvent string
)

var hookCmd = &cobra.Command{
	Use:    "hook",
	Short:  "Agent hook handler (Claude Code by default; --agent for Codex / Copilot CLI / Kimi / Hermes / Pi / Oh My Pi / OpenCode / Gemini / Antigravity)",
	Hidden: true, // Not for direct user invocation.
	Run: func(cmd *cobra.Command, args []string) {
		setting, value := pluginHookModeSetting()
		mode, warning := resolveHookMode(hookMode, cmd.Flags().Changed("mode"), hookFromPlugin(args), setting, value, hookAgent)
		if warning != "" {
			fmt.Fprintln(os.Stderr, warning)
		}
		hookMode = mode
		// --agent selects the hook wire protocol. Empty (the default) is the
		// Claude Code format; protocol-specific agents branch below, and the
		// remaining external agents share the hookSpecificOutput.additionalContext
		// wire shape.
		// Attribute every telemetry row this process writes to the harness that
		// invoked it, before any handler runs.
		hooks.SetAgent(hookAgent)

		switch strings.ToLower(strings.TrimSpace(hookAgent)) {
		case "hermes":
			// Hermes (NousResearch hermes-agent) sends
			// snake_case events and expects an action/message decision shape, so
			// it gets its own dispatcher.
			hooks.RunHermes(hookPort, hooks.ParseMode(hookMode))
			return
		case "pi":
			// Pi (earendil-works/pi) has no MCP; its Gortex extension
			// shells `gortex hook --agent=pi`, sending a normalized event
			// envelope on stdin and applying the PiDecision read back.
			hooks.RunPi(hookPort, hooks.ParseMode(hookMode))
			return
		case "omp", "oh-my-pi", "ohmypi":
			// Oh My Pi (OMP): the external `ohmypi-gortex` plugin bridges
			// lifecycle events to `gortex hook --agent=oh-my-pi`, sharing
			// the neutral BridgeEvent core via RunOhMyPi.
			hooks.RunOhMyPi(hookPort, hooks.ParseMode(hookMode))
			return
		case "opencode":
			// OpenCode has no hook configuration at all — its Gortex plugin
			// (JS) shells `gortex hook --agent=opencode` from
			// tool.execute.before / permission.ask / chat.message and applies
			// the BridgeDecision read back, so it shares Pi's bridge core.
			hooks.RunOpenCode(hookPort, hooks.ParseMode(hookMode))
			return
		case "copilot-cli":
			// GitHub Copilot CLI: camelCase lifecycle events and a flat,
			// per-event stdout shape (permissionDecision / modifiedPrompt /
			// additionalContext) rather than Claude's hookSpecificOutput
			// envelope, over a lowercase tool vocabulary of its own.
			hooks.RunCopilot(hookPort, hooks.ParseMode(hookMode))
			return
		case "codex":
			// Codex defaults to advisory context. Explicit postures add hard
			// deny, conservative input rewrite, or PostToolUse result replacement.
			hooks.RunCodex(hookPort, hooks.ParseCodexMode(hookMode))
			return
		case "kimi":
			// Kimi Code CLI: UserPromptSubmit / PreToolUse / Stop /
			// SubagentStart. Soft guidance rides Kimi's plain-stdout context
			// channel; an indexed whole-file read is blocked via the documented
			// hookSpecificOutput.permissionDecision shape.
			hooks.RunKimi(hookPort, hooks.ParseMode(hookMode))
			return
		case "antigravity":
			// Google Antigravity (agy CLI / Antigravity 2.0 / IDE):
			// protojson stdin with workspacePaths + toolCall, call_mcp_tool
			// unwrapping, and per-event injectSteps / decision stdout.
			hooks.RunAntigravity(hookPort, hooks.ParseMode(hookMode), hookEvent)
			return
		case "", "claude":
			// Claude Code — handled below.
		default:
			hooks.RunExternalAgent()
			return
		}
		hooks.Run(hookPort, hooks.ParseMode(hookMode))
	},
}

// hookModeEnv selects the hook posture for the Claude Code marketplace
// plugin, whose hooks are the same for everyone and so have no other way to
// pick one.
const hookModeEnv = "GORTEX_HOOK_MODE"

// hookModeOptionEnv is where Claude Code puts the plugin's hook_mode option
// (userConfig in plugin.json) for the plugin's hooks.
const hookModeOptionEnv = "CLAUDE_PLUGIN_OPTION_HOOK_MODE"

// pluginHookModeSetting returns the variable a plugin hook takes its posture
// from, and its value. GORTEX_HOOK_MODE wins: it predates the option, so a value
// people already export keeps working.
func pluginHookModeSetting() (setting, value string) {
	if value = os.Getenv(hookModeEnv); strings.TrimSpace(value) == "" {
		if option := os.Getenv(hookModeOptionEnv); option != "" {
			return hookModeOptionEnv, option
		}
	}
	return hookModeEnv, value
}

// hookPluginEnv is set by the wrapper script that older versions of the plugin
// run their hooks through. An installed plugin can be older than the binary, so
// keep it for a release or two.
const hookPluginEnv = "GORTEX_HOOK_PLUGIN"

// hookFromPlugin reports whether the marketplace plugin started this hook. Only
// then is GORTEX_HOOK_MODE read, so hook commands written by `gortex install`
// keep the posture they were installed with: the default deny posture is
// written as a bare `gortex hook`, which must not pick up a GORTEX_HOOK_MODE
// left in the host environment. CLAUDE_PLUGIN_ROOT is no substitute for the
// marker, because processes started by a plugin inherit it.
func hookFromPlugin(args []string) bool {
	return slices.Contains(args, claudecode.PluginHookMarker) || os.Getenv(hookPluginEnv) != ""
}

// resolveHookMode returns the posture `gortex hook` runs with. An explicit
// `--mode` always wins, and the plugin's setting (pluginHookModeSetting) is only
// consulted for the plugin invocation. There it is used when it names a posture
// the agent accepts; an unrecognised value is dropped with a warning so the
// default posture applies.
func resolveHookMode(flagValue string, flagSet, fromPlugin bool, setting, settingValue, agent string) (string, string) {
	if flagSet || !fromPlugin {
		return flagValue, ""
	}
	value := strings.ToLower(strings.TrimSpace(settingValue))
	if value == "" {
		return flagValue, ""
	}
	var allowed []string
	if agent == "codex" {
		allowed = []string{"enrich", "deny", "hard-deny", "rewrite", "input-rewrite", "suppress", "replace-output", "output-suppression"}
	} else {
		allowed = []string{"deny", "enrich", "consult-unlock", "nudge", "adaptive-nudge"}
	}
	for _, a := range allowed {
		if value == a {
			return value, ""
		}
	}
	if agent == "codex" {
		return flagValue, fmt.Sprintf("gortex hook: ignoring %s=%q: Codex accepts enrich|deny|rewrite|suppress; using the default posture", setting, settingValue)
	}
	return flagValue, fmt.Sprintf("gortex hook: ignoring %s=%q: expected deny|enrich|consult-unlock|nudge; using the default posture", setting, settingValue)
}

func init() {
	hookCmd.Flags().IntVar(&hookPort, "port", 8765, "Gortex web server port")
	hookCmd.Flags().StringVar(&hookMode, "mode", "",
		"hook posture: Claude defaults to deny and accepts deny|enrich|consult-unlock|nudge; Codex defaults to enrich and accepts enrich|deny|rewrite|suppress. When unset, the Claude Code plugin's hooks use "+hookModeEnv+", then the plugin's hook_mode option")
	hookCmd.Flags().StringVar(&hookAgent, "agent", "",
		"hook wire protocol: empty/'claude' (Claude Code lifecycle hooks), 'codex' (Codex Bash/MCP/apply_patch hooks), 'copilot-cli' (GitHub Copilot CLI hooks), 'kimi' (Kimi Code CLI hooks), 'hermes' (NousResearch hermes-agent hooks), 'pi' (Pi extension bridge), 'omp'/'oh-my-pi' (Oh My Pi plugin bridge), 'opencode' (OpenCode plugin bridge), 'antigravity' (Google Antigravity hooks), or 'gemini'. Default (empty) is Claude Code.")
	hookCmd.Flags().StringVar(&hookEvent, "event", "",
		"lifecycle event name when the host omits it from stdin (e.g. Antigravity SessionStart|PreInvocation|PreToolUse|PostToolUse|Stop)")
	rootCmd.AddCommand(hookCmd)
}
