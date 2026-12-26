package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/aider"
	"github.com/zzet/gortex/internal/agents/antigravity"
	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/agents/cline"
	"github.com/zzet/gortex/internal/agents/codex"
	"github.com/zzet/gortex/internal/agents/continuedev"
	"github.com/zzet/gortex/internal/agents/copilotcli"
	"github.com/zzet/gortex/internal/agents/cursor"
	"github.com/zzet/gortex/internal/agents/gemini"
	"github.com/zzet/gortex/internal/agents/hermes"
	"github.com/zzet/gortex/internal/agents/kilocode"
	"github.com/zzet/gortex/internal/agents/kimi"
	"github.com/zzet/gortex/internal/agents/kiro"
	"github.com/zzet/gortex/internal/agents/muse"
	"github.com/zzet/gortex/internal/agents/ohmypi"
	"github.com/zzet/gortex/internal/agents/openclaw"
	"github.com/zzet/gortex/internal/agents/opencode"
	"github.com/zzet/gortex/internal/agents/pi"
	"github.com/zzet/gortex/internal/agents/vscode"
	"github.com/zzet/gortex/internal/agents/windsurf"
	"github.com/zzet/gortex/internal/agents/zed"
	"github.com/zzet/gortex/internal/claudemd"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/query"
	genskills "github.com/zzet/gortex/internal/skills"
	"github.com/zzet/gortex/internal/telemetry"
	"github.com/zzet/gortex/internal/workspace"
)

// Per-flag globals. Behaviour flags stay separate from UX flags so
// the wizard and the orchestrator read them without cross-pollution.
var (
	// Core behaviour
	initAnalyze      bool
	initInstallHooks = true
	initNoHooks      bool
	initHooksOnly    bool
	initHookMode     string

	// Community skills generation (replaces the old `gortex skills`).
	initSkills          = true
	initNoSkills        bool
	initSkillsMinSize   int
	initSkillsMaxSkills int

	// Non-interactive / reporting knobs
	initYes          bool
	initInteractive  bool
	initAgents       string
	initAgentsSkip   string
	initJSON         bool
	initDryRun       bool
	initDryRunIntake bool
	initForce        bool

	// initLSPBuildTrust is the --lsp-build-trust choice ("" leaves the
	// user's setting as it is).
	initLSPBuildTrust string

	// initTeam is --team: enable the Claude Code plugin for everyone in the
	// repository, through the project's shared settings.
	initTeam bool
)

