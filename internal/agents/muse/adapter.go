// Package muse implements the Gortex init/install integration for
// Muse Code, Meta's terminal coding agent.
//
// Muse reads MCP servers from the `mcpServers` key of its settings
// file — `$XDG_CONFIG_HOME/muse/settings.json`, defaulting to
// `~/.config/muse/settings.json` — for the user scope, and from
// `<root>/.mcp.json` for the project scope. Both are stdio entries:
//
//	{
//	  "mcpServers": {
//	    "gortex": { "type": "stdio", "command": "gortex", "args": ["mcp"] }
//	  }
//	}
//
// `muse mcp add gortex --user -- gortex mcp` writes exactly this shape;
// the adapter merges it programmatically so `gortex install` and
// `gortex init` stay hermetic and idempotent. The `type` discriminator
// is load-bearing — without it Muse rejects the entry — so a
// Gortex-authored stanza that lacks it (shared with a client that
// omits the key) is healed in place. A user-owned `gortex` entry is
// never touched.
//
// Project rules live in `<root>/AGENTS.md` (that is what `muse init`
// scaffolds), so the communities routing block lands there, converging
// with Claude Code, Codex, and OpenCode on a single block. Generated
// per-community skills land in `<root>/.agents/skills/`, which Muse
// scans for project skills; the codebase-agnostic curated pack lands
// in `<configDir>/skills/`, where `muse skills install --scope user`
// puts user skills.
//
// Hooks and a user-level rule block are deliberately out of scope for
// this first pass: Muse's hook surface is managed externally here and
// no user-level rules file is documented, so v1 ships MCP + routing +
// skills and says so in the docs.
//
// Docs: https://meta-models.github.io/muse-code-sdk/next/guides/extend/mcp-servers/
package muse

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

const Name = "muse"

// DocsURL is Meta's MCP-servers guide for Muse Code, which documents
// the settings.json `mcpServers` shape this adapter targets.
const DocsURL = "https://meta-models.github.io/muse-code-sdk/next/guides/extend/mcp-servers/"

// serverName is the key this adapter owns under `mcpServers`.
const serverName = "gortex"

// stdioTransport is the transport discriminator Muse requires on a
// process-spawned server entry.
const stdioTransport = "stdio"

type Adapter struct{}

func New() *Adapter                { return &Adapter{} }
func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

// WritesSkillFiles reports that this adapter installs the generated
// community skills as files under <root>/.agents/skills.
func (a *Adapter) WritesSkillFiles() bool { return true }

// WritesCommunitiesRouting reports that this adapter merges the
// communities routing block into its instruction file (project mode).
func (a *Adapter) WritesCommunitiesRouting() bool { return true }

// CommunitiesRoutingPath reports the instruction file that carries the
// communities block in project mode. `muse init` scaffolds AGENTS.md
// as the project rules file, so the block converges with the other
// AGENTS.md adapters there.
func (a *Adapter) CommunitiesRoutingPath(env agents.Env) string {
	return filepath.Join(env.Root, "AGENTS.md")
}

// ConfigDir returns the Muse config directory: $XDG_CONFIG_HOME/muse
// when set (per Meta's docs), otherwise ~/.config/muse. Exported
// because the render fence and uninstall paths resolve the same
// directory.
func ConfigDir(home string) string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "muse")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "muse")
}

// SettingsPath is the user-level settings file carrying the
// `mcpServers` map.
func SettingsPath(home string) string {
	if dir := ConfigDir(home); dir != "" {
		return filepath.Join(dir, "settings.json")
	}
	return ""
}

// projectMCPPath is the repo-local MCP file `muse mcp add --project`
// writes. It is the same `.mcp.json` Claude Code owns; both adapters
// merge the same `mcpServers.gortex` key and the muse upsert heals the
// missing `type` discriminator a typeless Gortex-authored stanza
// carries, so the two converge instead of fighting.
func projectMCPPath(root string) string {
	return filepath.Join(root, ".mcp.json")
}

// Detect reports whether Muse Code is in use: the `muse` CLI on PATH
// or an existing Muse config directory.
func (a *Adapter) Detect(env agents.Env) (bool, error) {
	if p, err := exec.LookPath("muse"); err == nil && p != "" {
		return true, nil
	}
	if dir := ConfigDir(env.Home); dir != "" {
		if _, err := os.Stat(dir); err == nil {
			return true, nil
		}
	}
	return false, nil
}

func (a *Adapter) Plan(env agents.Env) (*agents.Plan, error) {
	p := &agents.Plan{}
	if env.Mode == agents.ModeGlobal {
		if path := SettingsPath(env.Home); path != "" {
			p.Files = append(p.Files, agents.FileAction{
				Path: path, Action: agents.ActionWouldMerge, Keys: []string{"mcpServers"},
			})
		}
		for _, id := range CuratedSkillNames() {
			if path := curatedSkillPath(env.Home, id); path != "" {
				p.Files = append(p.Files, agents.FileAction{
					Path: path, Action: agents.ActionWouldCreate, Keys: []string{"skill"},
				})
			}
		}
		return p, nil
	}

	p.Files = append(p.Files, agents.FileAction{
		Path: projectMCPPath(env.Root), Action: agents.ActionWouldMerge,
		Keys: []string{"mcpServers"},
	})
	if env.SkillsRouting != "" && env.Root != "" {
		p.Files = append(p.Files, agents.FileAction{
			Path: a.CommunitiesRoutingPath(env), Action: agents.ActionWouldMerge,
			Keys: []string{"communities-block"},
		})
	}
	if env.Root != "" {
		for _, s := range env.GeneratedSkills {
			if !validSkillDir(s.DirName) {
				continue
			}
			p.Files = append(p.Files, agents.FileAction{
				Path: generatedSkillPath(env.Root, s.DirName), Action: agents.ActionWouldCreate,
				Keys: []string{"skill"},
			})
		}
	}
	return p, nil
}

