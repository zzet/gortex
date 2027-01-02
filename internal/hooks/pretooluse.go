// Package hooks provides Claude Code hook handlers for Gortex.
package hooks

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/toolref"
)

// HookInput is the JSON structure Claude Code sends to PreToolUse hooks via stdin.
type HookInput struct {
	HookEventName string         `json:"hook_event_name"`
	ToolName      string         `json:"tool_name"`
	ToolInput     map[string]any `json:"tool_input"`
	ToolUseID     string         `json:"tool_use_id"`
	CWD           string         `json:"cwd"`
	// SessionID identifies the Claude Code session. Used to key the
	// per-session state store (consult-unlock marker, nudge streak).
	SessionID string `json:"session_id"`
	// PromptID is accepted when a host supplies it. Current Claude Code hook
	// schemas guarantee tool_use_id instead, so terminal state primarily uses
	// the per-turn token correlated through that field.
	PromptID string `json:"prompt_id"`
	// AgentID is present inside subagents and isolates their terminal state from
	// the parent agent sharing the same Claude session.
	AgentID string `json:"agent_id"`
	// PermissionMode is the host's active permission posture
	// ("default" / "acceptEdits" / "plan" / "bypassPermissions" / "auto" / "dontAsk").
	// Drives the auto-approve branch for Gortex's own MCP tools and
	// updatedInput rewrite normalization.
	PermissionMode string `json:"permission_mode"`
}

// HookOutput is the JSON structure the hook writes to stdout.
type HookOutput struct {
	Decision           string              `json:"decision,omitempty"`
	Reason             string              `json:"reason,omitempty"`
	Continue           *bool               `json:"continue,omitempty"`
	StopReason         string              `json:"stopReason,omitempty"`
	SystemMessage      string              `json:"systemMessage,omitempty"`
	HookSpecificOutput *HookSpecificOutput `json:"hookSpecificOutput,omitempty"`
}