var initCmd = &cobra.Command{
	Use:   "init [path]",
	Short: "Wire Gortex into the current repository for every detected AI coding assistant",
	Long: `Configure Gortex for this repository: per-repo MCP and instruction files for each
detected assistant, optional agent hooks, community-derived routing, and (with --analyze)
a richer CLAUDE.md overview.

For one-time machine-wide setup (user MCP config, user skills /
Knowledge Items, user hooks), run ` + "`gortex install`" + ` once.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runInit,
}

func init() {
	initCmd.Flags().BoolVar(&initAnalyze, "analyze", false, "index the repo to generate a richer CLAUDE.md with codebase overview")
	initCmd.Flags().BoolVar(&initInstallHooks, "hooks", true, "install supported agent hooks; use --no-hooks to skip")
	initCmd.Flags().BoolVar(&initNoHooks, "no-hooks", false, "skip installing supported agent hooks (inverse of --hooks)")
	initCmd.Flags().BoolVar(&initHooksOnly, "hooks-only", false, "only install/update supported agent hooks, skip everything else")
	initCmd.Flags().StringVar(&initHookMode, "hook-mode", "deny",
		"hook posture: 'deny' (PreToolUse redirects Grep/Glob/Read of indexed source) or 'enrich' "+
			"(PreToolUse never denies; PostToolUse appends graph context after the tool runs)")

	initCmd.Flags().BoolVar(&initSkills, "skills", true, "generate per-community routing + SKILL.md files; use --no-skills to skip")
	initCmd.Flags().BoolVar(&initNoSkills, "no-skills", false, "skip community-skill generation (inverse of --skills)")
	initCmd.Flags().IntVar(&initSkillsMinSize, "skills-min-size", 3, "minimum community size to generate a skill")
	initCmd.Flags().IntVar(&initSkillsMaxSkills, "skills-max", 20, "maximum number of skills to generate")

	initCmd.Flags().BoolVarP(&initYes, "yes", "y", false, "skip the interactive wizard (implied when stdin is not a TTY)")
	initCmd.Flags().BoolVarP(&initInteractive, "interactive", "i", false, "force the full-screen wizard (banner + agent checklist + options panel + live dashboard) even when stdin would normally fall through to defaults")
	initCmd.Flags().StringVar(&initAgents, "agents", "", "comma-separated list of agents to configure ('auto' means every registered adapter)")
	initCmd.Flags().StringVar(&initAgentsSkip, "agents-skip", "", "comma-separated list of agents to skip (composable with --agents)")
	initCmd.Flags().BoolVar(&initJSON, "json", false, "emit a structured JSON report on stdout")
	initCmd.Flags().BoolVar(&initDryRun, "dry-run", false, "plan writes without modifying disk")
	initCmd.Flags().BoolVar(&initDryRunIntake, "dry-run-intake", false, "emit a privacy-safe corpus intake manifest and exit before parsing or writing")
	initCmd.Flags().BoolVar(&initForce, "force", false, "overwrite keys we would otherwise preserve during a merge; also bypasses the filesystem-root/home-directory safety check")
	initCmd.Flags().StringVar(&initLSPBuildTrust, "lsp-build-trust", "",
		"language servers that run the project's build code (Swift, C#, Kotlin, Ruby, Zig, OCaml, Lua, Haskell, Elixir, pyrefly): "+
			"'off' (the default), 'project' (on for this repository) or 'global' (on everywhere). Any agent with Gortex access "+
			"can make these servers run code as you. Recorded in your user config; unset leaves it unchanged")
	initCmd.Flags().BoolVar(&initTeam, "team", false,
		"enable the Gortex Claude Code plugin for the whole team: add the gortex marketplace and the enabled plugin to the "+
			"committed .claude/settings.json. It only adds what is missing; a gortex entry the file already has is left as it is")

	rootCmd.AddCommand(initCmd)
}

// buildRegistry wires up every registered adapter. Registration
// order is also execution order — Claude Code first (hooks-heavy),
// then Cursor (common MCP + project rules), then alphabetical for
// stable --json.
func buildRegistry() *agents.Registry {
	r := agents.NewRegistry()
	r.Register(claudecode.New())
	r.Register(cursor.New())
	r.Register(aider.New())
	r.Register(antigravity.New())
	r.Register(cline.New())
	r.Register(codex.New())
	r.Register(continuedev.New())
	r.Register(copilotcli.New())
	r.Register(gemini.New())
	r.Register(hermes.New())
	r.Register(kimi.New())
	r.Register(kilocode.New())
	r.Register(kiro.New())
	r.Register(muse.New())
	r.Register(ohmypi.New())
	r.Register(opencode.New())
	r.Register(openclaw.New())
	r.Register(pi.New())
	r.Register(vscode.New())
	r.Register(windsurf.New())
	r.Register(zed.New())
	return r
}

func runInit(cmd *cobra.Command, args []string) (err error) {
	root := "."
	if len(args) > 0 {
		root = args[0]
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	// A bare repository's directory (`repo/` of `git clone --bare <url>
	// repo/.git` with worktrees beside it) is nobody's working copy. Init
	// there acts on the worktree that has the repository's HEAD branch
	// checked out, exactly as `cd <worktree> && gortex init` would: its
	// .gortex.yaml and .gitignore, its files only, its agent config, and
	// its global-config entry (#1746).
	if mapped, mapErr := mapBareRoot(commandContext(cmd), absRoot, cmd.ErrOrStderr(), "gortex init"); mapErr != nil {
		return mapErr
	} else if mapped != absRoot {
		absRoot, root = mapped, mapped
	}
	if !initForce {
		if reason := indexer.UnsafeIndexRootReason(absRoot); reason != "" {
			return fmt.Errorf("%s; pass --force to init it anyway", reason)
		}
	}

	if initLSPBuildTrust != "" && !validLSPBuildTrustMode(initLSPBuildTrust) {
		return fmt.Errorf("--lsp-build-trust: want off, project or global, got %q", initLSPBuildTrust)
	}
	if initTeam && initHooksOnly {
		return fmt.Errorf("--team cannot be combined with --hooks-only: the plugin it enables brings its own hooks")
	}
	if initNoHooks {
		initInstallHooks = false
	}
	if initNoSkills {
		initSkills = false
	}

	// Interactive wizard. Two flavours:
	//   * --interactive (-i) or a TTY without --yes: launch the full
	//     bubbletea wizard (banner + agent checklist + options panel +
	//     confirm). The wizard owns every decision; if the user cancels
	//     we return without touching disk.
	//   * Non-TTY or --yes: fall through to the legacy bufio prompt for
	//     the single hooks question so CI scripts that piped a yes/no
	//     line into `gortex init` keep working.
	wantWizard := initInteractive || (!initDryRunIntake && !initYes && !initHooksOnly && progress.IsTTY(cmd.ErrOrStderr()) && isInteractive())
	if wantWizard {
		cancelled, err := runInitWizard(cmd, &cobraInitState{
			rootPath: root,
			lspTrust: true,
		})
		if err != nil {
			return err
		}
		if cancelled {
			fmt.Fprintln(cmd.ErrOrStderr(), "  cancelled — no changes made.")
			return nil
		}
	} else if !initYes && !initHooksOnly && isInteractive() {
		hooksPreset := cmd.Flags().Changed("hooks") || cmd.Flags().Changed("no-hooks")
		if choice, ran := runInteractiveInit(os.Stdin, cmd.ErrOrStderr(), hooksPreset); ran {
			if !hooksPreset {
				initInstallHooks = choice.Hooks
			}
		}
	}

	if initDryRunIntake {
		return emitInitDryRunIntake(cmd, absRoot)
	}

	// Resolve the adapter set before any stage runs: the skills stage
	// wording depends on how the selected adapters deliver communities
	// (skill files vs routing block), and an invalid --agents name
	// should fail before indexing starts. The wizard above owns the
	// final value of initAgents, so this stays after it.
	registry := buildRegistry()
	selected, err := registry.Filter(initAgents, initAgentsSkip)
	if err != nil {
		return err
	}
	if initTeam && !slices.ContainsFunc(selected, func(a agents.Adapter) bool { return a.Name() == claudecode.Name }) {
		return fmt.Errorf("--team enables the Claude Code plugin, but %s is not among the selected agents", claudecode.Name)
	}

	// A repo .gortex.yaml that fails to parse, or carries unknown keys
	// (at any depth), is silently reduced to defaults — the exact moment
	// a one-character typo turns into "indexing proceeds on the wrong
	// file set". Say it out loud before anything else runs.
	warnIfWorkspaceConfigIgnored(cmd.ErrOrStderr(), absRoot)

	// Bind this directory as a single-project entry point so the MCP
	// server can resolve it without --hooks-only setups, daemon-less
	// clients, or future runs needing manual setup. The marker is the
	// `.gortex/` directory itself (see internal/workspace.IndexDir);
	// nothing else needs to live inside it.
	if !initDryRun && !initHooksOnly {
		if err := ensureProjectMarker(absRoot, cmd.ErrOrStderr()); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "[gortex init] warning: could not create %s: %v\n", workspace.IndexDir, err)
		}
	}

	// Record the language server build trust choice (flag or wizard) in the
	// user's own config, never in the repository.
	if initLSPBuildTrust != "" && !initHooksOnly {
		if err := applyLSPBuildTrust(cmd.ErrOrStderr(), initLSPBuildTrust, absRoot, initDryRun); err != nil {
			return err
		}
	}

	// --hooks-only short-circuit: install/heal supported agent hooks
	// and exit. Everything else is a no-op.
	if initHooksOnly {
		return runInitHooksOnly(cmd, absRoot)
	}

	realStderr := cmd.ErrOrStderr()
	prog := selectInitProgress(realStderr)
	prog.Start("Initializing gortex")

	// Buffer chatty adapter logs while the animation is running. On success
	// drop them — the summary already conveys outcome. On failure replay
	// them so the user can debug. env.Stderr is captured AFTER the swap so
	// adapters write into the buffer too.
	var (
		chatter   bytes.Buffer
		results   []*agents.Result
		opts      agents.ApplyOpts
		teamSteps []string
	)
	captured := prog.Enabled()
	if captured {
		cmd.SetErr(&chatter)
	}

	home, _ := os.UserHomeDir()
	env := agents.Env{
		Root:         absRoot,
		Home:         home,
		HookCommand:  claudecode.ResolveHookCommand(cmd.ErrOrStderr()),
		Mode:         agents.ModeProject,
		InstallHooks: initInstallHooks,
		HookMode:     initHookMode,
		TeamPlugin:   initTeam,
		AnalyzeRepo:  initAnalyze,
		Stderr:       cmd.ErrOrStderr(),
	}
	// What will actually run: Apply skips any adapter whose Detect() is
	// false, so the stage summaries are derived from this filtered set.
	// Labeling from `selected` alone counted every registered adapter on
	// a default run (Filter("", "") returns them all), claiming
	// instruction files for assistants that are not installed.
	running := runningAdapters(selected, env)
	defer func() {
		if err != nil {
			prog.Fail(err)
		} else {
			prog.Done()
		}
		if captured {
			cmd.SetErr(realStderr)
			if err != nil {
				_, _ = io.Copy(realStderr, &chatter)
			}
		}
		if err == nil {
			emitHumanSummary(realStderr, results, opts, teamSteps...)
		}
	}()

	// Indexing powers both --analyze (codebase overview in
	// CLAUDE.md) and --skills (community routing in every per-repo
	// instructions surface). Index once, feed both.
	needIndex := initAnalyze || initSkills
	if needIndex {
		// The index lives in a multi-gigabyte temporary store on a large
		// repository. Turn the first SIGINT/SIGTERM into a cancellation so
		// the indexer stops and the store is removed; a second signal exits
		// at once (#1746). Installed only around the stages that own the
		// store, so an interrupted prompt above still exits normally.
		sigCtx, stopSignals := initInterruptContext(commandContext(cmd), realStderr)
		defer stopSignals()
		prog.Stage(stageIndex, absRoot)
		ctx := progress.WithReporter(sigCtx, prog.Reporter())
		// Silence zap info logs from the indexer when the surface is live;
		// the dashboard / spinner already shows the same stage transitions.
		var idxLogger *zap.Logger
		if prog.Enabled() {
			idxLogger = zap.NewNop()
		}
		g, cleanup, idxErr := indexRepoForInit(ctx, absRoot, idxLogger)
		if idxErr != nil && sigCtx.Err() != nil {
			return fmt.Errorf("interrupted while indexing %s; the temporary index was removed", absRoot)
		}
		if idxErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "[gortex init] indexing failed: %v — proceeding without analysis/skills\n", idxErr)
		} else {
			defer cleanup()
			prog.StageDone(stageIndex, "")
			if initAnalyze {
				prog.Stage(stageAnalyze, "")
				eng := query.NewEngine(g)
				env.AnalyzedOverview = claudemd.Generate(eng, 180)
				prog.StageDone(stageAnalyze, "")
			}
			if initSkills {
				prog.Stage(stageSkills, "")
				generated, routing := genskills.Build(g, genskills.BuildOpts{
					MinSize:   initSkillsMinSize,
					MaxSkills: initSkillsMaxSkills,
				})
				if len(generated) > 0 {
					env.GeneratedSkills = toEnvSkills(generated)
					env.SkillsRouting = routing
					prog.StageDone(stageSkills, skillsStageLabel(len(generated), running, env))
				} else {
					prog.StageDone(stageSkills, fmt.Sprintf("no communities large enough (min-size: %d)", initSkillsMinSize))
				}
			}
			// Analysis and skill generation do not watch the context; an
			// interrupt during them still stops init before any agent file is
			// written, and the deferred cleanup removes the store.
			if sigCtx.Err() != nil {
				return fmt.Errorf("interrupted; no agent files were written and the temporary index was removed")
			}
			// Nothing below reads the graph: free the store's disk now, and
			// hand Ctrl-C back to its default while agent files are written.
			cleanup()
		}
		stopSignals()
	}

	prog.Stage(stageAdapters, "")

	opts = agents.ApplyOpts{DryRun: initDryRun, Force: initForce}
	results = make([]*agents.Result, 0, len(selected))
	for _, a := range selected {
		prog.Sub(a.Name())
		r, applyErr := a.Apply(env, opts)
		if applyErr != nil {
			if a.Name() == claudecode.Name {
				return fmt.Errorf("%s: %w", a.Name(), applyErr)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "[gortex init] warning: %s setup failed: %v\n", a.Name(), applyErr)
		}
		if r != nil {
			results = append(results, r)
		}
	}
	// "Configured" counts adapters Apply actually ran: an undetected
	// adapter still returns a Result (Detected: false, nothing written),
	// and counting it claimed setup that never happened.
	prog.StageDone(stageAdapters, fmt.Sprintf("%d adapter(s) configured", countConfigured(results)))

	// Enabling a plugin in the shared settings does not install it: say what
	// everyone, the person running init included, still runs.
	if initTeam {
		if plugin := claudecode.TeamPluginEnabled(absRoot); plugin != "" {
			teamSteps = []string{fmt.Sprintf("commit .claude/settings.json; you and each collaborator then trust the folder in Claude Code and run `claude plugin install %s --scope project` once per clone", plugin)}
		}
	}

	// Always update Gortex's own global config so the daemon picks
	// up this repo next time it starts (harmless when no daemon).
	if !initDryRun {
		if err := ensureGlobalConfig(absRoot); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "[gortex init] warning: could not update global config: %v\n", err)
		}
	}

	// One-time opt-in telemetry notice. Telemetry is off by default; this
	// only informs and records the default choice so it shows at most once.
	// Goes to stderr, so it never pollutes --json output. Skipped on dry run.
	if !initDryRun {
		telemetry.MaybeFirstRunNotice(platform.TelemetryDir(), cmd.ErrOrStderr())
	}

	if initJSON {
		if err := emitJSONReport(cmd.OutOrStdout(), results, opts); err != nil {
			return err
		}
	}
	return nil
}

