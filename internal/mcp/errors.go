package mcp

import (
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
)

// Structured MCP error responses.
//
// MCP tool handlers historically returned errors as text content with
// no machine-readable code, leaving agents to regex-parse English
// strings to decide whether to retry, reauth, or surface to the user.
// Iteration 1 introduces a small set of stable error codes for the
// failure modes the workspace boundary checks introduce, plus the
// multi-server routing that can fail in distinct ways the agent
// should react to differently.
//
// The codes live here (one place to grep) so cross-package code that
// surfaces MCP errors can refer to a single canonical list. The
// payload is JSON-encoded into a TextContent block so existing
// transports keep working — the `is_error` flag on CallToolResult
// signals the structured shape, and a leading `{"error_code": ...}`
// is what a smart client decodes.

// ErrorCode is the stable identifier surfaced under
// `error_code` in tool error payloads. Adding new codes is OK; renaming
// or removing an existing one is a wire-contract break.
type ErrorCode string

const (
	// ErrCodeWorkspaceUnknown — the requested workspace doesn't
	// exist on this server. Routing guidance: the daemon should fall
	// back to the "default" server, surface a hint to the user, or
	// fail.
	ErrCodeWorkspaceUnknown ErrorCode = "workspace_unknown"

	// ErrCodeProjectUnknown — workspace exists but the requested
	// project slug doesn't (e.g. monorepo missing the named project).
	ErrCodeProjectUnknown ErrorCode = "project_unknown"

	// ErrCodeRepoNotTracked — the cwd wasn't found in any tracked
	// repo's root tree. Used by the daemon's MCP front-door.
	ErrCodeRepoNotTracked ErrorCode = "repo_not_tracked"

	// ErrCodeRepoLoading — the cwd belongs to a configured repository the
	// daemon has not finished loading since it started. Retryable: tools
	// start working in place once the repository registers, with no
	// reconnect and no change to tracking configuration.
	ErrCodeRepoLoading ErrorCode = "repo_loading"

	// ErrCodeRepoRebuilding — the cwd belongs to a configured repository
	// whose warmup is running a whole-repo re-track: its files were evicted
	// and are being parsed again. Retryable, with that repository's own
	// phase and percent; tools start working in place once the rebuild
	// publishes. Re-tracking would only restart the rebuild.
	ErrCodeRepoRebuilding ErrorCode = "repo_rebuilding"

	// ErrCodeStoreBusy reports transient SQLite contention on a symbol search.
	ErrCodeStoreBusy ErrorCode = "store_busy"

	// ErrCodeRepoUnavailable — the cwd belongs to a configured repository
	// whose load after a start ended without registering it (a failed
	// index, a taken prefix) or whose path is gone. Not retryable as is;
	// the error's reason names what to repair.
	ErrCodeRepoUnavailable ErrorCode = "repo_unavailable"
	// ErrCodePrefixCollision names an already-owned repository namespace.
	ErrCodePrefixCollision ErrorCode = "prefix_collision"

	// ErrCodeNotGitRepository — a diff root is not inside a git work tree, so
	// `change detect` has nothing to diff against. Not retriable with the same
	// call: `change ranges` reads the graph and answers where git cannot.
	ErrCodeNotGitRepository ErrorCode = "not_a_git_repository"

	// ErrCodeSymbolNotFound — the requested symbol id is not in the
	// index. Recoverable: the agent can search for it instead.
	ErrCodeSymbolNotFound ErrorCode = "symbol_not_found"

	// ErrCodeSymbolNotIndexed — the symbol's file exists and is in scope but
	// carries no indexed symbols, so semantic rename cannot see it.
	ErrCodeSymbolNotIndexed ErrorCode = "symbol_not_indexed"

	// ErrCodeSymbolEditPending reports that a prior edit's publication prevents
	// resolving the current edit's target. The current edit has not written.
	ErrCodeSymbolEditPending ErrorCode = "symbol_edit_pending"

	// ErrCodeFileLockBusy reports that an exclusive file lock is held past half
	// its max hold budget. The call did not write and can be retried shortly.
	ErrCodeFileLockBusy ErrorCode = "file_lock_busy"

	// ErrCodeFileNotIndexed — no symbols are indexed for the requested
	// file (new / ignored / unsupported language). Recoverable.
	ErrCodeFileNotIndexed ErrorCode = "file_not_indexed"

	// ErrCodeRouteUnresolved — the multi-server router couldn't
	// pick a server for the request (no servers.toml entry covers
	// the workspace, no roster claims it, no default). Retriable
	// after the user adjusts servers.toml.
	ErrCodeRouteUnresolved ErrorCode = "route_unresolved"

	// ErrCodeProxyUpstream — the router proxied to a remote server
	// and the upstream returned a non-2xx. error.data carries
	// `upstream_status` and `upstream_body` for debugging.
	ErrCodeProxyUpstream ErrorCode = "proxy_upstream"

	// ErrCodeOverlayDrift — an overlay push carried a BaseSHA that
	// disagrees with the file's current on-disk SHA. The client
	// should re-read the file and resubmit a fresh overlay.
	ErrCodeOverlayDrift ErrorCode = "overlay_drift"

	// ErrCodeOverlaySessionUnknown — the overlay session ID isn't
	// registered (expired, dropped, or never existed).
	ErrCodeOverlaySessionUnknown ErrorCode = "overlay_session_unknown"

	// ErrCodeOverlayCohortRequiresSession — the request named an
	// overlay cohort (X-Gortex-Overlay-Session) without a real MCP
	// session id to own it. Cohorts live under their session; send
	// Mcp-Session-Id (or ?session_id=) with the header.
	ErrCodeOverlayCohortRequiresSession ErrorCode = "overlay_cohort_requires_session"

	// ErrCodeOverlayCohortSessionUnknown — the request named an overlay
	// cohort under a session id the server does not know (never minted,
	// expired, or ended). The request is refused and no session is
	// created; open a new MCP session and retry with its id.
	ErrCodeOverlayCohortSessionUnknown ErrorCode = "overlay_cohort_session_unknown"

	// ErrCodeOverlayCohortInvalid — the X-Gortex-Overlay-Session cohort
	// name is not 1-64 letters, digits, ".", "_" or "-" starting with a
	// letter or digit. In particular it may not contain "/", which
	// separates a session id from its cohorts.
	ErrCodeOverlayCohortInvalid ErrorCode = "overlay_cohort_invalid"

	// ErrCodeInvalidArgument — the tool args failed validation.
	// Generic catch-all so per-tool handlers don't have to invent
	// their own code for "you passed nonsense".
	ErrCodeInvalidArgument ErrorCode = "invalid_argument"

	// ErrCodeBudgetTooSmall — max_bytes or max_tokens cannot hold the part of
	// an answer that must not be cut. The error data carries the size needed.
	ErrCodeBudgetTooSmall ErrorCode = "budget_too_small"

	// ErrCodeToolBlockedByMode — the call was refused because the
	// session's runtime mode forbids it (an editing tool while the
	// session is in planning mode). Switch with set_planning_mode.
	ErrCodeToolBlockedByMode ErrorCode = "tool_blocked_by_mode"

	// ErrCodeToolOutOfPhase — an active workflow does not allow this
	// tool in the current phase. The error data carries the current
	// phase and the allowed-tool list.
	ErrCodeToolOutOfPhase ErrorCode = "tool_out_of_phase"

	// ErrCodeLocalizationComplete — an explicit localization-only request
	// already produced its terminal evidence. The caller must respond, or make
	// the one exact read named by data.completion when that state is returned.
	ErrCodeLocalizationComplete ErrorCode = "localization_complete"

	// ErrCodeLocalizationTerminal — a localization contract is already in its
	// terminal answer_ready state. The original successful response contains
	// the evidence; retrying navigation cannot add evidence and is not
	// retriable. This is distinct from LocalizationComplete, which also covers
	// non-terminal refinement and in-flight states.
	ErrCodeLocalizationTerminal ErrorCode = "localization_terminal"

	// These two read-only refusals explicitly permit a fresh client request.
	// Neither makes the refused selection or its first response correct.
	ErrCodeProjectionSuperseded ErrorCode = "projection_superseded"
	ErrCodeFileViewPending      ErrorCode = "file_view_pending"
)