// HookSpecificOutput carries the permission decision and/or additional context.
type HookSpecificOutput struct {
	HookEventName            string         `json:"hookEventName"`
	AdditionalContext        string         `json:"additionalContext,omitempty"`
	PermissionDecision       string         `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string         `json:"permissionDecisionReason,omitempty"`
	UpdatedInput             map[string]any `json:"updatedInput,omitempty"`
}

// enrichResult separates hard refusals from context for permitted calls.
type enrichResult struct {
	context string
	deny    bool
	reason  string
	// Only enrich and unlocked consult turn a denial into this advisory.
	// Unlike context, it stays silent below the adaptive-nudge threshold.
	onDowngrade string
	// Explicit checkout refusal must leave the native path open even when
	// nudge would otherwise turn an advisory into a periodic deny.
	readOnlyAllowance bool
}

// gortexMCPToolPrefix is the namespace Claude Code gives Gortex's own
// MCP tools (server name "gortex"). A tool call whose name starts with
// this prefix is a graph query — the in-process hook sees it like any
// other tool call, which is what lets the consult-unlock handshake and
// the adaptive-nudge streak reset work without an external signal.
const gortexMCPToolPrefix = "mcp__gortex__"

// runPreToolUse is the bytes-accepting helper the generic Run dispatcher
// and the Codex bridge share. In ModeEnrich the deny branch is downgraded
// to an additionalContext message — the agent is informed about the graph
// alternative but the original call still runs and PostToolUse can layer
// graph context on the actual output.
func runPreToolUse(data []byte, gortexPort int, mode Mode) {
	runPreToolUseForHost(data, gortexPort, mode, preToolUseClaude)
}

func runPreToolUseForHost(data []byte, gortexPort int, mode Mode, host preToolUseHost) {
	started := time.Now()
	var input HookInput
	if err := json.Unmarshal(data, &input); err != nil {
		return
	}

	if input.HookEventName != "PreToolUse" {
		return
	}

	// Terminal enforcement is deliberately the first policy branch. It is a
	// local marker lookup, so it neither waits for the daemon nor gets bypassed
	// by permissive permission modes. A new user prompt clears the marker.
	if enforceLocalizationTerminalPreToolUse(input, started) {
		return
	}
	terminalTurn, terminalTurnReady := currentLocalizationTurnState(input.SessionID, input.PromptID, input.AgentID, input.CWD)
	terminalIdentity := terminalTurn.Identity
	localizationAuthToken := ""
	if terminalTurnReady {
		// Correlate the current turn with this exact tool invocation. The nonce is
		// injected into the MCP request, then the server publishes a one-shot
		// answer_ready receipt under it immediately before returning. PostToolUse
		// consumes both the snapshot and receipt, so stripped response metadata,
		// delayed events, and visible JSON cannot arm terminal state.
		if authToken, snapshotReady := snapshotLocalizationToolUseWithAuth(input, terminalIdentity); snapshotReady {
			localizationAuthToken = authToken
		}
	}
	updatedInput := localizationPreToolUpdatedInput(input, localizationAuthToken, terminalTurn.ProblemStatement)

	// Record what this call is about to rewrite, so a Stop-hook briefing can
	// tell this session's edits apart from a sibling session's on a shared
	// checkout. Placed here deliberately: after the terminal deny above (a
	// refused call is never credited) but ahead of both gates below, because
	// MultiEdit / NotebookEdit are outside preToolUsePolicyTools and every
	// Gortex MCP write short-circuits at the auto-approve branch under a
	// permissive permission mode. It is deferred so a write the policy below
	// refuses is not credited either. For a tool that writes nothing this
	// returns before touching disk, so the no-op contract below still holds.
	refused := false
	if host == preToolUseClaude && isBatchTool(input.ToolName, input.ToolInput) {
		updatedInput = prepareHookBatch("claude", input)
		if updatedInput != nil {
			host = preToolUseClaudeBatch
		}
	} else {
		defer func() {
			if !refused {
				recordSessionWriteTargets(input)
			}
		}()
	}

	// The installed matcher is deliberately broad so terminal state can stop
	// any tool. With no marker, tools outside the historical access-policy
	// matcher must be an immediate no-op: no daemon probe, classification,
	// enrichment, or telemetry I/O beyond the write-target record above.
	if !mode.governsTool(input.ToolName) {
		return
	}

	daemonUp := daemonReachableFn()
	emitted := false
	defer func() {
		logHookEffectiveness("PreToolUse", emitted, daemonUp, hookAlternationSegmentCount(input), time.Since(started))
	}()

	isGortexMCP := isGortexMCPToolName(input.ToolName)
	if isGortexMCP {
		markGortexMCPSeen(input.SessionID)
	}

	// Auto-approve: under a permissive permission mode the host has
	// already granted blanket approval, so Gortex's own MCP tools
	// should ride along with it. This branch is independent of Mode —
	// it fires in any posture — and runs before the per-tool enrich
	// switch and the other modes' logic so a gortex tool is never
	// processed further.
	if isGortexMCP && isPermissivePermissionMode(input.PermissionMode) {
		// Returning early skips the consult-unlock branch below, so record
		// the marker here or fallback reads would stay locked all session.
		if mode == ModeConsultUnlock {
			markGraphConsulted(input.SessionID)
		}
		hso := &HookSpecificOutput{
			HookEventName:            "PreToolUse",
			PermissionDecision:       "allow",
			PermissionDecisionReason: "[Gortex] auto-approved: Gortex MCP graph tool under a permissive permission mode.",
		}
		// The read-discipline nudge still rides along as soft context —
		// a permissive permission mode means low friction, not "stop
		// reminding me my full-body read is expensive". Never a hard
		// deny here: auto-approve has already promised to allow the call.
		// Skipped during a daemon outage: coaching the shape of a call
		// that is about to fail on transport is noise (#486).
		if daemonUp {
			if adv := gortexReadNudge(input.ToolName, input.ToolInput); adv != "" {
				hso.AdditionalContext = adv
			}
		}
		if updatedInput != nil {
			hso.UpdatedInput = updatedInput
		}
		emitted = hso.AdditionalContext != "" || hso.PermissionDecisionReason != ""
		emitPreToolUseForHost(host, input.PermissionMode, HookOutput{HookSpecificOutput: hso})
		return
	}

	// Consult-unlock handshake: any Gortex MCP tool call records that
	// the agent has consulted the graph this session. The hook sees the
	// MCP call in-process, so the marker is fully self-contained. The
	// call itself is a no-op pass-through — nothing to enrich.
	if mode == ModeConsultUnlock && isGortexMCP {
		markGraphConsulted(input.SessionID)
		if updatedInput != nil {
			emitPreToolUseForHost(host, input.PermissionMode, HookOutput{HookSpecificOutput: &HookSpecificOutput{
				HookEventName: "PreToolUse",
				UpdatedInput:  updatedInput,
			}})
		}
		return
	}

	// Daemon outage: per-call enforcement stands down (#486). Every deny and
	// advisory the enrichment below can produce mandates Gortex MCP tools;
	// while the daemon cannot serve them that guidance deadlocks the agent —
	// instructed to use tools that cannot answer and flagged for using the
	// tools that can. Degrade the way the SessionStart briefing does
	// (rule-only enforcement): stay quiet per call, surface one notice per
	// session so a mid-session outage is explained, and keep the
	// localization input passthrough intact. The terminal deny above stays
	// live on purpose — it is daemon-independent and carries its own answer.
	if !daemonUp {
		hso := &HookSpecificOutput{HookEventName: "PreToolUse"}
		if updatedInput != nil {
			hso.UpdatedInput = updatedInput
		}
		if hookCallTargetsTrackedRepo(input.ToolName, input.ToolInput, input.CWD) {
			hso.AdditionalContext = daemonDownNoticeOnce(input.SessionID)
		}
		if hso.AdditionalContext == "" && hso.UpdatedInput == nil {
			return
		}
		emitted = hso.AdditionalContext != ""
		emitPreToolUseForHost(host, input.PermissionMode, HookOutput{HookSpecificOutput: hso})
		return
	}

	result := mode.evaluateToolCall(input, isGortexMCP, gortexPort)

	if result.context == "" && !result.deny {
		if updatedInput != nil {
			emitPreToolUseForHost(host, input.PermissionMode, HookOutput{HookSpecificOutput: &HookSpecificOutput{
				HookEventName: "PreToolUse",
				UpdatedInput:  updatedInput,
			}})
		}
		return
	}

	// Tools-absent stand-down (#2405): a session that likely started before
	// Gortex was installed has no MCP tools registered, so the redirect names
	// tools it cannot call. The stand-down requires the daemon's positive
	// report that no agent MCP session is registered for this workspace (or a
	// cached one), not mere absence of an observed call — a normal session
	// that simply has not called a Gortex tool yet keeps full enforcement.
	// Stand down instead of hard-denying its native file and search tools,
	// mirroring the daemon-outage branch.
	if result.deny && nativeFileTool(input.ToolName) &&
		input.SessionID != "" && sessionToolsAbsent(input.SessionID, input.CWD) {
		hso := &HookSpecificOutput{HookEventName: "PreToolUse"}
		if notice := toolsAbsentNoticeOnce(input.SessionID); notice != "" {
			hso.AdditionalContext = notice
		}
		if hso.AdditionalContext == "" && updatedInput == nil {
			return
		}
		if updatedInput != nil {
			hso.UpdatedInput = updatedInput
		}
		emitted = true
		emitPreToolUseForHost(host, input.PermissionMode, HookOutput{HookSpecificOutput: hso})
		return
	}

	output := HookOutput{
		HookSpecificOutput: &HookSpecificOutput{
			HookEventName: "PreToolUse",
		},
	}
	if updatedInput != nil {
		output.HookSpecificOutput.UpdatedInput = updatedInput
	}

	if result.deny {
		refused = true
		output.HookSpecificOutput.PermissionDecision = "deny"
		output.HookSpecificOutput.PermissionDecisionReason = result.reason
	} else {
		output.HookSpecificOutput.AdditionalContext = result.context
	}

	emitted = true
	emitPreToolUseForHost(host, input.PermissionMode, output)
}

// enforceLocalizationTerminalPreToolUse applies only the local terminal
// contract and reports whether it emitted a deny. Keeping this seam separate
// lets hosts with specialized per-tool behavior (notably Codex) enforce the
// same all-tool terminal policy before dispatching to those handlers.
func enforceLocalizationTerminalPreToolUse(input HookInput, started time.Time) bool {
	terminalTurn, ready := currentLocalizationTurnState(input.SessionID, input.PromptID, input.AgentID, input.CWD)
	if !ready {
		return false
	}
	marker, marked := localizationTerminalMarkerFor(terminalTurn.Identity)
	if !marked || localizationContinuationRequested(input) {
		return false
	}

	reason := ""
	switch {
	case !marker.Advisory:
		reason = localizationTerminalDenyReason
	case localizationNavigationTool(input.ToolName):
		reason = localizationAdvisoryDenyReason
	case localizationRedirectedHostTool(input.ToolName):
		// Left to the access policy this deny becomes "call a Gortex graph
		// tool instead", and the navigation branch then refuses that call.
		reason = localizationAdvisoryDenyReason
	}
	if reason == "" {
		return false
	}
	if answer := strings.TrimSpace(marker.FinalResponse); answer != "" {
		reason += "\n\n" + answer
	}
	emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
		HookEventName:            "PreToolUse",
		PermissionDecision:       "deny",
		PermissionDecisionReason: reason,
	}})
	localizationTerminalTelemetry("denied", true, started)
	return true
}

func hookAlternationSegmentCount(input HookInput) int {
	var pattern string
	switch input.ToolName {
	case "Grep":
		pattern, _ = input.ToolInput["pattern"].(string)
	case "Bash":
		command, _ := input.ToolInput["command"].(string)
		classification := classifyBashCommand(command)
		if classification.Action == BashActionGrepLike || classification.Action == BashActionFindName {
			pattern = classification.Pattern
		}
	}
	if pattern == "" || !strings.Contains(pattern, "|") {
		return 0
	}
	return len(splitAlternation(pattern))
}

// applyMode adjusts a raw enrich result according to the active posture.
// Shared by the Claude Code PreToolUse handler (runPreToolUse) and the Pi
// bridge (RunPi) so the deny / enrich / consult-unlock / nudge semantics
// stay identical across agents. Modes are mutually exclusive — only one
// branch ever fires for a given mode.
//
//   - ModeDeny (default): result passes through unchanged — a deny stays a
//     hard deny.
//   - ModeEnrich: a deny is downgraded to soft additionalContext so the
//     original call still runs.
//   - ModeConsultUnlock: a deny stays hard until the agent has queried the
//     graph once this session, then downgrades to soft context.
//   - ModeAdaptiveNudge: per-call denial is replaced with a single
//     soft-deny per burst of non-symbolic fallback calls.
func applyMode(input HookInput, isGortexMCP bool, mode Mode, result enrichResult) enrichResult {
	if result.readOnlyAllowance {
		return result
	}
	switch mode {
	case ModeEnrich:
		if result.deny {
			return enrichResult{context: downgradeReason(result)}
		}
	case ModeConsultUnlock:
		if result.deny {
			if loadSessionState(input.SessionID).GraphConsulted {
				return enrichResult{context: downgradeReason(result)}
			}
			result.reason = consultUnlockReason(result.reason)
		}
	case ModeAdaptiveNudge:
		return adaptiveNudge(input, isGortexMCP, result)
	}
	return result
}

// markGraphConsulted flips the per-session consult-unlock marker idempotently; a blank session id is a no-op.
func markGraphConsulted(sessionID string) {
	if sessionID == "" {
		return
	}
	// The marker is never cleared, so once it is set no lock is needed.
	if loadSessionState(sessionID).GraphConsulted {
		return
	}
	updateSessionState(sessionID, func(st *sessionState) bool {
		if st.GraphConsulted {
			return false
		}
		st.GraphConsulted = true
		return true
	})
}

type preToolUseHost uint8

const (
	preToolUseClaude preToolUseHost = iota
	preToolUseCodex
	preToolUseClaudeBatch // evidence only; keep Claude's ordinary permission flow
)

// normalizePreToolUseOutput applies the host-specific rewrite contract without
// broadening the user's permission policy. Claude Code can ask while carrying
// updatedInput; Codex requires allow for every rewrite and does not support ask.
func normalizePreToolUseOutput(host preToolUseHost, permissionMode string, output HookOutput) HookOutput {
	hso := output.HookSpecificOutput
	if hso == nil || hso.HookEventName != "PreToolUse" {
		return output
	}

	normalized := *hso
	if normalized.UpdatedInput == nil {
		// Codex rejects allow when there is no replacement input. Removing it
		// restores the host's normal permission flow instead of broadening it.
		if host == preToolUseCodex && normalized.PermissionDecision == "allow" {
			normalized.PermissionDecision = ""
			normalized.PermissionDecisionReason = ""
		}
		output.HookSpecificOutput = &normalized
		return output
	}

	switch normalized.PermissionDecision {
	case "":
		switch {
		case host == preToolUseCodex || isPermissivePermissionMode(permissionMode):
			normalized.PermissionDecision = "allow"
		case host == preToolUseClaudeBatch || host == preToolUseClaude && strings.TrimSpace(permissionMode) == "dontAsk":
			// Claude evaluates its configured permissions on the rewritten input.
			// A receipt alone must not force a new permission prompt.
		default:
			normalized.PermissionDecision = "ask"
		}
	case "allow":
		// Valid for both hosts when paired with updatedInput.
	case "ask":
		if host == preToolUseCodex {
			normalized.PermissionDecision = "deny"
			normalized.PermissionDecisionReason = "[Gortex] Codex cannot safely apply an ask rewrite."
			normalized.UpdatedInput = nil
		}
	default:
		// A deny, defer, or future non-rewrite decision keeps its policy but
		// cannot carry replacement input.
		normalized.UpdatedInput = nil
	}
	output.HookSpecificOutput = &normalized
	return output
}

func emitPreToolUseForHost(host preToolUseHost, permissionMode string, output HookOutput) {
	emitPreToolUse(normalizePreToolUseOutput(host, permissionMode, output))
}

// emitPreToolUse marshals a PreToolUse HookOutput to stdout. A marshal
// failure is swallowed — a hook must never block the host agent's flow.
func emitPreToolUse(output HookOutput) {
	out, err := json.Marshal(output)
	if err != nil {
		return
	}
	fmt.Print(string(out))
}

// A denial is never safe to use as additionalContext. Writes already
// carry their normal advisory in context, even with edit blocking on.
func downgradeReason(result enrichResult) string {
	return cmp.Or(result.onDowngrade, result.context)
}

// A threshold nudge really does stop this call. Keep the original remedy,
// preferring write advice without the edit-blocking bypass instructions.
func nudgeDeny(result enrichResult) enrichResult {
	return enrichResult{deny: true, reason: nudgeReason(cmp.Or(result.context, result.reason))}
}

// consultUnlockReason augments a hard deny reason with the one-line
// instruction for unlocking fallback file reads under ModeConsultUnlock.
func consultUnlockReason(reason string) string {
	tool := "any mcp__gortex__ tool"
	if ActiveAgent() == AgentOhMyPi {
		tool = "any Gortex MCP tool listed by OMP"
	}
	unlock := "\n[Gortex] consult-unlock: query the Gortex graph once (" + tool + ") to unlock fallback file reads for the rest of this session."
	if reason == "" {
		return strings.TrimPrefix(unlock, "\n")
	}
	return reason + unlock
}

// isPermissivePermissionMode reports whether the host's permission mode
// is one under which Gortex's own MCP tools should be auto-approved.
//
// Implemented as an allowlist — only "acceptEdits", "auto", and
// "bypassPermissions" return true. Everything else (including "default",
// "plan", "dontAsk", and the empty string) returns false, so an unknown
// future permission mode — or a deny-by-default mode whose allow list the
// user manages explicitly — is never auto-approved by default.
// bypassPermissions must be on the list: a rewrite carrying updatedInput
// (the terminal-auth token) otherwise falls back to "ask", which print-mode
// runs reject (#841).
func isPermissivePermissionMode(mode string) bool {
	switch strings.TrimSpace(mode) {
	case "acceptEdits", "auto", "bypassPermissions":
		return true
	default:
		return false
	}
}

// nudgeThreshold is the number of consecutive non-symbolic fallback
// tool calls that triggers a single soft-deny under ModeAdaptiveNudge.
const nudgeThreshold = 3

// adaptiveNudge implements the ModeAdaptiveNudge posture. Rather than
// denying every Read / Grep / Glob fallback, it tracks a per-session
// streak of non-symbolic calls and soft-denies exactly once when the
// streak reaches nudgeThreshold, then resets the streak so the very
// next call proceeds. A symbolic or Gortex MCP call resets the streak.
//
// result is the outcome of the per-tool enrich switch. result.deny is
// the signal that the current call is a non-symbolic fallback the
// classifiers flagged; anything else is treated as symbolic.
func adaptiveNudge(input HookInput, isGortexMCP bool, result enrichResult) enrichResult {
	// A Gortex MCP call (or any call enrich didn't flag as a deny) is
	// symbolic enough — reset the streak and let it proceed. Any
	// advisory context still rides along.
	if isGortexMCP || !result.deny {
		resetNonSymbolicStreak(input.SessionID)
		return enrichResult{context: result.context}
	}

	// Non-symbolic fallback call: extend the streak.
	if extendNonSymbolicStreak(input.SessionID) {
		logHookDecision(input.ToolName, "", DecisionNudged, 0, 0)
		return nudgeDeny(result)
	}

	// Below threshold — the streak is recorded; let the call through
	// with whatever advisory context enrich produced.
	return enrichResult{context: result.context}
}

// resetNonSymbolicStreak clears the session's non-symbolic streak, saving only
// when it was set. A streak already at zero needs no lock, which keeps the
// common symbolic call to one read.
func resetNonSymbolicStreak(sessionID string) {
	if loadSessionState(sessionID).NonSymbolicStreak == 0 {
		return
	}
	updateSessionState(sessionID, func(st *sessionState) bool {
		if st.NonSymbolicStreak == 0 {
			return false
		}
		st.NonSymbolicStreak = 0
		return true
	})
}

// extendNonSymbolicStreak counts one more non-symbolic fallback call and
// reports whether the streak reached nudgeThreshold. At the threshold it
// resets the streak, so the reminder fires once and the next identical call
// is allowed through: the nudge is per-burst, not per-call. The count and the
// decision share one locked update, so concurrent hook processes neither lose
// a call nor both fire on the same burst.
func extendNonSymbolicStreak(sessionID string) (nudge bool) {
	updateSessionState(sessionID, func(st *sessionState) bool {
		st.NonSymbolicStreak++
		if st.NonSymbolicStreak >= nudgeThreshold {
			st.NonSymbolicStreak = 0
			nudge = true
		}
		return true
	})
	return nudge
}

// nudgeReason builds the soft-deny message shown when the adaptive
// nudge fires. It keeps the underlying graph-tool guidance and adds the
// one-shot notice so the agent knows the next call will proceed.
func nudgeReason(guidance string) string {
	var b strings.Builder
	b.WriteString("[Gortex] You've made several raw file-search calls in a row. ")
	b.WriteString("Call `explore` for the task, then use `search`, `read`, or `relations`; do not continue the raw search/read loop.\n")
	b.WriteString(toolref.MCPRequiredLine())
	if guidance != "" {
		b.WriteString(guidance)
		if !strings.HasSuffix(guidance, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("This reminder fires once — the next call will proceed.")
	return b.String()
}

func enrich(input HookInput, port int) enrichResult {
	return ModeDeny.enrichWithProbe(input, port, sessionFileScopeProbe(input.SessionID))
}

// Search needs the posture before probing: a tracked scope is enough for
// enforcement, but only concrete symbol hits are useful as enrichment.
func (mode Mode) evaluateToolCall(input HookInput, isGortexMCP bool, port int) enrichResult {
	result := mode.enrichWithProbe(input, port, sessionFileScopeProbe(input.SessionID))
	return applyMode(input, isGortexMCP, mode, result)
}

func (mode Mode) enrichWithProbe(input HookInput, port int, probe fileScopeProbe) enrichResult {
	var lookup hookRepoLookup
	// Native file and search tools also admit linked worktrees of configured repos.
	// An outside-family candidate can still establish read-only recovery from
	// its exact file probe. Gortex MCP calls have their own scoping.
	if !isGortexMCPToolName(input.ToolName) {
		lookup.repos = hookTrackedReposFn()
		if !lookup.targetsTrackedRepo(input.ToolName, input.ToolInput, input.CWD) {
			return lookup.outsideConfiguredReadOnlyRecovery(input, probe)
		}
	}
	switch input.ToolName {
	case "Read":
		return lookup.enrichRead(input.ToolInput, input.CWD, probe)
	case "Grep":
		return lookup.enrichGrep(input.ToolInput, input.CWD, mode)
	case "Glob":
		return lookup.enrichGlob(input.ToolInput, input.CWD)
	case "Task":
		return enrichTask(input.ToolInput, port)
	case "Bash":
		return mode.enrichBashWithProbe(input.ToolInput, input.CWD, probe)
	case "MultiEdit":
		if path, _ := input.ToolInput["file_path"].(string); !lookup.blocksNativeWrite(mode, input.CWD, path) {
			return enrichResult{}
		}
		return lookup.enrichNativeWrite(input.ToolName, input.ToolInput, input.CWD, probe, mode)
	case "Edit", "Write":
		return lookup.enrichNativeWrite(input.ToolName, input.ToolInput, input.CWD, probe, mode)
	case gortexReadFileTool, gortexEditingContextTool, gortexCompactReadTool:
		return enrichGortexRead(input.ToolName, input.ToolInput)
	default:
		return enrichResult{}
	}
}

// enrichRead blocks reads of indexed source files and suggests graph tools.
// Ranged reads are included: indexed source must stay on the graph-aware read path.
func enrichRead(toolInput map[string]any, cwd string) enrichResult {
	return enrichReadWithProbe(toolInput, cwd, queryFileIndexScope)
}

func enrichReadWithProbe(toolInput map[string]any, cwd string, probe fileScopeProbe) enrichResult {
	return newHookRepoLookup().enrichRead(toolInput, cwd, probe)
}

func (lookup *hookRepoLookup) enrichRead(toolInput map[string]any, cwd string, probe fileScopeProbe) enrichResult {
	filePath, ok := toolInput["file_path"].(string)
	if !ok || filePath == "" {
		return enrichResult{}
	}

	// Skip non-source files — allow reading .md, .yaml, .json, etc.
	if !looksLikeSourceFile(filePath) {
		return enrichResult{}
	}

	st := probe(cwd, filePath)
	if st.ReadOnly {
		return readOnlyNativeAllowance(false)
	}
	if st.Loading {
		return enrichResult{context: repoLoadingNativeAllowance(st.LoadingRepo)}
	}
	if st.Unavailable {
		return enrichResult{context: repoUnavailableNativeAllowance(st.LoadingRepo, st.UnavailableState, st.RetryStopped)}
	}
	wtRoot := lookup.worktreeRemedyRoot(cwd, filePath)

	// If the file is indexed, BLOCK the read and provide graph alternatives.
	if st.Indexed {
		outline := readOutlineEvidence(cwd, filePath, lookup.fileSummaryQuery(cwd, filePath, wtRoot))
		advice := fmt.Sprintf("[Gortex] Read allowed: %s (%d symbols indexed). For individual symbols, `read(target:{symbol:\"<id>\"})` is available.\n", hookLabel(filePath), st.Count)
		if wtRoot != "" {
			return enrichResult{
				deny:        true,
				reason:      worktreeReadDeny(filePath, wtRoot, st) + outline,
				onDowngrade: advice + worktreeViewNote(wtRoot, st.View) + outline,
			}
		}
		var reason strings.Builder
		fmt.Fprintf(&reason, "[Gortex] BLOCKED: Read of %s (%d symbols indexed). Call `explore` first, then use `read` instead:\n", hookLabel(filePath), st.Count)
		reason.WriteString("  - `read(target:{symbol:\"<id>\"})` — one symbol\n")
		reason.WriteString("  - `read(target:{symbols:[\"<id>\"]})` — several symbols\n")
		reason.WriteString("  - `read(operation:\"editing_context\", target:{file:\"<path>\"})` — full editing context\n")
		reason.WriteString(gcxTip)
		reason.WriteString(toolref.MCPRequiredLine())
		reason.WriteString(noGortexToolsRestartTip)
		// Naming the replacement tool without showing what the graph holds
		// makes the caller spend its next turn asking for what the hook can
		// already see. The outline is additive: with no answer the deny reads
		// exactly as it did before.
		reason.WriteString(outline)

		return enrichResult{
			deny:        true,
			reason:      reason.String(),
			onDowngrade: advice + outline,
		}
	}

	// Stay silent when the graph has no answer to redirect to: the file is
	// unindexable by design, it is held but defines no symbols, or no usable
	// verdict came back at all.
	if st.noGraphAnswer() {
		return enrichResult{}
	}

	// Tracked and indexable, just not indexed yet — allow with advisory.
	if wtRoot != "" {
		return enrichResult{context: worktreeReadAdvisory(filePath, wtRoot, st)}
	}
	var guidance strings.Builder
	guidance.WriteString("[Gortex] Use `explore` first, then `read` for indexed source:\n")
	guidance.WriteString("  - one symbol: `read(target:{symbol:\"<id>\"})`\n")
	guidance.WriteString("  - before editing: `read(operation:\"editing_context\", target:{file:\"<path>\"})`\n")
	guidance.WriteString("  - file overview: `read(operation:\"summary\", target:{file:\"<path>\"})`\n")
	guidance.WriteString(gcxTip)
	guidance.WriteString(toolref.MCPRequiredLine())

	return enrichResult{context: guidance.String()}
}