// countConfigured reports how many Apply results actually configured an
// adapter. An undetected adapter still returns a Result (Detected: false,
// nothing written), and a failed one has Configured false — neither must
// count as configured.
func countConfigured(results []*agents.Result) int {
	n := 0
	for _, r := range results {
		if r != nil && r.Configured {
			n++
		}
	}
	return n
}

// runningAdapters filters selected down to the adapters Apply will not
// skip: Apply gates on Detect(), and gortex init never sets ForceDetect.
// Detect errors mirror Apply's own handling — treated as not detected.
func runningAdapters(selected []agents.Adapter, env agents.Env) []agents.Adapter {
	running := make([]agents.Adapter, 0, len(selected))
	for _, a := range selected {
		if ok, _ := a.Detect(env); ok {
			running = append(running, a)
		}
	}
	return running
}

// skillsStageLabel describes what the skills stage delivers, per the
// mechanisms the adapters that will actually run declare. Both delivery
// mechanisms are declared capabilities: SkillFilesWriter adapters
// (Claude Code, Codex, Copilot CLI, opencode) write the generated
// SKILL.md files, RoutingBlockWriter adapters merge the communities
// block into their instruction file, and MCP/KI-only adapters (kiro,
// antigravity, …) consume neither. Inferring routing from the absence
// of skill files counted the neither-adapter class, and counting from
// the unfiltered selection counted adapters Apply never runs — a flat
// or inflated summary sent users hunting for files that are never
// written. The routing count is over distinct instruction files, not
// adapters: four adapters (claude-code, codex, opencode, pi) upsert the
// block into the same repo AGENTS.md and vscode / copilot-cli share
// .github/copilot-instructions.md, so counting adapters claimed the
// same file once per writer.
func skillsStageLabel(n int, running []agents.Adapter, env agents.Env) string {
	files, routing := 0, 0
	seenRouting := make(map[string]bool, len(running))
	for _, a := range running {
		if w, ok := a.(agents.SkillFilesWriter); ok && w.WritesSkillFiles() {
			files++
		}
		if r, ok := a.(agents.RoutingBlockWriter); ok && r.WritesCommunitiesRouting() {
			path := r.CommunitiesRoutingPath(env)
			if !seenRouting[path] {
				seenRouting[path] = true
				routing++
			}
		}
	}
	switch {
	case files == 0 && routing == 0:
		return fmt.Sprintf("%d community skill(s) generated (no selected adapter consumes them)", n)
	case files > 0 && routing > 0:
		return fmt.Sprintf("%d community skill(s) + communities block(s) in %d instruction file(s)", n, routing)
	case files > 0:
		return fmt.Sprintf("%d community skill(s)", n)
	default:
		return fmt.Sprintf("communities block(s) in %d instruction file(s) (no skill files)", routing)
	}
}

