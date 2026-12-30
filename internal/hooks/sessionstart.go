package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/profiles"
	"github.com/zzet/gortex/internal/textsafe"
	"github.com/zzet/gortex/internal/toolref"
)

// SessionStartInput is the JSON Claude Code sends on SessionStart. We
// only consume the fields we use; unknown fields are ignored.
type SessionStartInput struct {
	HookEventName  string `json:"hook_event_name"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	CWD            string `json:"cwd"`
	// Source is "startup" | "resume" | "clear" | "compact" | "fork".
	// Only "compact" changes the briefing: it is the one injection point
	// Gortex has after a compaction, because PreCompact cannot add context
	// (see runPreCompact). Every other source gets the same orientation block.
	Source string `json:"source"`
}

// sessionSourceCompact is the SessionStart source Claude Code sets when the
// session continues after its context window was compacted.
const sessionSourceCompact = "compact"

// runSessionStart handles a SessionStart hook by querying the daemon
// for status and emitting an additionalContext block. The block is
// appended to the session's system prompt and visible for every turn,
// so it's the strongest "rule restated" surface we have.
//
// Graceful degradation: if the daemon socket can't be dialled, the
// hook still emits a block — but its content tells the user that
// enforcement is disabled and how to fix it.
func runSessionStart(data []byte, port int) {
	started := time.Now()
	var input SessionStartInput
	if err := json.Unmarshal(data, &input); err != nil {
		return
	}
	if input.HookEventName != "SessionStart" {
		return
	}
	clearedTerminal := clearLocalizationTerminalFromHook(data)
	emitted := false
	defer func() {
		logHookEffectiveness("SessionStart", emitted, daemonReachableFn(), 0, time.Since(started))
		if clearedTerminal {
			localizationTerminalTelemetry("cleared_session", true, started)
		}
	}()

	ctx := buildSessionStartBriefing(input.CWD)
	if ctx == "" {
		return
	}
	// A compacted session is the only one that wakes up holding re-injected
	// file content, and this is the only hook that can tell it so.
	if strings.EqualFold(strings.TrimSpace(input.Source), sessionSourceCompact) {
		ctx += buildCompactionBriefing(port)
	}

	output := HookOutput{
		HookSpecificOutput: &HookSpecificOutput{
			HookEventName:     "SessionStart",
			AdditionalContext: ctx,
		},
	}
	out, err := json.Marshal(output)
	if err != nil {
		return
	}
	emitted = true
	fmt.Print(string(out))
}

// sessionStartStatusFn is the seam tests use to inject a fake daemon
// status without spinning up a real socket. Production reads the
// default (queries the daemon socket directly via Control RPC).
var sessionStartStatusFn = sessionStartStatus

// fetchDaemonStatus dials the daemon's control socket and asks for
// status. Returns errDaemonUnreachable when the socket is missing —
// every other error is propagated so callers can surface it.
func fetchDaemonStatus() (*daemon.StatusResponse, error) {
	client, err := daemon.Dial(daemon.Handshake{
		Mode:       daemon.ModeControl,
		ClientName: "gortex-hook-sessionstart",
	})
	if err != nil {
		if errors.Is(err, daemon.ErrDaemonUnavailable) {
			return nil, errDaemonUnreachable
		}
		return nil, err
	}
	defer client.Close()

	// Explicit budget: a session-start hook must degrade fast, well inside
	// Control's default, so a busy daemon delays nothing the user sees.
	resp, err := client.ControlWithTimeout(daemon.ControlStatus, nil, 2*time.Second)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, fmt.Errorf("daemon rejected status: %s", resp.ErrorMsg)
	}

	var status daemon.StatusResponse
	if err := unmarshalResult(resp.Result, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// fetchDaemonProbeAsStatus asks ControlProbe and shapes the answer as a
// StatusResponse so the briefing renderers need no second code path.
//
// This is the fallback for a status call that ran out of budget. Status takes
// the controller mutex, which a track / reload / enrichment holds for minutes,
// so its timeout carries no information about daemon health — measured over
// 233 real fires, 81.5% of sessions exceeded the 2s budget and rendered
// "status query failed" against a daemon that was fine. Probe cannot queue
// behind indexing, so it can distinguish "busy" from "down" where the status
// timeout cannot.
//
// The aggregate counters are left zero and CountsUnknown is set: the probe
// deliberately computes none of them, and presenting an unasked zero as a real
// one would trade one wrong briefing for another.
func fetchDaemonProbeAsStatus() (*daemon.StatusResponse, error) {
	client, err := daemon.Dial(daemon.Handshake{
		Mode:       daemon.ModeControl,
		ClientName: "gortex-hook-sessionstart",
	})
	if err != nil {
		if errors.Is(err, daemon.ErrDaemonUnavailable) {
			return nil, errDaemonUnreachable
		}
		return nil, err
	}
	defer client.Close()

	resp, err := client.ControlWithTimeout(daemon.ControlProbe, nil, sessionStartProbeBudget)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, fmt.Errorf("daemon rejected probe: %s", resp.ErrorMsg)
	}

	var probe daemon.ProbeResponse
	if err := unmarshalResult(resp.Result, &probe); err != nil {
		return nil, err
	}

	return sessionStartStatusFromProbe(probe), nil
}

func sessionStartStatusFromProbe(probe daemon.ProbeResponse) *daemon.StatusResponse {
	status := &daemon.StatusResponse{
		Version:            probe.Version,
		PID:                probe.PID,
		UptimeSeconds:      probe.UptimeSeconds,
		Sessions:           probe.Sessions,
		Ready:              probe.Ready,
		EnrichmentComplete: probe.Enriched,
		WarmupIncomplete:   probe.WarmupIncomplete,
		CountsUnknown:      true,
	}
	status.WarmupIncompleteReason = probe.WarmupIncompleteReason
	status.EnrichmentPartial = probe.EnrichmentPartial
	for _, r := range probe.TrackedRepos {
		status.TrackedRepos = append(status.TrackedRepos, daemon.TrackedRepoStatus{
			Path:         r.Path,
			Prefix:       r.Prefix,
			Name:         r.Name,
			Workspace:    r.Workspace,
			Project:      r.Project,
			Loading:      r.State == daemon.RepoStateLoading,
			Unloaded:     r.State == daemon.RepoStateLoading || r.State == daemon.RepoStateFailed || r.State == daemon.RepoStateMissing || r.State == daemon.RepoStatePrefixCollision,
			Missing:      r.State == daemon.RepoStateMissing,
			LoadState:    unavailableLoadState(r.State),
			LoadReason:   r.StateReason,
			RetryStopped: r.RetryStopped,
			ErrorCode:    r.ErrorCode,
			OwnerPath:    r.OwnerPath,
			OwnerState:   r.OwnerState,
		})
	}
	return status
}

// sessionStartProbeBudget bounds the fallback. Probe touches no store, no
// mutex and no filesystem, so anything it cannot answer inside this is a
// genuinely unreachable daemon rather than a busy one.
const sessionStartProbeBudget = 500 * time.Millisecond

// sessionStartStatus resolves the daemon state the briefing renders: the full
// status when it answers inside its budget, otherwise the probe. Only when
// both fail is the daemon actually unreachable.
func sessionStartStatus() (*daemon.StatusResponse, error) {
	status, err := fetchDaemonStatus()
	if err == nil {
		return status, nil
	}
	if errors.Is(err, errDaemonUnreachable) {
		return nil, err
	}
	// Status overran its budget. That says nothing about health — ask the
	// call that indexing cannot delay before declaring enforcement degraded.
	if probe, probeErr := fetchDaemonProbeAsStatus(); probeErr == nil {
		return probe, nil
	}
	return nil, err
}

// buildSessionStartBriefing assembles the additionalContext block. It
// always emits something (even when the daemon is down) so the agent
// learns the rule applies regardless of enforcement state.
func buildSessionStartBriefing(cwd string) string {
	var sb strings.Builder
	sb.WriteString("## Gortex Session Orientation\n\n")

	status, err := sessionStartStatusFn()
	switch {
	case errors.Is(err, errDaemonUnreachable):
		sb.WriteString("⚠\ufe0f  **Gortex graph transport is unreachable.** Required native MCP tools and code-operation enforcement cannot be assumed healthy. " + daemonUnreachableStance + "\n\n")
		sb.WriteString(rulePreamble())
		return sb.String()
	case err != nil:
		// Unexpected error — surface it tersely so debugging is possible.
		fmt.Fprintf(&sb, "⚠\ufe0f  Gortex daemon status query failed: %v. Continuing with rule-only enforcement.\n\n", err)
		sb.WriteString(rulePreamble())
		return sb.String()
	}

	// Happy path: daemon is reachable. The lean hook tier (set by the
	// active instruction profile) compresses the status prose to one
	// line; the rule preamble — the positioning cues — survives every
	// tier, and so does the actionable not-covered warning.
	if activeHookTier() == profiles.HookTierLean {
		sb.WriteString(renderLeanReadiness(cwd, status))
	} else {
		sb.WriteString(renderDaemonReadiness(status))
		sb.WriteString(renderCwdCoverage(cwd, status))
	}
	sb.WriteString("\n")
	// No tracked repo covers this cwd, so the graph tools are legitimately
	// absent: the MCP-required rule would be an unliftable stop (#900).
	if cwdUntracked(cwd, status.TrackedRepos) {
		sb.WriteString(untrackedCwdPreamble)
		return sb.String()
	}
	sb.WriteString(rulePreamble())
	return sb.String()
}

// untrackedCwdPreamble replaces rulePreamble when the daemon confirms no
// tracked repo covers the session's cwd (an agent-created clone, a scratch
// checkout). Restating "native Gortex MCP is mandatory … stop" there leaves
// the agent nothing it may do, and a session-start block outranks the user's
// own "ignore Gortex", so the rule is scoped out instead of restated.
const untrackedCwdPreamble = "**Rule:** No tracked repo covers this directory, so the Gortex MCP-required and localization rules do not apply here. " +
	"Work with your native read, search, edit, and shell tools; missing Gortex tools are expected in this directory, not an integration failure.\n"

// cwdUntracked reports whether cwd is outside every tracked repo: not a
// tracked repo or inside one, not a workspace root containing one, and not a
// checkout awaiting automatic discovery into an already-tracked family. An
// empty cwd is never untracked — there is nothing to scope the rules by.
func cwdUntracked(cwd string, repos []daemon.TrackedRepoStatus) bool {
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = cwd
	}
	exact, contained := classifyCwd(abs, repos)
	if exact != nil || len(contained) > 0 {
		return false
	}
	return !pendingAutomaticCheckout(abs, repos)
}

// activeHookTier reads the machine's hook-verbosity tier from the
// active instruction profile. Package var so tests pin a tier without
// touching machine state.
var activeHookTier = profiles.ActiveHookTier

// daemonVersionLabel renders a daemon version with no leading "v", so a
// caller's own literal "v" cannot double it into "vv0.63.2".
//
// StatusResponse.Version is normally already v-prefixed — canonicalVersion
// composes it through version.Version.String(), which hardcodes the "v" — but
// its fallback branch returns a bare version instead, so the trim has to
// tolerate both and every "(v%s" site has to go through here.
func daemonVersionLabel(version string) string {
	return strings.TrimPrefix(version, "v")
}

// renderLeanReadiness is the one-line status the lean tier emits when
// the cwd is a tracked repo. The workspace-root and not-covered cases
// keep their full explanations in every tier — those are actionable
// warnings, not status prose.
func renderLeanReadiness(cwd string, s *daemon.StatusResponse) string {
	var totalNodes int
	for _, r := range s.TrackedRepos {
		totalNodes += r.Nodes
	}
	state := "ready"
	if !s.Ready {
		state = "warming up — enforcement partial"
	}
	// A probe-sourced response carries no counters. Printing its zero as a
	// node count would state something untrue about the graph.
	line := fmt.Sprintf("✓ Gortex %s (v%s): %d repo(s), %d nodes.",
		state, daemonVersionLabel(s.Version), len(s.TrackedRepos), totalNodes)
	if s.CountsUnknown {
		line = fmt.Sprintf("✓ Gortex %s (v%s): %d repo(s).",
			state, daemonVersionLabel(s.Version), len(s.TrackedRepos))
	}

	abs := cwd
	if cwd != "" {
		if a, err := filepath.Abs(cwd); err == nil {
			abs = a
		}
	}
	if abs != "" {
		if collision := prefixCollisionCoverage(abs, s.TrackedRepos); collision != "" {
			return line + "\n\n" + collision
		}
		if unavailable := unavailableRepoCoverage(abs, s.TrackedRepos); unavailable != "" {
			return line + "\n\n" + unavailable
		}
		if exact, _ := classifyCwd(abs, s.TrackedRepos); exact != nil {
			return fmt.Sprintf("%s cwd tracked as `%s` — enforcement active.\n", line, trackedRepoName(*exact))
		}
		// Workspace-root and not-covered explanations stay verbatim.
		return line + "\n\n" + renderCwdCoverage(cwd, s)
	}
	return line + "\n"
}

// renderDaemonReadiness summarises the daemon's overall state in one
// short paragraph: version, uptime, ready/warmup, totals.
func renderDaemonReadiness(s *daemon.StatusResponse) string {
	var totalNodes, totalEdges, totalRepos int
	totalRepos = len(s.TrackedRepos)
	for _, r := range s.TrackedRepos {
		totalNodes += r.Nodes
		totalEdges += r.Edges
	}

	var sb strings.Builder
	switch {
	case s.Ready && s.EnrichmentComplete && s.EnrichmentPartial != "":
		fmt.Fprintf(&sb, "✓ Gortex daemon ready (v%s, uptime %s); %s. ", daemonVersionLabel(s.Version), formatDuration(s.UptimeSeconds), s.EnrichmentPartial)
	case s.Ready && s.EnrichmentComplete:
		fmt.Fprintf(&sb, "✓ Gortex daemon ready (v%s, uptime %s). ", daemonVersionLabel(s.Version), formatDuration(s.UptimeSeconds))
	case s.Ready && s.WarmupIncomplete:
		reason := s.WarmupIncompleteReason
		if reason == "" {
			reason = "startup reference resolution failed; references may be incomplete"
		}
		fmt.Fprintf(&sb, "✓ Gortex daemon ready — queryable (v%s, uptime %s); warmup incomplete: %s (see the daemon log). ",
			daemonVersionLabel(s.Version), formatDuration(s.UptimeSeconds), reason)
	case s.Ready:
		fmt.Fprintf(&sb, "✓ Gortex daemon ready — references queryable (v%s, uptime %s); semantic enrichment still running. ",
			daemonVersionLabel(s.Version), formatDuration(s.UptimeSeconds))
	default:
		fmt.Fprintf(&sb, "⏳ Gortex daemon warming up (v%s, %s elapsed). Enforcement is partial until ready. ",
			daemonVersionLabel(s.Version), formatDuration(s.WarmupSeconds))
	}
	// A probe-sourced response never computed the aggregates; reporting its
	// zeros as real totals would say the graph is empty when it is not.
	if s.CountsUnknown {
		fmt.Fprintf(&sb, "%d tracked repo(s); graph totals not queried (the daemon was mid-index).\n\n", totalRepos)
		return sb.String()
	}
	fmt.Fprintf(&sb, "%d tracked repo(s), %d nodes, %d edges across %d workspace(s).\n\n",
		totalRepos, totalNodes, totalEdges, len(s.Workspaces))
	return sb.String()
}

// renderCwdCoverage tells the user whether the cwd is covered by a
// tracked repo, by a workspace root containing tracked repos, or
// neither. The third case is the actionable one — we tell them how
// to fix it without doing anything ourselves.
func renderCwdCoverage(cwd string, s *daemon.StatusResponse) string {
	if cwd == "" {
		return ""
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = cwd
	}
	if collision := prefixCollisionCoverage(abs, s.TrackedRepos); collision != "" {
		return collision
	}
	if unavailable := unavailableRepoCoverage(abs, s.TrackedRepos); unavailable != "" {
		return unavailable
	}

	exact, contained := classifyCwd(abs, s.TrackedRepos)
	switch {
	case exact != nil:
		// Coverage is the load-bearing claim here and the probe can answer it;
		// the node count is colour, and an uncomputed zero would misreport an
		// indexed repo as empty.
		name := trackedRepoName(*exact)
		// A repo still warming up reports zero nodes; that is not its size.
		if exact.Loading || (!s.Ready && exact.Nodes == 0) {
			return fmt.Sprintf("**cwd `%s` is tracked** as repo `%s` (workspace: `%s`, still loading). Enforcement is active.\n",
				hookLabel(abs), name, hookLabel(exact.Workspace))
		}
		if s.CountsUnknown {
			return fmt.Sprintf("**cwd `%s` is tracked** as repo `%s` (workspace: `%s`). Enforcement is active.\n",
				hookLabel(abs), name, hookLabel(exact.Workspace))
		}
		return fmt.Sprintf("**cwd `%s` is tracked** as repo `%s` (workspace: `%s`, %d nodes). Enforcement is active.\n",
			hookLabel(abs), name, hookLabel(exact.Workspace), exact.Nodes)
	case len(contained) > 0:
		// cwd is a parent of one or more tracked repos.
		names := make([]string, 0, len(contained))
		for _, r := range contained {
			names = append(names, trackedRepoName(r))
		}
		sort.Strings(names)
		shown := names
		extra := 0
		if len(shown) > 8 {
			shown = shown[:8]
			extra = len(names) - 8
		}
		summary := strings.Join(shown, ", ")
		if extra > 0 {
			summary = fmt.Sprintf("%s, +%d more", summary, extra)
		}
		example := "<repo>"
		if len(names) > 0 {
			example = names[0]
		}
		return fmt.Sprintf("**cwd `%s` is a workspace root** containing %d tracked repo(s): %s. "+
			"Enforcement is active for files inside these repos.\n\n"+
			"This cwd is not itself a tracked repo, so a tool call with no explicit scope fans out across "+
			"all %d repos. To target one repo, prefix file paths with the repo name "+
			"(e.g. `%s/path/to/file.go`) or pass an explicit `repo:` filter.\n",
			hookLabel(abs), len(contained), summary, len(contained), example)
	default:
		if pendingAutomaticCheckout(abs, s.TrackedRepos) {
			if view := routedAutomaticCheckout(abs); view != nil {
				return fmt.Sprintf("**cwd `%s` is tracked** as an automatic checkout of repo `%s` (checkout `%s`). Enforcement is active.\n",
					hookLabel(abs), hookLabel(view.RepoPrefix), hookLabel(view.CheckoutID))
			}
			return fmt.Sprintf("⏳ **Checkout discovery is pending for cwd `%s`.** %s\n", hookLabel(abs), agents.PendingAutomaticCheckoutGuidance)
		}
		return fmt.Sprintf("⚠\ufe0f  **cwd `%s` is not covered by any tracked repo.** Read/Grep/Glob/Bash will fall through to soft guidance only — graph tools won't be available for this directory.\n\nTo enable enforcement: `gortex track %s`\n",
			hookLabel(abs), textsafe.ShellArg(abs, "<path>"))
	}
}

func prefixCollisionCoverage(cwd string, repos []daemon.TrackedRepoStatus) string {
	var collision *daemon.TrackedRepoStatus
	for i := range repos {
		rec := &repos[i]
		if rec.ErrorCode == daemon.ErrPrefixCollision && (pathkey.EqualPaths(cwd, rec.Path) || hasPathPrefix(cwd, rec.Path)) &&
			(collision == nil || len(rec.Path) > len(collision.Path)) {
			collision = rec
		}
	}
	if collision == nil {
		return ""
	}
	remedy := "Set a unique name in the global config and run `gortex daemon reload`."
	if collision.OwnerState == "missing" {
		remedy = fmt.Sprintf("The owner no longer exists; inspect `gortex untrack %s` for that owner before retrying.", textsafe.ShellArg(collision.OwnerPath, "<owner path>"))
	}
	return fmt.Sprintf("Gortex cannot admit `%s`: prefix_collision for `%s`, owned by `%s`. %s Native file reads and edits remain available.\n", hookLabel(collision.Path), hookLabel(collision.Prefix), hookLabel(collision.OwnerPath), remedy)
}

// unavailableLoadState keeps a probe state only when it is a load that ended
// failed or missing.
func unavailableLoadState(state string) string {
	if state == daemon.RepoStateFailed || state == daemon.RepoStateMissing {
		return state
	}
	return ""
}

// unavailableRepoCoverage explains a cwd whose repository's load ended failed
// or missing: cwd is in that repository (and no deeper live one), or in a
// checkout of its Git family when no live family member could serve it. It
// returns "" for any other cwd.
func unavailableRepoCoverage(cwd string, repos []daemon.TrackedRepoStatus) string {
	var deepest *daemon.TrackedRepoStatus
	var unavailableRoots, liveRoots []string
	for i := range repos {
		rec := &repos[i]
		if rec.LoadState != "" {
			unavailableRoots = append(unavailableRoots, rec.Path)
		} else if !rec.Unloaded || rec.Loading {
			liveRoots = append(liveRoots, rec.Path)
		}
		if (pathkey.EqualPaths(cwd, rec.Path) || hasPathPrefix(cwd, rec.Path)) &&
			(deepest == nil || len(rec.Path) > len(deepest.Path)) {
			deepest = rec
		}
	}
	if len(unavailableRoots) == 0 {
		return ""
	}
	hit := deepest
	if hit == nil {
		if _, live := agents.AutomaticCheckoutFamily(cwd, liveRoots); live != "" {
			return ""
		}
		_, root := agents.AutomaticCheckoutFamily(cwd, unavailableRoots)
		for i := range repos {
			if root != "" && repos[i].LoadState != "" && pathkey.EqualPaths(repos[i].Path, root) {
				hit = &repos[i]
				break
			}
		}
	}
	if hit == nil || hit.LoadState == "" {
		return ""
	}
	reason := hit.LoadReason
	if reason == "" {
		reason = "no reason recorded"
	}
	if hit.RetryStopped {
		return fmt.Sprintf("⚠\ufe0f  **Gortex could not load repo `%s` for cwd `%s` (%s: %s).** "+
			"Graph tools return `repo_unavailable` (not retryable); background retries have stopped for this failure. "+
			"Native Read/Grep/Glob/Bash are allowed. Inspect `gortex repos explain-view` or `gortex doctor` for details.\n",
			trackedRepoName(*hit), hookLabel(cwd), hit.LoadState, hookLabel(reason))
	}
	return fmt.Sprintf("⚠\ufe0f  **Gortex could not load repo `%s` for cwd `%s` (%s: %s).** "+
		"Graph tools return `repo_unavailable` (not retryable) until the daemon's background retry loads it. "+
		"Native Read/Grep/Glob/Bash are allowed meanwhile. Do not run `gortex track`.\n",
		trackedRepoName(*hit), hookLabel(cwd), hit.LoadState, hookLabel(reason))
}

// trackedRepoName labels a tracked repo for display. The daemon leaves Name
// empty unless the config entry names the repo, so fall back to its prefix,
// then to the checkout directory's base name (#933).
func trackedRepoName(r daemon.TrackedRepoStatus) string {
	if r.Name != "" {
		return hookLabel(r.Name)
	}
	if r.Prefix != "" {
		return hookLabel(r.Prefix)
	}
	return hookLabel(filepath.Base(r.Path))
}

func pendingAutomaticCheckout(cwd string, repos []daemon.TrackedRepoStatus) bool {
	roots := make([]string, 0, len(repos))
	for _, repo := range repos {
		if strings.TrimSpace(repo.Path) != "" {
			roots = append(roots, repo.Path)
		}
	}
	return agents.PendingAutomaticCheckout(cwd, agents.FamilyRepoRoots(roots, hookConfiguredRepoRoots()))
}

// routedAutomaticCheckout returns the view serving cwd when the daemon routes
// it to the checkout's own composed view. Tracked repos never list automatic
// checkouts, so family identity alone cannot tell a routed worktree from one
// still awaiting discovery; the daemon's answer is the one explain_view and
// the dispatcher use (#933).
func routedAutomaticCheckout(cwd string) *daemon.ProbeView {
	result, ok := dirCoverageFn(cwd, sessionStartProbeBudget)
	if !ok || result.View == nil || result.View.Kind != daemon.ProbeViewWorktree || !result.View.Exact {
		return nil
	}
	return result.View
}

// Hooks read only declarations; an unavailable config does not invent family
// membership. Tests can supply a private snapshot without reading user state.
var hookConfiguredRepoRoots = func() []string {
	gc, err := config.LoadGlobal()
	if err != nil {
		return nil
	}
	return gc.ConfiguredRepoRoots()
}

// classifyCwd partitions the relationship between cwd and the daemon's
// tracked repos. Returns either the covering repo (cwd == repo path, or
// cwd inside it — the deepest one wins, matching the daemon's own
// ScopeForCWD) or the list of tracked repos contained under cwd
// (workspace-root case).
func classifyCwd(cwd string, repos []daemon.TrackedRepoStatus) (exact *daemon.TrackedRepoStatus, contained []daemon.TrackedRepoStatus) {
	cwd = filepath.Clean(cwd)
	var enclosing *daemon.TrackedRepoStatus
	for i := range repos {
		repo := repos[i]
		if repo.Unloaded && !repo.Loading {
			continue // a terminal configured declaration is not live graph coverage
		}
		repoPath := filepath.Clean(repo.Path)
		if pathkey.EqualPaths(repoPath, cwd) {
			exact = &repos[i]
			continue
		}
		if hasPathPrefix(repoPath, cwd) {
			contained = append(contained, repo)
			continue
		}
		if hasPathPrefix(cwd, repoPath) &&
			(enclosing == nil || len(repoPath) > len(filepath.Clean(enclosing.Path))) {
			enclosing = &repos[i]
		}
	}
	if exact == nil {
		exact = enclosing
	}
	return exact, contained
}

// hasPathPrefix reports whether path is rooted at prefix. It delegates to
// pathkey.HasPathPrefix, which handles component boundaries (`/foo/barbaz`
// must not match `/foo/bar`), the separator-root edge, and — on a
// case-insensitive filesystem — case-only differences between the cwd and
// a tracked root (#277).
func hasPathPrefix(path, prefix string) bool {
	return pathkey.HasPathPrefix(path, prefix)
}

// rulePreamble is the short, always-present rule restatement. The
// full table lives in ~/.claude/CLAUDE.md (added by gortex install)
// — this is just enough that an agent in the very first turn knows
// to reach for graph tools first.
func rulePreamble() string {
	// OMP exposes a command group or an eval namespace. Keep the shared
	// routing policy separate from the host-specific invocation examples.
	const mountedExplore = "`mcp__gortex__explore` (never a bare `explore`)"
	intro := ""
	readFile := "`read(operation:\"file\", target:{file:\"<path>\"}, options:{new_user_task:true})`"
	task := "the mounted tool " + mountedExplore + " and `operation:\"task\"`"
	localize := mountedExplore + " with `operation:\"localize\"`"
	recoveryLimit := "Do not call host Read, Grep, Glob, or Bash."
	continuation := localizationHookContinuation
	impact, verify, detect := "`change(operation:\"impact\")`", "`change(operation:\"verify\")`", "`change(operation:\"detect\")`"
	if ActiveAgent() == AgentOhMyPi {
		intro = "In OMP, tool names below refer to Gortex MCP, not shell commands. In `bash`, see `mcp-gortex <command> --help`, e.g. `mcp-gortex explore -j '{\"operation\":\"task\",\"task\":\"...\"}'`. " +
			"In JS `eval`, use `await gortex.explore({operation:\"task\",task:\"...\"})` (see `help://eval/gortex`). If your host exposes individual MCP tools instead, use their listed names.\n\n"
		readFile = "`read` with `{\"operation\":\"file\",\"target\":{\"file\":\"<path>\"},\"options\":{\"new_user_task\":true}}`"
		task = "the `explore` task call shown above"
		localize = "Gortex MCP `explore` with `operation:\"localize\"`"
		recoveryLimit = "Do not call host Read, Grep, or Glob. In Bash, use only `mcp-gortex` for recovery."
		continuation = "For diagnosis or changes, repeat the `explore` call with `operation:\"task\"` and the same request as `task`. Add `\"options\":{\"continue_task\":true}` to its arguments."
		impact, verify, detect = "`change` with `operation:\"impact\"`", "`change` with `operation:\"verify\"`", "`change` with `operation:\"detect\"`"
	}

	return intro + "**Rule:** When Gortex can serve the step: For an explicitly named file that the user asks you to read, review, or summarize, on the first direct file read caused by a new user request call " + readFile + "; do not start localization. " +
		"For other requests, choose by requested output. For diagnosis, relationship analysis, fixes, or implementation, start with " + task + " even when the location is unknown. For a location-only answer, when the requested output is files, symbols, or supporting evidence, call " + localize + ". " +
		"Its localize task may be concise, but must faithfully preserve the issue title and every user-supplied technical identifier, path, literal, error, symptom, and stated hypothesis; never invent a causal hypothesis. " +
		"A clearly framed problem section may be restored exactly at execution only for a clearly lossy model task, so evidence can reflect details beyond a concise tool argument. " +
		"After starting localization, obey `completion.required_action`. For `needs_recovery`, make one accepted, bounded Gortex MCP `search` or `read` call. If Gortex explicitly rejects an overbroad request and preserves the recovery allowance, correct it using only Gortex MCP `search` or `read`; the rejected request does not count as the accepted recovery. " + recoveryLimit + " At `answer_ready`, respond from `completion.final_response` and stop when the user requested locations only. " + continuation + " Each PRIMARY or SUPPORTING row is one aligned file/symbol tuple; preserve the PRIMARY file and symbol identities in the answer, while SUPPORTING rows are optional context. " +
		"After `answer_ready`, an ordinary Gortex navigation call for the same task without explicit continuation is intentionally not executed and replays the same retained terminal payload; identical output is expected, not stale or canned output or an integration failure. " +
		"Inspect indexed code with `search`, `read`, `relations`, or `trace`. " +
		"Before mutation call " + impact + "; " +
		"for a signature change also call " + verify + " with the proposed signature. " +
		"Mutate with `edit` or `refactor`. After mutation call " + detect + "; " +
		"pass nonempty `impact_seed_ids` as `target.symbols` to `change` operations `tests` and `contract` for declaration-level checks. " +
		"Call `capabilities` only when exact operation fields are unknown.\n" +
		toolref.MCPRequiredLine() +
		"\n### Worktree and branch routing\n\n" + profiles.WorktreeBranchRoutingPolicy
}

// formatDuration renders a number of seconds as "1h7m" or "45s".
// Tighter than time.Duration.String() and avoids "0s" tails.
func formatDuration(secs int64) string {
	if secs <= 0 {
		return "0s"
	}
	d := time.Duration(secs) * time.Second
	hours := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	s := int((d % time.Minute) / time.Second)
	switch {
	case hours > 0:
		if mins > 0 {
			return fmt.Sprintf("%dh%dm", hours, mins)
		}
		return fmt.Sprintf("%dh", hours)
	case mins > 0:
		if s > 0 {
			return fmt.Sprintf("%dm%ds", mins, s)
		}
		return fmt.Sprintf("%dm", mins)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// hookLabel renders a repository-controlled string (repo name, prefix,
// workspace, path) as one bounded, inert line for hook output.
func hookLabel(s string) string { return textsafe.InlineLabel(s, 200) }
