package hooks

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// postTaskDiffScope is the detect_changes scope both Stop-hook briefings
// measure. "all" == `git diff HEAD`: staged and unstaged changes to tracked
// files. The previous "unstaged" hid staged work entirely, so a session that
// staged its edits got a briefing about only what it had *not* staged.
// Untracked files are invisible to every scope — MapGitDiff parses git diff
// output, which never lists them.
const postTaskDiffScope = "all"

// postTaskScopePhrase describes postTaskDiffScope in prose. Kept beside the
// constant so the scope we request and the scope we claim cannot drift.
const postTaskScopePhrase = "uncommitted (staged + unstaged) changes to tracked files"

// PostTaskInput is the JSON structure Claude Code sends to Stop hooks.
// stop_hook_active is true when the hook is already being rerun (another
// Stop hook asked the agent to continue) — we must skip in that case to
// avoid recursion.
type PostTaskInput struct {
	HookEventName        string `json:"hook_event_name"`
	SessionID            string `json:"session_id"`
	PromptID             string `json:"prompt_id"`
	AgentID              string `json:"agent_id"`
	TranscriptPath       string `json:"transcript_path"`
	CWD                  string `json:"cwd"`
	LastAssistantMessage string `json:"last_assistant_message"`
	StopHookActive       bool   `json:"stop_hook_active"`
}

// runPostTask handles a Stop hook invocation with the raw stdin bytes.
// It runs diagnostics on any changed symbols (dead-code, test targets,
// guards, contract violations) and injects the findings as informational
// additionalContext.
//
// Degrades silently when: the bridge is unreachable, detect_changes gave no
// result (not answered within its budget, or refused late by a busy daemon),
// detect_changes answered with a transient pending state (pending or
// files_pending; #2766), there are no changes, the session was already given
// the same report, GORTEX_HOOK_STOP_DIAGNOSTICS=off, or stop_hook_active is
// true. Non-pending non-ready graph states (failed, stale, superseded) still
// report a short notice saying diagnostics could not run. A host can answer
// additionalContext on Stop with another turn (#2766), so whatever is emitted
// here must carry something to act on.
func runPostTask(data []byte, port int) {
	runPostTaskWith(data, port, claudeStopBriefing)
}

// claudeStopBriefing wraps the briefing in Claude Code's
// hookSpecificOutput.additionalContext envelope.
func claudeStopBriefing(briefing string) HookOutput {
	return HookOutput{
		HookSpecificOutput: &HookSpecificOutput{
			HookEventName:     "Stop",
			AdditionalContext: briefing,
		},
	}
}

// codexStopBriefing carries the briefing as a top-level systemMessage.
// Codex's Stop output schema is closed (additionalProperties: false) and
// has no hookSpecificOutput, so the Claude envelope fails validation with
// "invalid stop hook JSON output" (#779). decision:block would validate
// too, but it forces another turn on every dirty working tree.
func codexStopBriefing(briefing string) HookOutput {
	return HookOutput{SystemMessage: briefing}
}

// runPostTaskWith is runPostTask with a host-specific envelope for the
// diagnostics briefing. The claim-check block (decision/reason) is valid
// on every host, so it does not go through wrap.
//
// The whole invocation, the repeat gate and the output included, runs inside
// stopHookBudget from here: one absolute deadline covers every daemon call.
func runPostTaskWith(data []byte, port int, wrap func(briefing string) HookOutput) {
	defer beginStopDeadline(time.Now())()
	var input PostTaskInput
	if err := json.Unmarshal(data, &input); err != nil {
		return
	}
	if input.HookEventName != "Stop" {
		return
	}
	claimCheck, briefing := postTaskFindings(input, port)
	var output HookOutput
	switch {
	case claimCheck != "":
		output = HookOutput{Decision: "block", Reason: claimCheck}
	case briefing != "":
		output = wrap(briefing)
	default:
		return
	}
	out, err := json.Marshal(output)
	if err != nil {
		return
	}
	fmt.Print(string(out))
}

// postTaskFindings runs the Stop checks every host shares: the claim check,
// which asks the agent to keep working, and otherwise the diagnostics
// briefing. At most one is non-empty, and both are empty on a rerun Stop.
func postTaskFindings(input PostTaskInput, port int) (claimCheck, briefing string) {
	started := time.Now()
	_ = clearLocalizationProblemStatementForTurn(input.SessionID, input.PromptID, input.AgentID, input.CWD)
	defer func() {
		logHookEffectiveness("Stop", claimCheck != "" || briefing != "", daemonReachableFn(), 0, time.Since(started))
	}()
	// Prevent recursion — if we're already rerunning a Stop hook, don't fire again.
	if input.StopHookActive {
		return "", ""
	}
	if claimCheck = localizationClaimCheck(input); claimCheck != "" {
		return claimCheck, ""
	}
	return "", stopBriefing(port, sessionScope{
		SessionID: input.SessionID,
		CWD:       firstNonEmpty(input.CWD, loadHookCWD()),
	})
}