// warnIfWorkspaceConfigIgnored surfaces a repo .gortex.yaml that exists but
// will not take effect: either it fails to parse (the whole file is ignored
// and builtins apply) or it contains keys at any depth that gortex does not
// recognize (those keys are silently dropped by yaml.Unmarshal). Both
// otherwise surface as "indexing proceeds on the wrong file set" with no
// hint at the cause.
//
// The parse goes through config.ParseWorkspaceFile — the daemon's own
// acceptance semantics — not config.Load: viper's weak decode and the
// workspace schema rules accept/reject a different file set than
// yaml.Unmarshal does, so this warning must not use them. Warn exactly
// when the daemon would ignore the file, stay silent when the daemon
// accepts it. Schema-only violations (e.g. both `project` and `projects`
// set) surface where they are enforced, not as a false "failed to parse"
// here.
func warnIfWorkspaceConfigIgnored(w io.Writer, root string) {
	cfgPath := filepath.Join(root, ".gortex.yaml")
	if _, err := os.Stat(cfgPath); err != nil {
		return
	}
	if _, err := config.ParseWorkspaceFile(cfgPath); err != nil {
		fmt.Fprintf(w, "[gortex init] warning: %s failed to parse — its settings are being ignored: %v\n", cfgPath, err)
		return
	}
	if unknown := config.UnknownWorkspaceKeys(cfgPath); len(unknown) > 0 {
		fmt.Fprintf(w, "[gortex init] warning: %s contains keys gortex does not recognize (they are ignored): %s\n",
			cfgPath, strings.Join(unknown, ", "))
	}
}

