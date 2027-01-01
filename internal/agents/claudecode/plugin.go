package claudecode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PluginBundleSpec describes one generation of the marketplace
// plugin bundle. The same emitter drives the Anthropic
// Plugin Marketplace artifact today; the Cursor variant in a follow-up
// will use the same struct with a different LayoutVariant.
type PluginBundleSpec struct {
	// TargetDir is the directory to emit into. The directory is created
	// if it does not exist; existing files within it are overwritten.
	TargetDir string

	// Version is the gortex SemVer string to bake into plugin.json
	// (e.g. "0.18.2"). Marketplace entries pin a release ref; this
	// string identifies what's inside.
	Version string

	// LayoutVariant chooses the output shape. Today only
	// LayoutVariantAnthropic is implemented; the Cursor variant will
	// arrive when its marketplace schema settles.
	LayoutVariant LayoutVariant
}

// LayoutVariant enumerates the marketplace layouts the emitter knows
// how to write.
type LayoutVariant string

const (
	// LayoutVariantAnthropic targets the Anthropic Plugin Marketplace
	// schema (https://anthropic.com/claude-code/marketplace.schema.json
	// and the per-plugin layout discovered via the example-plugin
	// reference shipped in claude-plugins-official).
	LayoutVariantAnthropic LayoutVariant = "anthropic"
)

// pluginAuthorName / pluginAuthorEmail / pluginHomepage are the
// fields baked into every plugin.json. They are package-level so the
// marketplace.json emitter (EmitMarketplace) reads the same values
// without re-deriving them.
const (
	pluginName        = "gortex"
	pluginDescription = "Your AI's live map of your codebase — every call, dependency, and contract indexed across repositories and shared through a local daemon. Exposes 21 focused MCP tools for exploration, graph navigation, change safety, editing, refactoring, and review without flooding the agent with one schema per operation. Works with Claude Code and any MCP-aware client. Real AST parsing across 92 languages is deterministic and local-first, with confidence-tagged results and no LLM calls during indexing. Apache 2.0 licensed."
	pluginAuthorName  = "Andrey Kumanyaev"
	pluginAuthorEmail = "support@gortex.dev"
	pluginHomepage    = "https://gortex.dev"
)

// pluginMCPJSON is the .mcp.json content for the marketplace plugin.
// Stdio form with `gortex mcp --proxy`: the marketplace user installs
// the plugin, the binary is on PATH (via the get.gortex.dev installer
// or Homebrew), and `--proxy` auto-detects the daemon and falls back
// to spawning a local MCPServer when no daemon is reachable.
//
// The tools_preset option goes in PluginToolsEnv rather than GORTEX_TOOLS. The
// latter would replace a value the user exports, and a daemon this server
// starts would inherit it and apply it to every client.
//
// Indentation matches Claude Code's reference plugins (2 spaces, no
// trailing newline beyond the final brace's).
const pluginMCPJSON = `{
  "gortex": {
    "command": "gortex",
    "args": ["mcp"],
    "env": {
      "` + PluginToolsEnv + `": "${user_config.tools_preset}"
    }
  }
}
`

// PluginToolsEnv carries the plugin's tools_preset option to `gortex mcp`.
const PluginToolsEnv = "GORTEX_PLUGIN_TOOLS"

// PluginToolsDefault is the tools_preset value that expresses no preference.
const PluginToolsDefault = "default"

// PluginToolsPresets are the values of the tools_preset option.
var PluginToolsPresets = []string{PluginToolsDefault, "core", "full"}

// pluginUserConfig declares the settings Claude Code asks for when the plugin
// is enabled. Only settings that belong to one session are here. The LLM
// provider and telemetry belong to the shared daemon, which keeps the
// environment it was started with, so an option could not change them.
//
// The values are listed in the descriptions rather than in an "options" key,
// which would give a picker. Claude Code before 2.1.271 refuses a manifest with
// that key, so updating the plugin there would stop it from loading. gortex
// checks the values instead and falls back to the default.
func pluginUserConfig() map[string]any {
	return map[string]any{
		"tools_preset": map[string]any{
			"type":        "string",
			"title":       "Tool preset",
			"description": "MCP tools Claude sees: default, core or full. default: your Gortex config, or the compact 21-tool surface. core: the everyday development tools. full: every tool, at a higher token cost.",
			"default":     PluginToolsDefault,
		},
		"hook_mode": map[string]any{
			"type":        "string",
			"title":       "Hook posture",
			"description": "How hooks steer Claude from file reads and searches to the graph: deny, enrich, consult-unlock or nudge. deny: block and redirect. enrich: never block, add graph context. consult-unlock: block until the graph has been used. nudge: block once after a run of them.",
			"default":     "deny",
		},
	}
}

