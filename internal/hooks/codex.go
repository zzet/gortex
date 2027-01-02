package hooks

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/modelhint"
)

// CodexMode is deliberately separate from the cross-agent hook Mode: Codex's
// compatibility default must remain advisory even though the generic hook
// command defaults to deny for Claude Code.
type CodexMode int

const (
	CodexModeEnrich CodexMode = iota
	CodexModeDeny
	CodexModeRewrite
	CodexModeSuppress
)

func ParseCodexMode(value string) CodexMode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "deny", "hard-deny":
		return CodexModeDeny
	case "rewrite", "input-rewrite":
		return CodexModeRewrite
	case "suppress", "replace-output", "output-suppression":
		return CodexModeSuppress
	default:
		return CodexModeEnrich
	}
}

func (m CodexMode) String() string {
	switch m {
	case CodexModeDeny:
		return "deny"
	case CodexModeRewrite:
		return "rewrite"
	case CodexModeSuppress:
		return "suppress"
	default:
		return "enrich"
	}
}

// RunCodex handles the Codex hook wire shape. Advisory enrich remains the
// default. Operators may opt into hard deny, conservative input rewrite, or
// supported PostToolUse result replacement (the current Codex release rejects
// the nominal suppressOutput field, so suppress mode never emits it).
func RunCodex(port int, selected ...CodexMode) {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return
	}
	runCodex(data, port, selected...)
}

func runCodex(data []byte, port int, selected ...CodexMode) {
	var peek struct {
		HookEventName string          `json:"hook_event_name"`
		ToolName      string          `json:"tool_name"`
		ToolUseID     string          `json:"tool_use_id"`
		ToolInput     json.RawMessage `json:"tool_input"`
		SessionID     string          `json:"session_id"`
		PromptID      string          `json:"prompt_id"`
		AgentID       string          `json:"agent_id"`
		CWD           string          `json:"cwd"`
		// Codex sends the active model slug on every hook event. Claude Code
		// does not, which is why its hint has to be recovered from the
		// transcript; here it is simply handed to us.
		Model string `json:"model"`
	}
	if err := json.Unmarshal(data, &peek); err != nil {
		return
	}
	captureCodexModelHint(peek.HookEventName, peek.CWD, peek.Model)
	mode := CodexModeEnrich
	if len(selected) > 0 {
		mode = selected[0]
	}
	setHookCWD(peek.CWD)
	defer setHookCWD("")

	// Codex has specialized Bash and Gortex-read handlers, so enforce the
	// shared terminal contract before dispatch. Codex permits tool_input to be
	// any JSON value. Only a structured continuation can pass the marker.
	var localizationArguments map[string]any
	if peek.HookEventName == "PreToolUse" && localizationNavigationTool(peek.ToolName) {
		_ = json.Unmarshal(peek.ToolInput, &localizationArguments)
	}
	if peek.HookEventName == "PreToolUse" && enforceLocalizationTerminalPreToolUse(HookInput{
		HookEventName: peek.HookEventName,
		ToolName:      peek.ToolName,
		ToolUseID:     peek.ToolUseID,
		ToolInput:     localizationArguments,
		SessionID:     peek.SessionID,
		PromptID:      peek.PromptID,
		AgentID:       peek.AgentID,
		CWD:           peek.CWD,
	}, time.Now()) {
		return
	}

	switch {
	case peek.HookEventName == "Stop":
		// Codex uses the same stop_hook_active and last_assistant_message
		// fields as the shared Stop handler. Unsupported/older hosts omit the
		// message and therefore fail open in runPostTask. The briefing rides
		// Codex's Stop envelope, which rejects hookSpecificOutput (#779).
		runPostTaskWith(data, port, codexStopBriefing)
	case peek.HookEventName == "SessionStart":
		runSessionStart(data, port)
	case peek.HookEventName == "PreToolUse" && peek.ToolName == "Bash":
		switch mode {
		case CodexModeDeny:
			runCodexBashHardDeny(data, port)
		case CodexModeRewrite:
			runCodexBashRewrite(data, port)
		default:
			runPreToolUseForHost(data, port, ModeEnrich, preToolUseCodex)
		}
	case peek.HookEventName == "PreToolUse" && CodeModeExecTool(peek.ToolName):
		runCodexCodeMode(data, port, mode)
	case peek.HookEventName == "PreToolUse" && (peek.ToolName == "apply_patch" || gortexMutationHookName(peek.ToolName)):
		runCodexMutationPreToolUse(data, mode)
	case peek.HookEventName == "PreToolUse" && codexLocalizationPreToolUseTool(peek.ToolName):
		runCodexLocalizationPreToolUse(data, mode)
	case peek.HookEventName == "PostToolUse" && (peek.ToolName == "Bash" || peek.ToolName == "apply_patch" || localizationNavigationTool(peek.ToolName) || gortexMutationHookName(peek.ToolName)):
		runCodexPostToolUse(data, port, mode)
	case peek.HookEventName == "UserPromptSubmit":
		// Re-surface graph symbols relevant to the prompt on every turn.
		// Codex forgets MCP tools as context grows, so a SessionStart
		// orientation alone fades; this lands a fresh, prompt-specific
		// nudge at the top of each turn (the wire shape is shared with
		// Claude Code — hookSpecificOutput.additionalContext).
		runUserPromptSubmit(data)
	}
}