func runInitHooksOnly(cmd *cobra.Command, absRoot string) error {
	opts := agents.ApplyOpts{DryRun: initDryRun, Force: initForce}

	registry := buildRegistry()
	selected, err := registry.Filter(initAgents, initAgentsSkip)
	if err != nil {
		return err
	}
	selectedAgents := make(map[string]bool, len(selected))
	for _, a := range selected {
		selectedAgents[a.Name()] = true
	}

	if selectedAgents[claudecode.Name] {
		home, _ := os.UserHomeDir()
		claudeAction, err := claudecode.InstallProjectHook(cmd.ErrOrStderr(), absRoot, home, initHookMode, opts)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "[gortex init --hooks-only] %s %s\n", claudeAction.Action, claudeAction.Path)
	}

	home, _ := os.UserHomeDir()
	if home == "" || !selectedAgents[codex.Name] {
		return nil
	}
	env := agents.Env{
		Root:         absRoot,
		Home:         home,
		HookCommand:  claudecode.ResolveHookCommand(cmd.ErrOrStderr()),
		Mode:         agents.ModeProject,
		InstallHooks: true,
		HookMode:     initHookMode,
		Stderr:       cmd.ErrOrStderr(),
	}
	detected, _ := codex.New().Detect(env)
	if !detected {
		return nil
	}

	codexPath := filepath.Join(home, ".codex", "config.toml")
	codexAction, err := codex.InstallHooksOnly(cmd.ErrOrStderr(), codexPath, env, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "[gortex init --hooks-only] %s %s\n", codexAction.Action, codexAction.Path)
	return nil
}