// stopBriefing is the end-of-turn diagnostics briefing every host shares. It
// is empty when the user opted out, when there is nothing to report, and when
// the session was already given this exact report: Stop fires after every
// turn, and an unchanged report repeated each time is noise the agent tends
// to answer, which costs a turn per stop.
func stopBriefing(port int, scope sessionScope) string {
	if StopDiagnosticsDisabled() {
		return ""
	}
	// Hosts that reach this without runPostTaskWith start the clock here.
	defer beginStopDeadline(time.Now())()
	return gateStopReport(scope.SessionID, buildPostTaskReport(port, scope))
}

// changedSymbol is one entry of detect_changes' changed_symbols list.
// FilePath carries the graph node's file, which is repo-prefixed in
// multi-repo mode while changed_files is not — see attributeChanges.
type changedSymbol struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	FilePath string `json:"file_path"`
}

// changeSet is the slice of a detect_changes response both Stop-hook
// briefings read. Scope/Repo/RepoRoot are echoed by the handler so the
// briefing can name the tree it actually diffed instead of guessing.
type changeSet struct {
	ChangedFiles   []string        `json:"changed_files"`
	ChangedSymbols []changedSymbol `json:"changed_symbols"`
	Risk           string          `json:"risk"`
	Summary        string          `json:"summary"`
	Scope          string          `json:"scope"`
	Repo           string          `json:"repo"`
	RepoRoot       string          `json:"repo_root"`
	// The label of an answer whose relations lag: graph_freshness on a
	// primary checkout, graph_status on a worktree.
	GraphFreshness   string `json:"graph_freshness"`
	GraphStatus      string `json:"graph_status"`
	PendingFileCount int    `json:"pending_file_count"`
	// FilesPending marks an answer given at the deadline before git listed
	// the changed files: RepoRoot is known, ChangedFiles is not.
	FilesPending bool `json:"files_pending"`
}

// detectChangesBudget bounds the detect_changes round trip of a briefing. A
// daemon still publishing edits answers inside it with a labelled partial; a
// stalled one is reported rather than waited on.
const detectChangesBudget = 300 * time.Millisecond

// detectChangesWait is how far into the budget the briefing's wait_deadline
// lets the daemon wait for pending edits before it labels them. The rest of
// the budget is for the diff walk and the transport.
const detectChangesWait = detectChangesBudget / 2

// detectChangesAnswerBy is the briefing's answer_deadline: late enough that a
// labelled partial bounded by detectChangesWait still arrives first, early
// enough to leave the transport the rest of the budget.
const detectChangesAnswerBy = detectChangesBudget - 50*time.Millisecond

// detectChangeSet asks the bridge for the current diff and decodes it.
// answered is false when the bridge did not reply within detectChangesBudget,
// or a daemon it reached replied with nothing once detectChangesWait had
// passed; changes is nil when it is unreachable or the payload is unusable.
func detectChangeSet(port int) (changes *changeSet, answered bool) {
	started := time.Now()
	raw, replied, reached := callServerToolWithin(port, "detect_changes", map[string]any{
		"scope": postTaskDiffScope,
		// The briefings never read by_depth; summary_only drops the
		// largest part of the response.
		"summary_only":  true,
		"wait_deadline": started.Add(detectChangesWait).UTC().Format(time.RFC3339Nano),
		// Past this, answer with the tree being diffed even if the diff is
		// still running, so a stall can be attributed like any lagging
		// answer instead of being reported to every session that wrote.
		"answer_deadline": started.Add(detectChangesAnswerBy).UTC().Format(time.RFC3339Nano),
	}, detectChangesBudget)
	if raw == "" {
		switch {
		case !replied:
			// Nothing came back inside the budget: a stalled daemon.
			return nil, false
		case !reached:
			// No transport got an answer (or the HTTP dial never connected
			// inside the budget): unreachable, which is silence however long
			// the dial took to fail (#2250). Elapsed time is no evidence — a
			// refused dial on WSL2 can outlast both detectChangesWait and
			// detectChangesBudget.
			return nil, true
		default:
			// A daemon answered, with nothing usable. It refuses a
			// wait_deadline that passed before it took the call up — a busy
			// daemon, not an unreachable one — and such a refusal cannot
			// arrive before the deadline.
			return nil, time.Since(started) < detectChangesWait
		}
	}
	if err := json.Unmarshal([]byte(raw), &changes); err != nil {
		return nil, true
	}
	return changes, true
}

