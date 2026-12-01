// Package muse implements the Gortex init/install integration for
// Muse Code, Meta's terminal coding agent.
//
// Muse reads MCP servers from the `mcpServers` key of its settings
// file — `$XDG_CONFIG_HOME/muse/settings.json`, defaulting to
// `~/.config/muse/settings.json` — for the user scope, and from
// `<root>/.mcp.json` for the project scope. Both resolve to a stdio
// server launched from `command` + `args`:
//
//	{
//	  "mcpServers": {
//	    "gortex": { "type": "stdio", "command": "gortex", "args": ["mcp"] }
//	  }
//	}
//
// `muse mcp add gortex --user -- gortex mcp` writes exactly this shape.
// The adapter merges the equivalent programmatically so
// `gortex install` and `gortex init` stay hermetic and idempotent, with
// one deliberate asymmetry between the scopes, verified against a live
// host: a project entry with no `type` at all loads and serves calls,
// and so does `"type": "stdio"`, but `"type": "local"` (which the
// copilot-cli adapter writes for the same shared `.mcp.json` entry)
// does not load. Project scope therefore never writes or rewrites the
// `type` key — typeless stays typeless, `local` stays `local` — so the
// two adapters converge instead of rewriting the entry back and forth.
// The user settings file always carries the explicit `"type": "stdio"`
// the host's own `mcp add` writes. A user-owned `gortex` entry is never
// touched in either scope.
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
	"encoding/json"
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

// stdioTransport is the transport discriminator the host's own
// `mcp add` writes on a process-spawned entry. It is optional — an
// entry with `command` is treated as stdio — so only the user-scope
// stanza carries it.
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

// configDir returns the Muse config directory: $XDG_CONFIG_HOME/muse
// when set (per Meta's docs), otherwise ~/.config/muse.
func configDir(home string) string {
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
	if dir := configDir(home); dir != "" {
		return filepath.Join(dir, "settings.json")
	}
	return ""
}

// projectMCPPath is the repo-local MCP file `muse mcp add --project`
// writes. It is the same `.mcp.json` Claude Code owns; both adapters
// merge the same `mcpServers.gortex` key. Muse never writes the `type`
// discriminator here (a typeless entry already loads), so the two
// converge instead of fighting over it.
func projectMCPPath(root string) string {
	return filepath.Join(root, ".mcp.json")
}

// Detect reports whether Muse Code is in use: the `muse` CLI on PATH
// or an existing Muse config directory.
func (a *Adapter) Detect(env agents.Env) (bool, error) {
	if p, err := exec.LookPath("muse"); err == nil && p != "" {
		return true, nil
	}
	if dir := configDir(env.Home); dir != "" {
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

	warnOnForeignProjectType(env, projectMCPPath(env.Root))

	action, err := agents.MergeJSON(env.Stderr, projectMCPPath(env.Root), func(root map[string]any, _ bool) (bool, error) {
		return upsertMuseMCPServer(root, opts, false), nil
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
		changed := false
		if _, hasVersion := root["schema_version"]; !hasVersion && len(root) == 0 {
			// A settings file without schema_version is refused
			// by the host. A missing, empty, or unparseable file
			// (MergeJSON backs the last one up to .bak and starts
			// fresh) all arrive here as an empty map, so seeding
			// it covers all three without ever touching a real
			// user file: any key the user wrote keeps the seed
			// away, and the key stays theirs to own or remove.
			root["schema_version"] = 1
			changed = true
		}
		if upsertMuseMCPServer(root, opts, true) {
			changed = true
		}
		return changed, nil
	}, opts)
	if err != nil {
		return res, fmt.Errorf("muse global settings: %w", err)
	}
	res.Files = append(res.Files, mcpAction)
	res.Files = append(res.Files, installCuratedSkills(env, opts)...)

	res.Configured = true
	return res, nil
}

// gortexGlobalMCPEntry is the shared {command, args} stanza plus the
// stdio transport discriminator the host's own `mcp add` writes. Built
// from agents.DefaultGortexMCPEntry so the launch command and args
// stay in lockstep with every other adapter — only "type" is
// Muse-specific. Project scope never uses this: a project entry
// carries no `type` at all (see upsertMuseMCPServer).
func gortexGlobalMCPEntry() map[string]any {
	entry := agents.DefaultGortexMCPEntry()
	entry["type"] = stdioTransport
	return entry
}

// gortexProjectMCPEntry is the project-scope stanza: the shared
// {command, args} with no `type` key. An entry with `command` is
// already treated as stdio by the host, and another adapter owns the
// `type` values that appear here (`local`), so writing one would start
// a rewrite war on every init.
func gortexProjectMCPEntry() map[string]any {
	return agents.DefaultGortexMCPEntry()
}

// warnOnForeignProjectType tells the user why the host may not load
// the server in this repo: a shared `.mcp.json` entry carrying another
// client's `type` (copilot-cli's `local`) is left exactly as it is to
// avoid a rewrite war, and the host does not load that spelling. Pure
// (read-only), so Plan stays silent and only Apply warns.
func warnOnForeignProjectType(env agents.Env, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return
	}
	entry, ok := servers[serverName].(map[string]any)
	if !ok {
		return
	}
	if !agents.IsGortexAuthoredMCPEntry(entry) {
		// The user owns this entry; a foreign `type` on it is
		// their deliberate config, not something we left behind.
		return
	}
	if t, _ := entry["type"].(string); t != "" && t != stdioTransport {
		internalutil.Warnf(env.Stderr,
			"muse: %s carries \"type\": %q from another client, which this host does not load; Gortex tools will be missing here until the entry is typeless or \"stdio\"",
			path, t)
	}
}

