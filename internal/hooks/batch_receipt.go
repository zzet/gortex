package hooks

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/opencode"
	"github.com/zzet/gortex/internal/localizationauth"
)

// A server name alone is not a capability. Only opt in for a local Gortex
// registration using this hook's executable and a receipt-aware daemon.
func localBatchServer(host string, input HookInput) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	var paths []string
	switch host {
	case "claude":
		if strings.HasPrefix(input.ToolName, gortexPluginMCPToolPrefix) {
			// The marketplace plugin bundles a fixed `gortex mcp` stanza.
			return localBatchCommand("gortex")
		}
		project := firstNonEmpty(os.Getenv("CLAUDE_PROJECT_DIR"), input.CWD)
		config := firstNonEmpty(os.Getenv("CLAUDE_CONFIG_DIR"), home)
		paths = []string{filepath.Join(project, ".mcp.json"), filepath.Join(config, ".claude.json")}
	case "opencode":
		paths = []string{filepath.Join(input.CWD, "opencode.jsonc"), filepath.Join(input.CWD, "opencode.json")}
		// OPENCODE_CONFIG may itself point to the project file.
		if global := filepath.Clean(opencode.GlobalConfigPath(home)); !slices.Contains(paths, global) {
			paths = append(paths, global)
		}
	case "antigravity":
		paths = []string{filepath.Join(home, ".gemini", "config", "mcp_config.json"), filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")}
	}
	found := false
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		var config map[string]any
		if err != nil || json.Unmarshal(agents.StripJSONComments(data), &config) != nil {
			return false
		}
		section := "mcpServers"
		if host == "opencode" {
			section = "mcp"
		}
		servers, _ := config[section].(map[string]any)
		raw, present := servers["gortex"]
		if host == "opencode" {
			// V2 moved registrations under mcp.servers. The native tool event,
			// not a codemode setting, identifies a direct call. Never guess
			// between registrations or across config scopes.
			nested, ok := servers["servers"].(map[string]any)
			if _, configured := servers["servers"]; configured && !ok {
				return false
			}
			if v2, exists := nested["gortex"]; exists {
				if present {
					return false
				}
				raw, present = v2, true
			}
			if found && present {
				return false
			}
		}
		if !present {
			continue
		}
		entry, _ := raw.(map[string]any)
		if entry["url"] != nil || entry["serverUrl"] != nil || entry["disabled"] == true || entry["enabled"] == false {
			return false
		}
		for _, key := range []string{"env", "environment"} {
			if raw, present := entry[key]; present {
				if env, ok := raw.(map[string]any); !ok || len(env) != 0 {
					return false
				}
			}
		}
		command, _ := entry["command"].(string)
		if host == "opencode" {
			argv, _ := entry["command"].([]any)
			if entry["type"] != "local" || len(argv) != 2 || argv[1] != "mcp" {
				return false
			}
			command, _ = argv[0].(string)
		} else {
			args, _ := entry["args"].([]any)
			if len(args) != 1 || args[0] != "mcp" || (entry["type"] != nil && entry["type"] != "stdio") {
				return false
			}
		}
		if !localBatchCommand(command) {
			return false
		}
		found = true
	}
	return found
}

func localBatchCommand(command string) bool {
	if command == "gortex" || command == "gortex.exe" {
		command, _ = exec.LookPath(command)
	}
	return sameHookExecutable(command)
}

func batchCallIdentity(host string, input HookInput) string {
	if !batchIdentity(input) {
		return ""
	}
	return localizationStateHash([]string{host, input.SessionID, input.AgentID, filepath.Clean(input.CWD), input.ToolName, input.ToolUseID})
}

// Keep the existing path-only attribution when a committing request cannot
// arm a receipt. Once armed, only verified PostToolUse evidence earns credit.
func prepareHookBatch(host string, input HookInput) map[string]any {
	if !isCommitBatch(input.ToolName, input.ToolInput) {
		return nil
	}
	raw, explicit := batchArgument(input.ToolInput, "commit_evidence")
	version, _ := raw.(string)
	if explicit && version != "v1" && version != "v2" {
		return nil
	}
	updated := armHookBatch(host, input, version)
	if updated == nil {
		recordSessionWriteTargets(input)
	}
	return updated
}

func armHookBatch(host string, input HookInput, version string) map[string]any {
	call := batchCallIdentity(host, input)
	if call == "" || !localBatchServer(host, input) {
		return nil
	}
	ack := hookBatchHandshake(input.CWD)
	if !ack.HookBatchReceipt || ack.HookBatchEvidence != "v2" {
		return nil
	}
	if version == "" {
		version = ack.HookBatchEvidence
	}
	updated := maps.Clone(input.ToolInput)
	delete(updated, localizationauth.ArgumentKey)
	updated["commit_evidence"] = version
	token := localizationauth.BeginBatch(call, shortGortexToolName(input.ToolName), updated)
	if token == "" {
		return nil
	}
	updated[localizationauth.ArgumentKey] = token
	return updated
}

func observeHookBatch(host string, input HookInput, succeeded bool) {
	call := batchCallIdentity(host, input)
	if call == "" {
		return
	}
	args, evidence := localizationauth.ConsumeBatch(call, shortGortexToolName(input.ToolName), input.ToolInput)
	if succeeded && evidence != nil {
		input.ToolInput = args
		recordBatchEvidence(input, evidence)
	}
}
