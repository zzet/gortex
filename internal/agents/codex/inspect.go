package codex

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/agents"
)

// inspect.go is the read-only counterpart to Apply: it reports what is
// actually on disk so `gortex doctor` can compare intent against reality.
// It reuses the same hook-entry predicates the writer uses, so a hook this
// package would install and a hook it recognises can never drift apart.

// InstallState is the observed state of the Codex integration.
//
// It answers "what did we write", not "is it working" — Codex gates hook
// execution behind per-hook trust, so a fully populated config here says
// nothing about whether any of it runs. That question is answered by the
// hook invocation log, and the two are only meaningful together.
type InstallState struct {
	ConfigPath    string `json:"config_path"`
	ConfigPresent bool   `json:"config_present"`
	MCPServer     bool   `json:"mcp_server"`
	// MCPStanza says whether the mcp_servers.gortex entry is what this
	// binary's installer writes: one of the MCPStanza* values.
	MCPStanza string `json:"mcp_stanza"`
	// HooksPath is the hooks.json Codex reads alongside config.toml.
	HooksPath string `json:"hooks_path,omitempty"`
	// Hooks is the per-event count merged across every source in
	// HookSources — the number of Gortex entries Codex ends up running.
	Hooks map[string]int `json:"hooks"`
	// HookSources is the per-file breakdown behind Hooks, in the order Codex
	// discovers the files. Callers that act on a file must read this rather
	// than Hooks: acting on config.toml because of entries that live in
	// hooks.json is how a merged total misleads.
	HookSources []HookSource `json:"hook_sources,omitempty"`
	// HooksDisabled reports the `[features] hooks = false` opt-out, which
	// stops every hook above from running no matter how well it is declared.
	HooksDisabled bool `json:"hooks_disabled"`
	// InstructionsPath is the file Codex will actually load; ShadowedBy is
	// set when an override file takes precedence over the one Gortex writes,
	// which turns a correctly-installed rule block into dead text.
	InstructionsPath  string `json:"instructions_path,omitempty"`
	InstructionsWired bool   `json:"instructions_wired"`
	ShadowedBy        string `json:"shadowed_by,omitempty"`
}

// HookSource is one file Codex reads hook declarations from, with the
// Gortex-authored entries found in it.
//
// Codex takes hooks from a hooks.json *and* from inline [hooks] tables in
// config.toml, and merges the two when both are in the same layer — so every
// hook declared twice runs twice. Counting per file lets a caller locate
// declarations even when user-layer hooks are spread over both files.
type HookSource struct {
	Path string `json:"path"`
	// Format is "json" for a hooks.json and "toml" for inline [hooks].
	Format string         `json:"format"`
	Hooks  map[string]int `json:"hooks"`
	Total  int            `json:"total"`
}

// HookCountIn reports the Gortex hooks declared in one specific file.
func (s InstallState) HookCountIn(path string) int {
	for _, src := range s.HookSources {
		if src.Path == path {
			return src.Total
		}
	}
	return 0
}

// The MCPStanza values of InstallState.
const (
	// MCPStanzaCurrent: Gortex wrote the entry, its command exists, and
	// installing from this binary would leave it unchanged.
	MCPStanzaCurrent = "current"
	// MCPStanzaStale: Gortex wrote the entry and its command exists, but
	// installing from this binary would update it.
	MCPStanzaStale = "stale"
	// MCPStanzaStaleCommandMissing: Gortex wrote the entry, but its command
	// is not there any more, so Codex cannot start the server.
	MCPStanzaStaleCommandMissing = "stale_command_missing"
	// MCPStanzaMissing: there is no mcp_servers.gortex entry.
	MCPStanzaMissing = "missing"
	// MCPStanzaForeign: the entry is not one Gortex writes (another command,
	// or a wrapper), so it is left alone and never reported current.
	MCPStanzaForeign = "foreign"
)

// MCPStanzaRemedy is how a user brings a stale Gortex entry up to date.
const MCPStanzaRemedy = "run `gortex install --agents=codex`"

// HookEvents are the lifecycle events this adapter installs, in the order
// they matter for adoption: SessionStart is what states the Gortex rule for
// the session, so its absence explains a silent integration on its own.
var HookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"}

// TrustRemedy is how a user approves hooks Codex is skipping.
const TrustRemedy = "run `/hooks` inside Codex, review the gortex entries, and trust them"

// HooksDisabledRemedy is how a user turns Codex hook execution back on.
const HooksDisabledRemedy = "set `hooks = true` under `[features]` in ~/.codex/config.toml"