// captureCodexModelHint records which model is driving this Codex session so
// the daemon can attribute savings to it. Without a writer of its own, a Codex
// session either recorded no model or — worse, before the reader learned to
// check the hint's agent — inherited whichever model Claude Code last
// announced for the same working directory.
//
// Only the once-per-session and once-per-turn events write. PreToolUse fires
// hundreds of times per session and would turn a 12-hour hint into a
// per-tool-call disk write for no extra freshness.
func captureCodexModelHint(event, cwd, model string) {
	switch event {
	case "SessionStart", "UserPromptSubmit":
	default:
		return
	}
	if strings.TrimSpace(model) == "" {
		return
	}
	// Tagged with the agent name; modelhint.SameClient bridges it to the
	// "codex-mcp-client" the MCP session reports.
	modelhint.Write(cwd, model, "codex")
}

func runCodexMutationPreToolUse(data []byte, mode CodexMode) {
	var e codexBatchEvent
	if !e.decode(data) {
		return
	}
	if mode == CodexModeDeny && e.ToolName == "apply_patch" && denyCodexPatch(e.HookInput) {
		return // a refused patch is never credited
	}
	if strings.TrimSpace(e.SessionID) == "" {
		return
	}
	switch {
	case e.ToolName == "apply_patch":
		recordCodexPatch(e.HookInput)
	case isBatchTool(e.ToolName, e.ToolInput):
		items := commitBatchItems(e.ToolName, e.ToolInput)
		if !codexBatchTool(e.ToolName) || len(items) == 0 {
			return // never record a preview or status lookup
		}
		if !batchIdentity(e.HookInput) || !runCodexBatchPreToolUse(e, mode) {
			// Keep path-only attribution for unarmed requests, including legacy
			// JSON-encoded edits. Armed calls must wait for verified evidence.
			e.ToolInput = map[string]any{"changes": items}
			recordSessionWriteTargets(e.HookInput)
		}
	case gortexMutationHookTool(e.ToolName, e.ToolInput):
		if dry, present := batchArgument(e.ToolInput, "dry_run"); !present || dry == false {
			recordSessionWriteTargets(e.HookInput)
		}
	}
}

// denyCodexPatch refuses a patch that changes the contents of indexed source,
// on the terms Edit gets in the generic deny posture. One such file refuses
// the whole patch, because Codex applies it as one call. Deletions and new
// files pass.
func denyCodexPatch(input HookInput) bool {
	started := time.Now()
	daemonUp, denied := daemonReachableFn(), false
	defer func() {
		logHookEffectiveness("PreToolUse", denied, daemonUp, 0, time.Since(started))
	}()
	if !daemonUp {
		return false
	}
	probe := sessionFileScopeProbe(input.SessionID)
	for _, path := range codexPatchTargets(input, "*** Update File", "*** Add File") {
		result := ModeDeny.enrichWithProbe(HookInput{
			ToolName:  "Edit",
			ToolInput: map[string]any{"file_path": path},
			SessionID: input.SessionID,
			CWD:       input.CWD,
		}, 0, probe)
		if result.deny {
			denied = true
			emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
				HookEventName:            "PreToolUse",
				PermissionDecision:       "deny",
				PermissionDecisionReason: result.reason,
			}})
			return true
		}
	}
	return false
}

func recordCodexPatch(input HookInput) {
	targets := codexPatchTargets(input, "*** Add File", "*** Update File", "*** Delete File", "*** Move to")
	if len(targets) != 0 {
		updateSessionState(input.SessionID, func(st *sessionState) bool {
			return st.recordWrites(targets, strings.TrimSpace(input.AgentID) != "")
		})
	}
}

