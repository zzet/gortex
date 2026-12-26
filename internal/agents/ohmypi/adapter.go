// Package ohmypi implements the Gortex integration for Oh My Pi (OMP).
//
// OMP supports native MCP (`.omp/mcp.json` and `<agentDir>/mcp.json`), and
// read-discipline hooks live in the external `ohmypi-gortex` plugin. This adapter
// mirrors internal/agents/pi: it configures MCP, writes the non-default
// `gortex.json` sidecar the plugin reads at runtime, and merges the
// communities-routing block into AGENTS.md when `--skills` is enabled.
//
// File layout written by the adapter:
//
//	ModeProject: <root>/.omp/mcp.json      mcpServers.gortex
//	             <root>/.omp/gortex.json   sidecar, non-defaults only (never `bin`)
//	             <root>/AGENTS.md          communities routing (--skills only)
//
//	ModeGlobal:  <agentDir>/mcp.json              mcpServers.gortex (0600)
//	             <agentDir>/gortex.json           sidecar, non-defaults only
//	             <agentDir>/skills/<id>/SKILL.md  curated Gortex skills (skillpack)
package ohmypi

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

const Name = "oh-my-pi"
const DocsURL = "https://github.com/gortexhq/ohmypi#readme"

type Adapter struct{}

func New() *Adapter                { return &Adapter{} }
func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

// WritesCommunitiesRouting reports that this adapter merges the
// communities routing block into AGENTS.md in project mode.
func (a *Adapter) WritesCommunitiesRouting() bool { return true }

// CommunitiesRoutingPath targets repo-root AGENTS.md so OMP shares one
// communities block with Claude Code, Codex, OpenCode, and Pi.
func (a *Adapter) CommunitiesRoutingPath(env agents.Env) string {
	return filepath.Join(env.Root, "AGENTS.md")
}

func isRealUserHome(home string) bool {
	real, err := os.UserHomeDir()
	return err == nil && real != "" && filepath.Clean(real) == filepath.Clean(home)
}

