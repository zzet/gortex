package ohmypi

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	_ "embed"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
	"github.com/zzet/gortex/internal/agents/skillpack"
)

//go:embed extension/gortex.ts
var extensionSource string

// HookMode represents the hook enforcement posture baked into the OMP extension
// or overridden in the user's gortex.json sidecar.
type HookMode string

const (
	ModeDeny          HookMode = "deny"
	ModeEnrich        HookMode = "enrich"
	ModeConsultUnlock HookMode = "consult-unlock"
	ModeNudge         HookMode = "nudge"
)

const (
	sentinelBin     = "{{GORTEX_BIN}}"
	sentinelArgv    = "{{GORTEX_HOOK_ARGV}}"
	sidecarFileName = "gortex.json"
)

// ExtensionFileName is the bridge extension's filename inside <agentDir>/extensions/.
const ExtensionFileName = "gortex.ts"

// hookAgentFlag is the `--agent=<flag>` passed to `gortex hook`.
const hookAgentFlag = Name

// ExtensionMarker identifies a wired Gortex OMP bridge for Inspect (doctor).
// Replacement (applyExtension) and removal (collectOwnedGlobalFiles /
// RemoveGlobal) prove ownership via isOwnedExtension (shipped template or
// generated-files manifest) rather than this marker alone.
const ExtensionMarker = `"--agent=` + hookAgentFlag + `"`

const legacyExtensionMarker = `"--agent=omp"`

func hasExtensionMarker(data []byte) bool {
	s := string(data)
	return strings.Contains(s, ExtensionMarker) || strings.Contains(s, legacyExtensionMarker)
}

// generatedManifestPath resolves the agents-applied.json manifest path;
// overridden in tests for hermeticity.
var generatedManifestPath = agents.GeneratedManifestPath

// isOwnedExtension reports whether data at path is an unmodified Gortex-shipped
// extension — either matching a known shipped template (with valid GORTEX_BIN
// and HOOK_ARGV bindings) or matching the sha256 recorded in the generated-files
// manifest. Custom user extensions (even those quoting "--agent=oh-my-pi") and
// user-edited generated extensions return false.
func isOwnedExtension(path string, data []byte) bool {
	if p, ok := parseInstalledExtension(data); ok && shippedExtensionTemplates[p.template] {
		return true
	}
	if path != "" {
		if m, err := agents.LoadGeneratedManifest(generatedManifestPath()); err == nil && m != nil {
			if want, ok := m.Files[path]; ok && want != "" && want == agents.GeneratedHash(data) {
				return true
			}
		}
	}
	return false
}

// ExtensionPath resolves the install location of Gortex's OMP extension so
// installers, doctor, refresh, and uninstall agree on one path.
func ExtensionPath(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "extensions", ExtensionFileName)
}

// SidecarPath resolves `<agentDir>/gortex.json`, where `/gortex mode` stores
// runtime hook-posture overrides without rewriting the managed extension file.
func SidecarPath(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, sidecarFileName)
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

func hookArgv(env agents.Env) []string {
	bin := resolveGortexBin(env)
	argv := []string{bin, "hook", "--agent=" + hookAgentFlag}
	if mode := normalizeHookMode(env.HookMode); mode != ModeDeny {
		argv = append(argv, "--mode="+string(mode))
	}
	return argv
}

func renderExtension(env agents.Env) string {
	argv := hookArgv(env)
	src := extensionSource
	src = strings.ReplaceAll(src, sentinelBin, jsonLiteral(argv[0]))
	src = strings.ReplaceAll(src, sentinelArgv, jsonLiteral(argv))
	return src
}