// toEnvSkills converts the skills generator's output into the
// agents.GeneratedSkill payload carried on Env. The two shapes are
// identical today; the mirror keeps the agents package free of the
// internal/skills dependency.
func toEnvSkills(src []genskills.GeneratedSkill) []agents.GeneratedSkill {
	out := make([]agents.GeneratedSkill, len(src))
	for i, s := range src {
		out[i] = agents.GeneratedSkill{
			CommunityID: s.CommunityID,
			Label:       s.Label,
			DirName:     s.DirName,
			Content:     s.Content,
		}
	}
	return out
}

// initRepoConfig resolves the layered per-repo config for root exactly the way
// the daemon does — builtin baseline, the repo's own `.gitignore` (unless
// `respect_gitignore: false`), global config, and workspace excludes — and
// returns it with Index.Exclude populated.
//
// init previously loaded the config with an empty *config file* path, which
// carries no repo, so the `.gitignore` layer never ran. indexer.New then saw an
// empty Index.Exclude and fell back to excludes.Builtin alone, so the init walk
// admitted gitignored trees (nested worktrees under an ignored directory,
// generated output) that the daemon's indexer prunes (#324).
//
// globalPath is empty in production (the default ~/.gortex/config.yaml); tests
// pass a temp path so they never read the developer's real global config.
func initRepoConfig(globalPath, root string, logger *zap.Logger) *config.Config {
	cm, err := config.NewConfigManager(globalPath)
	if err != nil {
		// Preserve the previous best-effort behaviour: an unreadable global
		// config should not block indexing outright.
		cfg, loadErr := config.Load("")
		if loadErr != nil {
			return &config.Config{}
		}
		return cfg
	}
	if logger != nil {
		cm.SetLogger(logger)
	}
	prefix := config.ResolvePrefix(config.RepoEntry{Path: root})
	cm.LoadWorkspaceConfig(prefix, root)
	return cm.GetRepoConfig(prefix)
}