// gcxTip is appended to every Read/Grep/Glob redirect so agents see the
// compact-output option at the exact moment they are picking a tool call.
// Public tools nest response shaping under output.
const gcxTip = "  - For compact output, pass `output:{format:\"gcx\"}`.\n"

// noGortexToolsRestartTip closes the hard Read deny. A session that was
// already running when Gortex was installed never loaded its MCP tools, so
// the redirect names tools it cannot call while the native Read stays
// blocked; only a new session picks them up (#2405).
const noGortexToolsRestartTip = "  - If no Gortex tools are available in this session at all, it likely started before Gortex was installed: ask the user to restart the session so it loads them.\n"

// isNarrowRead returns true if the Read has offset+limit targeting a small range,
// indicating the agent is reading a specific section for editing.
func isNarrowRead(toolInput map[string]any) bool {
	_, hasOffset := toolInput["offset"]
	_, hasLimit := toolInput["limit"]

	if hasOffset && hasLimit {
		// Any offset+limit read is considered narrow (the agent knows what it wants).
		return true
	}

	if hasOffset {
		// Offset alone means "read from this line" — likely targeted.
		return true
	}

	if hasLimit {
		// Limit alone — check if it's a small read.
		if limitVal, ok := toFloat64(toolInput["limit"]); ok && limitVal <= 50 {
			return true
		}
	}

	return false
}

// grepProbeTimeout caps the search_symbols probe so hooks never slow Grep.
const grepProbeTimeout = 200 * time.Millisecond

// grepSymbolHit mirrors daemon.SymbolHit but lives in this package so the
// probe interface can be swapped for tests without dragging the full
// daemon-protocol types into hook unit tests.
type grepSymbolHit struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line"`
}

// errProbeTimeout is the sentinel returned by the probe when the daemon
// didn't reply within grepProbeTimeout. Differentiates from "daemon
// unreachable" / "no hits" so telemetry can record it correctly.
var errProbeTimeout = errors.New("probe timeout")

// errDaemonUnreachable is returned when the daemon socket can't be dialed
// (no daemon, wrong path, permissions). Treated as "no signal" — fall
// through to soft guidance, do not log telemetry.
var errDaemonUnreachable = errors.New("daemon unreachable")

// grepProbeFn is the function the Grep enrichment uses to query the
// graph for symbol matches. Defaults to the daemon-socket implementation;
// tests swap it for a stub.
//
// scope is where the search was issued from. It rides along so the daemon can
// answer out of the graph that location reads through — an automatic worktree
// is served by its own composed view, and matching the pattern against the
// family primary's corpus would cite another working copy's code as evidence.
type grepProbeFn func(pattern, scope string, timeout time.Duration) ([]grepSymbolHit, error)