// Codex sends the patch as tool_input.command, including when a shell call
// was intercepted. Only headers in column zero name targets; a diff line can
// itself contain a header. A move changes both the source and destination.
func codexPatchTargets(input HookInput, kinds ...string) []string {
	patch, _ := input.ToolInput["command"].(string)
	header, body, _ := strings.Cut(strings.TrimSpace(patch), "\n")
	if strings.TrimSuffix(header, "\r") != "*** Begin Patch" || !strings.HasSuffix(body, "\n*** End Patch") {
		return nil
	}
	var targets []string
	for line := range strings.SplitSeq(body, "\n") {
		kind, name, ok := strings.Cut(line, ": ")
		if !ok || !slices.Contains(kinds, kind) {
			continue
		}
		if path, ok := hookAbsScopePath(name, input.CWD); ok {
			appendCapped(&targets, path)
		}
		if len(targets) >= sessionWritePathsPerCall {
			break
		}
	}
	return targets
}

func runCodexBashHardDeny(data []byte, port int) {
	started := time.Now()
	var input HookInput
	if err := json.Unmarshal(data, &input); err != nil || input.HookEventName != "PreToolUse" || input.ToolName != "Bash" {
		return
	}
	daemonUp := daemonReachableFn()
	emitted := false
	defer func() {
		logHookEffectiveness("PreToolUse", emitted, daemonUp, hookAlternationSegmentCount(input), time.Since(started))
	}()

	// Daemon outage: the deny posture stands down entirely (#486) — both the
	// deny escalation and its advisory fallback mandate MCP operations the
	// daemon cannot currently serve.
	if !daemonUp {
		return
	}

	result := codexBashPreToolResult(input, port, CodexModeDeny)
	if result.context == "" && !result.deny {
		return
	}
	hso := &HookSpecificOutput{HookEventName: "PreToolUse"}
	if result.deny {
		hso.PermissionDecision = "deny"
		hso.PermissionDecisionReason = result.reason
	} else {
		hso.AdditionalContext = result.context
	}
	emitted = true
	emitPreToolUse(HookOutput{HookSpecificOutput: hso})
}

func codexBashPreToolResult(input HookInput, port int, mode CodexMode) enrichResult {
	if mode != CodexModeDeny {
		return ModeEnrich.evaluateToolCall(input, false, port)
	}
	result := enrich(input, port)
	command := fmt.Sprint(input.ToolInput["command"])
	classification := classifyBashCommand(command)
	searchShape := classification.Action == BashActionGrepLike || classification.Action == BashActionFindName
	workspaceScoped := !searchShape || bashSearchTargetsWorkspace(command, input.CWD, classification.Action)
	if result.deny && searchShape && !workspaceScoped {
		// A graph hit does not prove an explicitly external grep/find target is
		// indexed. Keep the reminder but never block that command.
		result = enrichResult{context: defaultGrepGuidance()}
	}
	if !result.deny && workspaceScoped &&
		classification.Action == BashActionGrepLike && result.context != "" &&
		codexTextSearchHitFn(port, classification.Pattern) {
		result.deny = true
		result.reason = "[Gortex] BLOCKED by opt-in Codex deny posture. Use the public MCP search/relations operations instead of a raw source search.\n" + result.context
		result.context = ""
	}
	return result
}

// codexTextSearchHitFn confirms that a raw regex/literal search actually has
// an indexed-code match before the opt-in deny posture blocks it. Keeping the
// check behind a seam makes the hard-deny boundary testable without a daemon.
var codexTextSearchHitFn = codexTextSearchHasHit

func codexTextSearchHasHit(port int, pattern string) bool {
	if strings.TrimSpace(pattern) == "" {
		return false
	}
	raw := callServerTool(port, "search_text", map[string]any{
		"query": pattern, "regexp": true, "limit": 1,
	})
	var result struct {
		Count int `json:"count"`
	}
	return json.Unmarshal([]byte(raw), &result) == nil && result.Count > 0
}