// PluginHookMarker is the extra argument that tells `gortex hook` the plugin
// started it. A binary older than the marker ignores it, where an unknown flag
// would fail every hook.
const PluginHookMarker = "claude-plugin"

// pluginHooksJSON is the hooks/hooks.json content for the
// marketplace plugin. Six event bindings (PreToolUse, UserPromptSubmit,
// SubagentStart, SubagentStop, Stop, SessionStart) are listed here, and
// pluginHooksWithLocalizationTerminality adds PostToolUse as the seventh.
// All run `gortex hook` in exec form: with args set, Claude Code starts the
// binary itself and needs no shell, so the hooks also work on Windows without
// Git Bash. When gortex is not on PATH Claude Code shows a hook error and
// carries on.
//
// The %s is filled with CurrentPreToolUseMatcher at emit time so the
// marketplace plugin and the `gortex init` settings.json never drift.
const pluginHooksJSON = `{
  "description": "Gortex graph-aware hooks: parent and subagent turn state, PreToolUse routing, post-task diagnostics, SessionStart cold and post-compaction briefing.",
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "%s",
        "hooks": [
          {
            "type": "command",
            "command": "gortex",
            "args": ["hook", "claude-plugin"],
            "timeout": 15,
            "statusMessage": "Enforcing Gortex graph access policy..."
          }
        ]
      }
    ],
    "UserPromptSubmit": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "gortex",
            "args": ["hook", "claude-plugin"],
            "timeout": 3,
            "statusMessage": "Starting a fresh Gortex turn..."
          }
        ]
      }
    ],
    "SubagentStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "gortex",
            "args": ["hook", "claude-plugin"],
            "timeout": 3,
            "statusMessage": "Starting an isolated Gortex subagent turn..."
          }
        ]
      }
    ],
    "SubagentStop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "gortex",
            "args": ["hook", "claude-plugin"],
            "timeout": 3,
            "statusMessage": "Clearing Gortex subagent turn state..."
          }
        ]
      }
    ],
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "gortex",
            "args": ["hook", "claude-plugin"],
            "timeout": 45,
            "statusMessage": "Running Gortex post-task diagnostics..."
          }
        ]
      }
    ],
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "gortex",
            "args": ["hook", "claude-plugin"],
            "timeout": 3,
            "statusMessage": "Loading Gortex graph orientation..."
          }
        ]
      }
    ]
  }
}
`

