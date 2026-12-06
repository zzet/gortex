package ohmypi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

// PackageName is the external OMP plugin package name recorded in OMP's
// plugin registries (`omp-plugins.lock.json`, `plugins/package.json`, and
// `installed_plugins.json`).
const PackageName = "ohmypi-gortex"

// PluginInstallCommand is the user-facing command to install the external OMP
// plugin directly from GitHub (OMP installs git specs natively).
const PluginInstallCommand = "omp plugin install github:gortexhq/ohmypi"

// HookMode represents the hook enforcement posture stored in `gortex.json`.
type HookMode string

const (
	ModeDeny          HookMode = "deny"
	ModeEnrich        HookMode = "enrich"
	ModeConsultUnlock HookMode = "consult-unlock"
	ModeNudge         HookMode = "nudge"
)

const (
	defaultBin         = "gortex"
	sidecarFileName    = "gortex.json"
	pluginLockFileName = "omp-plugins.lock.json"
)

// SidecarPath resolves `<agentDir>/gortex.json`, where Gortex writes non-default
// binary/posture settings for the external `ohmypi-gortex` plugin.
func SidecarPath(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, sidecarFileName)
}

// ProjectSidecarPath resolves `<root>/.omp/gortex.json`, where `gortex init`
// writes non-default posture settings for a single repository.
func ProjectSidecarPath(root string) string {
	if root == "" {
		return ""
	}
	return filepath.Join(root, ".omp", sidecarFileName)
}

func sidecarPathFor(env agents.Env) string {
	if env.Mode == agents.ModeGlobal {
		return SidecarPath(env.Home)
	}
	return ProjectSidecarPath(env.Root)
}

// PluginsDir resolves OMP's plugins directory, matching OMP 19+ DirResolver:
//   - Only Linux/macOS honor an absolute XDG_DATA_HOME.
//   - Named profiles check `$XDG_DATA_HOME/omp/profiles/<profile>` specifically.
//   - Default profile honors `$XDG_DATA_HOME/omp` only when PI_CODING_AGENT_DIR
//     does not override `<configRoot>/agent`.
func PluginsDir(home string) string {
	if home == "" {
		return ""
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && isRealUserHome(home) {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			expanded := expandHomePath(xdg, home)
			if filepath.IsAbs(expanded) {
				base := filepath.Join(expanded, "omp")
				if profile := resolveProfile(home); profile != "" {
					profileBase := filepath.Join(base, "profiles", profile)
					if info, err := os.Stat(profileBase); err == nil && info.IsDir() {
						return filepath.Join(profileBase, "plugins")
					}
				} else {
					defaultAgent := filepath.Join(resolveConfigRoot(home), "agent")
					if AgentDir(home) == defaultAgent {
						if info, err := os.Stat(base); err == nil && info.IsDir() {
							return filepath.Join(base, "plugins")
						}
					}
				}
			}
		}
	}
	return filepath.Join(resolveProfileRoot(home), "plugins")
}

// PluginLockPath resolves `<pluginsDir>/omp-plugins.lock.json`,
// where `omp plugin install` / `omp plugin link` records installed plugins.
func PluginLockPath(home string) string {
	dir := PluginsDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, pluginLockFileName)
}

// HasPluginInstalled reports whether the external `ohmypi-gortex` plugin is
// installed and enabled across OMP's plugin registries under `<configRoot>/plugins/`:
//   - `omp-plugins.lock.json` (`plugins["ohmypi-gortex"]`, respecting `enabled: false`)
//   - `package.json` (`dependencies["ohmypi-gortex"]`, unless disabled in lockfile)
//   - `installed_plugins.json` (marketplace v2 registry: `"ohmypi-gortex"` or `"ohmypi-gortex@*"`)
func HasPluginInstalled(home string) bool {
	lockPath := PluginLockPath(home)
	if lockPath == "" {
		return false
	}
	pluginsDir := filepath.Dir(lockPath)

	// 1. Check omp-plugins.lock.json (authoritative enabled/disabled state for npm/local installs).
	lockPresent := false
	lockEnabled := true
	if data, err := os.ReadFile(lockPath); err == nil {
		var doc struct {
			Plugins map[string]struct {
				Enabled *bool `json:"enabled"`
			} `json:"plugins"`
		}
		if json.Unmarshal(data, &doc) == nil {
			if entry, ok := doc.Plugins[PackageName]; ok {
				lockPresent = true
				lockEnabled = entry.Enabled == nil || *entry.Enabled
			}
		}
	}
	if lockPresent && lockEnabled {
		return true
	}

	// 2. Check package.json#dependencies unless explicitly disabled in lockfile.
	if !lockPresent {
		if data, err := os.ReadFile(filepath.Join(pluginsDir, "package.json")); err == nil {
			var pkg struct {
				Dependencies map[string]string `json:"dependencies"`
			}
			if json.Unmarshal(data, &pkg) == nil {
				if _, ok := pkg.Dependencies[PackageName]; ok {
					return true
				}
			}
		}
	}

	// 3. Check installed_plugins.json (independent marketplace v2 registry).
	if data, err := os.ReadFile(filepath.Join(pluginsDir, "installed_plugins.json")); err == nil {
		var reg struct {
			Version int `json:"version"`
			Plugins map[string][]struct {
				Enabled *bool `json:"enabled"`
			} `json:"plugins"`
		}
		if json.Unmarshal(data, &reg) == nil && reg.Version == 2 {
			for id, entries := range reg.Plugins {
				if id != PackageName && !strings.HasPrefix(id, PackageName+"@") {
					continue
				}
				for _, e := range entries {
					if e.Enabled == nil || *e.Enabled {
						return true
					}
				}
			}
		}
	}

	return false
}