// grepProbe is the indirection point. Production reads probeViaDaemon;
// tests reassign this var via a t.Cleanup-restored helper.
var grepProbe grepProbeFn = probeViaDaemon

// enrichGrep denies searches within a proven tracked/indexed scope, regardless
// of pattern shape. When scope ownership cannot be established, the existing
// symbol probe and soft fallback preserve the historical posture.
func enrichGrep(toolInput map[string]any, _ int, cwdArg ...string) enrichResult {
	cwd := ""
	if len(cwdArg) > 0 {
		cwd = cwdArg[0]
	}
	return newHookRepoLookup().enrichGrep(toolInput, cwd, ModeDeny)
}

func (lookup *hookRepoLookup) enrichGrep(toolInput map[string]any, cwd string, mode Mode) enrichResult {
	pattern, _ := toolInput["pattern"].(string)
	if pattern == "" {
		return enrichResult{}
	}
	verdict := lookup.searchScope(cwd, toolInput)
	if verdict == searchScopeNonSource {
		// The search is confined to docs or config. Neither the deny nor the
		// "do not Grep indexed source" advisory is true of it, and the graph
		// surface both point at has no answer for it either.
		return enrichResult{}
	}
	scope, _ := toolInput["path"].(string)
	root := lookup.worktreeRemedyRoot(cwd, scope)
	if verdict == searchScopeIndexed && mode != ModeEnrich {
		const advice = "[Gortex] Grep allowed. For indexed source, `search` supports text and symbol lookups.\n"
		if root != "" {
			return enrichResult{
				deny:        true,
				reason:      worktreeSearchDeny("Grep", pattern, root),
				onDowngrade: advice + worktreeViewNote(root, nil),
			}
		}
		return enrichResult{deny: true, reason: formatTrackedSearchDeny("Grep", pattern), onDowngrade: advice}
	}
	if root != "" {
		cwd = root
	}
	return withWorktreeView(mode.probeSymbolPattern("Grep", pattern, cwd), root)
}

// searchScopeVerdict is what a Grep/Glob scope resolves to. The three states
// are deliberately distinct: only searchScopeIndexed is proof the policy
// applies, and only searchScopeNonSource is proof it does not. Unproven keeps
// the historical posture — probe the pattern, fall back to soft guidance.
type searchScopeVerdict int

const (
	searchScopeUnproven searchScopeVerdict = iota
	searchScopeIndexed
	searchScopeNonSource
)

// searchScope classifies what a Grep/Glob call actually searches, from its
// `path` scope plus (for Grep) the `type` / `glob` filters that narrow it.
func (lookup *hookRepoLookup) searchScope(cwd string, toolInput map[string]any) searchScopeVerdict {
	if searchRestrictedToNonSource(toolInput) {
		return searchScopeNonSource
	}

	scope, _ := toolInput["path"].(string)
	scope = strings.TrimSpace(scope)
	if ompSearchResource(scope) {
		return searchScopeNonSource
	}
	if scope != "" && scopeNamesFile(cwd, scope) {
		// A search scoped to one non-source file is out of policy whatever the
		// graph holds for it: grepping a README is a text search, not a
		// symbol lookup wearing a filename.
		if !looksLikeSourceFile(scope) {
			return searchScopeNonSource
		}
		st := queryFileIndexScope(cwd, scope)
		switch {
		case st.Loading || st.Unavailable:
			// Its repository is loading or failed to load: the graph cannot
			// answer this search.
			return searchScopeNonSource
		case st.Indexed:
			return searchScopeIndexed
		// Before Symbolless, which it can accompany: a size- or gate-skipped
		// file earns a synthetic node, so the graph holds it while its bytes
		// were never read. Denying would redirect a text search to an index
		// that has nothing of it.
		case st.NeverIndexable:
			return searchScopeNonSource
		// Symbolless denies here but not on the read doors: search(text),
		// search(files) and explore(outline) all have rows for a file the
		// graph holds, symbol-free or not.
		case st.Symbolless:
			return searchScopeIndexed
		}
		// A failed probe is not evidence. NonSource here would make narrowing
		// `path` to one file a way to switch enforcement off on a hiccup.
		return searchScopeUnproven
	}

	if scope == "" {
		scope = cwd
	}
	hasSource, probeOK := scopeTrackedFn(cwd, scope)
	switch {
	case hasSource:
		return searchScopeIndexed
	case probeOK:
		return searchScopeNonSource
	}
	return searchScopeUnproven
}

// scopeNamesFile reports whether a `path` scope names one file rather than a
// directory to search under. An existing path answers directly; one that is
// not on disk (a scope the agent typed from memory) is judged by whether it
// carries an extension (`.` and `..` are always directories).
func scopeNamesFile(cwd, scope string) bool {
	abs := scope
	if !filepath.IsAbs(abs) && cwd != "" {
		abs = filepath.Join(cwd, abs)
	}
	if info, err := os.Stat(abs); err == nil {
		return !info.IsDir()
	}
	if base := filepath.Base(scope); base == "." || base == ".." {
		return false
	}
	return filepath.Ext(scope) != ""
}

func formatTrackedSearchDeny(tool, query string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Gortex] BLOCKED: %s `%s` targets indexed source. Use the indexed search surface instead:\n", tool, hookLabel(query))
	b.WriteString("  - `search(operation:\"text\", query:\"<literal>\")` — literal or regex-related source lookup\n")
	b.WriteString("  - `search(operation:\"symbols\", query:\"<name>\")` — symbol lookup\n")
	b.WriteString(gcxTip)
	b.WriteString(toolref.MCPRequiredLine())
	return b.String()
}

// maxAlternationProbes caps how many identifier-shaped alternatives of a
// multi-keyword grep pattern (grep 'a|b|c') the hook probes, so a long
// alternation can't fan out into an unbounded number of daemon round-trips.
const maxAlternationProbes = 5

// probeSymbolPattern handles both native Grep and shell searches. A
// search that yields no symbol evidence has nothing to add in enrich mode.
func (mode Mode) probeSymbolPattern(tool, pattern, scope string) enrichResult {
	if len(pattern) < minGrepSymbolLen {
		return enrichResult{}
	}
	segments := splitAlternation(pattern)
	var hits []grepSymbolHit
	if len(segments) == 1 {
		hits = probeSinglePattern(tool, pattern, scope)
	} else {
		// The entire list has been validated. Skip identifiers too short
		// to probe and bound daemon round trips without copying the list.
		probes := segments[:0]
		for _, s := range segments {
			if len(s) >= minGrepSymbolLen {
				probes = append(probes, s)
				if len(probes) == maxAlternationProbes {
					break
				}
			}
		}
		if len(probes) == 0 {
			logHookDecision(tool, pattern, DecisionSkippedNonSymbol, 0, 0)
		} else {
			start := time.Now()
			var reached bool
			hits, reached = probeSegments(probes, scope)
			if reached {
				decision := DecisionProbedMiss
				if len(hits) > 0 {
					decision = DecisionProbedHit
				}
				logHookDecision(tool, pattern, decision, len(hits), time.Since(start))
			}
		}
	}

	if len(hits) == 0 {
		if mode == ModeEnrich {
			return enrichResult{}
		}
		return enrichResult{context: defaultGrepGuidance()}
	}
	if mode == ModeEnrich {
		return enrichResult{context: grepHitAdvisory(grepHitEvidence(hits))}
	}
	return formatGrepDeny(pattern, hits)
}

func probeSinglePattern(tool, pattern, scope string) []grepSymbolHit {
	if classifyGrepPattern(pattern) != GrepPatternSymbol {
		logHookDecision(tool, pattern, DecisionSkippedNonSymbol, 0, 0)
		return nil
	}

	start := time.Now()
	hits, err := grepProbe(pattern, scope, grepProbeTimeout)
	dur := time.Since(start)
	switch {
	case errors.Is(err, errProbeTimeout):
		logHookDecision(tool, pattern, DecisionTimedOut, 0, dur)
	case errors.Is(err, errDaemonUnreachable):
		// No daemon = no signal. Don't count an outage as a miss.
	case err != nil || len(hits) == 0:
		logHookDecision(tool, pattern, DecisionProbedMiss, 0, dur)
	default:
		logHookDecision(tool, pattern, DecisionProbedHit, len(hits), dur)
		return hits
	}
	return nil
}

// probeSegments probes each alternation segment and returns the deduplicated
// union of hits plus whether the daemon answered at least once. A per-segment
// error (timeout, decode) drops that segment silently — one bad alternative
// shouldn't sink the whole redirect — and an unreachable daemon leaves
// reached=false so the caller can stay quiet instead of logging a false miss.
func probeSegments(segs []string, scope string) (hits []grepSymbolHit, reached bool) {
	seen := make(map[string]bool)
	for _, s := range segs {
		found, err := grepProbe(s, scope, grepProbeTimeout)
		if errors.Is(err, errDaemonUnreachable) {
			continue
		}
		reached = true
		if err != nil {
			continue
		}
		for _, h := range found {
			key := fmt.Sprintf("%s:%d:%s", h.FilePath, h.Line, h.Name)
			if seen[key] {
				continue
			}
			seen[key] = true
			hits = append(hits, h)
		}
	}
	return hits, reached
}

// Split only complete lists of identifiers. An apparent identifier inside
// a group or character class is not a standalone search alternative.
func splitAlternation(pattern string) []string {
	if !strings.Contains(pattern, "|") {
		return []string{pattern}
	}
	var out []string
	for part := range strings.SplitSeq(pattern, "|") {
		part = strings.TrimSpace(part)
		if !symbolShaped.MatchString(part) {
			return []string{pattern}
		}
		out = append(out, part)
	}
	return out
}

func defaultGrepGuidance() string {
	var b strings.Builder
	b.WriteString("[Gortex] Do not Grep indexed source. Call `explore` for a task, then use:\n")
	b.WriteString("  - symbol name: `search(operation:\"symbols\", query:\"...\")`; literal text: use operation `text`\n")
	b.WriteString("  - references: `relations(operation:\"usages\", target:{symbol:\"<id>\"})`; choose `callers` or `implementations` when that is the required relation\n")
	b.WriteString("  - TODOs or contracts: `analyze(kind:\"todos\")` or `analyze(kind:\"contracts\")`\n")
	b.WriteString(gcxTip)
	b.WriteString(toolref.MCPRequiredLine())
	return b.String()
}

func grepHitAdvisory(evidence string) string {
	if evidence == "" {
		return ""
	}
	return "[Gortex] Search allowed. Matching indexed symbols:\n" + evidence
}