// bashSearchTargetsWorkspace accepts only a single grep/find command whose
// explicit search roots stay under cwd. Compound commands remain advisory;
// an absolute or ../ scope outside the workspace can never be hard-denied just
// because the same pattern happens to exist in the graph.
func bashSearchTargetsWorkspace(command, cwd string, action BashAction) bool {
	if !simpleBashCommand(command) {
		return false
	}
	tokens := tokenize(command)
	for len(tokens) > 0 && (tokens[0] == "sudo" || tokens[0] == "time" ||
		(strings.Contains(tokens[0], "=") && !strings.HasPrefix(tokens[0], "-"))) {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return false
	}
	var scopes []string
	switch action {
	case BashActionGrepLike:
		_, patternAt, ok := extractGrepPatternAt(tokens)
		if !ok {
			return false
		}
		first := patternAt + 1
		if grepReadsPatternFile(tokens) {
			first = 1 // no word is the pattern, so every operand is a path
		}
		for i := first; i < len(tokens); i++ {
			token := tokens[i]
			if token == "--" {
				scopes = append(scopes, tokens[i+1:]...)
				break
			}
			if strings.HasPrefix(token, "-") && token != "-" {
				i += grepOptionWidth(tokens[0], token) - 1
				continue
			}
			scopes = append(scopes, token)
		}
	case BashActionFindName:
		for _, token := range tokens[1:] {
			if strings.HasPrefix(token, "-") || token == "!" || token == "(" {
				break
			}
			scopes = append(scopes, token)
		}
	default:
		return false
	}
	if len(scopes) == 0 {
		scopes = []string{"."}
	}
	for _, scope := range scopes {
		if !pathWithinWorkspace(cwd, scope) {
			return false
		}
	}
	return true
}

// grepReadsPatternFile reports whether a grep or rg invocation takes its
// patterns from a file (-f, --file).
func grepReadsPatternFile(tokens []string) bool {
	for i := 1; i < len(tokens) && tokens[i] != "--"; i++ {
		if ok, _ := grepPatternFileOption(tokens[0], tokens[i]); ok {
			return true
		}
		if strings.HasPrefix(tokens[i], "-") {
			i += grepOptionWidth(tokens[0], tokens[i]) - 1 // a value such as `-e -f` is not an option
		}
	}
	return false
}

// grepPatternFileOption reports whether token is the pattern-file option:
// `-f`, `--file`, or a short cluster that ends in it, such as `-rf`.
// nextIsValue means the file is the next word instead of part of token.
func grepPatternFileOption(tool, token string) (ok, nextIsValue bool) {
	if name, _, attached := strings.Cut(token, "="); name == "--file" {
		return true, !attached
	}
	if tool == "ag" || strings.HasPrefix(token, "--") || !strings.HasPrefix(token, "-") {
		return false, false // ag's -f follows symlinks
	}
	shortWithArg := grepShortFlagsTakingArg
	if tool == "rg" {
		shortWithArg = rgShortFlagsTakingArg
	}
	// The first option that takes a value owns the rest of the cluster.
	at := strings.IndexAny(token, shortWithArg)
	if at < 0 || token[at] != 'f' {
		return false, false
	}
	return true, at == len(token)-1
}