// UserHookFiles names the user-layer files Codex reads hook declarations
// from, in discovery order.
//
// Codex also reads a repo layer (<repo>/.codex/hooks.json and
// <repo>/.codex/config.toml). That is deliberately outside this package's
// scope: Inspect answers "what is installed for this user", and folding in a
// repo-local file would make that answer depend on whichever directory doctor
// happened to run in.
func UserHookFiles(home string) (hooksJSON, configTOML string) {
	return hookFilesIn(filepath.Join(home, defaultHomeName))
}

func hookFilesIn(codexHome string) (hooksJSON, configTOML string) {
	return filepath.Join(codexHome, "hooks.json"), filepath.Join(codexHome, "config.toml")
}

// defaultHomeName is the folder Codex uses when CODEX_HOME is not set. It is
// also the only one `gortex install` writes to.
const defaultHomeName = ".codex"

// Homes lists the folders Codex keeps its config and sessions in on this
// machine, each once: the active one, which CODEX_HOME may have moved, then
// ~/.codex, then every other ~/.codex* folder that Gortex is set up in.
// Somebody with two accounts keeps one folder for each, and only one is active
// at a time, so the last group is how the sessions of the others are found.
// Folders that don't exist are left out.
func Homes(home, active string) []string {
	var homes []string
	var seen []os.FileInfo
	add := func(dir string) {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return
		}
		if !slices.ContainsFunc(seen, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			homes, seen = append(homes, dir), append(seen, info)
		}
	}
	if home == "" {
		add(active)
		return homes
	}
	standard := filepath.Join(home, defaultHomeName)
	if a, err := os.Stat(active); err == nil {
		// Another name for ~/.codex, such as a symlink, is not another folder.
		if b, err := os.Stat(standard); err == nil && os.SameFile(a, b) {
			active = standard
		}
	}
	add(active)
	add(standard)
	entries, _ := os.ReadDir(home)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), defaultHomeName) {
			continue
		}
		if dir := filepath.Join(home, entry.Name()); InspectHome(dir).Installed() {
			add(dir)
		}
	}
	return homes
}

// Installed reports whether the config has any Gortex entry, the MCP server or
// a hook.
func (s InstallState) Installed() bool {
	return s.MCPServer || totalHooks(s.Hooks) > 0
}

// Inspect is InspectHome for ~/.codex, the folder `gortex install` writes to.
func Inspect(home string) InstallState {
	if home == "" {
		return InspectHome("")
	}
	return InspectHome(filepath.Join(home, defaultHomeName))
}

// InspectHome reads the config and instructions file in codexHome. Every
// failure degrades to "not configured" rather than an error: doctor's job is
// to describe a broken machine, not to fail on one.
//
// Hooks are counted from every user-layer file Codex reads them from, not
// only from the inline [hooks] tables this package writes. Reading one of the
// two representations and reporting the other as absent turns a healthy
// JSON-configured machine into a false alarm — and into advice to install a
// second, duplicate representation.
func InspectHome(codexHome string) InstallState {
	state := InstallState{Hooks: map[string]int{}, MCPStanza: MCPStanzaMissing}
	if codexHome == "" {
		return state
	}
	for _, event := range HookEvents {
		state.Hooks[event] = 0
	}
	state.HooksPath, state.ConfigPath = hookFilesIn(codexHome)

	if src, ok := inspectJSONHookFile(state.HooksPath); ok {
		state.HookSources = append(state.HookSources, src)
	}

	if data, err := os.ReadFile(state.ConfigPath); err == nil {
		state.ConfigPresent = true
		root := map[string]any{}
		if toml.Unmarshal(data, &root) == nil {
			if servers, ok := root["mcp_servers"].(map[string]any); ok {
				_, state.MCPServer = servers["gortex"]
			}
			state.MCPStanza = mcpStanzaStatus(root)
			state.HooksDisabled = hooksFeatureDisabled(root)
			state.HookSources = append(state.HookSources, hookSourceFrom(state.ConfigPath, "toml", root))
		}
	}

	for _, src := range state.HookSources {
		for event, n := range src.Hooks {
			state.Hooks[event] += n
		}
	}

	// Codex prefers the override file in its home and then ignores AGENTS.md
	// entirely, so report the file it will really read.
	base := filepath.Join(codexHome, codexGlobalInstructionsFile)
	override := filepath.Join(codexHome, codexGlobalInstructionsOverrideFile)
	state.InstructionsPath = base
	if _, err := os.Stat(override); err == nil {
		if _, err := os.Stat(base); err == nil {
			state.ShadowedBy = override
		}
		state.InstructionsPath = override
	}
	if body, err := os.ReadFile(state.InstructionsPath); err == nil {
		text := string(body)
		state.InstructionsWired = strings.Contains(text, "gortex:rules:start") ||
			strings.Contains(text, "MANDATORY: Use Gortex MCP")
	}
	return state
}

