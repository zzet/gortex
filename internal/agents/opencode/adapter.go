// Package opencode implements the Gortex init integration for
// OpenCode. OpenCode reads its project config from `opencode.json` or
// `opencode.jsonc` at the repo root (and `~/.config/opencode/` for the
// global config); it does NOT read `.opencode/config.json` — Gortex
// wrote there historically and OpenCode silently ignored it, so the MCP
// server was never registered. We now write the MCP stanza to a root
// `opencode.json` (or merge into an existing `opencode.json` /
// `opencode.jsonc`).
//
// OpenCode uses a different MCP schema than the canonical
// Claude / Cursor shape:
//
//	{
//	  "$schema": "https://opencode.ai/config.json",
//	  "mcp": {
//	    "gortex": {
//	      "type": "local",
//	      "command": ["gortex", "mcp", ...],
//	      "environment": {...},
//	      "enabled": true
//	    }
//	  }
//	}
//
// Project files keep this layout for compatibility with both versions.
// In the user config, OpenCode 2 nests servers under mcp.servers and uses
// disabled instead of enabled. We preserve an existing $schema reference.
//
// # What lands where
//
//	ModeProject: <root>/opencode.json               (mcp stanza)
//	             <root>/AGENTS.md                   (community routing, --skills)
//	             <root>/.opencode/skills/<dir>/SKILL.md  (generated community skills)
//
//	ModeGlobal:  <home>/.config/opencode/skills/<id>/SKILL.md   (curated pack)
//	             <home>/.config/opencode/commands/<id>.md       (slash commands)
//	             <home>/.config/opencode/plugin/gortex.js       (enforcement bridge)
//
// skills.go explains the split (codebase-agnostic playbooks are a
// user-level concern, repo-derived skills are not) and plugin.go explains
// why the one executable artifact is user-level only.
package opencode

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/version"
)

const Name = "opencode"
const DocsURL = "https://opencode.ai/docs/mcp"
const SchemaURL = "https://opencode.ai/config.json"

type Adapter struct {
	majorVersion func() int // optional probe override for hermetic tests
}

func New() *Adapter                { return &Adapter{} }
func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

// WritesSkillFiles reports that this adapter installs the generated
// community skills as files under .opencode/skills.
func (a *Adapter) WritesSkillFiles() bool { return true }

// WritesCommunitiesRouting reports that this adapter merges the
// communities routing block into its instruction file (project mode).
func (a *Adapter) WritesCommunitiesRouting() bool { return true }

// CommunitiesRoutingPath reports the instruction file that carries the
// communities block in project mode.
func (a *Adapter) CommunitiesRoutingPath(env agents.Env) string {
	return filepath.Join(env.Root, "AGENTS.md")
}

func (a *Adapter) Detect(env agents.Env) (bool, error) {
	if _, err := os.Stat(filepath.Join(env.Root, ".opencode")); err == nil {
		return true, nil
	}
	if p, err := exec.LookPath("opencode"); err == nil && p != "" {
		return true, nil
	}
	if env.Home != "" {
		if _, err := os.Stat(filepath.Join(env.Home, ".config", "opencode")); err == nil {
			return true, nil
		}
	}
	return false, nil
}

// projectConfigPath resolves the file the MCP stanza should be written
// into. OpenCode reads `opencode.json` / `opencode.jsonc` from the repo
// root, so we merge into an existing one (preferring `.jsonc`, since a
// hand-authored, comment-bearing config keeps its extension) and
// otherwise default to a fresh `opencode.json`.
func projectConfigPath(root string) string {
	for _, name := range []string{"opencode.jsonc", "opencode.json"} {
		p := filepath.Join(root, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(root, "opencode.json")
}

// GlobalConfigPath is the user-level config OpenCode reads for every
// project, `~/.config/opencode/opencode.json`. An existing `.jsonc` wins
// for the same reason it does per-repo: a hand-authored, comment-bearing
// config keeps its extension, and writing the sibling `.json` would
// leave the user with two configs and no clue which one OpenCode reads.
//
// $OPENCODE_CONFIG overrides the location entirely. It is honoured only
// when Home is the machine's real home, so the render fence and the
// adapter tests — which set a sandbox Home but inherit the process
// environment — cannot be steered into the developer's real config by an
// exported variable.
func GlobalConfigPath(home string) string {
	if override := strings.TrimSpace(os.Getenv("OPENCODE_CONFIG")); override != "" && isRealUserHome(home) {
		return override
	}
	dir := filepath.Join(home, ".config", "opencode")
	for _, name := range []string{"opencode.jsonc", "opencode.json"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(dir, "opencode.json")
}

// isRealUserHome reports whether home is the machine's actual home, so
// environment overrides apply to a real install but never to a sandbox.
func isRealUserHome(home string) bool {
	real, err := os.UserHomeDir()
	return err == nil && real != "" && real == home
}

// versionProbe reports the installed OpenCode major version for adapters
// built by New. Tests in other packages replace it with SetVersionProbe so
// their output does not depend on the OpenCode on PATH.
var versionProbe = openCodeMajor

// SetVersionProbe replaces the version probe used by adapters built by New
// and returns a func that restores the previous one. It is meant for tests.
func SetVersionProbe(probe func() int) (restore func()) {
	prev := versionProbe
	versionProbe = probe
	return func() { versionProbe = prev }
}

// OpenCode prints either "1.x.y" or "opencode v2.x.y". A missing CLI or
// an unrecognised banner leaves the existing layout in charge.
func openCodeMajor() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "opencode", "--version")
	platform.ConfigureBackgroundCommand(cmd)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		for _, field := range strings.Fields(string(out)) {
			if v, err := version.Parse(field); err == nil {
				return v.Major
			}
		}
	}
	return 0
}