func expandHomePath(raw, home string) string {
	switch {
	case raw == "~":
		return home
	case strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`):
		return filepath.Join(home, filepath.FromSlash(raw[2:]))
	default:
		return raw
	}
}

func resolveConfigRoot(home string) string {
	configDir := ".omp"
	if isRealUserHome(home) {
		if override := strings.TrimSpace(os.Getenv("PI_CONFIG_DIR")); override != "" {
			configDir = override
		}
	}
	// Matching OMP 19+ dirs.ts: PI_CONFIG_DIR is always joined under home.
	return filepath.Join(home, configDir)
}

func isWindowsReservedProfileName(name string) bool {
	base := name
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

func isValidProfileName(name string) bool {
	if len(name) == 0 || len(name) > 64 || name[len(name)-1] == '.' || isWindowsReservedProfileName(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
			continue
		}
		if !isLower && !isDigit && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func resolveProfile(home string) string {
	if !isRealUserHome(home) {
		return ""
	}
	profile, hasOMP := os.LookupEnv("OMP_PROFILE")
	if !hasOMP {
		profile = os.Getenv("PI_PROFILE")
	}
	profile = strings.TrimSpace(profile)
	if profile == "" || strings.EqualFold(profile, "default") {
		return ""
	}
	if !isValidProfileName(profile) {
		return ""
	}
	return profile
}

func resolveProfileRoot(home string) string {
	root := resolveConfigRoot(home)
	if profile := resolveProfile(home); profile != "" {
		return filepath.Join(root, "profiles", profile)
	}
	return root
}

// AgentDir resolves OMP's active agent directory (<home>/.omp/agent by default).
// Matching OMP 19+ DirResolver, a named non-default OMP_PROFILE / PI_PROFILE
// takes precedence over PI_CODING_AGENT_DIR; PI_CODING_AGENT_DIR is honored only
// in the default profile (and only when home is the machine's real user home so
// render sandboxes stay hermetic).
func AgentDir(home string) string {
	if home == "" {
		return ""
	}
	if isRealUserHome(home) {
		if profile := resolveProfile(home); profile != "" {
			return filepath.Join(resolveConfigRoot(home), "profiles", profile, "agent")
		}
		if explicit := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); explicit != "" {
			expanded := expandHomePath(explicit, home)
			if abs, err := filepath.Abs(expanded); err == nil {
				return abs
			}
			return filepath.Clean(expanded)
		}
		return filepath.Join(resolveConfigRoot(home), "agent")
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

func ownsDefaultMCPEntry(entry any) bool {
	expected := agents.DefaultGortexMCPEntry()
	if agents.MCPEntriesEqual(entry, expected) {
		return true
	}
	// Older OMP installs shipped this exact worker limit.
	expected["env"] = map[string]string{"GORTEX_INDEX_WORKERS": "8"}
	return agents.MCPEntriesEqual(entry, expected)
}

func upsertMCPServer(env agents.Env, opts agents.ApplyOpts) func(map[string]any, bool) (bool, error) {
	entry := agents.DefaultGortexMCPEntry()
	bin := sidecarBin(env)
	sidecar := sidecarPathFor(env)
	if bin != "" {
		entry["command"] = bin
	}
	return func(root map[string]any, _ bool) (bool, error) {
		servers, _ := root["mcpServers"].(map[string]any)
		if existing, ok := servers["gortex"]; ok {
			if agents.MCPEntriesEqual(existing, entry) {
				return false, nil
			}
			if !opts.Force && !ownsMCPServer(root, sidecar, env.Mode) {
				return false, nil
			}
		}
		if bin != "" && !isAbsoluteGortexCommand(bin) {
			// A wrapper needs an installer-managed sidecar to record the pin.
			if _, err := os.Lstat(sidecar); !errors.Is(err, os.ErrNotExist) && !isOwnedSidecarFile(sidecar, env.Mode) {
				return false, fmt.Errorf("cannot pin Oh My Pi executable %q with an unmanaged sidecar at %s", bin, sidecar)
			}
		}
		return agents.UpsertMCPServerChecked(root, "gortex", entry, agents.ApplyOpts{Force: true})
	}
}

// Detect reports whether OMP is present via project .omp/, user ~/.omp/,
// OMP_PROFILE's profile root, or `omp` on PATH. Shared Pi env vars
// (PI_CODING_AGENT_DIR / PI_CONFIG_DIR) are deliberately NOT treated as proof
// of OMP on their own so Pi-only users are never false-positived.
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
		if isRealUserHome(env.Home) && strings.TrimSpace(os.Getenv("OMP_PROFILE")) != "" && resolveProfile(env.Home) != "" {
			if dir := AgentDir(env.Home); dir != "" {
				if _, err := os.Stat(dir); err == nil {
					return true, nil
				}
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
			for _, id := range CuratedSkillNames() {
				p.Files = append(p.Files, agents.FileAction{
					Path: curatedSkillPath(env.Home, id), Action: agents.ActionWouldCreate,
				})
			}
		}
		p.Files = append(p.Files, planSidecar(env)...)
		return p, nil
	}

	if env.Root != "" {
		p.Files = append(p.Files, agents.FileAction{
			Path: projectMCPPath(env.Root), Action: agents.ActionWouldMerge, Keys: []string{"mcpServers"},
		})
	}
	p.Files = append(p.Files, planSidecar(env)...)
	if env.Root != "" && env.SkillsRouting != "" {
		p.Files = append(p.Files, agents.FileAction{
			Path: filepath.Join(env.Root, "AGENTS.md"), Action: agents.ActionWouldMerge,
			Keys: []string{"communities-block"},
		})
	}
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

	configDir := filepath.Dir(projectMCPPath(env.Root))
	info, err := os.Lstat(configDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("oh-my-pi project config directory: %w", err)
	}
	if err == nil && !info.IsDir() {
		return res, fmt.Errorf("oh-my-pi project config directory %s is not a real directory", configDir)
	}

	internalutil.Logf(env.Stderr, "[gortex init] setting up Oh My Pi integration...")
	action, err := agents.MergeJSONC(env.Stderr, projectMCPPath(env.Root), upsertMCPServer(env, opts), opts)
	if err != nil {
		return res, fmt.Errorf("oh-my-pi project mcp: %w", err)
	}
	res.Files = append(res.Files, action)

	sidecarActions, err := applySidecar(env, opts)
	if err != nil {
		return res, fmt.Errorf("oh-my-pi sidecar: %w", err)
	}
	res.Files = append(res.Files, sidecarActions...)

	if env.SkillsRouting != "" {
		agentsMdPath := filepath.Join(env.Root, "AGENTS.md")
		routingAction, err := agents.UpsertMarkedBlock(env.Stderr, agentsMdPath, env.SkillsRouting,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return res, fmt.Errorf("oh-my-pi communities routing: %w", err)
		}
		res.Files = append(res.Files, routingAction)
	}

	res.Configured = true
	return res, nil
}

func (a *Adapter) applyGlobal(env agents.Env, opts agents.ApplyOpts, res *agents.Result) error {
	if env.Home == "" {
		return fmt.Errorf("oh-my-pi: global mode requires a resolved home directory")
	}
	internalutil.Logf(env.Stderr, "[gortex install] setting up Oh My Pi integration...")

	mcpAction, err := agents.MergePrivateJSONC(env.Stderr, GlobalMCPPath(env.Home), upsertMCPServer(env, opts), opts)
	if err != nil {
		return fmt.Errorf("oh-my-pi global mcp: %w", err)
	}
	res.Files = append(res.Files, mcpAction)

	sidecarActions, err := applySidecar(env, opts)
	if err != nil {
		return fmt.Errorf("oh-my-pi sidecar: %w", err)
	}
	res.Files = append(res.Files, sidecarActions...)

	res.Files = append(res.Files, installCuratedSkills(env, opts)...)

	if env.InstallHooks && !HasPluginInstalled(env.Home) {
		res.Warnings = append(res.Warnings, fmt.Sprintf("install the Oh My Pi hook plugin with: %s", PluginInstallCommand))
	}

	res.Configured = true
	return nil
}
