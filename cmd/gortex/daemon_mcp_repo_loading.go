package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/pathkey"
)

// repoPendingAdmission is cwdReachableChecked's verdict for a cwd in a
// configured repository the registry does not hold yet. It travels as an
// error so the reachability signature stays (bool, error), but it is not a
// failure of the check: Dispatch unwraps it and answers the session with the
// repository's load state instead of treating the cwd as untracked.
type repoPendingAdmission struct {
	load               indexer.RepoLoad
	familyInstructions string
}

func (a *repoPendingAdmission) Error() string {
	return fmt.Sprintf("repository %s is %s", a.load.Root, a.load.State)
}

// pendingRepoRefusal decides one frame from a session whose repository is not
// registered yet. It returns the refusal to send, or nil to let the frame
// through to the server.
//
// While the repository is loading, the connection metadata, the repository
// list and the tools that explain or wait for the load answer; every
// graph-backed call, resource read and mutation gets repo_loading. Once the
// load has ended failed or missing, every tool call except the bootstrap tools
// and explain_view gets the non-retryable repo_unavailable with the reason; the
// daemon retries the load in the background, so no tracking change is needed.
func (d *mcpDispatcher) pendingRepoRefusal(sess *daemon.Session, frame []byte, pending *repoPendingAdmission) []byte {
	rec := pending.load
	method := peekFrameMethod(frame)
	if pending.familyInstructions != "" {
		if method == "tools/call" && !untrackedBootstrapCall(frame) {
			return familyDiscoveryError(requestCWD(sess, frame), frame, "family_pending")
		}
		return nil
	}
	if !rec.State.Loading() {
		if method == "tools/call" && !untrackedBootstrapCall(frame) {
			name, args := peekFrameToolCall(frame)
			legacy := name
			if d.srv != nil {
				legacy = d.srv.LegacyToolForCall(name, args)
			}
			if legacy == "explain_view" {
				return nil
			}
			return repoUnavailableError(sess, frame, rec)
		}
		return nil
	}
	switch {
	case method == "tools/call":
		name, args := peekFrameToolCall(frame)
		legacy := name
		if d.srv != nil {
			legacy = d.srv.LegacyToolForCall(name, args)
		}
		switch {
		case legacy == "index_health":
			return d.loadingIndexHealth(frame, rec)
		case legacy == "list_repos":
			return loadingRepoList(frame, rec)
		case loadingAdmittedTool(legacy):
			if rec.State == indexer.RepoLoadIdentityPending && (legacy == "track_repository" || legacy == "index_repository") {
				return d.repoLoadingError(sess, frame, rec)
			}
			return nil
		default:
			return d.repoLoadingError(sess, frame, rec)
		}
	case loadingMetadataMethod(method):
		return nil
	default:
		return d.repoLoadingError(sess, frame, rec)
	}
}

// bulkQueryRefusal runs after workspace routing so a local bulk load cannot
// block a remote server. Lower facade calls through the execution registry;
// checkout-family admission must not bypass this physical-store constraint.
func (d *mcpDispatcher) bulkQueryRefusal(ctx context.Context, sess *daemon.Session, frame []byte) []byte {
	if !d.srv.BulkQueryIndexesUnavailable() || peekFrameMethod(frame) != "tools/call" {
		return nil
	}
	name, args := peekFrameToolCall(frame)
	if !d.srv.IsToolEnabledForSession(ctx, name) {
		return nil
	}
	if d.srv.BulkQueryBlocked(name, args) {
		return jsonRPCErrorFrame(frame, "query indexes are being restored after bulk loading", map[string]any{
			"error_code": string(gortexmcp.ErrCodeRepoLoading), "retryable": true,
			"phase": "bulk_load", "path": requestCWD(sess, frame),
			"suggestion": "Retry shortly in this session. Query indexes are being built or repaired; no reconnect or tracking change is needed.",
		})
	}
	return nil
}

// loadingAdmittedTool names the implementation tools a loading session may
// call. They read no repository graph: the static catalog, the readiness
// subscriptions, explain_view, which reports the load itself, and
// track/index, whose handlers answer already_configured for a repository that
// is still loading. graph_stats is not here: it reads
// the store and can block behind warmup, which is the wait it would report on.
func loadingAdmittedTool(legacy string) bool {
	switch legacy {
	case "capabilities", "tools_search", "track_repository", "index_repository", "explain_view":
		return true
	}
	return strings.HasPrefix(legacy, "subscribe_") || strings.HasPrefix(legacy, "unsubscribe_")
}

