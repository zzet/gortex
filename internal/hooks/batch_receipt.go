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
	"github.com/zzet/gortex/internal/pathkey"
)

// Large Claude user files also contain history and settings. Decode only
// registration scopes; even unrelated server objects can stay opaque.
type hookBatchConfig struct {
	Servers  map[string]json.RawMessage `json:"mcpServers"`
	OpenCode map[string]json.RawMessage `json:"mcp"`
	Projects map[string]struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	} `json:"projects"`
}

// A server name alone is not a capability. Only opt in for a local Gortex
// registration using this hook's executable and a receipt-aware daemon.
func localBatchServer(host string, input HookInput) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	var paths []string
	var claudeProject, claudeUser string
	switch host {
	case "claude":
		if strings.HasPrefix(input.ToolName, gortexPluginMCPToolPrefix) {
			// The marketplace plugin bundles a fixed `gortex mcp` stanza.
			return localBatchCommand("gortex")
		}
		claudeProject = firstNonEmpty(os.Getenv("CLAUDE_PROJECT_DIR"), input.CWD)
		claudeUser = filepath.Join(firstNonEmpty(os.Getenv("CLAUDE_CONFIG_DIR"), home), ".claude.json")
		paths = []string{filepath.Join(claudeProject, ".mcp.json"), claudeUser}
	case "opencode":
		paths = []string{filepath.Join(input.CWD, "opencode.jsonc"), filepath.Join(input.CWD, "opencode.json")}
		// OPENCODE_CONFIG may itself point to the project file.
		if global := filepath.Clean(opencode.GlobalConfigPath(home)); !slices.Contains(paths, global) {
			paths = append(paths, global)
		}
	case "antigravity":
		paths = []string{
			filepath.Join(input.CWD, ".agents", "mcp_config.json"),
			filepath.Join(home, ".gemini", "config", "mcp_config.json"),
			filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"),
		}
	}
	found := false
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		var config hookBatchConfig
		if err != nil || !decodeHookBatchConfig(data, &config) {
			return false
		}
		if path == claudeUser {
			// A local registration in the active project shadows user and
			// shared project registrations. Never trust a different project's.
			for dir, project := range config.Projects {
				if raw := project.Servers["gortex"]; raw != nil && pathkey.EqualPaths(dir, claudeProject) {
					return localBatchEntry(host, raw)
				}
			}
		}
		raw := config.Servers["gortex"]
		if host == "opencode" {
			entry, valid := openCodeBatchEntry(config.OpenCode)
			if !valid || found && entry != nil {
				return false
			}
			raw = entry
		}
		if raw != nil {
			if !localBatchEntry(host, raw) {
				return false
			}
			found = true
		}
	}
	return found
}

func decodeHookBatchConfig(data []byte, config *hookBatchConfig) bool {
	// Avoid copying a multi-megabyte JSON file through the JSONC stripper.
	err := json.Unmarshal(data, config)
	if _, commentsPossible := err.(*json.SyntaxError); commentsPossible {
		err = json.Unmarshal(agents.StripJSONComments(data), config)
	}
	return err == nil
}

// V2 moved registrations under mcp.servers. The native tool event, not a
// codemode setting, identifies a direct call. Never guess between versions.
func openCodeBatchEntry(mcp map[string]json.RawMessage) (json.RawMessage, bool) {
	legacy := mcp["gortex"]
	if raw := mcp["servers"]; raw != nil {
		var servers map[string]json.RawMessage
		if json.Unmarshal(raw, &servers) != nil || servers == nil {
			return nil, false
		}
		if entry := servers["gortex"]; entry != nil {
			return entry, legacy == nil
		}
	}
	return legacy, true
}

func localBatchEntry(host string, raw json.RawMessage) bool {
	var entry struct {
		Command          json.RawMessage
		Args             []string
		Type             string
		URL, ServerURL   string
		Disabled         bool
		Enabled          *bool
		Env, Environment map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &entry) != nil || entry.URL != "" || entry.ServerURL != "" ||
		entry.Disabled || (entry.Enabled != nil && !*entry.Enabled) || len(entry.Env) != 0 || len(entry.Environment) != 0 {
		return false
	}
	if host == "opencode" {
		var argv []string
		return entry.Type == "local" && json.Unmarshal(entry.Command, &argv) == nil &&
			len(argv) == 2 && argv[1] == "mcp" && localBatchCommand(argv[0])
	}
	var command string
	return (entry.Type == "" || entry.Type == "stdio") && len(entry.Args) == 1 && entry.Args[0] == "mcp" &&
		json.Unmarshal(entry.Command, &command) == nil && localBatchCommand(command)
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
	if !ack.HookBatchReceipt || ack.HookBatchEvidence != "v2" || ack.HookBatchReceiptRootSHA256 == "" ||
		ack.HookBatchReceiptRootSHA256 != localizationauth.BatchReceiptRootDigest() {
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