// indexRepoForInit runs a one-shot index of the repo. Kept inside
// cmd/gortex (not an adapter) because the indexer pulls in many
// gortex-internal packages we'd rather not leak into internal/agents.
// The ctx carries a progress.Reporter so the caller's spinner picks up
// stage transitions ("walking files", "parsing", …) as sub-status.
// Pass a Nop logger when running under an animated spinner so structured
// info logs don't duplicate the mesh frame.
//
// It indexes into a temporary on-disk sqlite store rather than an
// all-in-memory graph: nodes persist per file and the content sink leans
// document / section text to disk, so a content-heavy repo (a RAG corpus
// of decks, spreadsheets, and dataset shards) can't pin the whole
// post-parse graph in RAM and OOM `gortex init` (#120). The store inherits
// the indexer's shadow / byte-budget guards. The returned cleanup closes
// the store and removes the temp dir; callers MUST call it once they are
// done reading the returned graph.
func indexRepoForInit(ctx context.Context, root string, logger *zap.Logger) (graph.Store, func(), error) {
	if logger == nil {
		logger = newLogger()
	}
	defer func() { _ = logger.Sync() }()

	cfg := initRepoConfig("", root, logger)

	// Stores an earlier init left behind (killed, or from a release that did
	// not clean up on interrupt) are reclaimed before a new one is made.
	sweepStaleInitStores(os.TempDir(), logger)
	tmpDir, err := os.MkdirTemp("", initStoreDirPattern)
	if err != nil {
		return nil, nil, err
	}
	if err := writeInitStoreOwner(tmpDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, nil, err
	}
	st, err := store_sqlite.Open(filepath.Join(tmpDir, "init.sqlite"))
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, nil, err
	}
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			_ = st.Close()
			_ = os.RemoveAll(tmpDir)
		})
	}

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)

	idx := indexer.New(st, reg, cfg.Index, logger)
	// This process indexes one repository into its own store and exits, so
	// it does not share the daemon's process-wide in-memory budget (1 GiB,
	// about 8,000 files): past it a repository takes the direct-to-disk
	// path, which is many times slower (#1746).
	idx.ConfigureOneShotIndex(indexer.OneShotShadowBudgetBytes())
	// Make a long resolve visible: pass start, periodic progress, tail
	// phases, completion. A Nop logger (live progress surface) stays silent.
	idx.SetResolverLogger(initResolverLogger(logger))
	// An interrupt must not sit out one of the store's own index builds.
	defer context.AfterFunc(ctx, st.BeginClose)()
	if _, ierr := idx.IndexCtx(ctx, root); ierr != nil {
		cleanup()
		return nil, nil, ierr
	}
	return st, cleanup, nil
}

