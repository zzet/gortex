package codex

import (
	"regexp"

	"github.com/zzet/gortex/internal/agents"
)

// StaleConfigs reports the hook source when its Gortex hooks no longer
// match what `gortex install --agents=codex` from this binary writes:
// a moved binary, a changed matcher, a new event. The file is never rewritten
// here. Codex records trust against each hook's hash and skips a changed hook
// until the user approves it again, so a silent rewrite after an upgrade
// would turn every Gortex hook off (#1052).
//
// Compare the selected source to the current installer definitions in memory.
// A layer without installed Gortex hooks has no versions to compare.
func (a *Adapter) StaleConfigs(env agents.Env) []agents.StaleConfig {
	if env.Mode != agents.ModeGlobal || env.Home == "" {
		return nil
	}
	_, configPath := UserHookFiles(env.Home)
	path, _, _ := codexHookPath(configPath)
	if path == "" {
		return nil
	}
	read := readCodexTOMLHooks
	if path != configPath {
		read = readCodexJSONHooks
	}
	root, err := read(path)
	if err != nil {
		return nil
	}
	if !hasOwnedCodexHooks(root) {
		return nil
	}
	// The posture comes from GORTEX_CODEX_HOOK_MODE when install ran, which
	// the process checking now may not have; it is the user's choice, not
	// drift, so compare the hooks as if they carried this process's mode.
	pinCodexHookModes(root, codexHookMode())
	changed, blocked := mutateCodexHookGroups(root, func(root map[string]any) bool {
		return upsertCodexHooks(root, env, agents.ApplyOpts{})
	})
	if blocked {
		return []agents.StaleConfig{{Path: path, Note: codexHookIndexNotice}}
	}
	if !changed {
		return nil
	}
	return []agents.StaleConfig{{Path: path, Note: codexHookTrustNotice}}
}

var codexModeFlag = regexp.MustCompile(`--mode=\S*`)

// pinCodexHookModes rewrites the --mode= flag of every Gortex hook command in
// root to mode.
func pinCodexHookModes(root map[string]any, mode string) {
	hooks, ok := root["hooks"].(map[string]any)
	if !ok {
		return
	}
	for event, list := range hooks {
		entries, ok := codexHookList(list)
		if !ok {
			continue
		}
		for _, entry := range entries {
			if !codexOwnsHookGroup(event, entry) {
				continue
			}
			group, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			handlers, _ := codexHookList(group["hooks"])
			for _, handler := range handlers {
				fields, ok := handler.(map[string]any)
				if !ok {
					continue
				}
				if cmd, _ := fields["command"].(string); codexCommandInvokesCodexHook(cmd) {
					fields["command"] = codexModeFlag.ReplaceAllString(cmd, "--mode="+mode)
				}
			}
		}
	}
}
