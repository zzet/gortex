// Package ohmypi implements the Gortex integration for Oh My Pi (OMP).
//
// File layout written by the adapter:
//
//	ModeProject: <root>/.omp/mcp.json                      mcpServers.gortex
//	             <root>/AGENTS.md                          communities routing (--skills)
//	             <root>/.omp/skills/<dir>/SKILL.md         generated community skills
//
//	ModeGlobal:  <agentDir>/mcp.json                       mcpServers.gortex
//	             <agentDir>/extensions/gortex.ts           lifecycle bridge + tool_result augmentation
//	             <agentDir>/rules/gortex.md                active instruction profile (marked block)
//	             <agentDir>/skills/<id>/SKILL.md           curated Gortex skill pack
//	             <agentDir>/commands/<id>.md               Gortex slash commands
//	             <agentDir>/agents/<id>.md                 read-only Gortex subagents
package ohmypi

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

const Name = "oh-my-pi"
const DocsURL = "https://github.com/can1357/oh-my-pi/blob/main/docs/mcp-config.md"

type Adapter struct{}

func New() *Adapter                { return &Adapter{} }
func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

// WritesSkillFiles reports that this adapter installs generated community
// skills as SKILL.md files under .omp/skills/.
func (a *Adapter) WritesSkillFiles() bool { return true }

// WritesCommunitiesRouting reports that this adapter merges the
// communities routing block into AGENTS.md in project mode.
func (a *Adapter) WritesCommunitiesRouting() bool { return true }

// CommunitiesRoutingPath targets repo-root AGENTS.md so OMP shares one
// communities block with Claude Code, Codex, and OpenCode.
func (a *Adapter) CommunitiesRoutingPath(env agents.Env) string {
	return filepath.Join(env.Root, "AGENTS.md")
}

func isRealUserHome(home string) bool {
	real, err := os.UserHomeDir()
	return err == nil && real != "" && real == home
}

// AgentDir resolves OMP's active agent directory (<home>/.omp/agent by default),
// honoring PI_CODING_AGENT_DIR, OMP_PROFILE/PI_PROFILE, and PI_CONFIG_DIR when
// home is the machine's real user home (so render sandboxes stay hermetic).
func AgentDir(home string) string {
	if home == "" {
		return ""
	}
	if isRealUserHome(home) {
		if explicit := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); explicit != "" {
			var expanded string
			switch {
			case explicit == "~":
				expanded = home
			case strings.HasPrefix(explicit, "~/"):
				expanded = filepath.Join(home, filepath.FromSlash(explicit[2:]))
			default:
				expanded = explicit
			}
			if abs, err := filepath.Abs(expanded); err == nil {
				return abs
			}
			return filepath.Clean(expanded)
		}
		configDir := ".omp"
		if override := strings.TrimSpace(os.Getenv("PI_CONFIG_DIR")); override != "" {
			configDir = override
		}
		profile, hasOMP := os.LookupEnv("OMP_PROFILE")
		if !hasOMP {
			profile = os.Getenv("PI_PROFILE")
		}
		profile = strings.TrimSpace(profile)
		root := filepath.Join(home, configDir)
		if profile != "" {
			return filepath.Join(root, "profiles", profile, "agent")
		}
		return filepath.Join(root, "agent")
	}
	return filepath.Join(home, ".omp", "agent")
}

// GlobalMCPPath resolves OMP's user-level MCP config so install, inspect,
// and uninstall operate on the same file.
func GlobalMCPPath(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "mcp.json")
}

func projectMCPPath(root string) string {
	return filepath.Join(root, ".omp", "mcp.json")
}

func upsertMCPServer(opts agents.ApplyOpts) func(map[string]any, bool) (bool, error) {
	return func(root map[string]any, _ bool) (bool, error) {
		servers, ok := root["mcpServers"].(map[string]any)
		if !ok {
			servers = make(map[string]any)
		}
		if _, exists := servers["gortex"]; exists && !opts.Force {
			return false, nil
		}
		servers["gortex"] = map[string]any{
			"command": "gortex",
			"args":    []string{"mcp"},
		}
		root["mcpServers"] = servers
		return true, nil
	}
}