// upsertMuseMCPServer registers Gortex under the "mcpServers" map —
// or under the legacy "mcp_servers" map when that is the key the file
// already uses, since mixing the two spellings turns every MCP server
// in the file off. manageType selects the scope behaviour: the user
// settings file always carries the explicit `"type": "stdio"` the
// host's own `mcp add` writes, while project scope never adds, changes
// or removes `type` (typeless and `local` entries are both left
// exactly as they are — verified live: typeless loads, `local` does
// not, and rewriting it would fight the adapter that wrote it).
//
// Otherwise both scopes behave the same: an entry we did not author is
// left exactly as it is (the user owns it), including a
// Gortex-launching entry that uses the legacy `"transport"` key; one we
// did author is healed in place — command/args normalised — which is
// how a stale stanza converges on the next run without losing user
// extras like env or timeout.
func upsertMuseMCPServer(root map[string]any, opts agents.ApplyOpts, manageType bool) bool {
	serversKey := "mcpServers"
	servers, ok := root[serversKey].(map[string]any)
	if !ok {
		if _, exists := root[serversKey]; exists {
			// Present but not an object: a shape we don't understand
			// and must not overwrite.
			return false
		}
		// The legacy root key is only honoured in user scope: the
		// host accepts legacy spellings in settings.json, while
		// every project `.mcp.json` reader uses `mcpServers`.
		if manageType {
			if legacy, ok := root["mcp_servers"].(map[string]any); ok {
				serversKey = "mcp_servers"
				servers = legacy
			}
		}
		if servers == nil {
			servers = make(map[string]any)
		}
	}
	fresh := func() map[string]any {
		if manageType {
			return gortexGlobalMCPEntry()
		}
		return gortexProjectMCPEntry()
	}
	if existing, exists := servers[serverName]; exists && !opts.Force {
		if !agents.IsGortexAuthoredMCPEntry(existing) {
			return false
		}
		entry, ok := existing.(map[string]any)
		if !ok {
			return false
		}
		if _, hasTransport := entry["transport"]; hasTransport {
			// Legacy spelling on a Gortex-launching entry: it loads
			// as-is, so leave it rather than mix spellings.
			return false
		}
		changed := false
		if !agents.GortexMCPEntryCurrent(existing) {
			want := agents.DefaultGortexMCPEntry()
			entry["command"] = want["command"]
			entry["args"] = want["args"]
			changed = true
		}
		if manageType {
			if t, _ := entry["type"].(string); t != stdioTransport {
				entry["type"] = stdioTransport
				changed = true
			}
		}
		if !changed {
			// Current stanza, possibly with user extras (env,
			// timeout, ...) or, in project scope, another
			// adapter's `type`: nothing to do.
			return false
		}
		servers[serverName] = entry
	} else {
		servers[serverName] = fresh()
	}
	root[serversKey] = servers
	return true
}