func jsonLiteral(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func resolveGortexBin(env agents.Env) string {
	if env.HookCommand != "" {
		fields := strings.Fields(env.HookCommand)
		if len(fields) > 0 && fields[0] != "" {
			return fields[0]
		}
	}
	return agents.ResolveGortexHookBinary()
}

func applyExtension(env agents.Env, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	if !env.InstallHooks || env.Home == "" {
		return nil, nil
	}
	path := ExtensionPath(env.Home)
	if path == "" {
		return nil, nil
	}
	info, statErr := os.Lstat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		action, err := agents.WriteOwnedFile(env.Stderr, path, renderExtension(env), opts)
		if err != nil {
			return nil, err
		}
		return []agents.FileAction{action}, nil
	}
	if statErr != nil {
		return nil, statErr
	}
	if !info.Mode().IsRegular() {
		internalutil.Warnf(env.Stderr, "keeping %s: symlink or non-regular file", path)
		return []agents.FileAction{{Path: path, Action: agents.ActionSkip, Reason: "customized"}}, nil
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if isOwnedExtension(path, existing) || opts.Force {
		action, err := agents.WriteOwnedFile(env.Stderr, path, renderExtension(env), opts)
		if err != nil {
			return nil, err
		}
		return []agents.FileAction{action}, nil
	}
	internalutil.Warnf(env.Stderr, "keeping %s: modified or not a Gortex-shipped extension (pass --force to overwrite)", path)
	return []agents.FileAction{{Path: path, Action: agents.ActionSkip, Reason: "customized"}}, nil
}

func planExtension(env agents.Env) []agents.FileAction {
	if env.Mode != agents.ModeGlobal || !env.InstallHooks || env.Home == "" {
		return nil
	}
	path := ExtensionPath(env.Home)
	if path == "" {
		return nil
	}
	return []agents.FileAction{{Path: path, Action: agents.ActionWouldCreate}}
}

var extensionValueLine = regexp.MustCompile(`(?m)^const (GORTEX_BIN|HOOK_ARGV) = (.*);$`)

var shippedExtensionTemplates = map[string]bool{
	agents.GeneratedHash([]byte(extensionSource)): true,
}

type installedExtension struct {
	mode     HookMode
	template string
}

func parseInstalledExtension(b []byte) (installedExtension, bool) {
	var p installedExtension
	var bin string
	var argv []string
	seen := map[string]int{}
	bad := false
	template := extensionValueLine.ReplaceAllStringFunc(string(b), func(line string) string {
		m := extensionValueLine.FindStringSubmatch(line)
		seen[m[1]]++
		var sentinel string
		var target any
		switch m[1] {
		case "GORTEX_BIN":
			sentinel, target = sentinelBin, &bin
		case "HOOK_ARGV":
			sentinel, target = sentinelArgv, &argv
		}
		if json.Unmarshal([]byte(m[2]), target) != nil {
			bad = true
		}
		return "const " + m[1] + " = " + sentinel + ";"
	})
	if bad || len(seen) != 2 || seen["GORTEX_BIN"] != 1 || seen["HOOK_ARGV"] != 1 {
		return p, false
	}
	p.mode = ModeDeny
	switch {
	case len(argv) == 3:
	case len(argv) == 4 && strings.HasPrefix(argv[3], "--mode="):
		mode, ok := parseHookMode(strings.TrimPrefix(argv[3], "--mode="))
		if !ok || mode == ModeDeny {
			return p, false
		}
		p.mode = mode
	default:
		return p, false
	}
	if bin == "" || argv[0] != bin || argv[1] != "hook" || (argv[2] != "--agent="+hookAgentFlag && argv[2] != "--agent=omp") {
		return p, false
	}
	p.template = agents.GeneratedHash([]byte(template))
	return p, true
}

func parseSidecarDoc(data []byte) (mode HookMode, ok bool, onlyKnownKeys bool) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil || len(doc) == 0 {
		return "", false, false
	}
	onlyKnownKeys = true
	for k := range doc {
		if k != "hookMode" {
			onlyKnownKeys = false
			break
		}
	}
	raw, isStr := doc["hookMode"].(string)
	if !isStr {
		return "", false, onlyKnownKeys
	}
	mode, ok = parseHookMode(raw)
	return mode, ok, onlyKnownKeys
}

func readSidecarHookMode(home string) (HookMode, bool) {
	path := SidecarPath(home)
	if path == "" {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	mode, ok, _ := parseSidecarDoc(data)
	return mode, ok
}

// isOwnedSidecar reports whether data is a Gortex-managed sidecar JSON object
// containing only known Gortex keys so uninstall never deletes unrelated files.
func isOwnedSidecar(data []byte) bool {
	_, ok, onlyKnownKeys := parseSidecarDoc(data)
	return ok && onlyKnownKeys
}

// InstalledHookMode reads the active OMP hook posture so `gortex upgrade`
// preserves non-default postures (checking the sidecar override first, then
// the baked extension argv).
func InstalledHookMode(home string) (string, bool) {
	if mode, ok := readSidecarHookMode(home); ok {
		return string(mode), true
	}
	path := ExtensionPath(home)
	if path == "" {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	p, ok := parseInstalledExtension(b)
	if !ok || !shippedExtensionTemplates[p.template] {
		return "", false
	}
	return string(p.mode), true
}

const keptArtifactNote = "`gortex install` keeps an edited file, so delete it before reinstalling."

// OwnedFiles makes the extension, rulebook, curated skills, slash commands,
// and subagents part of `gortex upgrade` refresh.
func (a *Adapter) OwnedFiles(env agents.Env) []agents.OwnedFile {
	dir := AgentDir(env.Home)
	if dir == "" {
		return nil
	}
	out := []agents.OwnedFile{
		{
			Path: ExtensionPath(env.Home),
			Render: func(existing []byte) (string, bool) {
				installed, ok := parseInstalledExtension(existing)
				if !ok {
					return string(existing), false
				}
				env.HookMode = string(installed.mode)
				return renderExtension(env), shippedExtensionTemplates[installed.template]
			},
			Note: keptArtifactNote,
		},
		ruleOwnedFile(env),
	}
	if spec, err := curatedSkillSpec(globalSkillsDir(env.Home)); err == nil {
		out = append(out, skillpack.OwnedFiles(spec)...)
	}
	if commandsDir := globalCommandsDir(env.Home); commandsDir != "" {
		if commands, err := Commands(); err == nil {
			for _, c := range commands {
				content := renderCommand(c)
				out = append(out, agents.OwnedFile{
					Path: filepath.Join(commandsDir, c.ID+commandFileExt),
					Render: func(existing []byte) (string, bool) {
						return content, string(existing) == content
					},
					Note: keptArtifactNote,
				})
			}
		}
	}
	defs := SubAgents()
	for _, id := range SubAgentNames() {
		content, ok := defs[id]
		p := subAgentPath(env.Home, id)
		if !ok || p == "" {
			continue
		}
		out = append(out, agents.OwnedFile{
			Path: p,
			Render: func(existing []byte) (string, bool) {
				return content, string(existing) == content
			},
			Note: keptArtifactNote,
		})
	}
	return out
}