// Detect reports whether OMP is present via project .omp/, user ~/.omp/,
// resolved AgentDir, or `omp` on PATH.
func (a *Adapter) Detect(env agents.Env) (bool, error) {
	if env.Mode == agents.ModeProject && env.Root != "" {
		if _, err := os.Stat(filepath.Join(env.Root, ".omp")); err == nil {
			return true, nil
		}
	}
	if env.Home != "" {
		if _, err := os.Stat(filepath.Join(env.Home, ".omp")); err == nil {
			return true, nil
		}
		if dir := AgentDir(env.Home); dir != "" {
			if _, err := os.Stat(dir); err == nil {
				return true, nil
			}
		}
	}
	if p, err := exec.LookPath("omp"); err == nil && p != "" {
		return true, nil
	}
	return false, nil
}

func (a *Adapter) Plan(env agents.Env) (*agents.Plan, error) {
	p := &agents.Plan{}
	if env.Mode == agents.ModeGlobal {
		if env.Home != "" {
			p.Files = append(p.Files, agents.FileAction{
				Path: GlobalMCPPath(env.Home), Action: agents.ActionWouldMerge, Keys: []string{"mcpServers"},
			})
		}
		p.Files = append(p.Files, planExtension(env)...)
		p.Files = append(p.Files, planRule(env)...)
		skillFiles, err := planSkills(env)
		if err != nil {
			return nil, err
		}
		p.Files = append(p.Files, skillFiles...)
		p.Files = append(p.Files, planSubAgents(env)...)
		return p, nil
	}

	p.Files = append(p.Files, agents.FileAction{
		Path: projectMCPPath(env.Root), Action: agents.ActionWouldMerge, Keys: []string{"mcpServers"},
	})
	if env.SkillsRouting != "" {
		p.Files = append(p.Files, agents.FileAction{
			Path: filepath.Join(env.Root, "AGENTS.md"), Action: agents.ActionWouldMerge,
			Keys: []string{"communities-block"},
		})
	}
	skillFiles, err := planSkills(env)
	if err != nil {
		return nil, err
	}
	p.Files = append(p.Files, skillFiles...)
	return p, nil
}

func (a *Adapter) Apply(env agents.Env, opts agents.ApplyOpts) (*agents.Result, error) {
	res := &agents.Result{Name: Name, DocsURL: DocsURL}
	detected, _ := a.Detect(env)
	res.Detected = detected
	if !detected && !opts.ForceDetect {
		internalutil.Logf(env.Stderr, "[gortex init] skip Oh My Pi setup (oh-my-pi not detected)")
		return res, nil
	}
	if env.Mode == agents.ModeGlobal {
		return res, a.applyGlobal(env, opts, res)
	}

	internalutil.Logf(env.Stderr, "[gortex init] setting up Oh My Pi integration...")
	action, err := agents.MergeJSON(env.Stderr, projectMCPPath(env.Root), upsertMCPServer(opts), opts)
	if err != nil {
		return res, err
	}
	res.Files = append(res.Files, action)

	if env.SkillsRouting != "" {
		agentsMdPath := filepath.Join(env.Root, "AGENTS.md")
		routingAction, err := agents.UpsertMarkedBlock(env.Stderr, agentsMdPath, env.SkillsRouting,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return res, err
		}
		res.Files = append(res.Files, routingAction)
	}

	skillActions, err := applySkills(env, opts)
	if err != nil {
		return res, fmt.Errorf("oh-my-pi skills: %w", err)
	}
	res.Files = append(res.Files, skillActions...)
	res.Configured = true
	return res, nil
}

func (a *Adapter) applyGlobal(env agents.Env, opts agents.ApplyOpts, res *agents.Result) error {
	if env.Home == "" {
		return fmt.Errorf("oh-my-pi: global mode requires a resolved home directory")
	}
	internalutil.Logf(env.Stderr, "[gortex install] setting up Oh My Pi integration...")

	mcpAction, err := agents.MergePrivateJSON(env.Stderr, GlobalMCPPath(env.Home), upsertMCPServer(opts), opts)
	if err != nil {
		return fmt.Errorf("oh-my-pi global mcp: %w", err)
	}
	res.Files = append(res.Files, mcpAction)

	extActions, err := applyExtension(env, opts)
	if err != nil {
		return fmt.Errorf("oh-my-pi extension: %w", err)
	}
	res.Files = append(res.Files, extActions...)

	ruleActions, err := applyRule(env, opts)
	if err != nil {
		return fmt.Errorf("oh-my-pi rule: %w", err)
	}
	res.Files = append(res.Files, ruleActions...)

	skillActions, err := applySkills(env, opts)
	if err != nil {
		return fmt.Errorf("oh-my-pi skills: %w", err)
	}
	res.Files = append(res.Files, skillActions...)

	res.Files = append(res.Files, applySubAgents(env, opts)...)
	res.Configured = true
	return nil
}