// loadingMetadataMethod is the connection metadata a loading session keeps:
// the handshake, the catalog listings and liveness. None of it reads a graph.
func loadingMetadataMethod(method string) bool {
	switch method {
	case "resources/list", "resources/templates/list", "prompts/list":
		return true
	}
	return checkoutAdmissionMetadataMethod(method)
}

// peekFrameToolCall returns the tool name and arguments of a tools/call frame.
func peekFrameToolCall(frame []byte) (string, map[string]any) {
	var peek struct {
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &peek) != nil {
		return "", nil
	}
	return peek.Params.Name, peek.Params.Arguments
}

// repoLoadingError is the refusal for a graph-backed frame from a loading
// session. Retryable, with progress, and it never suggests tracking.
func (d *mcpDispatcher) repoLoadingError(sess *daemon.Session, inbound []byte, rec indexer.RepoLoad) []byte {
	if rec.State == indexer.RepoLoadIdentityPending {
		reason, phase, suggestion := "identity_pending", "identity_resolution", gortexmcp.ServerInstructionsIdentityPending()
		if rec.Reason == "scope_binding_pending" {
			reason, phase, suggestion = rec.Reason, "scope_binding", gortexmcp.ServerInstructionsScopeBindingPending()
		}
		return jsonRPCErrorFrame(inbound, "graph admission is pending", map[string]any{
			"error_code": string(gortexmcp.ErrCodeRepoLoading), "retryable": true, "path": requestCWD(sess, inbound),
			"state": reason, "reason": reason, "phase": phase, "percent": 0,
			"suggestion": suggestion,
		})
	}
	label := rec.Label()
	// A whole-repo re-track names this repository's own rebuild and how far
	// along it is, not warmup's daemon-wide progress.
	if stage, done, total, percent, ok := rec.RebuildProgress(); ok {
		return jsonRPCErrorFrame(inbound, fmt.Sprintf("repository rebuilding: %s (%s, %d%%)", label, stage, percent), map[string]any{
			"error_code":  string(gortexmcp.ErrCodeRepoRebuilding),
			"retryable":   true,
			"path":        requestCWD(sess, inbound),
			"repo":        rec.Prefix,
			"repo_path":   rec.Root,
			"state":       string(rec.State),
			"phase":       stage,
			"percent":     percent,
			"files_done":  done,
			"files_total": total,
			"suggestion":  gortexmcp.RepoRebuildingSuggestion(label),
		})
	}
	phase, percent := "starting", 0
	if d.srv != nil {
		phase, percent = d.srv.WarmupProgress()
	}
	return jsonRPCErrorFrame(inbound, fmt.Sprintf("repository loading: %s (%s, %d%%)", label, phase, percent), map[string]any{
		"error_code": string(gortexmcp.ErrCodeRepoLoading),
		"retryable":  true,
		"path":       requestCWD(sess, inbound),
		"repo":       rec.Prefix,
		"repo_path":  rec.Root,
		"state":      string(rec.State),
		"phase":      phase,
		"percent":    percent,
		"suggestion": gortexmcp.RepoLoadingSuggestion(label),
	})
}

// repoUnavailableError is the refusal for a session whose configured
// repository's load ended without registering it.
func repoUnavailableError(sess *daemon.Session, inbound []byte, rec indexer.RepoLoad) []byte {
	if rec.ErrorCode == daemon.ErrPrefixCollision {
		return jsonRPCErrorFrame(inbound, "repository prefix collision: "+rec.Reason, map[string]any{
			"error_code": daemon.ErrPrefixCollision, "retryable": false,
			"path": requestCWD(sess, inbound), "repo_path": rec.Root, "prefix": rec.Prefix,
			"owner_path": rec.OwnerPath, "owner_state": rec.OwnerState,
			"suggestion": gortexmcp.PrefixCollisionSuggestion(rec),
		})
	}
	return jsonRPCErrorFrame(inbound, fmt.Sprintf("repository unavailable: %s (%s: %s)", rec.Label(), rec.State, rec.Reason), map[string]any{
		"error_code":  string(gortexmcp.ErrCodeRepoUnavailable),
		"retryable":   false,
		"path":        requestCWD(sess, inbound),
		"repo":        rec.Prefix,
		"repo_path":   rec.Root,
		"state":       string(rec.State),
		"reason":      rec.Reason,
		"load_state":  string(rec.State),
		"load_reason": rec.Reason,
		"suggestion":  gortexmcp.RepoUnavailableSuggestion(rec),
	})
}

