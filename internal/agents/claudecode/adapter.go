package claudecode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/skillpack"
	"github.com/zzet/gortex/internal/profiles"
)

// Name is the stable identifier for this adapter, matching the
// --agents=<name> CLI flag.
const Name = "claude-code"

// DocsURL is the page we point users at when something about our
// Claude Code integration surprises them. Used in the --json report.
const DocsURL = "https://docs.claude.com/en/docs/claude-code/overview"

// Adapter implements agents.Adapter for Claude Code.
type Adapter struct{}

// New returns the Claude Code adapter. Callers register it via
// `agents.Registry.Register(claudecode.New())`.
func New() *Adapter { return &Adapter{} }

func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

// WritesSkillFiles reports that this adapter installs the generated
// community skills as SKILL.md files under .claude/skills/.
func (a *Adapter) WritesSkillFiles() bool { return true }

// WritesCommunitiesRouting reports that this adapter merges the
// communities routing block into its instruction file (project mode).
func (a *Adapter) WritesCommunitiesRouting() bool { return true }

// CommunitiesRoutingPath reports the instruction file that carries the
// communities block in project mode (the communities block is canonical in AGENTS.md; CLAUDE.md only carries the import).
func (a *Adapter) CommunitiesRoutingPath(env agents.Env) string {
	return filepath.Join(env.Root, "AGENTS.md")
}

// Detect always returns true. Claude Code is the "home" agent for
// `gortex init` — a project may not be opened in Claude Code today
// but we always want the integration files on disk so the team's
// next contributor is set up. Other adapters gate on detection
// because their artifacts make no sense without the IDE installed.
func (a *Adapter) Detect(env agents.Env) (bool, error) {
	return true, nil
}

// Plan reports the full set of files the adapter would touch for
// the given Env. Mode branches between project (`gortex init`) and
// global (`gortex install`) surfaces; InstallHooks elides hook files
// without affecting anything else.
func (a *Adapter) Plan(env agents.Env) (*agents.Plan, error) {
	p := &agents.Plan{}
	if env.Mode == agents.ModeGlobal {
		// User-level artifacts — machine-wide. Slash commands and
		// curated Gortex tool-usage skills both belong here: they're
		// codebase-agnostic, so duplicating them into every repo is
		// wasted disk and drift risk.
		plugin := enabledGortexPlugin(env.Home, "")
		if plugin == "" {
			p.Files = append(p.Files, agents.FileAction{Path: userClaudeJSONPath(env.Home), Action: agents.ActionWouldMerge, Keys: []string{"mcpServers"}})
		}
		settingsKeys := []string{"permissions"}
		if env.InstallHooks && plugin == "" {
			settingsKeys = append(settingsKeys, "hooks")
		}
		p.Files = append(p.Files, agents.FileAction{Path: userSettingsPath(env.Home), Action: agents.ActionWouldMerge, Keys: settingsKeys})
		if env.InstallGlobalInstructions {
			p.Files = append(p.Files, agents.FileAction{Path: userClaudeMdPath(env.Home), Action: agents.ActionWouldMerge, Keys: []string{"gortex-rules-block"}})
		}
		configDir := userClaudeConfigDir(env.Home)
		if configDir != "" && plugin == "" {
			for name := range GlobalSkills {
				p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(configDir, "skills", name, "SKILL.md"), Action: agents.ActionWouldCreate})
			}
			for name := range SlashCommands {
				p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(configDir, "commands", name), Action: agents.ActionWouldCreate})
			}
			for name := range SubAgents {
				p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(configDir, "agents", name), Action: agents.ActionWouldCreate})
			}
		}
		return p, nil
	}

	// Project mode — only genuinely repo-specific artifacts. No
	// tool-usage duplication: that lives at ~/.claude/skills/
	// (installed by `gortex install`). Community routing is canonical
	// in AGENTS.md; CLAUDE.md imports it and retains only --analyze
	// content in its marker-guarded block.
	plugin := enabledGortexPlugin(env.Home, env.Root)
	if plugin == "" {
		p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, ".mcp.json"), Action: agents.ActionWouldCreate, Keys: []string{"mcpServers"}})
	}
	p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, ".claude", "settings.json"), Action: agents.ActionWouldMerge, Keys: []string{"permissions"}})
	if env.InstallHooks && plugin == "" {
		p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, ".claude", "settings.local.json"), Action: agents.ActionWouldMerge, Keys: []string{"hooks"}})
	}
	if env.SkillsRouting != "" {
		p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, "AGENTS.md"), Action: agents.ActionWouldMerge, Keys: []string{"communities-block"}})
		p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, "CLAUDE.md"), Action: agents.ActionWouldMerge, Keys: []string{"agents-import", "communities-block"}})
	} else if env.AnalyzedOverview != "" {
		p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, "CLAUDE.md"), Action: agents.ActionWouldMerge, Keys: []string{"communities-block"}})
	}
	for _, s := range env.GeneratedSkills {
		p.Files = append(p.Files, agents.FileAction{Path: filepath.Join(env.Root, ".claude", "skills", "generated", s.DirName, "SKILL.md"), Action: agents.ActionWouldCreate})
	}
	return p, nil
}

