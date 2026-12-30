package hooks

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/gitstate"
)

func codexBatchTool(name string) bool {
	switch name {
	case gortexCodexMCPToolPrefix + "edit", gortexCodexMCPToolPrefix + "batch_edit",
		gortexMCPToolPrefix + "edit", gortexMCPToolPrefix + "batch_edit":
		return true
	}
	return false
}

// A hook-daemon ack says nothing about a similarly named remote server, a
// wrapper or a project override. Only rewrite the local, pinned installation.
func codexLocalBatchServer(cwd string) bool {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		home = filepath.Join(user, ".codex")
	}
	if !filepath.IsAbs(home) {
		return false
	}
	config := filepath.Join(home, "config.toml")
	root, _ := gitstate.CheckoutMarkerRoot(cwd)
	for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
		local := filepath.Join(dir, ".codex", "config.toml")
		if local != config {
			if _, err := os.Lstat(local); !os.IsNotExist(err) {
				return false
			}
		}
		if dir == root || dir == filepath.Dir(dir) {
			break
		}
	}
	data, err := os.ReadFile(config)
	if err != nil {
		return false
	}
	var cfg struct {
		Servers map[string]struct {
			Command string
			Args    []string
			URL     string
			Enabled *bool
			Env     map[string]string
		} `toml:"mcp_servers"`
	}
	if toml.Unmarshal(data, &cfg) != nil {
		return false
	}
	s := cfg.Servers["gortex"]
	return s.URL == "" && len(s.Env) == 0 && (s.Enabled == nil || *s.Enabled) &&
		len(s.Args) == 1 && s.Args[0] == "mcp" && sameHookExecutable(s.Command)
}

type codexBatchEvent struct {
	HookInput
	Remote     bool `json:"tool_target_is_remote"`
	ReviewOnly bool `json:"review_only"`
	Response   struct {
		Content []json.RawMessage          `json:"content"`
		IsError bool                       `json:"isError"`
		Meta    map[string]json.RawMessage `json:"_meta"`
	} `json:"tool_response"`
}

func (e *codexBatchEvent) decode(data []byte) bool {
	// Never round a numeric argument through float64 on the way to updatedInput.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(e) == nil && !e.Remote && !e.ReviewOnly
}

// Fingerprint only the paired fields: e.g. permission mode may legitimately
// change between hooks. Go's JSON encoder orders map keys on both sides.
func (e *codexBatchEvent) fingerprint() string {
	data, err := json.Marshal([]any{e.SessionID, e.AgentID, e.ToolUseID, e.CWD, e.ToolName, e.ToolInput})
	if err != nil {
		return ""
	}
	return batchDigest(data)
}

// runCodexBatchPreToolUse reports whether this call expects PostToolUse evidence.

func runCodexBatchPreToolUse(e codexBatchEvent, mode CodexMode) bool {
	version, explicit := batchArgument(e.ToolInput, "commit_evidence")
	if explicit {
		// An explicit choice requires no rewrite (and no permission decision).
		if version != "v1" && version != "v2" {
			return false
		}
	} else {
		if mode != CodexModeRewrite || !isPermissivePermissionMode(e.PermissionMode) ||
			!codexLocalBatchServer(e.CWD) || hookBatchHandshake(e.CWD).HookBatchEvidence != "v2" {
			return false
		}
		e.ToolInput["commit_evidence"] = "v2"
	}
	digest := e.fingerprint()
	if digest == "" {
		return false
	}
	updateSessionState(e.SessionID, func(st *sessionState) bool {
		if slices.Contains(st.CodexBatches, digest) {
			return false
		}
		// A denied or interrupted call may never get a PostToolUse. Age those
		// out instead of permanently disabling attribution for this session.
		if len(st.CodexBatches) >= 64 {
			st.CodexBatches = st.CodexBatches[len(st.CodexBatches)-63:]
		}
		st.CodexBatches = append(st.CodexBatches, digest)
		return true
	})
	if !explicit {
		emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
			HookEventName:      "PreToolUse",
			PermissionDecision: "allow",
			UpdatedInput:       e.ToolInput,
		}})
	}
	return true
}

func observeCodexBatch(data []byte) {
	var e codexBatchEvent
	if !e.decode(data) || !batchIdentity(e.HookInput) || !batchEvidenceRequested(e.ToolInput) || !isCommitBatch(e.ToolName, e.ToolInput) {
		return
	}
	digest := e.fingerprint()
	matched := false
	updateSessionState(e.SessionID, func(st *sessionState) bool {
		i := slices.Index(st.CodexBatches, digest)
		if digest == "" || i < 0 {
			return false
		}
		st.CodexBatches = slices.Delete(st.CodexBatches, i, i+1)
		matched = true
		return true
	})
	if matched && !e.Response.IsError && e.Response.Content != nil {
		recordBatchEvidence(e.HookInput, e.Response.Meta["gortex/commit_evidence"])
	}
}