const pluginReadmeBody = `# Gortex — Claude Code Plugin

Gortex is a graph-based code intelligence engine. This plugin connects Claude
Code to 21 focused MCP tools for exploration, navigation, change safety,
editing, refactoring, and review across 92 languages. A shared graph daemon
keeps agents, harnesses, and editor sessions in sync.

## Install

This plugin assumes the ` + "`gortex`" + ` binary is on PATH. Install it via:

` + "```sh\ncurl -fsSL https://get.gortex.dev | sh\n```" + `

The installer fetches a signed release tarball, verifies cosign + SHA256,
and installs to ` + "`~/.local/bin`" + ` (or ` + "`/usr/local/bin`" + `). Homebrew users on macOS
can also use:

` + "```sh\nbrew install zzet/tap/gortex\n```" + `

Then add the marketplace and install the plugin:

` + "```sh\nclaude plugin marketplace add gortexhq/claude-plugin\nclaude plugin install gortex@gortex\n```" + `

The plugin covers Claude Code's MCP server, workflow skills, sub-agents and
hooks. While it is enabled, ` + "`gortex install`" + ` and ` + "`gortex init`" + ` leave those to
it and write only what a plugin cannot: the permission rule for the plugin's
read-only tools, the CLAUDE.md blocks and the per-repo community skills under
` + "`.claude/skills/generated/`" + `. ` + "`gortex doctor`" + ` reports a setup that registers
Gortex twice.

The hooks start ` + "`gortex`" + ` directly rather than through a shell, so on Windows they
don't need Git Bash. This needs Claude Code 2.1.139 or newer: older versions run
plain ` + "`gortex`" + ` instead of ` + "`gortex hook`" + `, so the hooks do nothing and the help
text ends up in the session. If ` + "`gortex`" + ` is not on PATH, Claude Code shows a hook
error and carries on. Update the plugin and the binary together: an older binary
ignores the settings of a newer plugin.

## Settings

Claude Code asks for these when you enable the plugin in a session;
` + "`claude plugin install`" + ` keeps the defaults. To change them, open ` + "`/plugin`" + `, select
the plugin and choose **Configure options**, then run ` + "`/reload-plugins`" + `.

| Option | Values | Overridden by |
|--------|--------|---------------|
| ` + "`tools_preset`" + ` | ` + "`default`" + `, ` + "`core`" + `, ` + "`full`" + ` | ` + "`GORTEX_TOOLS`" + ` |
| ` + "`hook_mode`" + ` | ` + "`deny`" + ` (default), ` + "`enrich`" + `, ` + "`consult-unlock`" + `, ` + "`nudge`" + ` | ` + "`GORTEX_HOOK_MODE`" + ` |

With ` + "`default`" + ` the plugin asks for no preset: your ` + "`mcp.tools`" + ` config or
instruction profile applies, or else the compact 21-tool surface. The hook
postures are those of ` + "`gortex install --hook-mode`" + `. The environment variables
win, so a value you already export keeps working. Type a value as it is listed:
one that gortex does not recognise is ignored with a warning and the default
applies.

The LLM provider and telemetry are not plugin options, because the shared daemon
reads them. Set them in the Gortex config and with ` + "`gortex telemetry`" + `.

## What this plugin adds

| Surface | What you get |
|---------|--------------|
| **MCP server** | 21 tools over stdio via ` + "`gortex mcp`" + `: begin with ` + "`explore`" + `, inspect with ` + "`search`" + ` / ` + "`read`" + ` / ` + "`relations`" + ` / ` + "`trace`" + `, assess with ` + "`analyze`" + ` / ` + "`change`" + ` / ` + "`review`" + `, and mutate with ` + "`edit`" + ` / ` + "`refactor`" + `. ` + "`capabilities`" + ` returns an operation's exact schema on demand. |
| **Slash commands** | Discovery: ` + "`/gortex:guide`" + `, ` + "`/gortex:explore`" + `, ` + "`/gortex:debug`" + `, ` + "`/gortex:impact`" + `, ` + "`/gortex:dataflow-trace`" + `, ` + "`/gortex:cross-repo-usage`" + `, ` + "`/gortex:co-change`" + `, ` + "`/gortex:onboarding`" + ` · Edit & refactor: ` + "`/gortex:refactor`" + `, ` + "`/gortex:safe-edit`" + `, ` + "`/gortex:rename`" + `, ` + "`/gortex:extract-function`" + `, ` + "`/gortex:fix-all`" + `, ` + "`/gortex:add-test`" + ` · Review & operate: ` + "`/gortex:pr-review`" + `, ` + "`/gortex:pr-review-agent`" + `, ` + "`/gortex:architecture-review`" + `, ` + "`/gortex:quality-audit`" + `, ` + "`/gortex:incident-investigation`" + `, ` + "`/gortex:episode-replay`" + ` |
| **Skills** | Twenty model-invoked, task-shaped workflows require callable native MCP, start with ` + "`explore`" + `, gate mutations with ` + "`change`" + `, write through ` + "`edit`" + ` / ` + "`refactor`" + `, and verify the result. The separate CLI skill mirrors those names through ` + "`gortex call`" + ` only for a harness with no MCP transport by design. |
| **Hooks** | UserPromptSubmit parent-turn isolation, SubagentStart/SubagentStop agent isolation, PreToolUse graph routing, Stop post-task diagnostics, and SessionStart briefing (including after compaction). Hook guidance uses the same public MCP tool names. |

## First run

After install, point Claude Code at any code repository and ask a task that
involves understanding code structure ("how does authentication work?",
"what breaks if I rename ` + "`UserStore`" + `?"). Begin with ` + "`explore`" + `; the
slash commands provide short, ordered workflows for common tasks.

The MCP server owns graph startup and should expose the tools without a manual
daemon step. If configured tools are missing or unreachable, report an MCP
integration failure; do not start a daemon manually or switch to a CLI fallback.

## Links

- Homepage: https://gortex.dev
- Source:   https://github.com/zzet/gortex
- License:  https://github.com/zzet/gortex/blob/main/LICENSE.md (Apache 2.0)
`