// Apply performs the actual writes. Errors mid-way do not abort the
// whole adapter — we log each failure and continue, matching the
// pre-refactor behaviour where Kiro/Cursor/etc. setup failures only
// emit warnings. Claude Code's .mcp.json, CLAUDE.md, and hook install
// are the exception: they're the core integration and propagate
// failures upward.
func (a *Adapter) Apply(env agents.Env, opts agents.ApplyOpts) (*agents.Result, error) {
	w := env.Stderr
	res := &agents.Result{Name: Name, Detected: true, DocsURL: DocsURL}

	if env.Mode == agents.ModeGlobal {
		if err := a.applyGlobal(env, opts, res); err != nil {
			return res, err
		}
		res.Configured = true
		return res, nil
	}

	// --team enables the plugin in the project's shared settings first, so
	// the rest of this run already leaves the plugin's parts to it (#971).
	sharedSettings := filepath.Join(env.Root, ".claude", "settings.json")
	teamPending := false
	if env.TeamPlugin {
		// The permission rule goes into the same file later in this run, so
		// stop before the team entries are written when it cannot be added.
		if _, _, err := permissionsAllow(readSettings(sharedSettings), sharedSettings); err != nil {
			return res, fmt.Errorf("--team: %w", err)
		}
		teamAction, notes, err := enableTeamPlugin(w, sharedSettings, opts)
		if err != nil {
			return res, err
		}
		res.Files = append(res.Files, teamAction)
		res.Warnings = append(res.Warnings, notes...)
		teamPending = opts.DryRun && teamAction.Action != agents.ActionSkip
	}

	// An enabled gortex plugin already gives Claude Code the MCP server, the
	// hooks, the skills and the sub-agents, so write only what a plugin cannot
	// ship: the permission rule, the instruction blocks and the generated
	// skills (#962).
	plugin := enabledGortexPlugin(env.Home, env.Root)
	if plugin == "" && teamPending {
		// A dry run has not written the entry yet. It will enable the plugin
		// unless the local settings, which come first, name it too.
		local, _ := readSettings(filepath.Join(env.Root, ".claude", "settings.local.json"))["enabledPlugins"].(map[string]any)
		if _, decided := local[teamPluginID]; !decided {
			plugin = teamPluginID
		}
	}
	// --team sets the repository up for everyone who clones it, so what it
	// commits, .mcp.json and the permission rule in the shared settings,
	// follows the shared settings alone. The runner's local and user settings
	// decide only the local hooks.
	sharedPlugin := plugin
	if env.TeamPlugin {
		sharedPlugin = gortexPluginEnabledIn(sharedSettings)
		if sharedPlugin == "" && teamPending {
			sharedPlugin = teamPluginID
		}
	}
	if plugin != "" {
		left := "the MCP server and hooks"
		if sharedPlugin == "" {
			left = "the hooks"
		}
		logf(w, "[gortex init] the %s Claude Code plugin is enabled; leaving %s to it", plugin, left)
		env.InstallHooks = false
		res.Warnings = append(res.Warnings, pluginDuplicatesWarnings(env.Home, env.Root)...)
		if env.TeamPlugin {
			// enableTeamPlugin looks for another gortex plugin in the shared
			// settings alone, but the runner's own settings can turn one on too.
			scopes := []string{filepath.Join(env.Root, ".claude", "settings.local.json"), sharedSettings}
			if env.Home != "" {
				scopes = append(scopes, userSettingsPath(env.Home))
			}
			enabled := gortexPluginsIn(scopes...)
			if _, decided := gortexPluginsIn(scopes[0])[teamPluginID]; teamPending && !decided {
				enabled[teamPluginID] = true
			}
			var loaded []string
			for id, on := range enabled {
				if on {
					loaded = append(loaded, id)
				}
			}
			if len(loaded) > 1 {
				sort.Strings(loaded)
				res.Warnings = append(res.Warnings, fmt.Sprintf("%s are enabled in this clone, so Claude Code would load more than one copy of Gortex here; keep one and turn the others off with `claude plugin disable <id> --scope local`", strings.Join(loaded, " and ")))
			}
		}
	}

	// 1. Project .mcp.json — create if absent, skip otherwise.
	//
	// If gortex is already registered at user scope (~/.claude.json), a
	// project .mcp.json adds a second registration under the same name.
	// Claude Code keys OAuth tokens per endpoint and flags this as a
	// "conflicting scopes" diagnostic. The user-scope entry already
	// serves this repo machine-wide, so skip the project file unless
	// --force. (A pre-existing .mcp.json is left in place — we never
	// delete it — but we warn so the user can resolve the duplication.)
	mcpPath := filepath.Join(env.Root, ".mcp.json")
	if sharedPlugin != "" {
		res.Files = append(res.Files, agents.FileAction{Path: mcpPath, Action: agents.ActionSkip, Reason: "provided by the " + sharedPlugin + " plugin"})
	} else if !opts.Force && env.Home != "" && userScopeGortexRegistered(env.Home) && !pathExists(mcpPath) {
		logWarn(w, "gortex is already registered at user scope (%s); skipping project .mcp.json to avoid a Claude Code \"conflicting scopes\" warning. Re-run with --force to write it anyway (e.g. for teammates without a global install).", userClaudeJSONPath(env.Home))
		res.Files = append(res.Files, agents.FileAction{Path: mcpPath, Action: agents.ActionSkip, Reason: "gortex already registered at user scope"})
	} else {
		if !opts.Force && env.Home != "" && userScopeGortexRegistered(env.Home) && pathExists(mcpPath) {
			logWarn(w, "gortex is registered at both user scope (%s) and project scope (%s); Claude Code may warn about conflicting scopes — keep one with `claude mcp remove gortex -s user` or `-s project`.", userClaudeJSONPath(env.Home), mcpPath)
		}
		mcpAction, err := agents.WriteIfNotExists(w, mcpPath, ProjectMCPJSON, opts)
		if err != nil {
			return res, fmt.Errorf(".mcp.json: %w", err)
		}
		res.Files = append(res.Files, mcpAction)
		// Only --team gets here with a plugin on: the shared settings keep it
		// off, and the runner's own settings turn one on.
		if plugin != "" && mcpAction.Action != agents.ActionSkip {
			res.Warnings = append(res.Warnings, fmt.Sprintf("this run adds %s for the team next to the %s plugin enabled in your own settings, so Gortex is registered twice on this machine; drop one of the two, for example with `claude plugin disable %s --scope local`, then run `gortex init` again for the hooks", mcpPath, plugin, plugin))
		}
	}

	// 2. MCP permissions in .claude/settings.json — merge, not create.
	permAction, err := installPermissions(w, sharedSettings, mcpToolPrefix(sharedPlugin), opts)
	if err != nil {
		// Also in the result: the init progress UI drops stderr.
		logWarn(w, "could not install permissions: %v", err)
		res.Warnings = append(res.Warnings, fmt.Sprintf("could not install permissions: %v", err))
	}
	res.Files = append(res.Files, permAction)

	// 3. Hooks in .claude/settings.local.json — merge with healing.
	if env.InstallHooks {
		hookAction, stopWarn, err := InstallProjectHookWarn(w, env.Root, env.Home, env.HookMode, opts)
		if err != nil {
			logWarn(w, "could not install hook: %v", err)
			res.Warnings = append(res.Warnings, fmt.Sprintf("could not install hook: %v", err))
		}
		// Reported through the result: the init progress UI drops stderr.
		if stopWarn != "" {
			res.Warnings = append(res.Warnings, stopWarn)
		}
		res.Files = append(res.Files, hookAction)
	} else if plugin == "" {
		logf(w, "[gortex init] skipping hook installation (--no-hooks)")
	}

	// 4. Community routing is canonical in AGENTS.md so every agent can
	// share one generated table. Claude Code imports that canonical file
	// from CLAUDE.md; an existing Gortex-managed CLAUDE.md block is
	// migrated away while any --analyze overview remains Claude-specific.
	if env.SkillsRouting != "" {
		agentsMdPath := filepath.Join(env.Root, "AGENTS.md")
		routingAction, err := agents.UpsertMarkedBlock(w, agentsMdPath, env.SkillsRouting,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return res, fmt.Errorf("AGENTS.md: %w", err)
		}
		res.Files = append(res.Files, routingAction)
	}
	if env.AnalyzedOverview != "" || env.SkillsRouting != "" {
		claudeMdPath := filepath.Join(env.Root, "CLAUDE.md")
		claudeAction, err := agents.UpsertMarkedBlock(w, claudeMdPath, env.AnalyzedOverview,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return res, fmt.Errorf("CLAUDE.md: %w", err)
		}
		res.Files = append(res.Files, claudeAction)

		if env.SkillsRouting != "" {
			importAction, err := ensureProjectAgentsImport(w, claudeMdPath, opts)
			if err != nil {
				return res, fmt.Errorf("CLAUDE.md import: %w", err)
			}
			res.Files = append(res.Files, importAction)
		}
	}

	// 5. Generated community skills — per-community SKILL.md files
	// under .claude/skills/generated/. Claude Code auto-discovers
	// them next to the repo-local CLAUDE.md. Regenerated each init
	// run so they track the current graph.
	for _, s := range env.GeneratedSkills {
		path := filepath.Join(env.Root, ".claude", "skills", "generated", s.DirName, "SKILL.md")
		action, err := agents.WriteOwnedFile(w, path, s.Content, opts)
		if err != nil {
			logWarn(w, "could not write generated skill %s: %v", s.DirName, err)
			continue
		}
		res.Files = append(res.Files, action)
	}

	res.Configured = true
	return res, nil
}

