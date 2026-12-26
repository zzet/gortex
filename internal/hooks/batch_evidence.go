package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
)

// Probe only the local hook handshake. The hook role deliberately cannot list
// or call the mutating tools. No ack (including older daemons) means no rewrite.
var hookBatchHandshake = daemonBatchHandshake

func daemonBatchHandshake(cwd string) daemon.HandshakeAck {
	c, err := daemon.DialToWithDeadline(daemon.SocketPath(), hookMCPHandshake(cwd), hookCallDeadline(250*time.Millisecond))
	if err != nil {
		return daemon.HandshakeAck{}
	}
	defer c.Close()
	return c.Ack
}

// A server name alone cannot tell us whether a hook's local daemon actually
// serves that client. In particular, never infer what the host's PATH resolves.
func sameHookExecutable(command string) bool {
	if !filepath.IsAbs(command) {
		return false
	}
	binary, err := os.Executable()
	if err != nil {
		return false
	}
	self, err := os.Stat(binary)
	if err != nil {
		return false
	}
	server, err := os.Stat(command)
	return err == nil && os.SameFile(self, server)
}

// The facade accepts options and legacy argument containers as well as
// top-level fields. Follow normalizeFacadeArguments' precedence, high to low.
func batchArgument(args map[string]any, key string) (any, bool) {
	if v, ok := args[key]; ok {
		return v, true
	}
	for _, name := range [...]string{"output", "guard", "context", "source", "options", "arguments"} {
		m, _ := args[name].(map[string]any)
		if v, ok := m[key]; ok {
			return v, true
		}
	}
	return nil, false
}

func batchEvidenceRequested(args map[string]any) bool {
	_, present := batchArgument(args, "commit_evidence")
	return present
}

// isBatchTool includes previews and status calls, which must not fall through
// to the pre-execution write-target collector.
func isBatchTool(tool string, args map[string]any) bool {
	switch tool {
	case gortexMCPToolPrefix + "batch_edit", gortexPluginMCPToolPrefix + "batch_edit", gortexCodexMCPToolPrefix + "batch_edit":
		return true
	case gortexMCPToolPrefix + "edit", gortexPluginMCPToolPrefix + "edit", gortexCodexMCPToolPrefix + "edit":
		_, changes := batchArgument(args, "changes")
		return args["operation"] == "batch" || (args["operation"] == nil && changes)
	}
	return false
}

func batchItems(args map[string]any) []any {
	raw, changes := batchArgument(args, "changes")
	edits, legacy := batchArgument(args, "edits")
	if changes == legacy { // ambiguous or absent
		return nil
	}
	if legacy {
		raw = edits
	}
	items, _ := raw.([]any)
	if s, ok := raw.(string); ok { // legacy batch_edit JSON array
		if len(s) > batchFileBytes || json.Unmarshal([]byte(s), &items) != nil {
			return nil
		}
	}
	return items
}

func isCommitBatch(tool string, args map[string]any) bool {
	return len(commitBatchItems(tool, args)) != 0
}

func commitBatchItems(tool string, args map[string]any) []any {
	if !isBatchTool(tool, args) {
		return nil
	}
	for _, key := range [...]string{"dry_run", "status_only"} {
		if v, ok := batchArgument(args, key); ok && v != false {
			return nil
		}
	}
	return batchItems(args)
}

type batchProof struct {
	Version       string           `json:"version"`
	TransactionID string           `json:"transaction_id"`
	DiskStatus    string           `json:"disk_status"`
	CheckoutID    string           `json:"checkout_id"`
	Incarnation   string           `json:"checkout_incarnation"`
	Root          string           `json:"checkout_root"`
	Files         []batchProofFile `json:"files"`
}

type batchProofFile struct {
	Path         string             `json:"path"`
	BeforeSHA256 string             `json:"before_sha256"`
	AfterSHA256  string             `json:"after_sha256"`
	Reason       string             `json:"reason"`
	Replacements []batchReplacement `json:"replacements"`
}

// Zero is valid for each integer; an omitted or null field is not.
type batchReplacement struct {
	Index    *int    `json:"edit_index"`
	Offset   *int    `json:"offset"`
	Inserted *int    `json:"inserted_bytes"`
	EOL      string  `json:"eol"`
	Mask     *string `json:"crlf_mask"`
}

type verifiedBatchFile struct {
	Path          string           `json:"path"`
	BeforeSHA256  string           `json:"before_sha256"`
	AfterSHA256   string           `json:"after_sha256"`
	TransactionID string           `json:"transaction_id"`
	AgentID       string           `json:"agent_id,omitempty"`
	Edits         []verifiedSplice `json:"edits"`
}

// Each byte offset refers to the image immediately before this splice.
type verifiedSplice struct {
	Offset   int `json:"offset"`
	Removed  int `json:"removed"`
	Inserted int `json:"inserted"`
}

func batchIdentity(input HookInput) bool {
	return strings.TrimSpace(input.SessionID) != "" && len(input.SessionID) <= 512 &&
		strings.TrimSpace(input.ToolUseID) != "" && len(input.ToolUseID) <= 512 &&
		len(input.AgentID) <= 512 && filepath.IsAbs(input.CWD)
}