func formatGrepDeny(pattern string, hits []grepSymbolHit) enrichResult {
	evidence := grepHitEvidence(hits)
	var b strings.Builder
	fmt.Fprintf(&b, "[Gortex] BLOCKED: \"%s\" matches %d indexed symbol(s). Use `search(operation:\"symbols\")` or `relations(operation:\"usages\")`:\n\n", hookLabel(pattern), len(hits))
	b.WriteString(evidence)
	b.WriteString("\n")
	b.WriteString("Localizing a task rather than one symbol? `explore` returns the ranked neighborhood (symbols + source + call paths) in one call.\n")
	b.WriteString(gcxTip)
	b.WriteString(toolref.MCPRequiredLine())
	b.WriteString("To force text search, add a regex metachar (e.g. \\b) or quote the pattern.")
	return enrichResult{
		deny:        true,
		reason:      b.String(),
		onDowngrade: grepHitAdvisory(evidence),
	}
}

// A deny that only names the replacement tool costs the caller a turn to
// re-derive what the hook already asked the graph. These bounds decide how
// much of that answer rides along: enough rows to act on, never enough to
// bury the redirect itself.
const (
	denyEvidenceMaxLines = 5
	denyEvidenceMaxBytes = 600
)

// denyEvidenceRow is one graph result rendered into a deny: what was found,
// where it lives, and an optional parenthesised note (its kind).
type denyEvidenceRow struct {
	Label string
	File  string
	Line  int
	Note  string
}

// denyEvidenceBlock renders rows as "  label — file:line (note)" under an
// optional header, capped at denyEvidenceMaxLines rows and denyEvidenceMaxBytes
// for the whole block including the header and the trailing "... and N more".
// An empty return means nothing fit, and the caller's message stays as it was.
func denyEvidenceBlock(header string, rows []denyEvidenceRow) string {
	if len(rows) == 0 {
		return ""
	}
	lines := make([]string, 0, denyEvidenceMaxLines)
	used := len(header)
	for _, row := range rows {
		if len(lines) == denyEvidenceMaxLines {
			break
		}
		line := formatDenyEvidenceRow(row)
		// Reserve the tail before taking the line. The dropped count only
		// shrinks as more rows are taken, so budgeting for the tail this row
		// would leave behind keeps every stopping point inside the cap.
		tail := 0
		if dropped := len(rows) - len(lines) - 1; dropped > 0 {
			tail = len(denyEvidenceMoreLine(dropped))
		}
		if used+len(line)+tail > denyEvidenceMaxBytes {
			break
		}
		lines = append(lines, line)
		used += len(line)
	}
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(header)
	for _, line := range lines {
		b.WriteString(line)
	}
	if dropped := len(rows) - len(lines); dropped > 0 {
		b.WriteString(denyEvidenceMoreLine(dropped))
	}
	return b.String()
}

func formatDenyEvidenceRow(row denyEvidenceRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  %s — %s:%d", hookLabel(row.Label), hookLabel(row.File), row.Line)
	if row.Note != "" {
		fmt.Fprintf(&b, " (%s)", hookLabel(row.Note))
	}
	b.WriteString("\n")
	return b.String()
}

func denyEvidenceMoreLine(dropped int) string {
	return fmt.Sprintf("  ... and %d more\n", dropped)
}

// grepHitEvidence renders the probe hits the deny was decided on. The probe
// has already run by the time this is called, so the evidence costs nothing
// beyond formatting.
func grepHitEvidence(hits []grepSymbolHit) string {
	rows := make([]denyEvidenceRow, 0, len(hits))
	for _, h := range hits {
		kind := h.Kind
		if kind == "" {
			kind = "symbol"
		}
		rows = append(rows, denyEvidenceRow{Label: h.Name, File: h.FilePath, Line: h.Line, Note: kind})
	}
	return denyEvidenceBlock("", rows)
}

// readOutlineTimeout bounds the outline lookup behind a Read deny. It is much
// tighter than fileIndexedTimeout because the deny is already decided: the
// outline only enriches it, so a slow daemon must cost the refusal nothing.
const readOutlineTimeout = 250 * time.Millisecond

const readOutlineHeader = "\nSymbols indexed in this file:\n"

// readOutlineEvidence returns the head of filePath's indexed symbol outline,
// or "" when the daemon cannot answer inside readOutlineTimeout. Degrading to
// "" rather than to a half-formatted section keeps the daemon-less deny byte
// for byte what it has always been.
func readOutlineEvidence(cwd, filePath string, query hookFileQuery) string {
	summary, ok := fileOutlineWithin(cwd, filePath, query, readOutlineTimeout)
	if !ok || summary == nil {
		return ""
	}
	rows := make([]denyEvidenceRow, 0, len(summary.Symbols))
	for _, sym := range summary.Symbols {
		if sym.Name == "" || sym.StartLine <= 0 {
			continue
		}
		rows = append(rows, denyEvidenceRow{Label: sym.Name, File: filePath, Line: sym.StartLine, Note: sym.Kind})
	}
	return denyEvidenceBlock(readOutlineHeader, rows)
}

// fileOutlineWithin runs the shared get_file_summary probe under a deadline of
// its own. daemonFileSummaryRaw's socket deadline is sized for the indexed
// check that gates the deny; this call happens after that verdict, so it gets
// a budget the caller never waits on.
func fileOutlineWithin(cwd, filePath string, query hookFileQuery, timeout time.Duration) (*hookFileSummary, bool) {
	type outlineResult struct {
		summary *hookFileSummary
		ok      bool
	}
	// Read the seam here, not in the goroutine: an abandoned probe must not
	// race a test restoring it.
	probe := fileSummaryFn
	done := make(chan outlineResult, 1)
	go func() {
		summary, ok := probe(cwd, filePath, &query)
		done <- outlineResult{summary: summary, ok: ok}
	}()
	select {
	case res := <-done:
		return res.summary, res.ok
	case <-time.After(timeout):
		return nil, false
	}
}

// fileIndexStatus is the daemon's per-file verdict from one file_coverage
// probe. The flags are independent facts, not a ranking. ProbeOK false is an
// abstention, never a negative verdict, and Unreached (nothing came back) is
// kept apart from it — collapsing either into "no repo owns this" is the
// bypass this type exists to prevent.
type fileIndexStatus struct {
	Indexed        bool // the graph holds Count definition symbols; the only deny
	Symbolless     bool // held, but defines nothing
	NeverIndexable bool // the walk would reject it
	Tracked        bool // a registered checkout owns the path
	ProbeOK        bool // the daemon resolved the path to a graph and read it
	Unreached      bool // the probe never came back
	Count          int
	// View is the graph that answered, as the daemon reported it; nil when
	// it named none. It shapes message text only and decides nothing.
	View *daemon.ProbeView
	// Loading reports that the path belongs to a configured repository the
	// daemon has not registered since it started. Graph tools answer
	// repo_loading for it, so this is the one decision every door shares:
	// a loading repository is never denied a native tool, whatever its
	// persisted rows say, or the agent has no read path at all. The deny
	// resumes once the repository is ready. LoadingRepo names it.
	Loading          bool
	LoadingRepo      string
	Unavailable      bool
	UnavailableState string
	RetryStopped     bool
	ReadOnly         bool
	MutationKnown    bool
	MutationReason   string
}

func readOnlyNativeAllowance(writing bool) enrichResult {
	context := "[Gortex] Gortex writes are refused for this checkout; native reads and edits are allowed. Wait for a fresh view and retry the Gortex edit, or reconnect the MCP session."
	if writing {
		context += " Run git diff and the tests after the native edit."
	}
	return enrichResult{context: context + "\n", readOnlyAllowance: true}
}

// repoLoadingNativeAllowance is the context a native tool carries when the
// hook lets it through because the path's repository is still loading.
func repoLoadingNativeAllowance(repo string) string {
	if repo == "" {
		return "[Gortex] Graph admission for this path is still resolving and is not yet established (repo_loading, identity_pending). Native tools are allowed while this temporary state resolves. Retry shortly without changing tracking configuration.\n"
	}
	return fmt.Sprintf("[Gortex] %s is still loading or being rebuilt after a restart; graph tools return repo_loading or "+
		"repo_rebuilding until it is ready, without re-tracking. Native reads are allowed until then.\n", hookLabel(repo))
}

func repoUnavailableNativeAllowance(repo, state string, retryStopped bool) string {
	if state == daemon.RepoStatePrefixCollision {
		if repo == "" {
			return "[Gortex] This repository has a prefix collision with another tracked repository; graph tools return prefix_collision until its configured name is made unique and the daemon reloads. Native reads are allowed until then.\n"
		}
		return fmt.Sprintf("[Gortex] %s has a prefix collision with another tracked repository; graph tools return prefix_collision until its configured name is made unique and the daemon reloads. Native reads are allowed until then.\n", hookLabel(repo))
	}
	if retryStopped {
		if repo == "" {
			return fmt.Sprintf("[Gortex] This repository could not be loaded (%s); graph tools return repo_unavailable and background retries have stopped for this failure. Native reads are allowed. Inspect `gortex repos explain-view` or `gortex doctor` for details.\n", hookLabel(state))
		}
		return fmt.Sprintf("[Gortex] %s could not be loaded (%s); graph tools return repo_unavailable and background retries have stopped for this failure. Native reads are allowed. Inspect `gortex repos explain-view` or `gortex doctor` for details.\n", hookLabel(repo), hookLabel(state))
	}
	if repo == "" {
		return fmt.Sprintf("[Gortex] This repository could not be loaded (%s); graph tools return repo_unavailable. Native reads are allowed until the daemon recovers it.\n", hookLabel(state))
	}
	return fmt.Sprintf("[Gortex] %s could not be loaded (%s); graph tools return repo_unavailable. Native reads are allowed until the daemon recovers it.\n", hookLabel(repo), hookLabel(state))
}

// noGraphAnswer reports whether a redirect to graph tools has nothing true to
// say. READ-shaped doors only (Read, Bash cat/head/tail) — they redirect to
// symbol lookups; the search doors answer for symbol-free files too.
func (st fileIndexStatus) noGraphAnswer() bool {
	switch {
	case st.ReadOnly:
		return true
	case st.Loading || st.Unavailable:
		// The graph has an answer, but not for this session yet: a redirect
		// to tools that refuse with repo_loading says nothing true.
		return true
	case st.Indexed:
		// Before the Tracked tests below: an older daemon reports coverage
		// without the tracked flag, and they would silence it.
		return false
	case st.NeverIndexable || st.Symbolless:
		return true
	case st.ProbeOK:
		// Silence only for a path the daemon placed outside every checkout.
		return !st.Tracked
	case !daemonReachableFn():
		// The advisory would name tools the agent cannot reach.
		return true
	case st.Unreached:
		// A failed probe proves nothing, so enforcement stays on.
		return false
	default:
		return !st.Tracked
	}
}

// queryFileIndexed is the WRITE doors' shape: "does the graph hold symbols".
// Read-shaped callers need queryFileIndexScope — this collapses "excluded",
// "no verdict" and "not indexed yet" to (false, 0).
func queryFileIndexed(cwd, filePath string) (bool, int) {
	st := queryFileIndexScope(cwd, filePath)
	return st.Indexed, st.Count
}