func upsertMCPServer(opts agents.ApplyOpts, major int, mode agents.Mode) func(map[string]any, bool) (bool, error) {
	return func(root map[string]any, _ bool) (bool, error) {
		mcp, ok := root["mcp"].(map[string]any)
		if !ok {
			if root["mcp"] != nil {
				return false, fmt.Errorf("expected mcp to be an object")
			}
			mcp = make(map[string]any)
		}
		// An enabled-only entry toggles a server defined elsewhere. It
		// isn't a complete server and can't move under mcp.servers.
		if legacy, ok := mcp["gortex"].(map[string]any); ok {
			kind, _ := legacy["type"].(string)
			if strings.TrimSpace(kind) == "" {
				return false, nil
			}
		}
		servers, nested := mcp["servers"].(map[string]any)
		// In v1 "servers" can itself be a user-defined server. Nesting
		// gortex inside that entry would leave it invisible to OpenCode.
		_, namedServer := servers["type"].(string)
		// Project installs write the legacy layout. Leave a hand-written
		// nested registration alone instead of adding a second server.
		if mode == agents.ModeProject && !namedServer {
			_, hasFlat := mcp["gortex"]
			_, hasNested := servers["gortex"]
			if hasNested && !hasFlat {
				return false, nil
			}
		}
		v2 := major >= 2 || (major == 0 && nested && !namedServer)
		if v2 && namedServer {
			return false, fmt.Errorf("mcp.servers is a legacy server, rename it before installing OpenCode 2 support")
		}
		if !v2 {
			servers = mcp
		} else if !nested {
			if mcp["servers"] != nil {
				return false, fmt.Errorf("expected mcp.servers to be an object")
			}
			servers = make(map[string]any)
		}
		_, registered := servers["gortex"]
		if registered && !opts.Force {
			return false, nil
		}

		entry := map[string]any{"type": "local", "command": []string{"gortex", "mcp"}}
		if v2 {
			// Keep custom commands, environment and explicit preferences.
			if old, exists := mcp["gortex"]; exists && !opts.Force {
				entry, ok = old.(map[string]any)
				if !ok {
					return false, fmt.Errorf("cannot migrate non-object mcp.gortex")
				}
				if enabled, ok := entry["enabled"].(bool); ok {
					if _, set := entry["disabled"]; !set {
						entry["disabled"] = !enabled
					}
					delete(entry, "enabled")
				}
			}
			if _, set := entry["codemode"]; !set {
				entry["codemode"] = false
			}
			// Only remove the source of a migration. A pre-existing pair
			// may contain different user settings.
			if !registered {
				delete(mcp, "gortex")
			}
			mcp["servers"] = servers
		} else {
			entry["enabled"] = true
		}
		servers["gortex"] = entry
		root["mcp"] = mcp
		if _, hasSchema := root["$schema"]; !hasSchema {
			root["$schema"] = SchemaURL
		}
		return true, nil
	}
}