func pathWithinWorkspace(cwd, scope string) bool {
	if strings.TrimSpace(scope) == "" || scope == "-" {
		return false
	}
	// The shell expands a leading `~`, so judge the path it will hand over.
	if strings.HasPrefix(scope, "~") {
		expanded, ok := literalShellPath(scope)
		if !ok {
			return false
		}
		scope = expanded
	}
	root, err := filepath.Abs(cwd)
	if err != nil || strings.TrimSpace(cwd) == "" {
		root = ""
	}
	candidate := filepath.Clean(scope)
	if root == "" {
		return !filepath.IsAbs(candidate) && candidate != ".." && !strings.HasPrefix(candidate, ".."+string(filepath.Separator))
	}
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func codexMCPReadPreToolUseTool(toolName string) bool {
	switch toolName {
	case gortexCompactReadTool, gortexReadFileTool, gortexEditingContextTool:
		return true
	default:
		return false
	}
}

func codexLocalizationPreToolUseTool(toolName string) bool {
	return codexMCPReadPreToolUseTool(toolName) || localizationNavigationTool(toolName)
}

func runCodexLocalizationPreToolUse(data []byte, mode CodexMode) {
	started := time.Now()
	var input HookInput
	if err := json.Unmarshal(data, &input); err != nil {
		return
	}
	if input.HookEventName != "PreToolUse" || !codexLocalizationPreToolUseTool(input.ToolName) {
		return
	}

	updatedInput := map[string]any(nil)
	if turn, ok := currentLocalizationTurnState(input.SessionID, input.PromptID, input.AgentID, input.CWD); ok {
		if authToken, ready := snapshotLocalizationToolUseWithAuth(input, turn.Identity); ready {
			updatedInput = localizationPreToolUpdatedInput(input, authToken, turn.ProblemStatement)
		}
	}

	daemonUp := daemonReachableFn()
	emitted := false
	defer func() {
		logHookEffectiveness("PreToolUse", emitted, daemonUp, 0, time.Since(started))
	}()

	ctx := ""
	if daemonUp && codexMCPReadPreToolUseTool(input.ToolName) {
		ctx = gortexReadNudge(input.ToolName, input.ToolInput)
	}
	if ctx == "" && updatedInput == nil {
		return
	}
	hso := &HookSpecificOutput{
		HookEventName:     "PreToolUse",
		AdditionalContext: ctx,
		UpdatedInput:      updatedInput,
	}
	if updatedInput != nil {
		// Codex requires every input rewrite to carry an explicit allow.
		// Unlike Claude Code, it does not accept ask with updatedInput.
		hso.PermissionDecision = "allow"
	}
	if ctx != "" {
		switch mode {
		case CodexModeDeny:
			hso.AdditionalContext = ""
			hso.UpdatedInput = nil
			hso.PermissionDecision = "deny"
			hso.PermissionDecisionReason = ctx
		case CodexModeRewrite:
			hso.PermissionDecision = "allow"
			rewritten := rewrittenGortexReadInput(input.ToolName, input.ToolInput)
			for key, value := range updatedInput {
				rewritten[key] = value
			}
			hso.UpdatedInput = rewritten
		}
	}
	emitted = true
	emitPreToolUse(HookOutput{HookSpecificOutput: hso})
}

// Kept for existing callers that exercise the read-only Codex path directly.
func runCodexMCPReadPreToolUse(data []byte, mode CodexMode) {
	runCodexLocalizationPreToolUse(data, mode)
}

func rewrittenGortexReadInput(toolName string, input map[string]any) map[string]any {
	out := cloneStringAnyMap(input)
	switch strings.TrimSpace(toolName) {
	case gortexCompactReadTool, "read":
		options, _ := input["options"].(map[string]any)
		options = cloneStringAnyMap(options)
		options["compress_bodies"] = true
		out["options"] = options
	default:
		out["compress_bodies"] = true
	}
	return out
}

func cloneStringAnyMap(input map[string]any) map[string]any {
	out := make(map[string]any, len(input)+1)
	for key, value := range input {
		out[key] = value
	}
	return out
}

func runCodexBashRewrite(data []byte, port int) {
	started := time.Now()
	var input HookInput
	if err := json.Unmarshal(data, &input); err != nil || input.HookEventName != "PreToolUse" || input.ToolName != "Bash" {
		return
	}
	daemonUp := daemonReachableFn()
	emitted := false
	defer func() {
		logHookEffectiveness("PreToolUse", emitted, daemonUp, hookAlternationSegmentCount(input), time.Since(started))
	}()

	// Daemon outage: stand down (#486). Rewriting a working `cat` into a
	// `gortex call read` that cannot be served would break the command
	// outright, and the advisory fallback mandates the same unusable tools.
	if !daemonUp {
		return
	}

	// Rewriting and advisory fallback are two branches of one door decision.
	// Reuse its exact coverage observation rather than probing again on a
	// read-only/unreached result that cannot be rewritten.
	query := sessionFileScopeProbe(input.SessionID)
	var observed fileIndexStatus
	var observedCWD, observedPath string
	checked := false
	probe := func(cwd, path string) fileIndexStatus {
		if !checked || cwd != observedCWD || path != observedPath {
			observed = query(cwd, path)
			observedCWD, observedPath, checked = cwd, path, true
		}
		return observed
	}
	if updated, message, ok := rewrittenCodexBashInput(input, probe); ok {
		emitted = true
		emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
			HookEventName:      "PreToolUse",
			AdditionalContext:  message,
			PermissionDecision: "allow",
			UpdatedInput:       updated,
		}})
		return
	}

	result := applyMode(input, false, ModeEnrich, ModeEnrich.enrichWithProbe(input, port, probe))
	if result.context == "" {
		return
	}
	emitted = true
	emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
		HookEventName:     "PreToolUse",
		AdditionalContext: result.context,
	}})
}