// relationsState returns the non-ready graph state of a change set
// (graph_freshness on a primary checkout, or a non-"ready" graph_status on a
// worktree), or "" when the graph has published every change it reports.
func (c *changeSet) relationsState() string {
	if c.GraphFreshness != "" {
		return c.GraphFreshness
	}
	if c.GraphStatus != "" && c.GraphStatus != "ready" {
		return c.GraphStatus
	}
	return ""
}

// relationsPending reports whether the change set is in a transient pending
// state that clears on its own (files_pending, or state "pending"), as opposed
// to a lasting graph state (failed, stale, superseded) that will not clear by
// waiting.
func (c *changeSet) relationsPending() bool {
	return c.FilesPending || c.relationsState() == "pending"
}

// relationsLine is the label line of a change set whose graph state is not
// ready, or "" when the graph has published every change it reports.
func (c *changeSet) relationsLine() string {
	state := c.relationsState()
	if state == "" {
		return ""
	}
	files := c.PendingFileCount
	if files == 0 {
		files = len(c.ChangedFiles)
	}
	return fmt.Sprintf("relations: %s (%d files)", state, files)
}

// laggingChangesBriefing is the briefing for a change set the graph has not
// caught up with or could not serve: the relations line and the changed files,
// with the symbol-level diagnostics skipped. A stalled detect_changes (nil
// changes) is reported the same way instead of as silence, except to a session
// that recorded no writes: it has no change set to warn about. The Stop
// briefing stays silent for transient pending states (no detect_changes result,
// "pending", or files_pending), since a host that answers its additionalContext
// with another turn would begin it with nothing to act on (#2766), while still
// emitting this short notice for non-pending non-ready states (failed, stale,
// superseded). PostToolUse continues to emit every label here. lagging is
// false when the change set is complete.
func laggingChangesBriefing(heading string, scope sessionScope, changes *changeSet, includeHunks bool) (stopReport, bool) {
	line := fmt.Sprintf("relations: pending (detect_changes did not answer within %v)", detectChangesBudget)
	detail := "symbol-level diagnostics are skipped until the graph catches up; detect_changes reports them then."
	var files []string
	var attr attribution
	if changes == nil {
		if scope.SessionID != "" && len(loadSessionState(scope.SessionID).WrittenPaths) == 0 {
			return stopReport{}, true
		}
	} else if changes.FilesPending {
		line = fmt.Sprintf("relations: pending (detect_changes answered within %v before listing the changed files)", detectChangesBudget)
		if written, ok := writesInDiffedRepo(scope, changes); ok {
			if len(written.OwnedFiles) == 0 {
				return stopReport{}, true
			}
			files, attr = written.OwnedFiles, written
		}
	} else {
		state := changes.relationsState()
		if state == "" {
			return stopReport{}, false
		}
		line = changes.relationsLine()
		if state == "pending" {
			detail = "the graph is still publishing edits, so symbol-level diagnostics are skipped until the graph catches up; detect_changes reports them then."
		} else {
			detail = "symbol-level diagnostics could not run."
		}
		files = changes.ChangedFiles
		if attr = attributeChanges(scope, changes); attr.Attributed {
			if len(attr.OwnedFiles) == 0 {
				return stopReport{}, true
			}
			files = attr.OwnedFiles
		}
	}
	var sb strings.Builder
	sb.WriteString(heading + "\n\n")
	sb.WriteString(line + " — " + detail + "\n")
	if len(files) > 0 {
		sb.WriteString("\nChanged files:\n")
		const show = 10
		for i, f := range files {
			if i == show {
				fmt.Fprintf(&sb, "- (+%d more)\n", len(files)-show)
				break
			}
			by := ""
			switch {
			case slices.Contains(attr.SubagentFiles, f):
				by = " (edited by a subagent)"
			case slices.Contains(attr.SharedFiles, f):
				by = " (edited by you and a subagent)"
			}
			fmt.Fprintf(&sb, "- `%s`%s\n", hookLabel(f), by)
		}
	}
	var report stopReport
	if includeHunks && len(attr.verified) > 0 {
		sb.WriteString("\n")
		report.Hunks = renderSessionHunks(changes.RepoRoot, attr)
	}
	report.Body = sb.String()
	return report, true
}