func parseHookMode(raw string) (HookMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(ModeDeny):
		return ModeDeny, true
	case string(ModeEnrich):
		return ModeEnrich, true
	case string(ModeConsultUnlock):
		return ModeConsultUnlock, true
	case string(ModeNudge), "adaptive-nudge":
		return ModeNudge, true
	default:
		return "", false
	}
}

func normalizeHookMode(mode string) HookMode {
	if m, ok := parseHookMode(mode); ok {
		return m
	}
	return ModeDeny
}

// parseFirstShellToken extracts the first argv token from a shell command line
// such as `'C:/Program Files/gortex/gortex.exe' hook` or `'/Users/Jane Doe/bin/gortex' hook`,
// unescaping POSIX single-quoted and double-quoted forms.
func parseFirstShellToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			} else {
				b.WriteByte(c)
			}
		case inDouble:
			if c == '"' {
				inDouble = false
			} else if c == '\\' && i+1 < len(s) && (s[i+1] == '"' || (runtime.GOOS != "windows" && s[i+1] == '\\')) {
				i++
				b.WriteByte(s[i])
			} else {
				b.WriteByte(c)
			}
		default:
			if c == '\'' {
				inSingle = true
			} else if c == '"' {
				inDouble = true
			} else if c == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '"' || (runtime.GOOS != "windows" && (s[i+1] == ' ' || s[i+1] == '\\'))) {
				i++
				b.WriteByte(s[i])
			} else if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				return b.String()
			} else {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

func resolveGortexBin(env agents.Env) string {
	if env.HookCommand != "" {
		if tok := parseFirstShellToken(env.HookCommand); tok != "" {
			return tok
		}
	}
	if p, err := exec.LookPath(defaultBin); err == nil && p != "" {
		return p
	}
	return defaultBin
}

func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

// sidecarBin returns the gortex binary path to pin in the global sidecar, or ""
// when bare `gortex` on PATH already resolves to the same file (matching Pi).
// Project sidecars never carry `bin`.
func sidecarBin(env agents.Env) string {
	if env.Mode != agents.ModeGlobal {
		return ""
	}
	bin := resolveGortexBin(env)
	if bin == "" || bin == defaultBin {
		return ""
	}
	if onPath, err := exec.LookPath(defaultBin); err == nil && sameFile(onPath, bin) {
		return ""
	}
	return bin
}

func desiredSidecar(env agents.Env) map[string]any {
	doc := map[string]any{}
	if bin := sidecarBin(env); bin != "" {
		doc["bin"] = bin
	}
	if mode := normalizeHookMode(env.HookMode); mode != ModeDeny {
		doc["hook_mode"] = string(mode)
	}
	if !env.InstallHooks {
		doc["enforce"] = false
	}
	return doc
}

func renderSidecar(doc map[string]any) string {
	b, _ := json.MarshalIndent(doc, "", "  ")
	return string(b) + "\n"
}

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func isOwnedSidecarFile(path string, mode agents.Mode) bool {
	if !isRegularFile(path) {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return isOwnedSidecar(data, mode)
}

func planSidecar(env agents.Env) []agents.FileAction {
	sc := sidecarPathFor(env)
	if sc == "" {
		return nil
	}
	info, statErr := os.Lstat(sc)
	exists := statErr == nil
	if len(desiredSidecar(env)) > 0 {
		if !exists {
			return []agents.FileAction{{Path: sc, Action: agents.ActionWouldCreate}}
		}
		if !info.Mode().IsRegular() || !isOwnedSidecarFile(sc, env.Mode) {
			return []agents.FileAction{{Path: sc, Action: agents.ActionSkip, Reason: "customized"}}
		}
		return []agents.FileAction{{Path: sc, Action: agents.ActionWouldMerge}}
	}
	if exists {
		if isOwnedSidecarFile(sc, env.Mode) {
			return []agents.FileAction{{Path: sc, Action: agents.ActionWouldDelete}}
		}
		return []agents.FileAction{{Path: sc, Action: agents.ActionSkip, Reason: "customized"}}
	}
	return nil
}

func applySidecar(env agents.Env, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	sc := sidecarPathFor(env)
	var actions []agents.FileAction

	if sc != "" {
		doc := desiredSidecar(env)
		info, statErr := os.Lstat(sc)
		exists := statErr == nil
		switch {
		case len(doc) > 0:
			if exists && (!info.Mode().IsRegular() || !isOwnedSidecarFile(sc, env.Mode)) {
				internalutil.Warnf(env.Stderr, "keeping customised %s", sc)
				actions = append(actions, agents.FileAction{Path: sc, Action: agents.ActionSkip, Reason: "customized"})
			} else {
				action, err := agents.WriteOwnedFile(env.Stderr, sc, renderSidecar(doc), opts)
				if err != nil {
					return nil, err
				}
				actions = append(actions, action)
			}
		case exists && isOwnedSidecarFile(sc, env.Mode):
			if opts.DryRun {
				actions = append(actions, agents.FileAction{Path: sc, Action: agents.ActionWouldDelete})
			} else {
				if err := os.Remove(sc); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("remove %s: %w", sc, err)
				}
				internalutil.Logf(env.Stderr, "[gortex] removed %s", sc)
				actions = append(actions, agents.FileAction{Path: sc, Action: agents.ActionDelete})
			}
		case exists:
			internalutil.Warnf(env.Stderr, "keeping customised %s", sc)
			actions = append(actions, agents.FileAction{Path: sc, Action: agents.ActionSkip, Reason: "customized"})
		}
	}

	return actions, nil
}

func readSidecar(home string) (mode HookMode, hasMode bool, enforce *bool) {
	path := SidecarPath(home)
	if path == "" {
		return "", false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, nil
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return "", false, nil
	}
	if v, ok := doc["enforce"].(bool); ok {
		enforce = &v
	}
	raw, _ := doc["hook_mode"].(string)
	mode, hasMode = parseHookMode(raw)
	return mode, hasMode, enforce
}

func readLockfileSettings(home string) (mode HookMode, hasMode bool, enforce *bool) {
	lockPath := PluginLockPath(home)
	if lockPath == "" {
		return "", false, nil
	}
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return "", false, nil
	}
	var doc struct {
		Settings map[string]map[string]any `json:"settings"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return "", false, nil
	}
	s, ok := doc.Settings[PackageName]
	if !ok || len(s) == 0 {
		return "", false, nil
	}
	if v, ok := s["enforce"].(bool); ok {
		enforce = &v
	}
	if raw, ok := s["hook_mode"].(string); ok {
		mode, hasMode = parseHookMode(raw)
	}
	return mode, hasMode, enforce
}

// hooksDisabledSource reports whether hooks are disabled in OMP's global config
// (checking `omp-plugins.lock.json#settings["ohmypi-gortex"]` first, then
// `<agentDir>/gortex.json`, matching the plugin's runtime precedence) and
// returns the file path where `enforce: false` was set.
func hooksDisabledSource(home string) (bool, string) {
	if _, _, enf := readLockfileSettings(home); enf != nil {
		if !*enf {
			return true, PluginLockPath(home)
		}
		return false, ""
	}
	if _, _, enf := readSidecar(home); enf != nil && !*enf {
		return true, SidecarPath(home)
	}
	return false, ""
}

// isOwnedSidecar accepts only settings the installer could have generated.
func isOwnedSidecar(data []byte, mode agents.Mode) bool {
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || len(fields) == 0 {
		return false
	}
	for key, value := range fields {
		switch key {
		case "bin":
			bin, ok := value.(string)
			if mode != agents.ModeGlobal || !ok || bin == "" {
				return false
			}
		case "hook_mode":
			raw, _ := value.(string)
			if _, ok := parseHookMode(raw); !ok {
				return false
			}
		case "enforce":
			if _, ok := value.(bool); !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// PreserveHookSettings carries forward the sidecar's own values during a
// migration. Plugin settings are applied independently at runtime.
func PreserveHookSettings(env agents.Env) agents.Env {
	mode, hasMode, enforce := readSidecar(env.Home)
	if hasMode {
		env.HookMode = string(mode)
	}
	if enforce != nil {
		env.InstallHooks = *enforce
	}
	return env
}

// InstalledHookMode returns the effective configured global OMP posture.
func InstalledHookMode(home string) (string, bool) {
	if mode, ok, _ := readLockfileSettings(home); ok {
		return string(mode), true
	}
	if mode, ok, _ := readSidecar(home); ok {
		return string(mode), true
	}
	if disabled, _ := hooksDisabledSource(home); disabled {
		return "", false
	}
	if HasPluginInstalled(home) || hasGlobalMCPServer(home) {
		return string(ModeDeny), true
	}
	return "", false
}