// applyGlobal handles Mode=ModeGlobal writes (entered via `gortex
// install`). Everything here is codebase-agnostic user-level
// machinery: MCP config pointing at `gortex mcp`, user-level
// hooks, curated Gortex tool-usage skills, and Gortex slash
// commands. No per-repo artifacts.
func (a *Adapter) applyGlobal(env agents.Env, opts agents.ApplyOpts, res *agents.Result) error {
	w := env.Stderr
	if env.Home == "" {
		return fmt.Errorf("global mode requires a resolved home directory")
	}

	// An enabled gortex plugin already gives Claude Code the MCP server, the
	// hooks, the skills and the sub-agents, so write only what a plugin cannot
	// ship: the permission rule and the CLAUDE.md block (#962). Only the user
	// settings count: a plugin enabled for one project leaves the others
	// needing this setup.
	plugin := enabledGortexPlugin(env.Home, "")
	if plugin != "" {
		logf(w, "[gortex install] the %s Claude Code plugin is enabled; leaving the MCP server, hooks, skills, slash commands and sub-agents to it", plugin)
		env.InstallHooks = false
		res.Warnings = append(res.Warnings, pluginDuplicatesWarnings(env.Home, "")...)
	}

	// 1. ~/.claude.json — MCP stanza pointing at `gortex mcp`.
	mcpPath := userClaudeJSONPath(env.Home)
	if plugin != "" {
		res.Files = append(res.Files, agents.FileAction{Path: mcpPath, Action: agents.ActionSkip, Reason: "provided by the " + plugin + " plugin"})
	} else {
		action, err := upsertGlobalMCPConfig(w, mcpPath, opts)
		if err != nil {
			return fmt.Errorf("global MCP config: %w", err)
		}
		res.Files = append(res.Files, action)
	}

	// 2. ~/.claude/settings.json — user-level MCP permission allowlist.
	// Mirrors the project-mode call so `mcp__gortex__*` is auto-allowed
	// machine-wide; without this every Gortex tool call shows an
	// approval prompt until the user adds the rule by hand.
	permAction, err := installPermissions(w, userSettingsPath(env.Home), mcpToolPrefix(plugin), opts)
	if err != nil {
		logWarn(w, "could not install global permissions: %v", err)
		res.Warnings = append(res.Warnings, fmt.Sprintf("could not install global permissions: %v", err))
	}
	res.Files = append(res.Files, permAction)

	// 3. ~/.claude/settings.json — user-level hooks. Claude Code only
	// loads settings.local.json as a project file, so user-scope hooks
	// must live in settings.json to run.
	if env.InstallHooks {
		hookAction, err := InstallHookWithMode(w, userSettingsPath(env.Home), env.HookMode, opts)
		if err != nil {
			return fmt.Errorf("global hooks: %w", err)
		}
		res.Files = append(res.Files, hookAction)

		// Installs that predate #840 left hooks in settings.local.json.
		// Claude Code reads that file as project settings, so in a
		// session rooted at $HOME a stale entry would fire next to the
		// new user-level one. Drop them.
		if _, err := removeGlobalHooks(w, userSettingsLocalPath(env.Home), opts); err != nil {
			logWarn(w, "could not remove legacy hooks from settings.local.json: %v", err)
		}

		// The reverse order of #2154: a project that already carries a Stop
		// hook will run both. Report it as a result warning (the install CLI
		// hides adapter chatter behind its progress UI); no project file is
		// edited from a machine-wide install. Checked after the legacy cleanup
		// so a stale $HOME settings.local.json does not trigger it.
		if env.Root != "" && !opts.DryRun {
			if dup := stopHookElsewhere(userSettingsPath(env.Home), projectSettingsPaths(env.Root)); dup != "" {
				res.Warnings = append(res.Warnings, StopScopeWarning(userSettingsPath(env.Home), dup))
			}
		}
	}

	// 4. Instruction profiles + ~/.claude/CLAUDE.md pointer block.
	// The generated profiles live under the gortex home; CLAUDE.md
	// carries only a thin marker-fenced block that @-includes the
	// active profile, so `gortex instructions switch` changes
	// guidance depth without ever rewriting CLAUDE.md. Without the
	// block, the rule only surfaces at deny-time (PreToolUse) which
	// is late: the agent has already wasted a turn on a forbidden
	// tool.
	insDir := agents.InstructionsDir(env)
	if env.InstallGlobalInstructions {
		insAction := agents.FileAction{Path: insDir, Action: agents.ActionMerge, Keys: []string{"instruction-profiles"}}
		if opts.DryRun {
			insAction.Action = agents.ActionWouldMerge
			res.Files = append(res.Files, insAction)
		} else if err := profiles.Generate(insDir, env.BinaryVersion); err != nil {
			logWarn(w, "could not generate instruction profiles: %v", err)
		} else {
			logf(w, "[gortex install] wrote instruction profiles to %s", insDir)
			res.Files = append(res.Files, insAction)
		}
		claudeMdPath := userClaudeMdPath(env.Home)
		mdAction, err := agents.UpsertMarkedBlock(w, claudeMdPath, agents.GlobalPointerBody(insDir),
			agents.GlobalRulesStartMarker, agents.GlobalRulesEndMarker, opts)
		if err != nil {
			logWarn(w, "could not install global CLAUDE.md: %v", err)
		} else if !opts.DryRun && mdAction.Action != agents.ActionSkip {
			logf(w, "[gortex install] wrote rule block to %s", claudeMdPath)
		}
		// UpsertMarkedBlock is shared with the per-repo communities
		// block, so it labels every action with "communities-block".
		// Relabel here so the install report distinguishes the two.
		if mdAction.Keys != nil {
			mdAction.Keys = []string{"gortex-rules-block"}
		}
		res.Files = append(res.Files, mdAction)
	}

	// The plugin ships the skills, which are also its slash commands, and
	// the sub-agents.
	if plugin != "" {
		return nil
	}

	// 3. ~/.claude/skills/gortex-*/SKILL.md — curated tool-usage
	// skills, reconciled against the active instruction profile's
	// subset (nil = all shipped skills). Existing files are never
	// overwritten so user edits survive; out-of-profile skills are
	// removed only when they still match a shipped body. The paired
	// ~/.claude/commands/gortex-*.md slash commands follow the same
	// subset.
	skillActions, err := SyncGlobalSkills(w, env.Home, profiles.Active(insDir).Skills, opts)
	if err != nil {
		logWarn(w, "could not install user-level skills: %v", err)
	}
	res.Files = append(res.Files, skillActions...)

	// 5. ~/.claude/agents/gortex-*.md — sub-agent definitions. Claude
	// Code auto-routes user prompts to sub-agents based on their
	// frontmatter description, so shipping these gives gortex a
	// delegation surface beyond skills + slash commands. The tool
	// allowlist in each file pins sub-agents to gortex graph tools
	// only — Bash / Grep / Glob are unavailable by construction.
	agentActions, err := installGlobalSubAgents(w, env.Home, opts)
	if err != nil {
		logWarn(w, "could not install user-level sub-agents: %v", err)
	}
	res.Files = append(res.Files, agentActions...)

	return nil
}

