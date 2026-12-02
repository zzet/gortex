package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/agents"
)

const codexHookIndexNotice = "updating Gortex hooks would change existing user hook positions. Keep Gortex hooks in separate groups after user hooks and run the command again"

var codexDirectHook = regexp.MustCompile(`^([A-Za-z0-9_./:+-]+|'(?:[^'\r\n]|'\\'')*') hook --agent(?:=| )codex(?: --mode=[a-z-]+)?$`)

// codexHookPath selects the existing hook representation for this layer.
// A hook's trust key includes its file name and array position, so moving
// declarations between files can invalidate the user's approvals.
func codexHookPath(configPath string) (path, warning string, err error) {
	jsonPath := filepath.Join(filepath.Dir(configPath), "hooks.json")
	jsonRoot, err := readCodexJSONHooks(jsonPath)
	if errors.Is(err, os.ErrNotExist) {
		return configPath, "", nil
	}
	if err != nil {
		return "", fmt.Sprintf("fix %s before updating Codex hooks (%v)", jsonPath, err), nil
	}
	if !hasCodexHookDeclarations(jsonRoot) {
		return configPath, "", nil
	}

	tomlRoot, err := readCodexTOMLHooks(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return jsonPath, "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("fix %s to select a Codex hook source: %w", configPath, err)
	}
	if hasCodexHookDeclarations(tomlRoot) {
		return "", fmt.Sprintf("%s and %s both declare Codex hooks. Consolidate this layer into a single representation and run the command again", jsonPath, configPath), nil
	}
	return jsonPath, "", nil
}

func hasCodexHookDeclarations(root map[string]any) bool {
	hooks, ok := root["hooks"].(map[string]any)
	if !ok {
		return root["hooks"] != nil
	}
	for event, value := range hooks {
		// Codex stores per-hook approvals in TOML even for JSON hooks.
		if event == "state" {
			continue
		}
		groups, valid := codexHookList(value)
		if !valid || len(groups) != 0 {
			return true
		}
	}
	return false
}

func readCodexTOMLHooks(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	root := map[string]any{}
	if err := toml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	return root, nil
}

func readCodexJSONHooks(path string) (map[string]any, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.UseNumber()
	var root map[string]any
	if err := decoder.Decode(&root); err != nil {
		return nil, err
	}
	if root == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("expected one JSON object")
	}
	if hooks, found := root["hooks"]; found {
		if _, ok := hooks.(map[string]any); !ok {
			return nil, fmt.Errorf("hooks must be a JSON object")
		}
	}
	return root, nil
}

func mergeCodexJSONHooks(path string, opts agents.ApplyOpts, mutate func(map[string]any) bool) (agents.FileAction, error) {
	action := agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "already-configured"}
	root, err := readCodexJSONHooks(path)
	if err != nil {
		return action, err
	}
	userGroups := codexUserHookGroups(root)
	if !mutate(root) {
		return action, nil
	}
	if !reflect.DeepEqual(userGroups, codexUserHookGroups(root)) {
		action.Reason = codexHookIndexNotice
		return action, nil
	}
	action.Action, action.Reason, action.Keys = agents.ActionWouldMerge, "", []string{"hooks"}
	if opts.DryRun {
		return action, nil
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return action, err
	}
	// Follow a dotfile symlink to preserve it and keep the original file mode.
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return action, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return action, err
	}
	if err := agents.AtomicWriteFile(target, append(data, '\n'), info.Mode().Perm()); err != nil {
		return action, err
	}
	action.Action = agents.ActionMerge
	return action, nil
}

// Protect whole user groups and their offsets, including groups where a
// user combined a Gortex handler with one of their own handlers.
func codexUserHookGroups(root map[string]any) map[string]map[int]any {
	user := map[string]map[int]any{}
	hooks, _ := root["hooks"].(map[string]any)
	for event, value := range hooks {
		groups, valid := codexHookList(value)
		if !valid {
			user[event] = map[int]any{-1: value}
			continue
		}
		for i, group := range groups {
			if codexOwnsHookGroup(event, group) {
				continue
			}
			if user[event] == nil {
				user[event] = map[int]any{}
			}
			user[event][i] = group
		}
	}
	return user
}

func codexOwnsHookGroup(event string, entry any) bool {
	group, ok := entry.(map[string]any)
	if !ok || !slices.Contains(HookEvents, event) {
		return false
	}
	handlers, ok := codexHookList(group["hooks"])
	if !ok || len(handlers) == 0 {
		return false
	}
	for _, handler := range handlers {
		fields, ok := handler.(map[string]any)
		if !ok || fields["type"] != "command" {
			return false
		}
		command, _ := fields["command"].(string)
		windows, _ := fields["command_windows"].(string)
		if event == "SessionStart" && (command == v060CodexSessionStartCommand || windows == v060CodexSessionStartWindowsCommand) {
			continue
		}
		parts := codexDirectHook.FindStringSubmatch(strings.TrimSpace(command))
		if parts == nil {
			return false
		}
		executable := strings.ToLower(filepath.Base(strings.Trim(parts[1], "'")))
		if executable != "gortex" && executable != "gortex.exe" {
			return false
		}
	}
	return true
}