// StructuredError is the JSON shape encoded into the TextContent
// block of an MCP error. Smart clients parse the leading `{` to read
// it; older clients see the human-readable Message field as a
// fallback.
type StructuredError struct {
	ErrorCode ErrorCode      `json:"error_code"`
	Message   string         `json:"message"`
	Retriable bool           `json:"retriable,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

// RepoNotTrackedError returns the canonical refusal for a client-reported cwd
// that is outside every tracked repository. Keeping the human-readable message
// and recovery fields here lets MCP and REST expose the same contract while
// retaining their transport-specific envelopes.
func RepoNotTrackedError(cwd string) StructuredError {
	const recovery = "Use `gortex repos` to list tracked repositories, then reconnect MCP with its working directory inside the intended repository."
	return StructuredError{
		ErrorCode: ErrCodeRepoNotTracked,
		Message:   fmt.Sprintf("repository not tracked: %s. %s", cwd, recovery),
		Data: map[string]any{
			"path":       cwd,
			"suggestion": fmt.Sprintf("%s Alternatively, run `gortex track %s` to include this repo in the shared graph.", recovery, cwd),
		},
	}
}

// NewStructuredErrorResult returns a CallToolResult whose IsError is
// true and whose single TextContent block is the JSON form of err.
// Use this from any MCP handler that wants to surface a typed
// failure instead of a free-form string.
func NewStructuredErrorResult(err StructuredError) *mcp.CallToolResult {
	return newStructuredErrorResult(err, false)
}

// newStructuredErrorResult preserves the exported constructor's historical
// wire shape while allowing protocol contracts that require an explicit
// retriable boolean to opt in locally.
func newStructuredErrorResult(err StructuredError, explicitRetriable bool) *mcp.CallToolResult {
	if err.ErrorCode == "" {
		err.ErrorCode = ErrCodeInvalidArgument
	}
	if err.Message == "" {
		err.Message = string(err.ErrorCode)
	}
	var (
		body []byte
		mErr error
	)
	if explicitRetriable {
		body, mErr = json.Marshal(struct {
			ErrorCode ErrorCode      `json:"error_code"`
			Message   string         `json:"message"`
			Retriable bool           `json:"retriable"`
			Data      map[string]any `json:"data,omitempty"`
		}{
			ErrorCode: err.ErrorCode,
			Message:   err.Message,
			Retriable: err.Retriable,
			Data:      err.Data,
		})
	} else {
		body, mErr = json.Marshal(err)
	}
	if mErr != nil {
		// Fallback to plain text — never let a marshal failure mask
		// the actual error.
		return mcp.NewToolResultError(fmt.Sprintf("%s: %s", err.ErrorCode, err.Message))
	}
	res := mcp.NewToolResultError(string(body))
	res.IsError = true
	return res
}