// RemoveGlobal undoes applyGlobal: it strips the Gortex footprint
// from the user-level Claude Code config — the MCP server stanza, the
// permission allow-entry, the hook entries, the CLAUDE.md rule block,
// and the curated skills / commands / sub-agents. Merged files keep
// every non-Gortex key (other MCP servers, the user's own
// permissions / hooks, hand-written CLAUDE.md prose); owned files
// (skills / commands / agents) are deleted outright. The config root
// honors the --claude-config-dir override / $CLAUDE_CONFIG_DIR /
// the ~/.claude default. Returns the number of artifacts
// removed-or-cleaned and any per-artifact failures — a partial clean
// still reports rather than aborting. Invoked by `gortex uninstall
// --global`.
func (a *Adapter) RemoveGlobal(env agents.Env, opts agents.ApplyOpts) (removed int, failures []string) {
	w := env.Stderr
	if env.Home == "" {
		return 0, []string{"global cleanup requires a resolved home directory"}
	}

	count := func(action agents.FileAction, err error, label string) {
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", label, err))
			return
		}
		if action.Action != agents.ActionSkip {
			removed++
		}
	}

	// 1. ~/.claude.json — drop the "gortex" MCP server stanza.
	mcpPath := userClaudeJSONPath(env.Home)
	mcpAction, err := removeGlobalMCPConfig(w, mcpPath, opts)
	count(mcpAction, err, mcpPath)

	// 2. settings.json — drop the mcp__gortex__* permission entry and
	// the Gortex hook entries.
	settingsPath := userSettingsPath(env.Home)
	// Both edits hit the same file, so it counts once.
	permAction, err := removeGlobalPermissions(w, settingsPath, opts)
	userHookAction, hookErr := removeGlobalHooks(w, settingsPath, opts)
	if err == nil && hookErr != nil {
		err = hookErr
	}
	if permAction.Action == agents.ActionSkip {
		permAction = userHookAction
	}
	count(permAction, err, settingsPath)

	// 3. settings.local.json — drop hook entries left there by installs
	// that predate the user-settings fix.
	localPath := userSettingsLocalPath(env.Home)
	hookAction, err := removeGlobalHooks(w, localPath, opts)
	count(hookAction, err, localPath)

	// 4. CLAUDE.md — strip the marker-fenced rule block. An empty
	// body makes UpsertMarkedBlock remove the block in place,
	// preserving any surrounding user prose.
	mdPath := userClaudeMdPath(env.Home)
	mdAction, err := agents.UpsertMarkedBlock(w, mdPath, "",
		agents.GlobalRulesStartMarker, agents.GlobalRulesEndMarker, opts)
	count(mdAction, err, mdPath)

	// 5. skills / commands / agents — delete the owned files.
	ownedRemoved, ownedFailures := removeGlobalOwnedFiles(w, env.Home, opts)
	removed += ownedRemoved
	failures = append(failures, ownedFailures...)

	// 6. Generated instruction profiles — gortex-owned generated
	// files (plus the tiny active-state record), safe to delete.
	insDir := agents.InstructionsDir(env)
	if _, err := os.Stat(insDir); err == nil {
		if opts.DryRun {
			removed++
		} else if err := profiles.Remove(insDir); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", insDir, err))
		} else {
			logf(w, "[gortex] removed instruction profiles at %s", insDir)
			removed++
		}
	}

	return removed, failures
}

// GlobalArtifacts returns the user-level Claude Code paths gortex
// install manages that currently carry a Gortex footprint — the MCP
// config, settings files, and CLAUDE.md when they contain Gortex
// entries, plus the unchanged shipped skill SKILL.md files (in
// non-symlinked directories), commands, and sub-agents. Sorted for
// stable output. The config root honors the --claude-config-dir
// override / $CLAUDE_CONFIG_DIR. Used by `gortex uninstall --global`
// to preview the blast radius before deleting.
func GlobalArtifacts(home string) []string {
	var present []string

	// Merged files: list only when they actually carry a Gortex
	// footprint, so the preview (and its count) matches what
	// RemoveGlobal will really touch.
	if fileContains(userClaudeJSONPath(home), `"gortex"`) {
		present = append(present, userClaudeJSONPath(home))
	}
	if settingsHaveGortex(userSettingsPath(home)) {
		present = append(present, userSettingsPath(home))
	}
	if settingsHaveGortex(userSettingsLocalPath(home)) {
		present = append(present, userSettingsLocalPath(home))
	}
	if fileContains(userClaudeMdPath(home), agents.GlobalRulesStartMarker) {
		present = append(present, userClaudeMdPath(home))
	}

	// Owned files: present on disk AND still a body Gortex shipped (and
	// for skills, a real regular file in a non-symlinked folder) — the
	// same rule RemoveGlobal applies, so the preview never promises to
	// delete a file the user customised or symlinked.
	spec := globalSkillSpec(home)
	for _, t := range globalOwnedTargets(home) {
		if t.skillName != "" {
			if p := spec.RemovableSkillPath(t.skillName); p != "" {
				present = append(present, p)
			}
			continue
		}
		if isShippedClaudeTarget(t) {
			present = append(present, t.path)
		}
	}

	sort.Strings(present)
	return present
}

// removeGlobalMCPConfig drops the gortex MCP server from a
// {"mcpServers": {...}} config, leaving the user's other servers
// intact. A missing file or absent stanza is a no-op skip.
func removeGlobalMCPConfig(w io.Writer, path string, opts agents.ApplyOpts) (agents.FileAction, error) {
	return agents.MergeJSON(w, path, func(root map[string]any, _ bool) (bool, error) {
		return agents.RemoveMCPServer(root, "gortex"), nil
	}, opts)
}

// removeGlobalPermissions drops the mcp__gortex__* and plugin-scoped
// entries from permissions.allow, pruning the allow list / permissions map
// when removal leaves them empty. User-added allow entries survive.
func removeGlobalPermissions(w io.Writer, settingsPath string, opts agents.ApplyOpts) (agents.FileAction, error) {
	return agents.MergeJSON(w, settingsPath, func(settings map[string]any, _ bool) (bool, error) {
		perms, ok := settings["permissions"].(map[string]any)
		if !ok {
			return false, nil
		}
		allow, ok := perms["allow"].([]any)
		if !ok {
			return false, nil
		}
		kept := make([]any, 0, len(allow))
		removedAny := false
		for _, entry := range allow {
			if s, ok := entry.(string); ok && (strings.Contains(s, userMCPToolPrefix) || strings.HasPrefix(s, pluginMCPToolPrefix)) {
				removedAny = true
				continue
			}
			kept = append(kept, entry)
		}
		if !removedAny {
			return false, nil
		}
		if len(kept) == 0 {
			delete(perms, "allow")
		} else {
			perms["allow"] = kept
		}
		if len(perms) == 0 {
			delete(settings, "permissions")
		}
		return true, nil
	}, opts)
}

// removeGlobalHooks drops every Gortex-owned hook entry across the
// events the installer writes, pruning the hooks map when removal
// leaves it empty. Hooks owned by other tools survive.
func removeGlobalHooks(w io.Writer, settingsPath string, opts agents.ApplyOpts) (agents.FileAction, error) {
	return agents.MergeJSON(w, settingsPath, func(settings map[string]any, _ bool) (bool, error) {
		hooks, ok := settings["hooks"].(map[string]any)
		if !ok {
			return false, nil
		}
		removed := 0
		for _, event := range []string{"PreToolUse", "PreCompact", "PostToolUse", "Stop", "SessionStart", "UserPromptSubmit", "SubagentStart", "SubagentStop"} {
			removed += removeGortexHookEntries(hooks, event)
		}
		if removed == 0 {
			return false, nil
		}
		if len(hooks) == 0 {
			delete(settings, "hooks")
		}
		return true, nil
	}, opts)
}

// globalOwnedTarget is one user-level file gortex install ships, plus
// the bodies that count as ours. dir is the skill folder to prune after
// its SKILL.md is deleted (empty for single-file commands and agents).
type globalOwnedTarget struct {
	path      string
	dir       string
	skillName string // non-empty for skill entries checked via RemovableSkillPath
	shipped   string
	hashes    []string
	kind      string
}

// globalOwnedTargets resolves every user-level skill, command and
// sub-agent to the exact file gortex writes. Shared by GlobalArtifacts
// and removeGlobalOwnedFiles so the preview and the removal cannot
// disagree about what is ours.
func globalOwnedTargets(home string) []globalOwnedTarget {
	configDir := userClaudeConfigDir(home)
	spec := globalSkillSpec(home)
	var targets []globalOwnedTarget

	skillNames := make([]string, 0, len(GlobalSkills))
	for name := range GlobalSkills {
		skillNames = append(skillNames, name)
	}
	sort.Strings(skillNames)
	for _, name := range skillNames {
		dir := filepath.Join(configDir, "skills", name)
		targets = append(targets, globalOwnedTarget{
			path:      filepath.Join(dir, "SKILL.md"),
			dir:       dir,
			skillName: name,
			shipped:   spec.Rendered[name],
			hashes:    spec.KnownHashes[name],
			kind:      "skill",
		})
	}

	cmdNames := make([]string, 0, len(SlashCommands))
	for name := range SlashCommands {
		cmdNames = append(cmdNames, name)
	}
	sort.Strings(cmdNames)
	for _, name := range cmdNames {
		content := SlashCommands[name]
		targets = append(targets, globalOwnedTarget{
			path:    filepath.Join(configDir, "commands", name),
			shipped: content,
			hashes:  artifactMigrationHashes(content, v060SlashCommandHashes[name], preWorktreeSlashCommandHashes[name]),
			kind:    "slash command",
		})
	}

	agentNames := make([]string, 0, len(SubAgents))
	for name := range SubAgents {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)
	for _, name := range agentNames {
		content := SubAgents[name]
		targets = append(targets, globalOwnedTarget{
			path:    filepath.Join(configDir, "agents", name),
			shipped: content,
			hashes:  artifactMigrationHashes(content, v060SubAgentHashes[name], preWorktreeSubAgentHashes[name]),
			kind:    "sub-agent",
		})
	}

	return targets
}