// A linked checkout must be the one selected by the request, or the one the
// hook is running inside. An ID-only selector never authorizes a sibling root
// without the committing server's matching ID and incarnation.
func (p *batchProof) checkout(input HookInput) string {
	cwd, err := filepath.EvalSymlinks(input.CWD)
	if err != nil {
		return ""
	}
	root, ok := gitstate.CheckoutMarkerRoot(cwd)
	if !ok {
		root = cwd
	}
	linked := p.Root != "" || p.CheckoutID != "" || p.Incarnation != ""
	var selected string
	if linked {
		if !filepath.IsAbs(p.Root) || p.CheckoutID == "" || p.Incarnation == "" {
			return ""
		}
		selected, err = filepath.EvalSymlinks(p.Root)
		if err != nil {
			return ""
		}
	}
	if selector, present := input.ToolInput["view"]; present {
		view, ok := selector.(map[string]any)
		if !ok {
			return ""
		}
		switch view["kind"] {
		case "auto":
			if view["checkout_id"] != nil || view["path"] != nil {
				return ""
			}
		case "worktree":
			id, path := mapString(view, "checkout_id"), mapString(view, "path")
			if !linked || (id == "" && path == "") || (id != "" && id != p.CheckoutID) {
				return ""
			}
			if path != "" {
				physical, err := filepath.EvalSymlinks(path)
				if err != nil || !filepath.IsAbs(path) || !pathWithinWorkspace(selected, physical) {
					return ""
				}
			}
			root = selected
		default:
			return ""
		}
	}
	if linked && selected != root {
		return ""
	}
	return root
}

// recordBatchEvidence is shared by adapters that have already paired a host
// call and its result. Only the original structured _meta object comes here:
// display text, graph status, receipts and previews are never evidence.
func recordBatchEvidence(input HookInput, evidence json.RawMessage) {
	if len(evidence) == 0 || len(evidence) > 512<<10 || !batchIdentity(input) {
		return
	}
	items := commitBatchItems(input.ToolName, input.ToolInput)
	if len(items) == 0 {
		return
	}
	version, _ := batchArgument(input.ToolInput, "commit_evidence")
	var proof batchProof
	if (version != "v1" && version != "v2") || json.Unmarshal(evidence, &proof) != nil ||
		proof.Version != version || proof.DiskStatus != "committed" || len(proof.TransactionID) > 200 ||
		strings.TrimSpace(proof.TransactionID) == "" || len(proof.Files) == 0 || len(proof.Files) > sessionWrittenPathsCap {
		return
	}
	if raw, ok := batchArgument(input.ToolInput, "transaction_id"); ok {
		id, valid := raw.(string)
		if !valid || (strings.TrimSpace(id) != "" && strings.TrimSpace(id) != proof.TransactionID) {
			return
		}
	}
	root := proof.checkout(input)
	if root == "" {
		return
	}
	verifier := batchVerifier{root: root, items: items, version: proof.Version, work: 64 << 20, masks: 64 << 10}
	seen := make(map[string]bool, len(proof.Files))
	var verified []verifiedBatchFile
	occurrences := 0
	for _, f := range proof.Files {
		occurrences += len(f.Replacements)
		if occurrences > 1024 {
			return
		}
		if f.Reason != "" || len(f.Replacements) == 0 {
			continue
		}
		f.Path = batchPhysicalPath(f.Path)
		if f.Path == "" {
			continue
		}
		if seen[f.Path] {
			return
		}
		seen[f.Path] = true
		if edits := verifier.verify(f); len(edits) > 0 {
			verified = append(verified, verifiedBatchFile{
				Path: f.Path, TransactionID: proof.TransactionID, AgentID: input.AgentID,
				BeforeSHA256: f.BeforeSHA256, AfterSHA256: f.AfterSHA256, Edits: edits,
			})
		}
	}
	if len(verified) == 0 || verifier.masks < 0 {
		return
	}
	updateSessionState(input.SessionID, func(st *sessionState) bool {
		return st.recordVerifiedBatch(verified)
	})
}

// Keep a contiguous history for hunk attribution. An intervening write that
// the server didn't verify breaks the chain, so its older ranges can no longer
// be placed in the new image. Work backwards from the newest known preimages.
func (st *sessionState) recordVerifiedBatch(files []verifiedBatchFile) bool {
	for _, saved := range st.VerifiedEdits {
		if saved.TransactionID == files[0].TransactionID {
			return false // a duplicate delivery cannot credit a different agent
		}
	}
	paths := make([]string, len(files))
	want := make(map[string]string, len(files))
	splices := 0
	for i, f := range files {
		paths[i] = f.Path
		want[f.Path] = f.BeforeSHA256
		splices += len(f.Edits)
	}

	// The ordinary path recorder stops at capacity. Reserve space first so a
	// long session can still report a new verified write. Never evict a path
	// that this same batch is about to update.
	excess := len(st.WrittenPaths) + len(files) - sessionWrittenPathsCap
	if excess > 0 {
		for _, path := range st.WrittenPaths {
			if _, incoming := want[path]; incoming {
				excess--
			}
		}
		if excess > 0 {
			st.WrittenPathsTruncated = true
			st.WrittenPaths = slices.DeleteFunc(st.WrittenPaths, func(path string) bool {
				if excess == 0 || want[path] != "" {
					return false
				}
				excess--
				delete(st.SubagentPaths, path)
				want[path] = "" // also retire its proof history below
				return true
			})
		}
	}

	history := st.VerifiedEdits
	first := len(history)
	for i := len(history) - 1; i >= 0; i-- {
		f := history[i]
		if digest, known := want[f.Path]; known && f.AfterSHA256 != digest {
			want[f.Path] = ""
			continue
		}
		splices += len(f.Edits)
		if len(history)-first+len(files) >= sessionWrittenPathsCap || splices > 4096 {
			st.WrittenPathsTruncated = true
			break
		}
		want[f.Path] = f.BeforeSHA256
		first--
		history[first] = f
	}
	st.VerifiedEdits = append(history[first:], files...)
	st.recordWrites(paths, strings.TrimSpace(files[0].AgentID) != "")
	return true
}