// pluginLicenseBody is the LICENSE shipped inside the plugin
// directory. Plugins under claude-plugins-official tend to ship the
// project's own license rather than a marketplace-imposed one — we
// follow that pattern by emitting a one-line pointer to the canonical
// LICENSE.md in the upstream repo. Keeps the plugin directory small
// and avoids drift from the source-of-truth license.
const pluginLicenseBody = `Gortex is licensed under the Apache License, Version 2.0. The full
license text lives in LICENSE.md at the root of the upstream repository:
https://github.com/zzet/gortex/blob/main/LICENSE.md

Copyright 2024-2026 Andrey Kumanyaev <me@zzet.org>
`

// EmitPluginBundle writes a marketplace plugin layout under
// spec.TargetDir. The directory is created if missing; existing files
// within it are overwritten so re-runs converge on a deterministic
// output. Returns the list of paths written, relative to TargetDir,
// in stable order.
//
// Single source of truth: skills come from agents.GlobalSkills, reused
// from the agents package without duplication, so a change to a skill's
// body flows through both the user-level install (~/.claude/skills/) and
// the marketplace plugin (claude-plugin/plugins/gortex/skills/) on the
// next emit. Only the skill name differs; see pluginSkillName.
func EmitPluginBundle(spec PluginBundleSpec) ([]string, error) {
	if spec.LayoutVariant == "" {
		spec.LayoutVariant = LayoutVariantAnthropic
	}
	if spec.LayoutVariant != LayoutVariantAnthropic {
		return nil, fmt.Errorf("unsupported plugin layout variant %q (only %q is implemented)", spec.LayoutVariant, LayoutVariantAnthropic)
	}
	if spec.TargetDir == "" {
		return nil, fmt.Errorf("EmitPluginBundle: TargetDir is required")
	}
	if spec.Version == "" {
		return nil, fmt.Errorf("EmitPluginBundle: Version is required (e.g. \"0.18.2\")")
	}

	if err := os.MkdirAll(spec.TargetDir, 0o755); err != nil {
		return nil, fmt.Errorf("create target dir: %w", err)
	}

	written := make([]string, 0, 16)
	write := func(rel string, body []byte, mode os.FileMode) error {
		full := filepath.Join(spec.TargetDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(rel), err)
		}
		if err := os.WriteFile(full, body, mode); err != nil {
			return fmt.Errorf("write %s: %w", rel, err)
		}
		written = append(written, rel)
		return nil
	}

	// 1. .claude-plugin/plugin.json
	manifest := map[string]any{
		"name":        pluginName,
		"description": pluginDescription,
		"version":     spec.Version,
		"author": map[string]any{
			"name":  pluginAuthorName,
			"email": pluginAuthorEmail,
		},
		"homepage":   pluginHomepage,
		"userConfig": pluginUserConfig(),
	}
	manifestJSON, err := marshalJSONStable(manifest)
	if err != nil {
		return nil, fmt.Errorf("marshal plugin.json: %w", err)
	}
	if err := write(".claude-plugin/plugin.json", manifestJSON, 0o644); err != nil {
		return nil, err
	}

	// 2. README.md
	if err := write("README.md", []byte(pluginReadmeBody), 0o644); err != nil {
		return nil, err
	}

	// 3. LICENSE
	if err := write("LICENSE", []byte(pluginLicenseBody), 0o644); err != nil {
		return nil, err
	}

	// 4. .mcp.json
	if err := write(".mcp.json", []byte(pluginMCPJSON), 0o644); err != nil {
		return nil, err
	}

	// 5. skills/<name>/SKILL.md — sorted for deterministic output. No
	// commands/ directory: a plugin skill is already a slash command, so
	// emitting both would list every workflow twice.
	for _, id := range sortedKeys(GlobalSkills) {
		name := pluginSkillName(id)
		body := pluginSkillBody(GlobalSkills[id], name)
		if err := write(filepath.Join("skills", name, "SKILL.md"), []byte(body), 0o644); err != nil {
			return nil, err
		}
	}

	// 6. agents/<name> — sub-agent definitions, sorted for
	// deterministic output. Mirrors the on-disk path Claude Code
	// expects under .claude/agents/ when the plugin is installed.
	for _, name := range sortedKeys(SubAgents) {
		body := pluginSubAgentBody(SubAgents[name])
		if err := write(filepath.Join("agents", name), []byte(body), 0o644); err != nil {
			return nil, err
		}
	}

	// 7. hooks/hooks.json
	pluginHooks, err := pluginHooksWithLocalizationTerminality(fmt.Appendf(nil, pluginHooksJSON, CurrentPreToolUseMatcher))
	if err != nil {
		return nil, err
	}
	if err := write("hooks/hooks.json", pluginHooks, 0o644); err != nil {
		return nil, err
	}

	return written, nil
}