// isShippedClaudeTarget reports whether path still holds a body Gortex
// shipped. The read-only half of removeOwnedClaudeTarget.
func isShippedClaudeTarget(t globalOwnedTarget) bool {
	data, err := os.ReadFile(t.path)
	return err == nil && isShippedAgentArtifact(data, t.shipped, t.hashes...)
}

// removeGlobalOwnedFiles deletes the user-level skills / commands /
// sub-agents the installer owns, but only when the on-disk file is
// still byte-identical to a body Gortex shipped. A customised copy is
// the user's work now: it is kept with a warning. A skill's SKILL.md
// is removed on its own and the folder is pruned only when nothing
// else is left in it, so user-added files survive. A not-yet-installed
// artifact is silently skipped; DryRun counts the target without
// touching disk.
func removeGlobalOwnedFiles(w io.Writer, home string, opts agents.ApplyOpts) (removed int, failures []string) {
	spec := globalSkillSpec(home)
	for _, t := range globalOwnedTargets(home) {
		if t.skillName != "" && spec.RemovableSkillPath(t.skillName) == "" {
			// Skip symlinked or non-regular skill trees silently; still warn
			// when a real regular SKILL.md was customised in place.
			if dirInfo, err := os.Lstat(t.dir); err == nil && dirInfo.IsDir() && dirInfo.Mode()&os.ModeSymlink == 0 {
				if fileInfo, err := os.Lstat(t.path); err == nil && fileInfo.Mode().IsRegular() {
					logWarn(w, "keeping customised %s %s", t.kind, t.path)
				}
			}
			continue
		}
		n, f := removeOwnedClaudeTarget(w, t, opts)
		removed += n
		failures = append(failures, f...)
		if n > 0 && !opts.DryRun && t.dir != "" {
			// os.Remove refuses a non-empty directory, which is the
			// guard we want: a user file beside SKILL.md keeps it alive.
			_ = os.Remove(t.dir)
		}
	}
	return removed, failures
}

func removeOwnedClaudeTarget(w io.Writer, t globalOwnedTarget, opts agents.ApplyOpts) (int, []string) {
	existing, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, []string{fmt.Sprintf("%s: %v", t.path, err)}
	}
	if !isShippedAgentArtifact(existing, t.shipped, t.hashes...) {
		logWarn(w, "keeping customised %s %s", t.kind, t.path)
		return 0, nil
	}
	if opts.DryRun {
		return 1, nil
	}
	if err := os.Remove(t.path); err != nil {
		return 0, []string{fmt.Sprintf("%s: %v", t.path, err)}
	}
	logf(w, "[gortex uninstall] removed %s", t.path)
	return 1, nil
}

func fileContains(path, needle string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), needle)
}

// settingsHaveGortex reports whether a settings file carries something
// RemoveGlobal would strip: a Gortex MCP permission or a Gortex hook
// entry. User-owned entries that merely mention gortex do not count.
func settingsHaveGortex(path string) bool {
	settings := readSettings(path)
	if perms, ok := settings["permissions"].(map[string]any); ok {
		if allow, ok := perms["allow"].([]any); ok {
			for _, entry := range allow {
				if s, ok := entry.(string); ok && (strings.Contains(s, userMCPToolPrefix) || strings.HasPrefix(s, pluginMCPToolPrefix)) {
					return true
				}
			}
		}
	}
	return settingsHaveGortexHooks(settings)
}

func settingsHaveGortexHooks(settings map[string]any) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	for event := range hooks {
		if hasGortexHookEntry(hooks, event) {
			return true
		}
	}
	return false
}

// readSettings returns the top-level object of a JSON settings file, or nil
// when the file is missing or malformed.
func readSettings(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var settings map[string]any
	if json.Unmarshal(data, &settings) != nil {
		return nil
	}
	return settings
}

// enabledGortexPlugin returns the ID of the gortex@<marketplace> plugin
// Claude Code has enabled, or "". Claude Code merges enabledPlugins with the
// project's local settings first, then its shared settings, then the user
// settings, so the first file that names a plugin decides it. An empty
// projectRoot reads the user settings alone.
func enabledGortexPlugin(home, projectRoot string) string {
	var paths []string
	if projectRoot != "" {
		paths = append(paths, filepath.Join(projectRoot, ".claude", "settings.local.json"), filepath.Join(projectRoot, ".claude", "settings.json"))
	}
	if home != "" {
		paths = append(paths, userSettingsPath(home))
	}
	return gortexPluginEnabledIn(paths...)
}

// gortexPluginEnabledIn is enabledGortexPlugin for the settings files at
// paths, listed in Claude Code's order of precedence.
func gortexPluginEnabledIn(paths ...string) string {
	plugin := ""
	for id, on := range gortexPluginsIn(paths...) {
		if on && (plugin == "" || id < plugin) {
			plugin = id
		}
	}
	return plugin
}

// gortexPluginsIn says whether each gortex@<marketplace> plugin named in the
// settings files at paths, listed in Claude Code's order of precedence, is on.
func gortexPluginsIn(paths ...string) map[string]bool {
	enabled := map[string]bool{}
	for _, path := range paths {
		plugins, _ := readSettings(path)["enabledPlugins"].(map[string]any)
		for id, value := range plugins {
			if _, decided := enabled[id]; !decided && strings.HasPrefix(id, pluginName+"@") {
				enabled[id], _ = value.(bool)
			}
		}
	}
	return enabled
}

// teamPluginID is the plugin `gortex init --team` enables, and
// teamMarketplaceRepo the GitHub repository its marketplace is published to.
const (
	teamPluginID        = pluginName + "@" + marketplaceName
	teamMarketplaceRepo = "gortexhq/claude-plugin"
)