// queryFileIndexScope returns the full per-file verdict under the standard
// probe budget.
func queryFileIndexScope(cwd, filePath string) fileIndexStatus {
	return fileIndexScopeFn(cwd, filePath, fileIndexedTimeout)
}

// fileIndexedTimeout bounds the daemon probe so a wedged daemon never
// stalls the PreToolUse critical path.
const fileIndexedTimeout = 2 * time.Second

// fileIndexScopeFn is the seam tests stub. The timeout is a parameter rather
// than a constant read inside because the witness walk raises several probes
// under one shared budget.
var fileIndexScopeFn = fileIndexScopeViaDaemon

// fileIndexScopeViaDaemon asks the daemon's file_coverage control verb what
// the graph serving this path holds for it, and what the index walk would do
// with it if it holds nothing.
//
// The path is sent absolute and resolved daemon-side. That is the whole point
// of the verb: which graph answers for a path is a catalog question — an
// automatic worktree reads a composed view, a dedicated checkout reads its own
// corpus — and a hook resolving the path against its own tracked-repo list
// cannot see any of it.
//
// The answer's view block is recorded, not acted on: a fallback answer still
// decides the deny the same way an exact one does, and the flag exists so the
// posture is visible before it is given weight.
func fileIndexScopeViaDaemon(cwd, filePath string, timeout time.Duration) fileIndexStatus {
	abs := filePath
	if !filepath.IsAbs(abs) {
		if cwd == "" {
			// Nothing to resolve against, so the path is placed nowhere. That
			// is an answer, not a failed probe.
			return fileIndexStatus{}
		}
		abs = filepath.Join(cwd, abs)
	}
	result, ok := fileCoverageViaDaemon(abs, timeout)
	if !ok {
		return fileIndexStatus{Unreached: true}
	}
	logProbeViewFallback(daemon.ControlFileCoverage, result.View)
	return fileIndexStatusFromCoverage(result)
}

// fileIndexStatusFromCoverage turns the daemon's coverage answer into the
// hook's verdict, split from the transport so it is testable without a daemon.
func fileIndexStatusFromCoverage(result daemon.FileCoverageResult) fileIndexStatus {
	// Covered counts as an answer whatever the daemon's vintage. A daemon
	// predating Answered still reports coverage truthfully, and gating on the
	// missing field would drop a real deny into silence for the whole life of
	// that process — daemons outlive the binary upgrade that starts them.
	// The advisory tier still degrades to silence there, because such a daemon
	// genuinely cannot say whether it tracks an uncovered path.
	st := fileIndexStatus{
		Tracked: result.Tracked,
		ProbeOK: result.Answered || result.Covered,
		View:    result.View,
	}
	if result.MutationState == "read_only" {
		st.ProbeOK, st.ReadOnly, st.MutationKnown, st.MutationReason = true, true, true, result.MutationReason
	}
	st.MutationKnown = st.MutationKnown || result.MutationState == "ready"
	if result.RepoState == daemon.RepoStateLoading || result.RepoState == daemon.RepoStateIdentityPending {
		// Coverage read from a loading repository's persisted rows is not a
		// reason to deny: report it as loading, never as indexed.
		st.ProbeOK, st.Loading, st.LoadingRepo = true, true, result.Repo
		return st
	}
	if result.RepoState == daemon.RepoStateFailed || result.RepoState == daemon.RepoStateMissing || result.RepoState == daemon.RepoStatePrefixCollision {
		// Persisted rows from a repository whose startup load failed or whose
		// path is missing must never deny native reads while graph tools refuse.
		st.ProbeOK, st.Unavailable, st.LoadingRepo, st.UnavailableState, st.RetryStopped = true, true, result.Repo, result.RepoState, result.RetryStopped
		return st
	}
	if result.View != nil && result.View.Kind == daemon.ProbeViewUnrouted {
		return st
	}
	if !st.ProbeOK {
		return st
	}
	st.Indexed = result.Covered
	st.Count = result.Symbols
	st.Symbolless = result.Held && !result.Covered
	st.NeverIndexable = result.Excluded || result.Unindexable
	return st
}

type hookFileQuery struct {
	root string
	path string
}

// fileSummaryQuery prepares the repo-relative path for get_file_summary.
// When called after the scope gate, it reuses that event's family lookup.
func (lookup *hookRepoLookup) fileSummaryQuery(cwd, filePath, viewRoot string) hookFileQuery {
	// Match file_coverage: whitespace can be part of a nonblank filename.
	if strings.TrimSpace(filePath) == "" {
		return hookFileQuery{}
	}
	if !filepath.IsAbs(filePath) {
		if !filepath.IsAbs(cwd) {
			return hookFileQuery{}
		}
		filePath = filepath.Join(cwd, filePath)
	}
	abs := filepath.Clean(filePath)
	_, root := lookup.resolve(abs)
	if root == "" {
		return hookFileQuery{}
	}
	if viewRoot != "" {
		root = viewRoot
	}
	if checkout := lookup.checkouts[abs]; checkout.commonDir != "" && checkout.root == root {
		abs = checkout.physicalPath
	}
	if !hasPathPrefix(abs, root) {
		return hookFileQuery{}
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return hookFileQuery{}
	}
	return hookFileQuery{root: root, path: rel}
}

// daemonFileSummaryRaw asks get_file_summary over the daemon's MCP socket.
// The handshake CWD selects the checkout view.
func daemonFileSummaryRaw(query hookFileQuery) ([]byte, bool) {
	if query.root == "" {
		return nil, false
	}
	client, err := daemon.Dial(hookMCPHandshake(query.root))
	if err != nil {
		return nil, false
	}
	defer client.Close()
	_ = client.Conn.SetDeadline(time.Now().Add(fileIndexedTimeout))

	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_file_summary",
			"arguments": map[string]any{"path": query.path, "format": "json"},
		},
	})
	if err != nil {
		return nil, false
	}
	if err := client.WriteMCPFrame(frame); err != nil {
		return nil, false
	}
	resp, err := client.ReadMCPFrame()
	if err != nil {
		return nil, false
	}
	return resp, true
}

// daemonStatusCacheTTL bounds how long a fetched tracked-repo list is reused
// within one hook process. The set is effectively static for the lifetime of
// a short-lived hook invocation, so a few seconds collapses a wide postGlob
// (which probes every matched path) from one control-status round-trip per
// file to ~one for the whole batch.
const daemonStatusCacheTTL = 5 * time.Second

var (
	statusCacheMu  sync.Mutex
	statusCacheVal *daemon.StatusResponse
	statusCacheErr error
	statusCacheAt  time.Time
)

// cachedDaemonStatus memoises fetchDaemonStatus for daemonStatusCacheTTL so
// repoRootForFile — called once per probed file — does not re-dial the daemon
// and re-marshal the entire tracked-repo list on every file in a postGlob
// loop. The error is cached too: within one short hook process the daemon does
// not realistically flip reachable↔unreachable, and a cached "down" short-
// circuits N failed dials straight to soft-fallback.
func cachedDaemonStatus() (*daemon.StatusResponse, error) {
	statusCacheMu.Lock()
	defer statusCacheMu.Unlock()
	if !statusCacheAt.IsZero() && time.Since(statusCacheAt) < daemonStatusCacheTTL {
		return statusCacheVal, statusCacheErr
	}
	statusCacheVal, statusCacheErr = fetchDaemonStatus()
	statusCacheAt = time.Now()
	return statusCacheVal, statusCacheErr
}

// repoRootForFile returns the tracked-repo root that contains abs (longest
// match wins for nested repos), or "" when no tracked repo owns it.
//
// TODO(hook-local altitude): this hand-rolls a subset of the MCP server's
// resolveFilePath (abs → repo-relative key) because get_file_summary does no
// path resolution of its own — it looks the path up verbatim in the graph's
// by-file index. It is also symlink-naive (no EvalSymlinks) where
// resolveFilePath enforces the SECURITY.md repo-confinement guard, and yields
// a bare repo-relative path that can diverge from the graph key in multi-repo
// mode. The deeper fix is to route get_file_summary's path through
// resolveFilePath server-side and have the hook forward {cwd, file_path}
// verbatim — left to the maintainer as it touches a shared handler.
func repoRootForFile(abs string) string {
	repo, ok := trackedRepoForPath(abs)
	if !ok {
		return ""
	}
	return repo.Path
}

// enrichBash classifies the Bash command and routes codebase-search shapes
// through the same graph probes the Grep and Read enrichments use, and shell
// mutations of indexed source through the same answer Edit and Write get.
// Anything not recognised passes through silently — false-deny is more
// disruptive than a miss, so the classifier only flags primary
// grep/rg/find-name/cat-source invocations and recognised write shapes.
func enrichBash(toolInput map[string]any, cwd string) enrichResult {
	return ModeDeny.enrichBashWithProbe(toolInput, cwd, queryFileIndexScope)
}

func (mode Mode) enrichBashWithProbe(toolInput map[string]any, cwd string, probe fileScopeProbe) enrichResult {
	cmd, _ := toolInput["command"].(string)
	if cmd == "" {
		return enrichResult{}
	}
	return mode.enrichBashCommand(cmd, cwd, probe, 0, time.Time{})
}

// maxBashCommand bounds shell scanning before the inline-Python budgets
// apply. Larger commands get no opinion, like oversized inline scripts.
const maxBashCommand = 256 << 10

// enrichBashCommand answers one command at the given nesting depth: 0 for
// the command the agent typed, 1 for a command it runs as text (`bash -c`,
// a Python os.system), whose own nested commands are not examined.
//
// The shapes the hook has always answered come first, exactly as before:
// their analysis and probes share nothing with what follows. Only a
// command they do not deny is looked at again for what they cannot see —
// os.open, scripts behind a wrapper, nested commands — in a second
// analysis with its own budget, starting after command scanning. A zero deadline
// gives each part its own; a nested command gets the deadline of the
// command it is nested in.
func (mode Mode) enrichBashCommand(cmd, cwd string, probe fileScopeProbe, depth int, deadline time.Time) enrichResult {
	if len(cmd) > maxBashCommand {
		return enrichResult{}
	}
	r := mode.enrichBashShapes(cmd, cwd, probe, deadline)
	if r.deny {
		return r
	}
	pyScripts, shells := inlineScriptsAt(cmd, true)
	if len(pyScripts) == 0 && len(shells) == 0 {
		return r
	}
	dirs := newCommandDirs(cmd)
	if deadline.IsZero() {
		deadline = time.Now().Add(inlineScriptTime)
	}
	scripts := analyzeInlineScripts(pyScripts, deadline, true)
	var nested []nestedCommand
	if depth == 0 {
		nested = nestedCommands(shells, scripts, dirs, cwd)
	}
	r = mode.enrichBashExtra(r, cwd, probe, deadline, scripts, shells, dirs, nested)
	if depth > 0 {
		return r
	}
	// A walk that reads the files it finds is answered last, after
	// everything else, nested commands included, and only ever adds a
	// deny.
	return enrichBashWalks(r, walkCandidates(pyScripts, dirs, cwd, nested), deadline)
}