const (
	userMCPToolPrefix   = "mcp__gortex__"
	pluginMCPToolPrefix = "mcp__plugin_gortex_gortex__"
)

// pluginSubAgentBody adapts only the frontmatter tool allowlist for the
// plugin's MCP server namespace. The same SubAgents source remains unchanged
// for user-level installs.
func pluginSubAgentBody(body string) string {
	lines := strings.SplitAfter(body, "\n")
	inFrontmatter := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			inFrontmatter = !inFrontmatter
			continue
		}
		if !inFrontmatter || !strings.HasPrefix(trimmed, "tools:") {
			continue
		}
		marker := strings.Index(line, "tools:")
		end := marker + len("tools:")
		lines[i] = line[:end] + strings.ReplaceAll(line[end:], userMCPToolPrefix, pluginMCPToolPrefix)
		break
	}
	return strings.Join(lines, "")
}

// pluginSkillName drops the "gortex-" prefix from a skill ID. Claude Code
// already namespaces plugin skills as "gortex:", so the prefixed name
// would read /gortex:gortex-explore. User-level installs keep the prefix
// because they have no namespace.
func pluginSkillName(id string) string {
	return strings.TrimPrefix(id, "gortex-")
}

// pluginSkillBody rewrites the frontmatter name to the plugin skill name.
// Frontmatter name overrides the directory name, so both must change.
// Only a leading "---" block counts as frontmatter, and only its
// top-level name key is rewritten.
func pluginSkillBody(body, name string) string {
	lines := strings.SplitAfter(body, "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		return body
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			break
		}
		if strings.HasPrefix(lines[i], "name:") {
			lines[i] = "name: " + name + "\n"
			break
		}
	}
	return strings.Join(lines, "")
}

// marshalJSONStable returns indented JSON with sorted keys at every
// level. Two-space indent matches Claude Code's reference plugins;
// trailing newline keeps the file POSIX-text-friendly and avoids
// editor diff noise.
func marshalJSONStable(v any) ([]byte, error) {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// sortedKeys returns the keys of m in lexicographic order. Used so
// the on-disk emit order is independent of map iteration order, which
// keeps the directory diff-stable across Go versions.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// PluginManifestPath / PluginMCPPath / PluginHooksPath return the
// in-bundle paths the emitter writes. Exposed so callers (e.g. the
// CI drift guard) can refer to them without hardcoding path strings.
func PluginManifestPath() string { return filepath.Join(".claude-plugin", "plugin.json") }
func PluginMCPPath() string      { return ".mcp.json" }
func PluginHooksPath() string    { return filepath.Join("hooks", "hooks.json") }

// PluginSkillPaths returns the in-bundle paths of all SKILL.md files
// in stable order.
func PluginSkillPaths() []string {
	out := make([]string, 0, len(GlobalSkills))
	for _, id := range sortedKeys(GlobalSkills) {
		out = append(out, filepath.Join("skills", pluginSkillName(id), "SKILL.md"))
	}
	return out
}

// PluginSubAgentPaths returns the in-bundle paths of all sub-agent
// files in stable order.
func PluginSubAgentPaths() []string {
	out := make([]string, 0, len(SubAgents))
	for _, name := range sortedKeys(SubAgents) {
		out = append(out, filepath.Join("agents", name))
	}
	return out
}