// enableTeamPlugin adds the gortex marketplace and its enabled plugin to the
// project's shared settings, which Claude Code applies for everyone who
// trusts the repository (#971). It only adds what is missing: a gortex
// marketplace entry the file already has stays as it is, and with the plugin
// turned off there, or a gortex plugin of another marketplace turned on,
// nothing is added, since two enabled copies would load side by side. notes
// says what was left alone. Settings the entries cannot be merged into are
// left unchanged and returned as an error, where MergeJSON would replace a
// file it cannot parse.
func enableTeamPlugin(w io.Writer, settingsPath string, opts agents.ApplyOpts) (action agents.FileAction, notes []string, err error) {
	if data, readErr := os.ReadFile(settingsPath); readErr == nil && strings.TrimSpace(string(data)) != "" {
		if jsonErr := json.Unmarshal(data, &map[string]any{}); jsonErr != nil {
			return action, nil, fmt.Errorf("--team: %s is not a JSON object (%v); it was left unchanged, fix it and run again", settingsPath, jsonErr)
		}
	}
	market := map[string]any{
		"source":     map[string]any{"source": "github", "repo": teamMarketplaceRepo},
		"autoUpdate": true,
	}
	action, err = agents.MergeJSON(w, settingsPath, func(settings map[string]any, _ bool) (bool, error) {
		// Claude Code ignores the alias once a file has both spellings.
		marketsKey := "extraKnownMarketplaces"
		if settings[marketsKey] == nil && settings["additionalMarketplaces"] != nil {
			marketsKey = "additionalMarketplaces"
		}
		plugins, _ := settings["enabledPlugins"].(map[string]any)
		markets, _ := settings[marketsKey].(map[string]any)
		if (plugins == nil && settings["enabledPlugins"] != nil) || (markets == nil && settings[marketsKey] != nil) {
			return false, fmt.Errorf("--team: enabledPlugins or %s in %s is not an object; the file was left unchanged, fix it and run again", marketsKey, settingsPath)
		}

		other := ""
		for id, on := range plugins {
			if id != teamPluginID && strings.HasPrefix(id, pluginName+"@") && on == true && (other == "" || id < other) {
				other = id
			}
		}
		switch on, set := plugins[teamPluginID]; {
		case on == true:
		case set:
			notes = append(notes, fmt.Sprintf("%s sets %s to %v, so --team left the plugin off; set it to true there to enable it for the team", settingsPath, teamPluginID, on))
			return false, nil
		case other != "":
			notes = append(notes, fmt.Sprintf("%s already enables %s, so --team did not add %s next to it; turn that one off there first to use the published plugin", settingsPath, other, teamPluginID))
			return false, nil
		}

		changed := false
		if markets == nil {
			markets = map[string]any{}
			settings[marketsKey] = markets
		}
		have, ownMarket := markets[marketplaceName]
		if !ownMarket {
			markets[marketplaceName] = market
			changed = true
		}
		if plugins == nil {
			plugins = map[string]any{}
			settings["enabledPlugins"] = plugins
		}
		if plugins[teamPluginID] != true {
			plugins[teamPluginID] = true
			changed = true
		}
		// Said once, by the run that enables the plugin from the team's entry.
		if changed && ownMarket && !reflect.DeepEqual(have, market) {
			notes = append(notes, fmt.Sprintf("%s already has a %s marketplace entry of its own, which --team left as it is; the plugin and its updates come from that entry", settingsPath, marketplaceName))
		}
		return changed, nil
	}, opts)
	if err == nil && action.Action == agents.ActionSkip && len(notes) > 0 {
		action.Reason = "existing gortex entries kept"
	}
	return action, notes, err
}

// TeamPluginEnabled returns the ID of the plugin `gortex init --team` enables
// when projectRoot's shared settings enable it, or "".
func TeamPluginEnabled(projectRoot string) string {
	plugins, _ := readSettings(filepath.Join(projectRoot, ".claude", "settings.json"))["enabledPlugins"].(map[string]any)
	if on, _ := plugins[teamPluginID].(bool); on {
		return teamPluginID
	}
	return ""
}

// mcpToolPrefix is the prefix of Gortex's MCP tool names: Claude Code puts
// a plugin's tools under the plugin's name.
func mcpToolPrefix(plugin string) string {
	if plugin != "" {
		return pluginMCPToolPrefix
	}
	return userMCPToolPrefix
}

// PluginDuplicates returns the ID of the enabled gortex plugin and the files
// in which `gortex install` or `gortex init` registered what that plugin
// also provides, so Claude Code loads both copies (#962). An empty
// projectRoot checks the user-level setup alone.
func PluginDuplicates(home, projectRoot string) (plugin string, paths []string) {
	if home == "" {
		return "", nil
	}
	plugin = enabledGortexPlugin(home, projectRoot)
	if plugin == "" {
		return "", nil
	}
	if userScopeGortexRegistered(home) {
		paths = append(paths, userClaudeJSONPath(home))
	}
	if settingsHaveGortexHooks(readSettings(userSettingsPath(home))) {
		paths = append(paths, userSettingsPath(home))
	}
	configDir := userClaudeConfigDir(home)
	for dir, names := range map[string]map[string]string{"skills": GlobalSkills, "commands": SlashCommands, "agents": SubAgents} {
		for name := range names {
			if pathExists(filepath.Join(configDir, dir, name)) {
				paths = append(paths, filepath.Join(configDir, dir))
				break
			}
		}
	}
	if projectRoot != "" {
		if mcpConfigHasGortex(filepath.Join(projectRoot, ".mcp.json")) {
			paths = append(paths, filepath.Join(projectRoot, ".mcp.json"))
		}
		if local := filepath.Join(projectRoot, ".claude", "settings.local.json"); settingsHaveGortexHooks(readSettings(local)) {
			paths = append(paths, local)
		}
	}
	sort.Strings(paths)
	return plugin, paths
}

// PluginDuplicatesRemedy says how to keep one copy of what PluginDuplicates
// listed. `gortex install` reads only the user settings, so for a plugin
// enabled in a project alone it would write the user-level copy again.
func PluginDuplicatesRemedy(home, projectRoot, plugin string, paths []string) string {
	userLevel := false
	var projectFiles []string
	for _, p := range paths {
		rel, err := filepath.Rel(projectRoot, p)
		if projectRoot != "" && err == nil && (rel == ".mcp.json" || rel == filepath.Join(".claude", "settings.local.json")) {
			projectFiles = append(projectFiles, rel)
		} else {
			userLevel = true
		}
	}
	remedy := fmt.Sprintf("keep one: `claude plugin disable %s`, or keep the plugin and ", plugin)
	var steps []string
	if enabledGortexPlugin(home, "") == "" {
		remedy = fmt.Sprintf("the plugin is enabled for this project only, so keep one here: `claude plugin disable %s --scope local`, or keep the plugin and ", plugin)
		if userLevel {
			steps = append(steps, "remove the user-level setup with `gortex uninstall --global`, which affects every project")
		}
	} else if userLevel {
		steps = append(steps, "run `gortex uninstall --global` then `gortex install`, which leaves the plugin's parts to it")
	}
	if len(projectFiles) > 0 {
		steps = append(steps, "remove Gortex's entries from this project's "+strings.Join(projectFiles, " and ")+" by hand")
	}
	return remedy + strings.Join(steps, ", and ")
}

// pluginDuplicatesWarnings reports what an earlier run registered next to the
// plugin: install and init skip those files but never remove them.
func pluginDuplicatesWarnings(home, projectRoot string) []string {
	plugin, paths := PluginDuplicates(home, projectRoot)
	if len(paths) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("an earlier setup still registers Gortex in %s next to the %s plugin, so Claude Code loads it twice; %s",
		strings.Join(paths, ", "), plugin, PluginDuplicatesRemedy(home, projectRoot, plugin, paths))}
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

const projectAgentsImport = "@AGENTS.md"

// ensureProjectAgentsImport adds Claude Code's project-level import for the
// canonical shared instructions without rewriting or duplicating user content.
func ensureProjectAgentsImport(w io.Writer, path string, opts agents.ApplyOpts) (agents.FileAction, error) {
	action := agents.FileAction{Path: path, Keys: []string{"agents-import"}}
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return action, err
	}
	if hasProjectAgentsImport(string(existing)) {
		action.Action = agents.ActionSkip
		action.Reason = "unchanged"
		return action, nil
	}

	newline := "\n"
	if strings.Contains(string(existing), "\r\n") {
		newline = "\r\n"
	}
	content := projectAgentsImport + newline
	if len(existing) > 0 {
		content += newline + string(existing)
	}
	if opts.DryRun {
		if os.IsNotExist(err) {
			action.Action = agents.ActionWouldCreate
		} else {
			action.Action = agents.ActionWouldMerge
		}
		return action, nil
	}
	if err := agents.AtomicWriteFile(path, []byte(content), 0o644); err != nil {
		return action, err
	}
	if os.IsNotExist(err) {
		action.Action = agents.ActionCreate
	} else {
		action.Action = agents.ActionMerge
	}
	logf(w, "[gortex init] ensured %s imports AGENTS.md", path)
	return action, nil
}