// briefingScope names the working tree detect_changes actually diffed.
// The daemon echoes repo / repo_root; when an older daemon omits both we
// say so rather than guessing from the hook cwd — diffRepoScope resolves
// the tree as explicit-selector → lone-tracked-repo → session cwd, so with
// several repos tracked a cwd-derived name can label a repo the diff never
// touched, replacing one wrong claim with a subtler one.
func briefingScope(repo, repoRoot string) string {
	switch {
	case strings.TrimSpace(repoRoot) != "":
		return "`" + hookLabel(repoRoot) + "`"
	case strings.TrimSpace(repo) != "":
		return "repo `" + hookLabel(repo) + "`"
	default:
		return "the working tree Gortex resolved for this session"
	}
}

// changedSymbolIDs projects a changed-symbol list to its IDs, dropping blanks.
func changedSymbolIDs(symbols []changedSymbol) []string {
	ids := make([]string, 0, len(symbols))
	for _, cs := range symbols {
		if id := strings.TrimSpace(cs.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// ownedRisk returns the blast-radius tier for just the session's own symbols.
// When the session owns the entire change set there is nothing to recompute,
// so detect_changes' own risk is reused and the round-trip skipped — the
// common single-session case. Never falls back to the tree-wide tier on a
// partition: that number belongs to another session's work.
func ownedRisk(port int, ownedIDs []string, treeRisk string, ownsAll bool) string {
	if ownsAll {
		return treeRisk
	}
	if len(ownedIDs) == 0 {
		return "unknown"
	}
	raw := callServerTool(port, "explain_change_impact", map[string]any{
		"ids":          strings.Join(ownedIDs, ","),
		"summary_only": true,
	})
	if raw == "" {
		return "unknown"
	}
	var impact struct {
		Risk string `json:"risk"`
	}
	if json.Unmarshal([]byte(raw), &impact) != nil || strings.TrimSpace(impact.Risk) == "" {
		return "unknown"
	}
	return impact.Risk
}

// quotedFiles lists the first few files inline.
func quotedFiles(files []string) string {
	const show = 5
	shown := files
	suffix := ""
	if len(shown) > show {
		shown = shown[:show]
		suffix = fmt.Sprintf(" (+%d more)", len(files)-show)
	}
	quoted := make([]string, len(shown))
	for i, f := range shown {
		quoted[i] = "`" + hookLabel(f) + "`"
	}
	return strings.Join(quoted, ", ") + suffix
}

// renderFileWriters says which agent wrote each of the session's files, or ""
// when no subagent wrote any: the heading already calls them all yours.
func renderFileWriters(attr attribution) string {
	if !attr.delegated() {
		return ""
	}
	var sb strings.Builder
	for _, group := range []struct {
		by    string
		files []string
	}{
		{"you", attr.mainFiles()},
		{"you and a subagent", attr.SharedFiles},
		{"a subagent", attr.SubagentFiles},
	} {
		if len(group.files) > 0 {
			fmt.Fprintf(&sb, "- edited by %s: %s\n", group.by, quotedFiles(group.files))
		}
	}
	return sb.String() + "\n"
}

// renderUnattributedFiles names the dirty files this session did not write, so
// an attribution miss degrades to a mention rather than a disappearance.
func renderUnattributedFiles(attr attribution) string {
	if len(attr.Unattributed) == 0 {
		return ""
	}
	out := "_Also dirty, not attributed to this session:_ " + quotedFiles(attr.Unattributed) + "\n"
	if attr.Capped {
		whose := "your own"
		if attr.delegated() {
			whose = "this session's"
		}
		out += "_This session's tracked-edit set hit its cap, so some of " + whose + " edits may be listed above._\n"
	}
	return out + "\n"
}

// stopReport keeps the independently gated hunks and contract findings
// separate from the body. The closing note is not part of the repeat key.
type stopReport struct {
	Body      string
	Hunks     hunkReport
	Checks    string
	Contracts string
	Footer    string
}

// text assembles the full briefing.
func (r stopReport) text() string {
	return r.Body + r.Hunks.text + r.Checks + r.Contracts + r.Footer
}

// riskNote qualifies the risk tier: detect_changes and explain_change_impact
// grade it from caller fan-in of the touched symbols, so a widely used file
// reads CRITICAL with nothing wrong in it.
const riskNote = " (from caller fan-in, not a finding)"

// buildPostTaskReport runs diagnostics on the changes this session made and
// returns them as a compact markdown report. The report is empty when there's
// nothing to report, whenever detect_changes returned no change set (an
// unreachable bridge, a daemon that did not answer within detectChangesBudget,
// or one that refused the call once its wait_deadline had passed), and whenever
// the returned change set is in a transient pending state (pending or
// files_pending). Such a pending advisory carries nothing to act on, and a Stop
// host that answers additionalContext with another turn would begin it over
// nothing (#2766). Non-pending non-ready graph states (failed, stale,
// superseded) do not clear by waiting, so Stop still emits a short notice via
// laggingChangesBriefing naming the state and that symbol-level diagnostics
// could not run. PostToolUse still emits every freshness label via
// laggingChangesBriefing.
//
// detect_changes answers about the whole working tree, so on a shared checkout
// it also carries a sibling session's in-flight edits. attributeChanges splits
// the result using the write targets PreToolUse recorded for this session; the
// diagnostics cover changed symbols in those files, not necessarily the
// session's own hunks. When the session cannot be identified at all the
// briefing falls back to the whole tree and labels itself as such.
//
// The wording is informational on purpose: the report lands after the agent
// has finished its turn, and an imperative there reads as a new instruction.
func buildPostTaskReport(port int, scope sessionScope) stopReport {
	changes, _ := detectChangeSet(port)
	if changes == nil || changes.relationsPending() {
		return stopReport{}
	}
	if briefing, lagging := laggingChangesBriefing("## Gortex Working-Tree Diagnostics", scope, changes, true); lagging {
		return briefing
	}

	if len(changes.ChangedSymbols) == 0 && len(changes.ChangedFiles) == 0 {
		return stopReport{}
	}
	attr := attributeChanges(scope, changes)
	symbols := changes.ChangedSymbols
	if attr.Attributed {
		symbols = attr.OwnedSymbols
	}
	if len(symbols) == 0 {
		// Docs and other unindexed edits still have a verifiable Git diff.
		if len(attr.verified) == 0 {
			return stopReport{}
		}
		return stopReport{
			Body:   "## Gortex Post-Task Diagnostics\n\n" + renderFileWriters(attr) + renderUnattributedFiles(attr),
			Hunks:  renderSessionHunks(changes.RepoRoot, attr),
			Footer: "_For information only. No reply is needed._\n",
		}
	}

	ids := changedSymbolIDs(symbols)
	idsCSV := strings.Join(ids, ",")

	heading, whose := "Your edits this session", "your"
	if attr.delegated() {
		heading, whose = "Edits this session", "this session's"
		if len(attr.SubagentFiles) == len(attr.OwnedFiles) {
			heading = "Subagent edits this session"
		}
	}

	if len(attr.verified) > 0 {
		heading = "Changes in files edited this session"
	}

	// Test targets and guards are asked for first: they are what the briefing
	// is for, so when the hook deadline runs short, the risk tier and the
	// optional sections below are the ones skipped.
	tests := renderTestTargets(port, idsCSV)
	guards := renderGuardViolations(port, idsCSV)
	risk := changes.Risk
	if attr.Attributed {
		risk = ownedRisk(port, ids, changes.Risk, len(attr.OwnedSymbols) == len(changes.ChangedSymbols))
	}

	var sb strings.Builder
	var report stopReport
	if attr.Attributed {
		// Only now is "post-task" a true description of the content.
		sb.WriteString("## Gortex Post-Task Diagnostics\n\n")
		fmt.Fprintf(&sb, "**%s:** %d symbol(s) across %d file(s) in %s — risk `%s`%s.\n\n",
			heading, len(symbols), len(attr.OwnedFiles), briefingScope(changes.Repo, changes.RepoRoot), risk, riskNote)
		sb.WriteString(renderFileWriters(attr))
		report.Hunks = renderSessionHunks(changes.RepoRoot, attr)
		sb.WriteString(renderUnattributedFiles(attr))
	} else {
		sb.WriteString("## Gortex Working-Tree Diagnostics\n\n")
		fmt.Fprintf(&sb, "**Measured:** %d symbol(s) across %d file(s) with %s in %s — aggregate risk `%s`%s.\n\n",
			len(symbols), len(changes.ChangedFiles), postTaskScopePhrase,
			briefingScope(changes.Repo, changes.RepoRoot), risk, riskNote)
		sb.WriteString("**Scope:** whole working tree. Gortex does not attribute these changes to a session — " +
			"this is a diff of everything uncommitted, not a record of your work. Anything left by another agent, " +
			"a parallel session on this same checkout, or an earlier turn is included below. " +
			"Untracked (never `git add`ed) files are invisible to this check entirely.\n\n")
	}

	report.Body = sb.String()
	sb.Reset()

	// Test targets — what covers the changed symbols.
	if tests != "" {
		sb.WriteString("### Tests Covering These Symbols\n\n")
		sb.WriteString(tests)
		sb.WriteString("\n")
	}

	// Guard rule violations.
	if guards != "" {
		sb.WriteString("### Guard Violations\n\n")
		sb.WriteString(guards)
		sb.WriteString("\n")
	}

	// Dead code — specifically whether any of the changed symbols are now orphaned.
	if dead := renderDeadCodeHits(port, ids); dead != "" {
		sb.WriteString("### Potential Dead Code (among uncommitted symbols)\n\n")
		sb.WriteString(dead)
		sb.WriteString("\n")
	}

	// Coverage gaps among changed symbols. Silent when the graph carries
	// no coverage_pct meta (the analyzer returns "no coverage gaps
	// matched" or just an empty body) — we don't want to nag when the
	// repo simply doesn't run `gortex enrich coverage`.
	if gaps := renderCoverageGapsHits(port, ids); gaps != "" {
		sb.WriteString("### Coverage Gaps (among uncommitted symbols)\n\n")
		sb.WriteString(gaps)
		sb.WriteString("\n")
	}

	// Stale-flag regression check. Silent unless one of the changed
	// symbols is itself a flag site or toggles one — pointing the agent
	// at flag rollouts they may have just touched.
	if flags := renderStaleFlagHits(port, ids); flags != "" {
		sb.WriteString("### Stale Flag Sites Among Uncommitted Symbols\n\n")
		sb.WriteString(flags)
		sb.WriteString("\n")
	}
	report.Checks = sb.String()

	// Contract mismatches, in this session's files when they are known.
	if contracts := renderContractMismatches(port, attr, changes.Repo); contracts != "" {
		heading := "### API Contract Issues\n\n"
		if attr.Attributed {
			heading = "### API Contract Issues (in files edited this session)\n\n"
		}
		report.Contracts = heading + contracts + "\n"
	}

	if len(attr.verified) > 0 {
		report.Footer = "_Symbol checks and risk cover changes in these files, including unverified hunks. No reply is needed._\n"
	} else if attr.Attributed {
		report.Footer = "_For information: these are the tests and checks Gortex links to " + whose + " uncommitted edits. " +
			"No reply is needed, and if these tests already passed there is nothing to do. This report repeats only " +
			"when " + whose + " edits or its findings change._\n"
	} else {
		report.Footer = "_For information: this covers the whole working tree, so some entries may not be your " +
			"edits. Only the ones that match changes you made this session concern you; leave changes you did not " +
			"make alone. No reply is needed. This report repeats only when the tree or its findings change._\n"
	}
	// In the footer, which the repeat gate does not key on: whether time ran
	// out varies from turn to turn, and must not by itself repeat a report.
	if hookDeadlineWasCut() {
		report.Footer += fmt.Sprintf("_Some checks were skipped to finish within the hook's %v budget, "+
			"so a missing section above is not a clean result._\n", stopHookBudget)
	}
	return report
}

// buildMutationBriefing is the focused PostToolUse pipeline for mutations that
// happen outside Gortex, notably Codex apply_patch. It detects affected graph
// symbols first, then asks for tests, guards, and contracts using that observed
// change set. The hook is advisory: an unavailable daemon or an edit touching
// no indexed symbol yields no output and never changes the completed mutation.
//
// Codex supplies session_id on both hooks, so this and Stop can attribute
// patch targets and single-file edits alongside verified batches. Hosts that
// omit it get the explicitly labeled whole-tree fallback.
func buildMutationBriefing(port int, scope sessionScope) string {
	changes, answered := detectChangeSet(port)
	if answered && changes == nil {
		return ""
	}
	if briefing, lagging := laggingChangesBriefing("## Gortex mutation follow-up", scope, changes, false); lagging {
		return briefing.Body
	}
	if len(changes.ChangedSymbols) == 0 {
		return ""
	}

	attr := attributeChanges(scope, changes)
	symbols := changes.ChangedSymbols
	risk := changes.Risk
	if attr.Attributed {
		if len(attr.OwnedSymbols) == 0 {
			return ""
		}
		symbols = attr.OwnedSymbols
		risk = ownedRisk(port, changedSymbolIDs(symbols), changes.Risk,
			len(attr.OwnedSymbols) == len(changes.ChangedSymbols))
	}

	ids := changedSymbolIDs(symbols)
	if len(ids) == 0 {
		return ""
	}
	idsCSV := strings.Join(ids, ",")

	var out strings.Builder
	out.WriteString("## Gortex mutation follow-up\n\n")
	if len(attr.verified) > 0 {
		fmt.Fprintf(&out, "After this mutation, %d changed symbol(s) across %d file(s) edited this session in %s; "+
			"risk `%s`. These file-level checks can include changes by others.\n\n",
			len(ids), len(attr.OwnedFiles), briefingScope(changes.Repo, changes.RepoRoot), risk)
		out.WriteString(renderUnattributedFiles(attr))
	} else if attr.Attributed {
		fmt.Fprintf(&out, "After this mutation, your session's uncommitted work is %d symbol(s) across %d file(s) "+
			"in %s; risk `%s`. The set spans everything you have edited this session, not only the patch just "+
			"applied.\n\n",
			len(ids), len(attr.OwnedFiles), briefingScope(changes.Repo, changes.RepoRoot), risk)
		out.WriteString(renderUnattributedFiles(attr))
	} else {
		fmt.Fprintf(&out, "Working-tree scan after this mutation: %d symbol(s) across %d file(s) with %s in %s; "+
			"aggregate risk `%s`. The scan covers every uncommitted change in the tree, not only the patch just "+
			"applied — entries that predate this mutation, or that belong to another agent on this checkout, are "+
			"included.\n\n",
			len(ids), len(changes.ChangedFiles), postTaskScopePhrase,
			briefingScope(changes.Repo, changes.RepoRoot), risk)
	}
	out.WriteString("Uncommitted symbols in scope:\n")
	for _, id := range ids {
		fmt.Fprintf(&out, "- `%s`\n", hookLabel(id))
	}
	out.WriteString("\n")
	if tests := renderTestTargets(port, idsCSV); tests != "" {
		out.WriteString("### Tests\n\n")
		out.WriteString(tests)
		out.WriteString("\n")
	}
	if guards := renderGuardViolations(port, idsCSV); guards != "" {
		out.WriteString("### Guards\n\n")
		out.WriteString(guards)
		out.WriteString("\n")
	}
	if contracts := renderContractMismatches(port, attr, changes.Repo); contracts != "" {
		out.WriteString("### Contracts\n\n")
		out.WriteString(contracts)
		out.WriteString("\n")
	}
	out.WriteString("Run the tests covering the symbols this patch actually changed, and resolve any guard or " +
		"contract finding the patch introduced. Ignore entries you did not touch.\n")
	return out.String()
}

// renderTestTargets asks the bridge for test files that exercise the changed symbols.
func renderTestTargets(port int, idsCSV string) string {
	raw := callServerTool(port, "get_test_targets", map[string]any{
		"ids":     idsCSV,
		"compact": true,
	})
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "no statically linked tests found" {
		return ""
	}
	return inertText(cappedText(raw, 15, 2000), 2000)
}

// renderGuardViolations asks the bridge for .gortex.yaml guard rule violations.
func renderGuardViolations(port int, idsCSV string) string {
	raw := callServerTool(port, "check_guards", map[string]any{
		"ids":     idsCSV,
		"compact": true,
	})
	raw = strings.TrimSpace(raw)
	// Two distinct clean sentinels: no violations found, and no rules to
	// evaluate in the first place.
	if raw == "" ||
		strings.HasPrefix(raw, "no guard rule violations") ||
		strings.HasPrefix(raw, "no guard rules configured") {
		return ""
	}
	return inertText(cappedText(raw, 10, 1500), 1500)
}

// renderDeadCodeHits filters analyze:dead_code results to the intersection
// with the currently-changed symbols (i.e. "did this task leave anything
// orphaned"). Emits nothing when the intersection is empty. A symbol listed
// on a "pending_unknown " line has unknown liveness while edits are pending
// and is never reported as dead.
func renderDeadCodeHits(port int, ids []string) string {
	raw := callServerTool(port, "analyze", map[string]any{
		"kind":    "dead_code",
		"compact": true,
	})
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	lines := strings.Split(raw, "\n")
	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	for _, line := range lines {
		if rest, unknown := strings.CutPrefix(line, "pending_unknown "); unknown {
			for _, field := range strings.Fields(rest) {
				delete(idSet, field)
			}
		}
	}

	var hits []string
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, "pending_unknown ") {
			continue
		}
		// Each compact line starts with the symbol descriptor including the
		// file path — we substring-match any of the changed IDs.
		for id := range idSet {
			if strings.Contains(line, id) {
				hits = append(hits, line)
				break
			}
		}
	}
	if len(hits) == 0 {
		return ""
	}
	if len(hits) > 8 {
		hits = hits[:8]
	}
	return inertText(strings.Join(hits, "\n")+"\n", 1500)
}

// renderCoverageGapsHits filters analyze:coverage_gaps results to
// the intersection with currently-changed symbols. Silent when no
// changed symbol carries coverage_pct (i.e. coverage hasn't been
// hydrated for this graph) or none of the changed symbols are
// undertested. The agent gets a nudge precisely when a coverage
// gap was just touched — not a noisy package-wide rollup.
func renderCoverageGapsHits(port int, ids []string) string {
	raw := callServerTool(port, "analyze", map[string]any{
		"kind":    "coverage_gaps",
		"compact": true,
	})
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "no coverage gaps") {
		return ""
	}

	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	var hits []string
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			continue
		}
		for id := range idSet {
			if strings.Contains(line, id) {
				hits = append(hits, line)
				break
			}
		}
	}
	if len(hits) == 0 {
		return ""
	}
	if len(hits) > 8 {
		hits = hits[:8]
	}
	return inertText(strings.Join(hits, "\n")+"\n", 1500)
}