// mcpStanzaStatus classifies the mcp_servers.gortex entry of a parsed
// config.toml. Authorship is checked first, so an entry Gortex did not write
// is never reported current; then the command must exist; then the installer
// runs on a copy of the entry, and "current" means it would change nothing.
func mcpStanzaStatus(root map[string]any) string {
	servers, _ := root["mcp_servers"].(map[string]any)
	entry, exists := servers["gortex"]
	if !exists {
		return MCPStanzaMissing
	}
	if !agents.IsGortexAuthoredMCPEntry(entry) {
		return MCPStanzaForeign
	}
	command, _ := entry.(map[string]any)["command"].(string)
	if !codexCommandExists(command) {
		return MCPStanzaStaleCommandMissing
	}
	probe := map[string]any{"mcp_servers": map[string]any{"gortex": cloneTOMLValue(entry)}}
	if upsertCodexMCPServer(probe, agents.ApplyOpts{}) {
		return MCPStanzaStale
	}
	return MCPStanzaCurrent
}

// codexCommandExists reports whether an MCP entry's command names a file:
// an absolute path is checked directly, a bare name through PATH.
func codexCommandExists(command string) bool {
	if command == "" {
		return false
	}
	if filepath.IsAbs(command) {
		info, err := os.Stat(command)
		return err == nil && !info.IsDir()
	}
	_, err := exec.LookPath(command)
	return err == nil
}

// cloneTOMLValue deep-copies a decoded TOML value (tables, arrays and
// scalars), so the installer can run on the copy without touching the
// original.
func cloneTOMLValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloneTOMLValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneTOMLValue(item)
		}
		return out
	default:
		return v
	}
}

// inspectJSONHookFile reads a Codex hooks.json.
//
// Its root carries the same "hooks" table keyed by event name that config.toml
// does, so the writer's own recognisers apply unchanged. The bool reports only
// whether the file exists — a file that exists but does not parse is returned
// with no entries, which is also what Codex will run from it.
func inspectJSONHookFile(path string) (HookSource, bool) {
	root, err := readCodexJSONHooks(path)
	if errors.Is(err, os.ErrNotExist) {
		return HookSource{}, false
	}
	src := HookSource{Path: path, Format: "json", Hooks: map[string]int{}}
	if err != nil {
		return src, true
	}
	countGortexHooks(root, src.Hooks)
	src.Total = totalHooks(src.Hooks)
	return src, true
}

// hookSourceFrom tallies one already-parsed configuration root.
func hookSourceFrom(path, format string, root map[string]any) HookSource {
	src := HookSource{Path: path, Format: format, Hooks: map[string]int{}}
	countGortexHooks(root, src.Hooks)
	src.Total = totalHooks(src.Hooks)
	return src
}

// hooksFeatureDisabled reports the `[features] hooks = false` opt-out. Codex
// runs hooks by default, so only an explicit false counts — an absent key is
// not a disabled feature.
func hooksFeatureDisabled(root map[string]any) bool {
	features, ok := root["features"].(map[string]any)
	if !ok {
		return false
	}
	enabled, ok := features["hooks"].(bool)
	return ok && !enabled
}

// totalHooks sums a per-event count.
func totalHooks(hooks map[string]int) int {
	total := 0
	for _, n := range hooks {
		total += n
	}
	return total
}

// countGortexHooks tallies configured Gortex invocations, including manually
// configured hooks that the installer treats as user-owned.
func countGortexHooks(root map[string]any, out map[string]int) {
	hooks, ok := root["hooks"].(map[string]any)
	if !ok {
		return
	}
	recognisers := map[string]func(any) bool{
		"SessionStart":     codexHookEntryIsGortexSessionStart,
		"UserPromptSubmit": codexHookEntryIsGortexUserPromptSubmit,
		"PreToolUse":       codexHookEntryIsGortexPreToolUse,
		"PostToolUse":      codexHookEntryIsGortexPostToolUse,
		"Stop":             codexHookEntryIsGortexStop,
	}
	for event, isGortex := range recognisers {
		entries, ok := codexHookList(hooks[event])
		if !ok {
			continue
		}
		for _, entry := range entries {
			if isGortex(entry) {
				out[event]++
			}
		}
	}
}