func hasProjectAgentsImport(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == projectAgentsImport {
			return true
		}
	}
	return false
}

// permissionsAllow returns the permissions object of settings and its allow
// list, each nil when absent or null, or an error when either is of another
// type.
func permissionsAllow(settings map[string]any, settingsPath string) (perms map[string]any, allow []any, err error) {
	perms, _ = settings["permissions"].(map[string]any)
	allow, _ = perms["allow"].([]any)
	if (perms == nil && settings["permissions"] != nil) || (allow == nil && perms["allow"] != nil) {
		return nil, nil, fmt.Errorf("permissions in %s is not an object, or its allow is not a list; the file was left unchanged, fix it and run again", settingsPath)
	}
	return perms, allow, nil
}

// installPermissions merges an {"permissions": {"allow":
// ["mcp__gortex__*"]}} stanza into settings.json, with toolPrefix naming
// the tools. Preserves any user-added entries; short-circuits when a
// gortex rule is already present. Settings whose permissions the rule cannot
// be merged into are left unchanged and returned as an error.
func installPermissions(w io.Writer, settingsPath, toolPrefix string, opts agents.ApplyOpts) (agents.FileAction, error) {
	return agents.MergeJSON(w, settingsPath, func(settings map[string]any, _ bool) (bool, error) {
		perms, allow, err := permissionsAllow(settings, settingsPath)
		if err != nil {
			return false, err
		}
		if perms == nil {
			perms = make(map[string]any)
			settings["permissions"] = perms
		}
		hasGortexRule := false
		hasPreCompactWildcard := false
		for _, entry := range allow {
			s, ok := entry.(string)
			if !ok || !strings.HasPrefix(s, toolPrefix) {
				continue
			}
			hasGortexRule = true
			hasPreCompactWildcard = hasPreCompactWildcard || s == "mcp__gortex__*"
		}
		// Exact existing entries are user policy. Do not widen them. The one
		// legacy wildcard is Gortex's old shipped rule and is safe to migrate.
		if hasGortexRule && !hasPreCompactWildcard {
			return false, nil
		}
		if hasPreCompactWildcard {
			filtered := allow[:0]
			for _, entry := range allow {
				if entry != "mcp__gortex__*" {
					filtered = append(filtered, entry)
				}
			}
			allow = filtered
		}
		seen := make(map[string]bool, len(allow))
		for _, entry := range allow {
			if value, ok := entry.(string); ok {
				seen[value] = true
			}
		}
		for _, tool := range agents.CompactMCPAutoApproveTools() {
			permission := toolPrefix + tool
			if !seen[permission] {
				allow = append(allow, permission)
			}
		}
		perms["allow"] = allow
		return true, nil
	}, opts)
}

// SyncGlobalSkills reconciles ~/.claude/skills/gortex-* with the
// allowed subset (nil = every shipped skill):
//
//   - allowed skills are installed when missing; an existing file is
//     never overwritten, so user edits survive;
//   - shipped skills OUTSIDE the subset are removed only when their
//     on-disk SKILL.md is still byte-identical to the shipped body —
//     a customised copy is kept (ActionSkip) with a warning, because
//     deleting user work to enforce a profile is never worth it.
//
// Also used by `gortex instructions switch` to re-shape the installed
// skill surface when the active profile changes.
//
// The slash command that shares a skill's ID (gortex-<id>.md) follows the
// skill: Claude Code lists commands next to skills, so a pruned skill whose
// command stayed behind would still show up in the model's skill list.
func SyncGlobalSkills(w io.Writer, home string, allowed []string, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	// An enabled gortex plugin ships the skills: keep and prune the ones
	// already here as before, but add none (#962).
	if enabledGortexPlugin(home, "") != "" {
		present := []string{}
		for id := range GlobalSkills {
			if (allowed == nil || slices.Contains(allowed, id)) && pathExists(filepath.Join(userClaudeConfigDir(home), "skills", id)) {
				present = append(present, id)
			}
		}
		allowed = present
	}
	// The two steps are independent: a failed skill write must not leave
	// the otherwise writable command files out of date, so run both and
	// report their errors separately.
	out, skillErr := skillpack.Sync(w, globalSkillSpec(home), allowed, opts)
	cmdActions, cmdErr := syncGlobalSlashCommands(w, home, allowed, opts)
	if skillErr != nil {
		skillErr = fmt.Errorf("sync skills: %w", skillErr)
	}
	if cmdErr != nil {
		cmdErr = fmt.Errorf("sync slash commands: %w", cmdErr)
	}
	return append(out, cmdActions...), errors.Join(skillErr, cmdErr)
}

// globalSkillSpec is the user-level skill pack, shared by the install, the
// profile switch and the post-upgrade refresh.
func globalSkillSpec(home string) skillpack.SyncSpec {
	known := make(map[string][]string, len(GlobalSkills))
	preWorktree := skillpack.PreWorktreeClaudeSkillHashes()
	preWorktree = skillpack.AddWorktreeV1Hashes(GlobalSkills, profiles.WorktreeBranchRoutingPolicy, preWorktree)
	for name := range GlobalSkills {
		known[name] = append(known[name], v060GlobalSkillHashes[name])
		known[name] = append(known[name], preWorktree[name]...)
	}
	return skillpack.SyncSpec{Dir: filepath.Join(userClaudeConfigDir(home), "skills"), Rendered: GlobalSkills, KnownHashes: known}
}

// OwnedFiles makes the user-level skills, slash commands and sub-agents part
// of the post-upgrade refresh, on the same ownership terms install uses.
func (a *Adapter) OwnedFiles(env agents.Env) []agents.OwnedFile {
	if env.Home == "" {
		return nil
	}
	out := skillpack.OwnedFiles(globalSkillSpec(env.Home))
	base := userClaudeConfigDir(env.Home)
	for _, set := range []struct {
		dir                 string
		bodies, v060, preWT map[string]string
	}{
		{"commands", SlashCommands, v060SlashCommandHashes, preWorktreeSlashCommandHashes},
		{"agents", SubAgents, v060SubAgentHashes, preWorktreeSubAgentHashes},
	} {
		names := make([]string, 0, len(set.bodies))
		for name := range set.bodies {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			content, known := set.bodies[name], artifactMigrationHashes(set.bodies[name], set.v060[name], set.preWT[name])
			out = append(out, agents.OwnedFile{
				Path: filepath.Join(base, set.dir, name),
				Render: func(existing []byte) (string, bool) {
					return content, isShippedAgentArtifact(existing, content, known...)
				},
				Note: keptArtifactNote,
			})
		}
	}
	return out
}

// keptArtifactNote is the slash-command and sub-agent twin of
// skillpack.KeptSkillNote: install keeps a customised copy too.
const keptArtifactNote = "`gortex install` keeps an edited file, so delete it before reinstalling."

// artifactMigrationHashes are the bodies earlier releases shipped for one
// slash command or sub-agent whose current body is content.
func artifactMigrationHashes(content, v060, preWorktree string) []string {
	return append([]string{v060, preWorktree}, skillpack.WorktreeBodyHashes(content, profiles.WorktreeBranchRoutingPolicy)...)
}