// enrichBashExtra answers what the shapes cannot see: os.open, scripts
// behind a wrapper and the nested commands.
func (mode Mode) enrichBashExtra(r enrichResult, cwd string, probe fileScopeProbe, deadline time.Time, scripts []analyzedScript, shells []inlineScript, dirs commandDirs, nested []nestedCommand) enrichResult {
	if len(scripts) == 0 && len(shells) == 0 {
		return r
	}
	if extra, ok := scriptReadAnswer(scripts, true, dirs, cwd, probe, time.Now()); ok {
		if extra.deny {
			return extra
		}
		if r == (enrichResult{}) {
			r = extra
		}
	}
	// A Python os.open write is a write shape the patterns cannot see: it
	// gets the shell-write answer.
	if writes := scriptWrites(scripts, dirs); len(writes) > 0 {
		if w, answered := enrichBashWrite(BashClassification{Action: BashActionWriteSource, Writes: writes}, cwd); answered {
			if w.deny {
				return w
			}
			r = w
		}
	}
	return mode.enrichNestedCommands(r, nested, probe, 0, deadline)
}

// enrichBashShapes answers the shell shapes and inline Python of a command.
func (mode Mode) enrichBashShapes(cmd, cwd string, probe fileScopeProbe, deadline time.Time) enrichResult {
	c := classifyBashCommand(cmd)
	if c.Action == BashActionWriteSource {
		if result, answered := enrichBashWrite(c, cwd); answered {
			return result
		}
		// The write targets are all outside the graph. Whatever the command
		// also reads still deserves the read answer, so re-read it without
		// the write pre-pass instead of returning silence.
		c = classifyBashReadCommand(cmd)
	}
	// A grep whose every target lies outside every tracked repo, or is docs or
	// config inside one, gets the silence `cat` of the same file and Grep with
	// `path:` already get (#893): the graph the redirect names has nothing for
	// it. Pass over it rather than stopping, so a source read chained after it
	// is still answered, unless the operands it read off the command cannot
	// be trusted (searchOperandsUncertain).
	trusted := !searchOperandsUncertain(cmd)
	outsideGraph := func(next BashClassification) bool {
		return next.Action == BashActionGrepLike && trusted && bashSearchOutsideGraph(next.Paths, cwd)
	}
	if outsideGraph(c) {
		c = classifyBashReadCommandSkipping(cmd, outsideGraph)
	}
	// An inline Python one-liner or heredoc that opens indexed source is the
	// read door agents take once cat and grep are redirected. It is answered
	// for every command, not only when the shell leaves it passthrough: a
	// read/grep/find that follows it would otherwise make the command
	// non-passthrough and skip the Python analysis, so `python3 -c "…"`
	// chained after a `head` still answers. The analysis is self-limiting and
	// silent for commands that carry no inline Python.
	//
	// A Python deny answers at once. Anything softer (the edit advisory, a
	// read-only or loading allowance) must not cost the command a deny its
	// shell read earns on its own, so the shell answer is taken first when
	// it denies.
	py, pyAnswered := enrichBashScriptRead(cmd, cwd, probe, deadline)
	if pyAnswered && (py.deny || c.Action == BashActionPassthrough) {
		return py
	}
	shell := mode.enrichBashShellRead(c, cwd, probe)
	if shell.deny || !pyAnswered {
		return shell
	}
	return py
}

const shellReadAdvice = "[Gortex] Shell read allowed. For indexed source, `read` can also return individual symbols or a file summary."

// enrichBashShellRead answers the grep, find or source read a classified
// Bash command leads with.
func (mode Mode) enrichBashShellRead(c BashClassification, cwd string, probe fileScopeProbe) enrichResult {
	switch c.Action {
	case BashActionGrepLike, BashActionFindName:
		return mode.probeSymbolPattern("Bash", c.Pattern, cwd)

	case BashActionReadSource:
		// Bash is the door an agent falls back to the moment Read denies, so
		// it has to reach the same verdict Read does — including the silences.
		st := probe(cwd, c.Path)
		if st.ReadOnly {
			return readOnlyNativeAllowance(false)
		}
		if st.Indexed {
			var reason strings.Builder
			fmt.Fprintf(&reason,
				"[Gortex] BLOCKED: Bash `%s %s` reads indexed source (%d symbols). Use graph tools instead:\n",
				c.Primary, c.Path, st.Count)
			reason.WriteString("  - one symbol: `read(target:{symbol:\"<id>\"})`\n")
			reason.WriteString("  - file overview: `read(operation:\"summary\", target:{file:\"<path>\"})`\n")
			reason.WriteString("  - before editing: `read(operation:\"editing_context\", target:{file:\"<path>\"})`\n")
			reason.WriteString(gcxTip)
			reason.WriteString(toolref.MCPRequiredLine())
			return enrichResult{deny: true, reason: reason.String(), onDowngrade: shellReadAdvice}
		}
		if st.noGraphAnswer() {
			return enrichResult{}
		}
		// Tracked, indexable, not indexed yet — soft guidance so Bash proceeds.
		var g strings.Builder
		g.WriteString("[Gortex] Use `read` instead of Bash cat/head/tail for indexed source:\n")
		g.WriteString("  - `read(target:{symbol:\"<id>\"})` for one symbol; use operation `summary` for an overview or `editing_context` before editing\n")
		g.WriteString(gcxTip)
		g.WriteString(toolref.MCPRequiredLine())
		return enrichResult{context: g.String()}
	}

	return enrichResult{}
}

// enrichBashWrite answers a shell command that would mutate indexed source.
// The shell is the write door that skips both the graph-aware edit tools and
// the pre-write parse gate, and it used to be the one door that said nothing
// at all — so an agent that fell back to `sed -i` once had no reason to ever
// come back. It now gets the same answer Edit and Write get. The posture
// alone never blocks it, because the target is read out of a command line
// rather than named by the call: that takes GORTEX_HOOK_BLOCK_EDIT.
//
// A path the daemon does not know is left alone, mirroring enrichWrite:
// writing a new file is not a graph operation yet. The second return reports
// whether the write shape was answered at all, so the caller can fall back to
// the read classification when it was not.
func enrichBashWrite(c BashClassification, cwd string) (enrichResult, bool) {
	started := time.Now()
	write, symbolCount, indexed := firstIndexedWriteTarget(c.Writes, cwd)
	if !indexed {
		return enrichResult{}, false
	}
	logHookDecision("Bash", "", DecisionRedirectedWrite, symbolCount, time.Since(started))
	return writeRedirect(
		fmt.Sprintf(
			"Bash `%s` writes %s (indexed source, %d symbols). A shell write goes around the graph, which only catches up afterwards, and around the parse gate `edit` runs before it touches disk. Use:",
			write.Shape, write.Path, symbolCount),
		"`edit(operation:\"symbol\", target:{symbol:\"<id>\"})` for one symbol",
		"`edit(operation:\"file\", target:{file:\"<path>\"})` for a guarded replacement — this one parse-gates",
		"`edit(operation:\"write\", target:{file:\"<path>\"})` for a whole-file write — this one too",
		"`refactor(operation:\"rename\")` for a coordinated rename",
	), true
}

// firstIndexedWriteTarget returns the first recognised target the daemon
// confirms is indexed. Candidates are already capped at bashWriteProbeLimit,
// so a compound command costs a bounded number of probes rather than one per
// redirect.
func firstIndexedWriteTarget(writes []BashWrite, cwd string) (BashWrite, int, bool) {
	for _, write := range writes {
		if indexed, symbolCount := queryFileIndexed(cwd, write.Path); indexed {
			return write, symbolCount, true
		}
	}
	return BashWrite{}, 0, false
}

// daemonReachableFn is the seam tests use to fake daemon availability
// without a real socket. Production reads daemon.IsRunning.
var daemonReachableFn = daemon.IsRunning

// scopeTrackedFn asks whether a Grep/Glob directory scope contains at least
// one indexed source file. The second return separates "asked, and the answer
// is no" from "could not ask" — without it a daemon hiccup is indistinguishable
// from a proven-empty vendored tree. Tests replace it so fallback cases stay
// deterministic.
var scopeTrackedFn = scopeTrackedViaDaemon

func scopeTrackedViaDaemon(cwd, scope string) (hasSource, probeOK bool) {
	if !daemonReachableFn() {
		return false, false
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = cwd
	}
	if scope == "" {
		return false, false
	}
	if !filepath.IsAbs(scope) {
		if cwd == "" {
			return false, false
		}
		scope = filepath.Join(cwd, scope)
	}
	scope = filepath.Clean(scope)
	info, err := os.Stat(scope)
	if err != nil || !info.IsDir() {
		return false, false
	}
	result, ok := dirCoverageFn(scope, fileIndexedTimeout)
	if !ok {
		return false, false
	}
	logProbeViewFallback(daemon.ControlDirCoverage, result.View)
	return scopeTrackedFromCoverage(result)
}

// dirCoverageFn asks the daemon what a directory scope holds. Tests replace it
// to drive scopeTrackedViaDaemon's verdict without a socket.
var dirCoverageFn = dirCoverageViaDaemon

// scopeTrackedFromCoverage turns the daemon's scope answer into the hook's
// verdict, split from the transport so it is testable without a daemon.
//
// Only a completed walk that claimed nothing proves a scope holds no source.
// From the graph alone a scope mid-walk looks exactly like an excluded one.
func scopeTrackedFromCoverage(result daemon.DirCoverageResult) (hasSource, probeOK bool) {
	switch result.RepoState {
	case daemon.RepoStateLoading, daemon.RepoStateIdentityPending,
		daemon.RepoStateFailed, daemon.RepoStateMissing, daemon.RepoStatePrefixCollision:
		// A loading or unavailable repository's scope holds nothing the graph
		// will answer for, whatever its persisted rows say (see
		// fileIndexStatus).
		return false, true
	}
	if !result.Answered {
		return false, false
	}
	if result.HasSource {
		return true, true
	}
	return false, result.Walked && !result.Indexable
}

// enrichGlob denies source enumeration within a proven tracked/indexed scope.
// Pattern shape no longer creates a bypass; unproven or unavailable scopes
// retain soft guidance so the hook never blocks code it cannot identify.
func enrichGlob(toolInput map[string]any, cwdArg ...string) enrichResult {
	cwd := ""
	if len(cwdArg) > 0 {
		cwd = cwdArg[0]
	}
	return newHookRepoLookup().enrichGlob(toolInput, cwd)
}