func (a *Adapter) Apply(env agents.Env, opts agents.ApplyOpts) (*agents.Result, error) {
	res := &agents.Result{Name: Name, DocsURL: DocsURL}
	detected, _ := a.Detect(env)
	res.Detected = detected
	if !detected && !opts.ForceDetect {
		internalutil.Logf(env.Stderr, "[gortex init] skip Muse Code setup (muse not detected)")
		return res, nil
	}
	if env.Mode == agents.ModeGlobal {
		return a.applyGlobal(env, opts, res)
	}
	return a.applyProject(env, opts)
}

func (a *Adapter) applyProject(env agents.Env, opts agents.ApplyOpts) (*agents.Result, error) {
	if env.Root == "" {
		return nil, fmt.Errorf("muse: requires a repository root")
	}
	internalutil.Logf(env.Stderr, "[gortex init] setting up Muse Code integration...")

	action, err := agents.MergeJSON(env.Stderr, projectMCPPath(env.Root), func(root map[string]any, _ bool) (bool, error) {
		return upsertMuseMCPServer(root, opts), nil
	}, opts)
	if err != nil {
		return nil, err
	}

	// AGENTS.md gets the marker-guarded community-routing block when
	// skills were generated (--skills, default on in `gortex init`).
	// The codex, opencode, and pi adapters target the same file with
	// the same markers so repos running several adapters converge on
	// one block.
	res := &agents.Result{Name: Name, DocsURL: DocsURL, Detected: true}
	res.Files = append(res.Files, action)
	if env.SkillsRouting != "" {
		routingAction, err := agents.UpsertMarkedBlock(env.Stderr, a.CommunitiesRoutingPath(env), env.SkillsRouting,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return nil, err
		}
		res.Files = append(res.Files, routingAction)
	}
	res.Files = append(res.Files, installGeneratedSkills(env, opts)...)

	res.Configured = true
	return res, nil
}

func (a *Adapter) applyGlobal(env agents.Env, opts agents.ApplyOpts, res *agents.Result) (*agents.Result, error) {
	path := SettingsPath(env.Home)
	if path == "" {
		return res, fmt.Errorf("muse: global mode requires a resolved home directory")
	}
	internalutil.Logf(env.Stderr, "[gortex install] setting up Muse Code integration...")

	mcpAction, err := agents.MergeJSON(env.Stderr, path, func(root map[string]any, _ bool) (bool, error) {
		return upsertMuseMCPServer(root, opts), nil
	}, opts)
	if err != nil {
		return res, fmt.Errorf("muse global settings: %w", err)
	}
	res.Files = append(res.Files, mcpAction)
	res.Files = append(res.Files, installCuratedSkills(env, opts)...)

	res.Configured = true
	return res, nil
}

// gortexMCPEntry is the shared {command, args} stanza plus the stdio
// transport discriminator Muse requires. Built from
// agents.DefaultGortexMCPEntry so the launch command and args stay in
// lockstep with every other adapter — only "type" is Muse-specific.
func gortexMCPEntry() map[string]any {
	entry := agents.DefaultGortexMCPEntry()
	entry["type"] = stdioTransport
	return entry
}

// upsertMuseMCPServer registers Gortex under "mcpServers". An entry we
// did not author is left exactly as it is (the user owns it); one we
// did author is healed in place — command/args normalised and the
// "type" discriminator added — which is how a stanza written before
// the discriminator was known, or shared typeless with another
// client, converges on the next run without losing user extras like
// env or timeout.
func upsertMuseMCPServer(root map[string]any, opts agents.ApplyOpts) bool {
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		if _, exists := root["mcpServers"]; exists {
			// Present but not an object: a shape we don't understand
			// and must not overwrite.
			return false
		}
		servers = make(map[string]any)
	}
	if existing, exists := servers[serverName]; exists && !opts.Force {
		if !agents.IsGortexAuthoredMCPEntry(existing) {
			return false
		}
		entry, ok := existing.(map[string]any)
		if !ok {
			return false
		}
		want := gortexMCPEntry()
		if agents.MCPEntriesEqual(existing, want) {
			return false
		}
		changed := false
		if !agents.GortexMCPEntryCurrent(existing) {
			entry["command"] = want["command"]
			entry["args"] = want["args"]
			changed = true
		}
		if t, _ := entry["type"].(string); t != stdioTransport {
			entry["type"] = want["type"]
			changed = true
		}
		if !changed {
			// Gortex-authored with user extras (env, timeout, ...)
			// on an otherwise current stanza: nothing to do.
			return false
		}
		servers[serverName] = entry
	} else {
		servers[serverName] = gortexMCPEntry()
	}
	root["mcpServers"] = servers
	return true
}