// rewrittenCodexBashInput rewrites only a single, unpiped `cat <source>` for
// a file the daemon confirms is indexed. Head/tail, compound commands,
// redirects, and search/list shapes retain advisory behavior because changing
// their output contract could alter caller semantics.
func rewrittenCodexBashInput(input HookInput, probe fileScopeProbe) (map[string]any, string, bool) {
	command, _ := input.ToolInput["command"].(string)
	classification := classifyBashCommand(command)
	if classification.Action != BashActionReadSource || classification.Primary != "cat" || !simpleBashCommand(command) {
		return nil, "", false
	}
	st := probe(input.CWD, classification.Path)
	if st.ReadOnly || !st.Indexed {
		return nil, "", false
	}
	args, err := json.Marshal(map[string]any{"target": map[string]any{"file": classification.Path}})
	if err != nil {
		return nil, "", false
	}
	updated := cloneStringAnyMap(input.ToolInput)
	updated["command"] = "gortex call read --json " + shellSingleQuote(string(args))
	return updated, fmt.Sprintf("[Gortex] Rewrote indexed source read %s to the exact public read mirror.", hookLabel(classification.Path)), true
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func runCodexPostToolUse(data []byte, port int, mode CodexMode) {
	started := time.Now()
	var input postHookInput
	if err := json.Unmarshal(data, &input); err != nil {
		return
	}
	if input.HookEventName != "PostToolUse" {
		return
	}
	// Doctor counts PostToolUse records as hook runs, so every dispatched
	// invocation must land exactly one — including the shapes this hook has
	// nothing to say about (a non-search Bash command, a localization tool
	// call without a terminal receipt). Otherwise a hook Codex demonstrably
	// ran reads as "configured but never ran" (#832). Paths that record their
	// own outcome set recorded; the fallback does no daemon I/O, so it
	// leaves reachability unknown rather than faking a sample.
	recorded := false
	defer func() {
		if !recorded {
			logHookEffectivenessUnknown("PostToolUse", false, 0, time.Since(started))
		}
	}()
	if codexBatchTool(input.ToolName) && isBatchTool(input.ToolName, input.ToolInput) {
		observeCodexBatch(data)
	}
	if observeMutationFallback(input, time.Now()) {
		return
	}
	if localizationNavigationTool(input.ToolName) {
		if terminal, observed := observeLocalizationTerminal(data); observed {
			// Same accounting as the Claude Code path (runPostToolUse).
			recorded = true
			localizationTerminalTelemetry("observed", emitLocalizationTerminalContext(terminal), started)
		}
		return
	}
	if input.ToolName == "apply_patch" {
		daemonUp := daemonReachableFn()
		ctx := ""
		// Daemon outage: the mutation briefing is built from daemon answers
		// only, so skip its round-trips instead of paying them just to
		// render nothing (#486).
		if daemonUp {
			ctx = buildMutationBriefing(port, sessionScope{
				SessionID: input.SessionID,
				CWD:       firstNonEmpty(input.CWD, loadHookCWD()),
			})
		}
		emitted := ctx != ""
		recorded = true
		logHookEffectiveness("PostToolUse", emitted, daemonUp, 0, time.Since(started))
		if !emitted {
			return
		}
		emitPostToolContext(ctx, mode == CodexModeSuppress)
		return
	}
	if input.ToolName != "Bash" {
		return
	}

	cmd, _ := input.ToolInput["command"].(string)
	classification := classifyBashCommand(cmd)
	switch classification.Action {
	case BashActionGrepLike:
		// Codex wraps grep/rg/ag in Bash. Re-label that narrow shape as Grep so
		// the existing PostToolUse enrichment can parse path:line output and do
		// the graph lookup without changing Claude Code behavior.
		input.ToolName = "Grep"
	case BashActionFindName, BashActionFileList:
		input.ToolName = "Glob"
	case BashActionReadSource, BashActionReadRange:
		if classification.Path == "" {
			return
		}
		if input.ToolInput == nil {
			input.ToolInput = make(map[string]any)
		}
		input.ToolName = "Read"
		input.ToolInput["file_path"] = classification.Path
	default:
		return
	}

	normalized, err := json.Marshal(input)
	if err != nil {
		return
	}
	if mode != CodexModeSuppress {
		// Carry the original tool across the second decode.
		recorded = true
		runPostToolUseWithOrigin(normalized, true)
		return
	}
	daemonUp := daemonReachableFn()
	ctx := ""
	// Same stand-down as runPostToolUse's own gate (#486): the follow-ups
	// need daemon answers and point at tools an outage cannot serve.
	if daemonUp {
		input.fromBash = true
		ctx = postToolContext(input)
	}
	emitted := ctx != ""
	recorded = true
	logHookEffectiveness("PostToolUse", emitted, daemonUp, 0, time.Since(started))
	if emitted {
		emitPostToolContext(ctx, true)
	}
}