func (lookup *hookRepoLookup) enrichGlob(toolInput map[string]any, cwd string) enrichResult {
	pattern, ok := toolInput["pattern"].(string)
	if !ok || pattern == "" {
		return enrichResult{}
	}
	if !looksLikeSourceFile(pattern) {
		return enrichResult{}
	}

	verdict := lookup.searchScope(cwd, toolInput)
	if verdict == searchScopeNonSource {
		// The enumeration is scoped to something that is not indexed source,
		// so neither the deny nor the soft guidance below describes it.
		return enrichResult{}
	}
	scope, _ := toolInput["path"].(string)
	root := lookup.worktreeRemedyRoot(cwd, scope)
	if verdict == searchScopeIndexed {
		var b strings.Builder
		fmt.Fprintf(&b, "[Gortex] BLOCKED: Glob `%s` targets indexed source. Use:\n", hookLabel(pattern))
		advice := "[Gortex] Glob allowed. For indexed filenames, `search(operation:\"files\")` is also available.\n"
		view := ""
		if root != "" {
			note := worktreeViewNote(root, nil)
			b.WriteString(note)
			advice += note
			view = ", " + worktreeViewSelector(root)
		}
		fmt.Fprintf(&b, "  - `explore(operation:\"outline\"%s)` — repository/file outline\n", view)
		fmt.Fprintf(&b, "  - `search(operation:\"files\", query:\"<name>\"%s)` — filename lookup\n", view)
		fmt.Fprintf(&b, "  - `search(operation:\"symbols\", query:\"<name>\"%s)` — symbols with file paths\n", view)
		fmt.Fprintf(&b, "  - `read(operation:\"summary\", target:{file:\"<path>\"}%s)` — a specific file overview\n", view)
		b.WriteString(gcxTip)
		b.WriteString(toolref.MCPRequiredLine())
		return enrichResult{deny: true, reason: b.String(), onDowngrade: advice}
	}

	return withWorktreeView(enrichResult{context: defaultGlobGuidance()}, root)
}

// defaultGlobGuidance is the soft-guidance message returned when a
// Glob pattern targets source files but isn't a greedy "all of this
// extension" pattern, or when the daemon is unreachable.
func defaultGlobGuidance() string {
	return "[Gortex] PREFER graph tools over Glob for source files:\n" +
		"  - symbol/file lookup: `search(operation:\"symbols\")`\n" +
		"  - file structure: `read(operation:\"summary\", target:{file:\"<path>\"})`\n" +
		"  - task-level discovery: `explore`\n" +
		"  - For migration / SQL globs (`db/migrations/*.sql`, `**/*.sql`): use `analyze kind=orphan_tables` and `kind=unreferenced_tables` to find queried-but-undeclared and provided-but-unused tables\n" +
		gcxTip +
		toolref.MCPRequiredLine()
}

// isGreedySourceGlob returns true when the pattern is a bare
// extension wildcard like `*.go`, `**/*.ts`, `src/**/*.tsx`. The
// classifier looks at the segment between the last `/` and the
// extension: if it's just `*` (or `**` collapsed), the agent is
// asking for "every source file of this kind" — exactly the shape
// `get_repo_outline` answers. Anything else (a literal filename, a
// substring wildcard like `*test*.go`) is treated as name-based
// search and not denied.
func isGreedySourceGlob(pattern string) bool {
	last := pattern
	if idx := strings.LastIndex(pattern, "/"); idx >= 0 {
		last = pattern[idx+1:]
	}
	dot := strings.LastIndex(last, ".")
	if dot <= 0 {
		return false
	}
	stem := last[:dot]
	// Bare wildcard stems indicate "all files of this extension".
	return stem == "*" || stem == "**"
}

// editBlockingEnvVar gates how hard a write redirect lands, not whether
// it happens. A write door that says nothing is how the shell quietly
// became the default one, so every door speaks in every posture and only
// the strength is gated. Turned on, it blocks at every door in the postures
// that deny. Left unset, ModeDeny still blocks the native edit tools on
// indexed source in a primary checkout. An explicit off value keeps those
// advisory too.
const editBlockingEnvVar = "GORTEX_HOOK_BLOCK_EDIT"

// editBlockingEnabled reports whether a write redirect blocks rather
// than advises. Anything besides empty/"0"/"false"/"no"/"off" enables.
func editBlockingEnabled() bool {
	return envGateEnabled(editBlockingEnvVar)
}

// editBlockingDisabled reports an explicit off value, which an unset
// variable is not.
func editBlockingDisabled() bool {
	return strings.TrimSpace(os.Getenv(editBlockingEnvVar)) != "" && !editBlockingEnabled()
}

// blocksNativeWrite reports whether the posture itself refuses a native
// write of indexed source. A linked worktree stays open: native edits there
// belong to the branch's own checkout.
func (lookup *hookRepoLookup) blocksNativeWrite(mode Mode, cwd, filePath string) bool {
	if mode != ModeDeny || editBlockingDisabled() {
		return false
	}
	abs, ok := hookAbsScopePath(filePath, cwd)
	return !ok || !lookup.linkedCheckout(abs).candidate
}

// writeRedirect renders the standard advice for mutations of indexed source.
func writeRedirect(subject string, alternatives ...string) enrichResult {
	return writeRedirectResult(writeRedirectBody(subject, alternatives...), editBlockingEnabled(),
		"To bypass this redirect: unset GORTEX_HOOK_BLOCK_EDIT, or target a path outside the tracked repos.\n")
}

func writeRedirectBody(subject string, alternatives ...string) string {
	var body strings.Builder
	body.WriteString(subject)
	body.WriteString("\n")
	for _, alternative := range alternatives {
		fmt.Fprintf(&body, "  - %s\n", alternative)
	}
	return body.String()
}

// writeRedirectResult renders standard and worktree redirects alike. Edit,
// Write, and shell writes share it so no door can drift into being the
// quiet one.
func writeRedirectResult(body string, block bool, hint string) enrichResult {
	body += "\n" + toolref.MCPRequiredLine()
	advisory := "[Gortex] " + body
	if !block {
		return enrichResult{context: advisory}
	}
	// The advisory text rides along with the deny. A posture that downgrades
	// a deny reads `context`, and handing it an empty string is how a blocking
	// door ends up quieter than an advisory one.
	return enrichResult{
		deny:    true,
		reason:  "[Gortex] BLOCKED: " + body + hint,
		context: advisory,
	}
}

// envGateEnabled reports whether a boolean env-var gate is on. Empty,
// "0", "false", "no", and "off" are off; anything else is on. Shared by
// the Edit/Write and force-compress gates so they read identically.
func envGateEnabled(name string) bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(name))) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// enrichEdit redirects whole-file edits of indexed source to the
// Gortex MCP edit tools, which don't require a prior Read and update the
// graph atomically. It carries no posture of its own, so it is advisory
// unless GORTEX_HOOK_BLOCK_EDIT is on.
func enrichEdit(toolInput map[string]any, cwd string) enrichResult {
	return enrichEditWithProbe(toolInput, cwd, queryFileIndexScope)
}

func enrichEditWithProbe(toolInput map[string]any, cwd string, probe fileScopeProbe) enrichResult {
	return newHookRepoLookup().enrichNativeWrite("Edit", toolInput, cwd, probe, ModeEnrich)
}

// enrichWrite mirrors enrichEdit for whole-file Write. New files
// (not yet indexed) pass through; rewrites of existing indexed
// files are redirected to `edit_file` / `write_file`.
func enrichWrite(toolInput map[string]any, cwd string) enrichResult {
	return enrichWriteWithProbe(toolInput, cwd, queryFileIndexScope)
}

func enrichWriteWithProbe(toolInput map[string]any, cwd string, probe fileScopeProbe) enrichResult {
	return newHookRepoLookup().enrichNativeWrite("Write", toolInput, cwd, probe, ModeEnrich)
}

func (lookup *hookRepoLookup) enrichNativeWrite(tool string, toolInput map[string]any, cwd string, probe fileScopeProbe, mode Mode) enrichResult {
	filePath, _ := toolInput["file_path"].(string)
	if filePath == "" || !looksLikeSourceFile(filePath) {
		return enrichResult{}
	}
	st := probe(cwd, filePath)
	if st.ReadOnly {
		return readOnlyNativeAllowance(true)
	}
	if !st.Indexed {
		return enrichResult{}
	}
	if root := lookup.worktreeRemedyRoot(cwd, filePath); root != "" {
		// A linked checkout can be in scope with only its primary configured.
		// Show the supported file operation in the target's exact view.
		operation, calls := "file", "Edits"
		if tool == "Write" {
			operation, calls = "write", "Writes"
		}
		var body strings.Builder
		fmt.Fprintf(&body, "%s of %s (indexed source). %s require an exact worktree view.\n", tool, hookLabel(filePath), calls)
		body.WriteString(worktreeViewNote(root, st.View))
		fmt.Fprintf(&body, "  - `edit(operation:%q, target:{file:\"<absolute path>\"}, %s)`\n", operation, worktreeViewSelector(root))
		return writeRedirectResult(body.String(), editBlockingEnabled(), "To return to advisory mode, unset GORTEX_HOOK_BLOCK_EDIT.\n")
	}
	redirect := writeRedirect
	if lookup.blocksNativeWrite(mode, cwd, filePath) {
		redirect = func(subject string, alternatives ...string) enrichResult {
			return writeRedirectResult(writeRedirectBody(subject, alternatives...), true,
				"The deny posture blocks native edits of indexed source. Set GORTEX_HOOK_BLOCK_EDIT=0 to make them advisory.\n")
		}
	}
	if tool != "Write" {
		return redirect(
			fmt.Sprintf("%s of %s (indexed source). Use Gortex MCP edit tools — they don't require a prior Read and update the graph atomically:", tool, hookLabel(filePath)),
			"choose `edit` operation `symbol`, `file`, or `batch`; for example `edit(operation:\"file\", target:{file:\"<path>\"})`",
			"`refactor(operation:\"rename\")` for a coordinated rename",
		)
	}
	return redirect(
		fmt.Sprintf("Write of %s (indexed source — would overwrite existing tracked file). Use:", hookLabel(filePath)),
		"`edit(operation:\"write\")` for a whole-file write",
		"`edit(operation:\"file\")` for a guarded replacement",
	)
}

// nativeFileTool reports whether tool is a native tool that names a file or
// search path of its own.
func nativeFileTool(tool string) bool {
	switch tool {
	case "Read", "Grep", "Glob", "Edit", "Write", "MultiEdit":
		return true
	}
	return false
}

func looksLikeSourceFile(path string) bool {
	sourceExts := []string{
		".go", ".ts", ".tsx", ".js", ".jsx", ".py", ".rs", ".java",
		".kt", ".scala", ".swift", ".php", ".rb", ".ex", ".exs",
		".c", ".h", ".cpp", ".cc", ".cxx", ".hpp", ".cs",
		".sql", ".proto", ".sh", ".bash",
	}
	lower := strings.ToLower(path)
	for _, ext := range sourceExts {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// toFloat64 attempts to convert an any value to float64.
// JSON numbers are decoded as float64 by encoding/json.
func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