// renderStaleFlagHits filters analyze:stale_flags results to the
// intersection with currently-changed symbols. Silent unless one
// of the changed symbols is a flag site (its id appears in the
// stale_flags output). Useful for catching a refactor that
// inadvertently touched a flag rollout that's been quiet for ages.
func renderStaleFlagHits(port int, ids []string) string {
	raw := callServerTool(port, "analyze", map[string]any{
		"kind":    "stale_flags",
		"compact": true,
	})
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "no stale flags") {
		return ""
	}

	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	var hits []string
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			continue
		}
		for id := range idSet {
			if strings.Contains(line, id) {
				hits = append(hits, line)
				break
			}
		}
	}
	if len(hits) == 0 {
		return ""
	}
	if len(hits) > 8 {
		hits = hits[:8]
	}
	return inertText(strings.Join(hits, "\n")+"\n", 1500)
}

// renderContractMismatches runs the contracts check and returns only the
// orphan providers/consumers. Empty when all contracts are matched.
//
// The compact summary always opens with `matched: N pairs` followed by one
// row per matched pair, and puts the orphan counts and rows at the END. So a
// leading "is it clean?" prefix test can never fire, and a leading line cap
// truncates the orphan lists — the only actionable part — off the bottom in
// any repo with enough matched pairs. Locate the orphan block and render from
// there instead.
//
// `contracts check` has no file filter, so when the changes are attributed the
// orphans outside this session's files are dropped here: the agent cannot act
// on them, and every session on the repo would be shown the same list.
func renderContractMismatches(port int, attr attribution, repoPrefix string) string {
	raw := strings.TrimSpace(callServerTool(port, "contracts", map[string]any{
		"action":  "check",
		"compact": true,
	}))
	if raw == "" {
		return ""
	}

	lines := strings.Split(raw, "\n")
	orphanStart := -1
	providers, consumers := 0, 0
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if n, _ := fmt.Sscanf(trimmed, "orphan providers: %d", &providers); n == 1 {
			if orphanStart < 0 {
				orphanStart = i
			}
			continue
		}
		if n, _ := fmt.Sscanf(trimmed, "orphan consumers: %d", &consumers); n == 1 && orphanStart < 0 {
			orphanStart = i
		}
	}
	// No recognizable orphan block (older or changed compact shape) — suppress
	// rather than paste an unparsed blob under an "issues" heading.
	if orphanStart < 0 || (providers == 0 && consumers == 0) {
		return ""
	}
	lines = lines[orphanStart:]
	if attr.Attributed {
		files := slices.Concat(attr.OwnedFiles, attr.OtherRepoFiles)
		if lines = orphansInFiles(lines, files, repoPrefix); len(lines) == 0 {
			return ""
		}
	}
	return cappedText(strings.TrimSpace(strings.Join(lines, "\n")), 10, 1500)
}

// orphansInFiles keeps the rows of a compact orphan block declared in one of
// files, under recounted headers; a list left empty loses its header too. A row
// reads `  [repo] <contract id> <path>:<line>`, where the path carries the repo
// prefix in multi-repo mode. Files of the diffed repo, the one at repoPrefix, never
// do; files of other repos always do.
func orphansInFiles(lines, files []string, repoPrefix string) []string {
	var out, rows []string
	label := ""
	flush := func() {
		if len(rows) > 0 {
			out = append(out, fmt.Sprintf("%s: %d", label, len(rows)))
			out = append(out, rows...)
		}
		rows = nil
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "orphan ") {
			flush()
			label, _, _ = strings.Cut(line, ":")
			continue
		}
		row := strings.TrimSpace(line)
		if i := strings.LastIndexByte(row, ':'); i >= 0 {
			row = strings.ReplaceAll(row[:i], `\`, "/")
		}
		if slices.ContainsFunc(files, func(f string) bool {
			f = strings.ReplaceAll(f, `\`, "/")
			return strings.HasSuffix(row, " "+f) ||
				repoPrefix != "" && strings.HasSuffix(row, " "+repoPrefix+"/"+f)
		}) {
			rows = append(rows, line)
		}
	}
	flush()
	return out
}