// loadingIndexHealth answers index_health for a loading session from the load
// record alone. The daemon-wide health snapshot names every repository; an
// unbound session must see only its own, so the answer is built here rather
// than filtered out of that snapshot.
func (d *mcpDispatcher) loadingIndexHealth(inbound []byte, rec indexer.RepoLoad) []byte {
	phase, percent := "starting", 0
	if d.srv != nil {
		phase, percent = d.srv.WarmupProgress()
	}
	message := gortexmcp.ServerInstructionsIdentityPending()
	reason := ""
	if rec.State == indexer.RepoLoadIdentityPending {
		phase, percent, reason = "identity_resolution", 0, "identity_pending"
		if rec.Reason == "scope_binding_pending" {
			phase, reason, message = "scope_binding", rec.Reason, gortexmcp.ServerInstructionsScopeBindingPending()
		}
	} else if stage, _, _, rebuildPercent, ok := rec.RebuildProgress(); ok {
		phase, percent, message = stage, rebuildPercent, gortexmcp.RepoRebuildingSuggestion(rec.Label())
	} else {
		message = gortexmcp.RepoLoadingSuggestion(rec.Label())
	}
	return loadingIndexHealthFrame(inbound, rec, phase, percent, message, reason)
}

func loadingIndexHealthFrame(inbound []byte, rec indexer.RepoLoad, phase string, percent int, message, reason string) []byte {
	return jsonRPCTextFrame(inbound, map[string]any{
		"status": "loading", "phase": phase, "percent": percent, "repos": loadingRepoEntries(rec), "message": message, "reason": reason,
	})
}

// loadingRepoList answers list_repos for a loading session. Like
// loadingIndexHealth it reads the load record alone: the session has no
// workspace yet, so it sees its own repository and no other.
func loadingRepoList(inbound []byte, rec indexer.RepoLoad) []byte {
	names, loading := []string{}, loadingRepoEntries(rec)
	if len(loading) > 0 {
		names = append(names, rec.Label())
	}
	return jsonRPCTextFrame(inbound, map[string]any{"mode": "loading", "repos": names, "loading": loading})
}

// loadingRepoEntries is the one repository a loading session may see, with its
// load state, or nothing while the repository's identity is pending.
func loadingRepoEntries(rec indexer.RepoLoad) []map[string]any {
	if rec.Root == "" || rec.State == indexer.RepoLoadIdentityPending {
		return []map[string]any{}
	}
	entry := map[string]any{"repo": rec.Prefix, "path": rec.Root, "state": string(rec.State), "since": rec.Since}
	if stage, done, total, percent, ok := rec.RebuildProgress(); ok {
		entry["phase"], entry["percent"], entry["files_done"], entry["files_total"] = stage, percent, done, total
	}
	return []map[string]any{entry}
}

// jsonRPCTextFrame builds a tool result paired to inbound's id, with payload
// as its JSON text.
func jsonRPCTextFrame(inbound []byte, payload map[string]any) []byte {
	text, _ := json.Marshal(payload)
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(inbound, &req)
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(text)}},
		},
	})
	return out
}

// jsonRPCErrorFrame builds a -32000 server error paired to inbound's id.
func jsonRPCErrorFrame(inbound []byte, message string, data map[string]any) []byte {
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(inbound, &req)
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"error": map[string]any{
			"code":    -32000,
			"message": message,
			"data":    data,
		},
	})
	return out
}

// notePendingRepoSession remembers a session whose initialize the server
// answered with loading instructions (stateAwareInstructions decides the
// instructions from the same load state this gate reads), so the session is
// told once its repository is ready.
func (d *mcpDispatcher) notePendingRepoSession(sess *daemon.Session, method string, rec indexer.RepoLoad) {
	if (method != "initialize" && method != "server/discover") || !rec.State.Loading() || sess == nil || sess.ID == "" {
		return
	}
	d.loadingSessions.Store(sess.ID, rec)
}

// notifyRepoReady tells every session whose initialize reported rec as loading
// that it is ready now. Each session is told once.
func (d *mcpDispatcher) notifyRepoReady(rec indexer.RepoLoad) {
	if d == nil || d.srv == nil {
		return
	}
	message := fmt.Sprintf("Gortex finished loading %s; graph tools answer for it now in this session, no reconnect needed.", rec.Label())
	d.loadingSessions.Range(func(key, value any) bool {
		told, _ := value.(indexer.RepoLoad)
		if !pathkey.EqualPaths(told.Root, rec.Root) {
			return true
		}
		d.loadingSessions.Delete(key)
		if id, _ := key.(string); id != "" {
			d.srv.NotifySessionMessage(id, "info", message)
		}
		return true
	})
}