// emitJSONReport writes a single JSON object to w. Shape kept
// compatible with earlier releases (agents array, dry_run, force)
// plus a mode discriminator so the install/init outputs are
// distinguishable.
func emitJSONReport(w io.Writer, results []*agents.Result, opts agents.ApplyOpts) error {
	payload := map[string]any{
		"dry_run": opts.DryRun,
		"force":   opts.Force,
		"mode":    "project",
		"agents":  results,
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(payload)
}

// emitHumanSummary prints the per-agent file counts to stderr, with
// extraSteps after the usual next steps.
func emitHumanSummary(w io.Writer, results []*agents.Result, opts agents.ApplyOpts, extraSteps ...string) {
	emitAgentSummary(w, results, opts, append([]string{
		"if this first init ran inside an active editor/agent session, start a new session so the host loads the generated MCP config; no separate MCP enablement is normally required, though host trust or admin policy may still require approval",
		"commit the generated files your team relies on (.mcp.json, .claude/, .cursor/, CLAUDE.md, and other adapter outputs)",
		"run `gortex install` once per machine to wire user-level integration",
	}, extraSteps...))
}

// ensureProjectMarker creates `.gortex/` at the repo root to hold the
// project's Gortex config (`.gortex.yaml` and friends). Idempotent: a
// no-op if the directory already exists. Reports first-time creation to
// stderr.
func ensureProjectMarker(root string, w io.Writer) error {
	dir := filepath.Join(root, workspace.IndexDir)
	existed := true
	if _, err := os.Stat(dir); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		existed = false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Keep the project's local index state out of git — write (or heal) a
	// self-scoping .gitignore inside the marker dir so a user never commits it.
	if _, err := workspace.EnsureIndexDirGitignore(dir); err != nil {
		return err
	}
	if !existed {
		fmt.Fprintf(w, "[gortex init] created %s/ to hold this project's Gortex config\n", workspace.IndexDir)
	}
	return nil
}

// ensureGlobalConfig adds this repo to ~/.gortex/config.yaml
// so the daemon picks it up on its next restart. Skipped in --dry-run.
func ensureGlobalConfig(root string) error {
	gc, err := config.LoadGlobal()
	if err != nil {
		return err
	}
	entry := config.RepoEntry{Path: root}
	// `init --force` past the broad-root guard records the same opt-in as
	// `gortex track --force`, or the daemon refuses this entry on every start.
	if initForce && indexer.UnsafeIndexRootReason(root) != "" {
		entry.AllowBroadRoot = true
	}
	if err := gc.AddRepo(entry); err != nil {
		return err
	}
	if err := gc.Save(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[gortex init] updated global config at %s\n", gc.ConfigPath())
	return nil
}