// syncGlobalSlashCommands reconciles ~/.claude/commands/gortex-*.md with the
// allowed skill subset (nil = every shipped command). A command is paired
// with the skill of the same ID (gortex-guide.md <-> gortex-guide); one
// with no such skill is always installed.
//
//   - allowed commands are installed when missing; an existing file is
//     never overwritten unless it is a body Gortex shipped, so user edits
//     survive;
//   - commands whose skill is OUTSIDE the subset are removed only when the
//     on-disk file is still a body Gortex shipped; a customised copy is
//     kept (ActionSkip) with a warning.
//
// Mirrors SyncGlobalSkills — both are user-level, codebase-agnostic
// artifacts installed by `gortex install`.
func syncGlobalSlashCommands(w io.Writer, home string, allowed []string, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	var allowedSet map[string]bool
	if allowed != nil {
		allowedSet = make(map[string]bool, len(allowed))
		for _, id := range allowed {
			allowedSet[id] = true
		}
	}
	names := make([]string, 0, len(SlashCommands))
	for name := range SlashCommands {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]agents.FileAction, 0, len(names))
	dir := filepath.Join(userClaudeConfigDir(home), "commands")
	for _, name := range names {
		content := SlashCommands[name]
		path := filepath.Join(dir, name)
		known := artifactMigrationHashes(content, v060SlashCommandHashes[name], preWorktreeSlashCommandHashes[name])

		id := strings.TrimSuffix(name, ".md")
		_, paired := GlobalSkills[id]
		if allowedSet != nil && paired && !allowedSet[id] {
			action, err := pruneAgentArtifact(w, path, content, known, opts)
			if err != nil {
				return out, err
			}
			out = append(out, action)
			continue
		}
		action, err := writeAgentArtifact(w, path, content, known, opts)
		if err != nil {
			return out, err
		}
		out = append(out, action)
	}
	return out, nil
}

// installGlobalSubAgents writes ~/.claude/agents/gortex-*.md for each
// entry in SubAgents. Skips existing files so user tweaks to the
// frontmatter (description tuning, tool allowlist edits) survive
// re-installs. Mirrors installGlobalSkills / syncGlobalSlashCommands.
func installGlobalSubAgents(w io.Writer, home string, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	out := make([]agents.FileAction, 0, len(SubAgents))
	dir := filepath.Join(userClaudeConfigDir(home), "agents")
	for name, content := range SubAgents {
		path := filepath.Join(dir, name)
		action, err := writeAgentArtifact(w, path, content, artifactMigrationHashes(content, v060SubAgentHashes[name], preWorktreeSubAgentHashes[name]), opts)
		if err != nil {
			return out, err
		}
		out = append(out, action)
	}
	return out, nil
}

// upsertGlobalMCPConfig is the user-level (~/.claude.json) MCP stanza
// installer. Unlike the project-level .mcp.json we never write from
// scratch with a static string here — we always merge so we don't
// clobber a user's other MCP servers or their permissions. If the
// existing file is malformed JSON, it's backed up before we
// overwrite.
func upsertGlobalMCPConfig(w io.Writer, path string, opts agents.ApplyOpts) (agents.FileAction, error) {
	// Prefer the bare "gortex" command when it resolves on PATH to the
	// binary we're running, so this user-scope entry matches the
	// portable project .mcp.json template byte-for-byte. Claude Code
	// keys OAuth tokens per endpoint, so a user-scope stanza that
	// disagrees with a project-scope one trips its "conflicting scopes"
	// diagnostic. Falls back to the absolute path only when gortex is
	// not on PATH (e.g. a Windows install whose dir isn't on PATH).
	entry := map[string]any{
		"command": agents.ResolveGortexCommand(),
		"args":    []string{"mcp"},
		"env":     map[string]any{},
	}

	// Try a direct merge first. MergeJSON handles malformed JSON with a
	// timestamped backup already. UpsertMCPServerWithMigration rewrites
	// a stale Gortex-authored stanza (including the older absolute-path
	// form) in place without clobbering a user's hand-rolled wrapper.
	wasMalformed := claudeConfigMalformed(path)
	action, err := agents.MergeJSON(w, path, func(root map[string]any, existed bool) (bool, error) {
		_ = existed
		return agents.UpsertMCPServerWithMigrationChecked(root, "gortex", entry, agents.ApplyOpts{Force: opts.Force})
	}, opts)
	if err != nil {
		return agents.FileAction{}, err
	}

	// Historical behaviour: if the file existed but was malformed,
	// rename it to a .bak-<ts> to preserve the original. MergeJSON
	// uses a plain ".bak" name; we mirror the timestamp-suffix
	// convention for global mode because the user is more likely
	// to have edited ~/.claude.json than a project .mcp.json.
	// Only rename a backup this run just wrote, and never during a
	// dry run.
	if !opts.DryRun && wasMalformed {
		if existing, statErr := os.Stat(path + ".bak"); statErr == nil && !existing.IsDir() {
			if err := os.Rename(path+".bak", fmt.Sprintf("%s.bak-%d", path, time.Now().Unix())); err != nil {
				logWarn(w, "could not timestamp malformed-config backup: %v", err)
			}
		}
	}
	return action, nil
}

func claudeConfigMalformed(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		return false
	}
	var root map[string]any
	return json.Unmarshal(data, &root) != nil
}

// userScopeGortexRegistered reports whether ~/.claude.json already
// registers a "gortex" MCP server at user scope. A project .mcp.json
// written on top of that produces a second registration under the same
// name, which Claude Code flags as a "conflicting scopes" warning
// because it stores OAuth tokens per endpoint. A missing or malformed
// file is treated as "not registered" — we only suppress the project
// write on positive evidence of a user-scope entry.
func userScopeGortexRegistered(home string) bool {
	return mcpConfigHasGortex(userClaudeJSONPath(home))
}

func mcpConfigHasGortex(path string) bool {
	servers, _ := readSettings(path)["mcpServers"].(map[string]any)
	_, ok := servers["gortex"]
	return ok
}

// Paths — user-level files.

func userClaudeJSONPath(home string) string {
	if dir := claudeConfigDirOverride(); dir != "" {
		return filepath.Join(dir, ".claude.json")
	}
	return filepath.Join(home, ".claude.json")
}

func userSettingsLocalPath(home string) string {
	return filepath.Join(userClaudeConfigDir(home), "settings.local.json")
}

// userSettingsPath is the user-level counterpart to
// `.claude/settings.json` in a project. Permissions live here (not
// in settings.local.json) so they survive when the user wipes the
// "local" overrides file.
func userSettingsPath(home string) string {
	return filepath.Join(userClaudeConfigDir(home), "settings.json")
}

// userClaudeMdPath is the machine-wide CLAUDE.md Claude Code reads on
// every session, regardless of cwd. We merge a marker-fenced rule
// block into it so the agent sees the Gortex rules from turn one.
func userClaudeMdPath(home string) string {
	return filepath.Join(userClaudeConfigDir(home), "CLAUDE.md")
}

// UserClaudeMdPath is the resolved user-level CLAUDE.md path Claude
// Code reads every session, honoring the --claude-config-dir override
// / $CLAUDE_CONFIG_DIR / the ~/.claude default. Exported so the
// installer banner names the real destination instead of a hardcoded
// ~/.claude path.
func UserClaudeMdPath(home string) string { return userClaudeMdPath(home) }

func userClaudeConfigDir(home string) string {
	if dir := claudeConfigDirOverride(); dir != "" {
		return dir
	}
	return filepath.Join(home, ".claude")
}

// configDirOverride, when non-empty, pins the Claude Code config root
// for the rest of the process regardless of $CLAUDE_CONFIG_DIR. It is
// set by `gortex install --claude-config-dir` / `gortex uninstall
// --global --claude-config-dir` so an operator can target a
// non-active profile or a CI sandbox without exporting the env var.
// Precedence: flag override > $CLAUDE_CONFIG_DIR > ~/.claude default.
var configDirOverride string

// SetConfigDirOverride pins the Claude Code config root for the rest
// of this process. An empty string clears the override so the env var
// / default resume.
func SetConfigDirOverride(dir string) { configDirOverride = strings.TrimSpace(dir) }

func claudeConfigDirOverride() string {
	if configDirOverride != "" {
		return configDirOverride
	}
	return strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
}

func logf(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, format+"\n", args...)
}

func logWarn(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, "[gortex init] warning: "+format+"\n", args...)
}