func (a *Adapter) Plan(env agents.Env) (*agents.Plan, error) {
	p := &agents.Plan{}
	if env.Mode == agents.ModeGlobal {
		if env.Home != "" {
			p.Files = append(p.Files, agents.FileAction{
				Path: GlobalConfigPath(env.Home), Action: agents.ActionWouldMerge, Keys: []string{"mcp"},
			})
		}
	} else {
		p.Files = append(p.Files, agents.FileAction{
			Path: projectConfigPath(env.Root), Action: agents.ActionWouldMerge, Keys: []string{"mcp"},
		})
		if env.SkillsRouting != "" {
			p.Files = append(p.Files, agents.FileAction{
				Path: filepath.Join(env.Root, "AGENTS.md"), Action: agents.ActionWouldMerge,
				Keys: []string{"communities-block"},
			})
		}
	}
	p.Files = append(p.Files, planPlugin(env)...)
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
		internalutil.Logf(env.Stderr, "[gortex init] skip OpenCode setup (OpenCode not detected)")
		return res, nil
	}
	if env.Mode == agents.ModeGlobal {
		return res, a.applyGlobal(env, opts, res)
	}
	internalutil.Logf(env.Stderr, "[gortex init] setting up OpenCode integration...")

	path := projectConfigPath(env.Root)
	// Gortex used to write `.opencode/config.json`, which OpenCode does
	// not read. If that stale file is still around, point the user at
	// the config we're actually writing now.
	if legacy := filepath.Join(env.Root, ".opencode", "config.json"); legacy != path {
		if _, err := os.Stat(legacy); err == nil {
			internalutil.Logf(env.Stderr, "[gortex init] note: %s is no longer read by OpenCode; writing the MCP config to %s instead", legacy, filepath.Base(path))
		}
	}
	// A committed project config must work for teammates on OpenCode 1.
	// OpenCode 2 also reads the legacy layout, so never probe the host here.
	action, err := agents.MergeJSONC(env.Stderr, path, upsertMCPServer(opts, 1, env.Mode), opts)
	if err != nil {
		return res, err
	}
	res.Files = append(res.Files, action)

	// AGENTS.md gets a marker-guarded community-routing block when
	// skills were generated (--skills, default on in `gortex init`).
	// The codex adapter targets the same file with the same markers
	// so a repo running both adapters converges on one block.
	if env.SkillsRouting != "" {
		agentsMdPath := filepath.Join(env.Root, "AGENTS.md")
		routingAction, err := agents.UpsertMarkedBlock(env.Stderr, agentsMdPath, env.SkillsRouting,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return res, err
		}
		res.Files = append(res.Files, routingAction)
	}

	// Generated community skills describe this repo, so they are the one
	// skill set that belongs in the repo tree. skills.go documents the
	// flat layout and the kebab-case gate.
	skillActions, err := applySkills(env, opts)
	if err != nil {
		return res, fmt.Errorf("opencode skills: %w", err)
	}
	res.Files = append(res.Files, skillActions...)

	res.Configured = true
	return res, nil
}

// applyGlobal handles `gortex install`: the codebase-agnostic artifacts
// that belong to the user, not to any one repo — the MCP server, the
// curated playbook and slash-command packs, and the enforcement bridge.
//
// The MCP registration is the load-bearing one and it must stay here.
// This function also installs 21 skills and a plugin that tell the model
// to reach for the Gortex tools on every turn; without a server entry
// those tools are not mounted, so the user gets an OpenCode that has
// been taught to ask for something it cannot call. Registering per-repo
// from `gortex init` alone is not a substitute — a user who runs only
// `gortex install`, which is the documented machine-wide step, would
// never get a server at all.
func (a *Adapter) applyGlobal(env agents.Env, opts agents.ApplyOpts, res *agents.Result) error {
	if env.Home == "" {
		return fmt.Errorf("opencode: global mode requires a resolved home directory")
	}
	internalutil.Logf(env.Stderr, "[gortex install] setting up OpenCode integration...")

	probe := a.majorVersion
	if probe == nil {
		probe = versionProbe
	}
	mcpAction, err := agents.MergeJSONC(env.Stderr, GlobalConfigPath(env.Home), upsertMCPServer(opts, probe(), env.Mode), opts)
	if err != nil {
		return fmt.Errorf("opencode global config: %w", err)
	}
	res.Files = append(res.Files, mcpAction)

	pluginActions, err := applyPlugin(env, opts)
	if err != nil {
		return fmt.Errorf("opencode plugin: %w", err)
	}
	res.Files = append(res.Files, pluginActions...)

	skillActions, err := applySkills(env, opts)
	if err != nil {
		return fmt.Errorf("opencode skills: %w", err)
	}
	res.Files = append(res.Files, skillActions...)

	res.Configured = true
	return nil
}
