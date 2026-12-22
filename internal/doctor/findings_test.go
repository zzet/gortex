package doctor

import (
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/hooks"
)

func codexAgent() AgentHooks {
	return AgentHooks{
		Agent:             "codex",
		Configured:        map[string]int{"SessionStart": 1, "UserPromptSubmit": 1, "PreToolUse": 2, "PostToolUse": 1},
		RequiresTrust:     true,
		TrustRemedy:       "run `/hooks` inside Codex",
		InstructionsPath:  "/home/u/.codex/AGENTS.md",
		InstructionsWired: true,
	}
}

func activity(events map[string]hooks.EventActivity) hooks.EffectivenessSummary {
	if events == nil {
		events = map[string]hooks.EventActivity{}
	}
	return hooks.EffectivenessSummary{Present: true, Events: events}
}

func findingWith(t *testing.T, findings []Finding, substr string) Finding {
	t.Helper()
	for _, f := range findings {
		if strings.Contains(f.Summary, substr) {
			return f
		}
	}
	t.Fatalf("no finding containing %q in %+v", substr, findings)
	return Finding{}
}

func assertNoFindingWith(t *testing.T, findings []Finding, substr string) {
	t.Helper()
	for _, f := range findings {
		if strings.Contains(f.Summary, substr) {
			t.Fatalf("unexpected finding %q in %+v", substr, findings)
		}
	}
}

// TestConfiguredButNeverRanIsABlocker is the reported failure: every hook is
// on disk and none of them runs, because Codex skips hooks it has not been
// told to trust. Config alone cannot distinguish this from a healthy install,
// so the finding has to carry the remedy.
func TestConfiguredButNeverRanIsABlocker(t *testing.T) {
	findings := Diagnose(codexAgent(), activity(nil), Adoption{}, time.Now())

	got := findingWith(t, findings, "none has run")
	if got.Severity != SeverityBlocker {
		t.Errorf("severity=%s want BLOCKER", got.Severity)
	}
	if !strings.Contains(got.Remedy, "/hooks") {
		t.Errorf("remedy should name /hooks, got %q", got.Remedy)
	}
	if !HasBlocker(findings) {
		t.Error("HasBlocker should be true so the command exits non-zero")
	}
	if findings[0].Severity != SeverityBlocker {
		t.Errorf("blockers must sort first, got %+v", findings)
	}
}

// TestNeverRanWithoutTrustGateAvoidsTheTrustRemedy keeps the Codex-specific
// explanation from being handed to agents that do not gate on trust — a
// wrong remedy costs more than a vague one.
func TestNeverRanWithoutTrustGateAvoidsTheTrustRemedy(t *testing.T) {
	agent := codexAgent()
	agent.Agent = "claude-code"
	agent.RequiresTrust = false
	agent.TrustRemedy = ""

	findings := Diagnose(agent, activity(nil), Adoption{}, time.Now())
	got := findingWith(t, findings, "none has run")
	if got.Severity != SeverityBlocker {
		t.Errorf("severity=%s want BLOCKER", got.Severity)
	}
	if strings.Contains(got.Summary, "trusted") {
		t.Errorf("trust wording leaked to a non-gating agent: %q", got.Summary)
	}
}

// TestSingleStaleHookIsReported: one event silent while its siblings run is
// still worth naming, but the siblings prove the harness runs Gortex's hooks,
// so it is a WARN without the trust remedy rather than a blocker (#766).
func TestSingleStaleHookIsReported(t *testing.T) {
	now := time.Now()
	findings := Diagnose(codexAgent(), activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 0, LastSeen: now.Add(-72 * time.Hour)},
		"UserPromptSubmit": {Runs: 5, Emitted: 5},
		"PreToolUse":       {Runs: 40, Emitted: 12},
		"PostToolUse":      {Runs: 3, Emitted: 1},
	}), Adoption{GortexCalls: 10, ShellCalls: 1}, now)

	got := findingWith(t, findings, "SessionStart is configured but never ran")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN", got.Severity)
	}
	// Codex records trust per hook, so a single entry's trust can lapse when
	// its definition changes: the remedy offers re-trusting that one entry
	// as an alternative, not the agent-wide "none has run" diagnosis.
	if !strings.Contains(got.Remedy, "re-trust that entry") || !strings.Contains(got.Remedy, "/hooks") {
		t.Errorf("remedy should offer re-trusting the one entry: %q", got.Remedy)
	}
	if !strings.Contains(got.Summary, "3d ago") {
		t.Errorf("should date the last run so a stale hook is distinguishable: %q", got.Summary)
	}
	assertNoFindingWith(t, findings, "none has run")
	if HasBlocker(findings) {
		t.Errorf("a single silent event beside running siblings is not a blocker: %+v", findings)
	}
}

// TestSilentStopBesideRunningHooksIsNotABlocker is #766: Codex ran its other
// hooks thousands of times and Stop never, because the user's long-lived
// sessions were killed rather than ended cleanly. Trust is demonstrably fine,
// so the /hooks remedy is wrong and nothing is blocked.
func TestSilentStopBesideRunningHooksIsNotABlocker(t *testing.T) {
	agent := codexAgent()
	agent.Configured["Stop"] = 1

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 139, Emitted: 139, DaemonKnown: 139, DaemonUp: 139},
		"UserPromptSubmit": {Runs: 236, Emitted: 13, DaemonKnown: 236, DaemonUp: 236},
		"PreToolUse":       {Runs: 10219, Emitted: 102, DaemonKnown: 10219, DaemonUp: 10219},
		"PostToolUse":      {Runs: 3352, Emitted: 56, DaemonKnown: 3352, DaemonUp: 3352},
	}), Adoption{GortexCalls: 87}, time.Now())

	got := findingWith(t, findings, "Stop is configured but never ran")
	if got.Severity != SeverityInfo {
		t.Errorf("severity=%s want INFO", got.Severity)
	}
	if !strings.Contains(got.Summary, "session ends cleanly") {
		t.Errorf("should explain when Stop fires: %q", got.Summary)
	}
	for _, f := range findings {
		if strings.Contains(f.Remedy, "/hooks") {
			t.Errorf("trust remedy offered while sibling hooks ran: %+v", f)
		}
	}
	if HasBlocker(findings) {
		t.Errorf("a silent Stop beside running hooks is not a blocker: %+v", findings)
	}
}

// TestSilentClaudeStopIsAWarn: Claude Code's Stop fires at the end of every
// turn, so unlike Codex's it cannot be explained away by sessions that never
// end cleanly. Silence beside running siblings stays a WARN, and Claude Code
// has no per-hook trust, so the remedy carries no re-trust hint.
func TestSilentClaudeStopIsAWarn(t *testing.T) {
	agent := AgentHooks{
		Agent:      "claude-code",
		Configured: map[string]int{"SessionStart": 1, "UserPromptSubmit": 1, "PreToolUse": 1, "PostToolUse": 1, "Stop": 1},
	}

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 12, Emitted: 12},
		"UserPromptSubmit": {Runs: 40, Emitted: 5},
		"PreToolUse":       {Runs: 300, Emitted: 30},
		"PostToolUse":      {Runs: 120, Emitted: 10},
	}), Adoption{GortexCalls: 20}, time.Now())

	got := findingWith(t, findings, "Stop is configured but never ran")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN", got.Severity)
	}
	if strings.Contains(got.Summary, "session ends cleanly") {
		t.Errorf("Claude Code's Stop is per turn, not session-end: %q", got.Summary)
	}
	if strings.Contains(got.Remedy, "trust") {
		t.Errorf("trust hint offered to an agent without per-hook trust: %q", got.Remedy)
	}
	if HasBlocker(findings) {
		t.Errorf("a silent Stop beside running hooks is not a blocker: %+v", findings)
	}
}

// TestSessionEndEventsArePerAgent: the same event name means different
// things on different hosts, so the classification is keyed by agent.
func TestSessionEndEventsArePerAgent(t *testing.T) {
	for _, tc := range []struct {
		agent, event string
		want         bool
	}{
		{"codex", "Stop", true},
		{"codex", "SessionStart", false},
		{"claude-code", "Stop", false},
		{"claude-code", "SubagentStop", false},
		{"claude-code", "SessionEnd", true},
		{"copilot-cli", "sessionEnd", true},
		{"copilot-cli", "agentStop", false},
		{"opencode", "Stop", false},
		{"unknown-agent", "Stop", false},
	} {
		if got := isSessionEndEvent(tc.agent, tc.event); got != tc.want {
			t.Errorf("isSessionEndEvent(%q, %q)=%v want %v", tc.agent, tc.event, got, tc.want)
		}
	}
}

// TestHookThatRunsButNeverInjectsIsAWarn separates "never fires" from "fires
// and has nothing to say" — the same symptom, entirely different causes.
func TestHookThatRunsButNeverInjectsIsAWarn(t *testing.T) {
	findings := Diagnose(codexAgent(), activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 4, Emitted: 4, DaemonKnown: 4, DaemonUp: 4},
		"UserPromptSubmit": {Runs: 9, Emitted: 0, DaemonKnown: 9, DaemonUp: 9},
		"PreToolUse":       {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
		"PostToolUse":      {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
	}), Adoption{GortexCalls: 20, ShellCalls: 2}, time.Now())

	got := findingWith(t, findings, "UserPromptSubmit ran 9")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN", got.Severity)
	}
	if HasBlocker(findings) {
		t.Errorf("a silent-but-live hook is not a blocker: %+v", findings)
	}
}

// TestUnreachableDaemonOutranksSilence: a hook that cannot reach the daemon
// is why it is silent, so reporting both would bury the cause under a
// symptom.
func TestUnreachableDaemonOutranksSilence(t *testing.T) {
	findings := Diagnose(codexAgent(), activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 3, Emitted: 0, DaemonKnown: 3, DaemonUp: 0},
		"UserPromptSubmit": {Runs: 3, Emitted: 3, DaemonKnown: 3, DaemonUp: 3},
		"PreToolUse":       {Runs: 3, Emitted: 3, DaemonKnown: 3, DaemonUp: 3},
		"PostToolUse":      {Runs: 3, Emitted: 3, DaemonKnown: 3, DaemonUp: 3},
	}), Adoption{GortexCalls: 5, ShellCalls: 1}, time.Now())

	got := findingWith(t, findings, "never reached the daemon")
	if got.Severity != SeverityBlocker {
		t.Errorf("severity=%s want BLOCKER", got.Severity)
	}
	if !strings.Contains(got.Remedy, "daemon start") {
		t.Errorf("remedy should start the daemon, got %q", got.Remedy)
	}
	assertNoFindingWith(t, findings, "SessionStart ran 3 time(s) and injected context 0")
}

func TestInstructionsFindings(t *testing.T) {
	healthy := activity(map[string]hooks.EventActivity{"SessionStart": {Runs: 2, Emitted: 2}})

	t.Run("missing block", func(t *testing.T) {
		agent := codexAgent()
		agent.InstructionsWired = false
		got := findingWith(t, Diagnose(agent, healthy, Adoption{}, time.Now()), "No Gortex rule block")
		if got.Severity != SeverityWarn || got.Remedy != "gortex install" {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("shadowed block", func(t *testing.T) {
		agent := codexAgent()
		agent.InstructionsShadowed = "/home/u/.codex/AGENTS.override.md"
		findings := Diagnose(agent, healthy, Adoption{}, time.Now())
		got := findingWith(t, findings, "instead of")
		if got.Severity != SeverityWarn {
			t.Errorf("severity=%s want WARN", got.Severity)
		}
		// A wired-but-shadowed block must not also be reported as missing:
		// the fix is different and the pair reads as contradictory.
		assertNoFindingWith(t, findings, "No Gortex rule block")
	})
}

func TestAdoptionFindings(t *testing.T) {
	healthy := activity(map[string]hooks.EventActivity{
		"SessionStart": {Runs: 1, Emitted: 1}, "UserPromptSubmit": {Runs: 1, Emitted: 1},
		"PreToolUse": {Runs: 1, Emitted: 1}, "PostToolUse": {Runs: 1, Emitted: 1},
	})

	cases := []struct {
		name     string
		adoption Adoption
		want     Severity
		substr   string
	}{
		{"all shell", Adoption{FilesFound: 3, InWindow: 3, ShellCalls: 20}, SeverityBlocker, "zero Gortex tool calls"},
		{"mostly shell", Adoption{FilesFound: 3, InWindow: 3, GortexCalls: 3, ShellCalls: 20, ShellReads: 15}, SeverityWarn, "13% of tool calls"},
		{"healthy", Adoption{FilesFound: 3, InWindow: 3, GortexCalls: 90, ShellCalls: 10}, SeverityOK, "90% of tool calls"},
		{"no transcripts", Adoption{}, SeverityInfo, "could not be measured"},
		{"no tool calls", Adoption{FilesFound: 4}, SeverityInfo, "could not be measured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := findingWith(t, Diagnose(codexAgent(), healthy, tc.adoption, time.Now()), tc.substr)
			if got.Severity != tc.want {
				t.Errorf("severity=%s want %s (%q)", got.Severity, tc.want, got.Summary)
			}
		})
	}
}

// TestNoHooksConfiguredIsNotATrustProblem: with nothing installed there is
// nothing to trust, so the remedy is the installer.
func TestNoHooksConfiguredIsNotATrustProblem(t *testing.T) {
	agent := codexAgent()
	agent.Configured = map[string]int{}

	findings := Diagnose(agent, activity(nil), Adoption{}, time.Now())
	got := findingWith(t, findings, "no Gortex lifecycle hooks")
	if got.Severity != SeverityWarn || got.Remedy != "gortex install" {
		t.Errorf("got %+v", got)
	}
	assertNoFindingWith(t, findings, "trusted")
}

// TestDiagnoseScopesEvidenceToTheAgent is the reason the invocation log
// gained an agent dimension: on a machine running Claude Code and Codex side
// by side, a busy Claude session must not vouch for hooks Codex is skipping.
func TestDiagnoseScopesEvidenceToTheAgent(t *testing.T) {
	now := time.Now()
	busyClaude := hooks.EffectivenessSummary{
		Present:    true,
		Attributed: true,
		Events: map[string]hooks.EventActivity{
			"SessionStart": {Runs: 40, Emitted: 40}, "UserPromptSubmit": {Runs: 40, Emitted: 40},
			"PreToolUse": {Runs: 400, Emitted: 90}, "PostToolUse": {Runs: 40, Emitted: 8},
		},
		ByAgent: map[string]map[string]hooks.EventActivity{
			"claude-code": {
				"SessionStart": {Runs: 40, Emitted: 40}, "UserPromptSubmit": {Runs: 40, Emitted: 40},
				"PreToolUse": {Runs: 400, Emitted: 90}, "PostToolUse": {Runs: 40, Emitted: 8},
			},
		},
	}

	findings := Diagnose(codexAgent(), busyClaude, Adoption{FilesFound: 2, InWindow: 2, ShellCalls: 9}, now)
	got := findingWith(t, findings, "none has run")
	if got.Severity != SeverityBlocker {
		t.Fatalf("severity=%s want BLOCKER — codex's silence was masked by another agent", got.Severity)
	}

	// The same evidence, asked about the agent that *was* busy, is healthy.
	claude := codexAgent()
	claude.Agent = "claude-code"
	claude.RequiresTrust = false
	assertNoFindingWith(t, Diagnose(claude, busyClaude, Adoption{}, now), "none has run")
}

// TestDiagnoseFallsBackOnUnattributedLogs: right after an upgrade every row
// predates attribution, and doctor must not turn that missing metadata into a
// blocker against a working install.
func TestDiagnoseFallsBackOnUnattributedLogs(t *testing.T) {
	legacy := hooks.EffectivenessSummary{
		Present:          true,
		Attributed:       false,
		UnattributedRows: 4,
		Events: map[string]hooks.EventActivity{
			"SessionStart": {Runs: 4, Emitted: 4}, "UserPromptSubmit": {Runs: 4, Emitted: 4},
			"PreToolUse": {Runs: 4, Emitted: 2}, "PostToolUse": {Runs: 4, Emitted: 2},
		},
	}

	findings := Diagnose(codexAgent(), legacy, Adoption{FilesFound: 1, InWindow: 1, GortexCalls: 9, ShellCalls: 1}, time.Now())
	assertNoFindingWith(t, findings, "none has run")
	if HasBlocker(findings) {
		t.Errorf("a pre-attribution log is not evidence of failure: %+v", findings)
	}
}

// TestMixedAttributionDoesNotAccuse reproduces the state every machine passes
// through right after the upgrade that introduced per-agent attribution: a
// window holding thousands of unattributed rows plus a handful of attributed
// ones. PreToolUse fires constantly and attributes itself within minutes;
// SessionStart fires once per session and has not run again yet. Reading its
// empty attributed bucket as silence accuses a working install of exactly the
// failure doctor exists to detect.
func TestMixedAttributionDoesNotAccuse(t *testing.T) {
	now := time.Now()
	mixed := hooks.EffectivenessSummary{
		Present:          true,
		Attributed:       true, // one attributed row is enough to flip this
		UnattributedRows: 17317,
		Events: map[string]hooks.EventActivity{
			"SessionStart": {Runs: 6, Emitted: 6}, "UserPromptSubmit": {Runs: 8, Emitted: 0},
			"PreToolUse": {Runs: 1700, Emitted: 400}, "PostToolUse": {Runs: 59, Emitted: 0},
		},
		// Only the constantly-firing hook has attributed rows yet.
		ByAgent: map[string]map[string]hooks.EventActivity{
			"codex": {"PreToolUse": {Runs: 15, Emitted: 3, DaemonKnown: 15, DaemonUp: 15}},
		},
		// Everything else in the window predates the field.
		Unattributed: map[string]hooks.EventActivity{
			"SessionStart": {Runs: 6, Emitted: 6}, "UserPromptSubmit": {Runs: 8},
			"PreToolUse": {Runs: 1685, Emitted: 397}, "PostToolUse": {Runs: 59},
		},
	}

	findings := Diagnose(codexAgent(), mixed, Adoption{FilesFound: 7, InWindow: 7, GortexCalls: 338, ShellCalls: 102}, now)

	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse"} {
		assertNoFindingWith(t, findings, event+" is configured but never ran")
	}
	if HasBlocker(findings) {
		t.Fatalf("mixed attribution is not evidence of failure: %+v", findings)
	}
}

// TestAttributedSilenceStillReported: once the window holds no unattributed
// runs of an event, an empty bucket really is silence and must still be
// reported — the guard above must not swallow the finding it exists to
// protect. A sibling ran, so it is a WARN rather than a blocker (#766).
func TestAttributedSilenceStillReported(t *testing.T) {
	now := time.Now()
	clean := hooks.EffectivenessSummary{
		Present:    true,
		Attributed: true,
		Events: map[string]hooks.EventActivity{
			"PreToolUse": {Runs: 15, Emitted: 3},
		},
		ByAgent: map[string]map[string]hooks.EventActivity{
			"codex": {"PreToolUse": {Runs: 15, Emitted: 3, DaemonKnown: 15, DaemonUp: 15}},
		},
		Unattributed: map[string]hooks.EventActivity{},
	}

	findings := Diagnose(codexAgent(), clean, Adoption{FilesFound: 1, InWindow: 1, GortexCalls: 9, ShellCalls: 1}, now)
	got := findingWith(t, findings, "SessionStart is configured but never ran")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN", got.Severity)
	}
	if !strings.Contains(got.Remedy, "re-trust that entry") {
		t.Errorf("remedy=%q", got.Remedy)
	}
}

// TestWhollyAmbiguousWindowReportsUncertainty: no attributed runs at all for
// this agent, but the window has unattributed runs — doctor must say it
// cannot tell rather than either accuse or stay silent.
func TestWhollyAmbiguousWindowReportsUncertainty(t *testing.T) {
	now := time.Now()
	summary := hooks.EffectivenessSummary{
		Present:          true,
		Attributed:       true,
		UnattributedRows: 40,
		Events: map[string]hooks.EventActivity{
			"SessionStart": {Runs: 10}, "UserPromptSubmit": {Runs: 10},
			"PreToolUse": {Runs: 10}, "PostToolUse": {Runs: 10},
		},
		ByAgent: map[string]map[string]hooks.EventActivity{
			"claude-code": {"Stop": {Runs: 3}},
		},
		Unattributed: map[string]hooks.EventActivity{
			"SessionStart": {Runs: 10}, "UserPromptSubmit": {Runs: 10},
			"PreToolUse": {Runs: 10}, "PostToolUse": {Runs: 10},
		},
	}

	findings := Diagnose(codexAgent(), summary, Adoption{}, now)
	got := findingWith(t, findings, "predate per-agent attribution")
	if got.Severity != SeverityInfo {
		t.Errorf("severity=%s want INFO — uncertainty is not a failure", got.Severity)
	}
	if HasBlocker(findings) {
		t.Errorf("must not accuse on evidence that cannot decide: %+v", findings)
	}
}

// TestHooksTurnedOffPreemptsTheTrustRemedy — an agent configured not to run
// hooks explains an idle install completely. Sending the user to approve
// hooks, or to check PATH, would be advice about something that is not broken.
func TestHooksTurnedOffPreemptsTheTrustRemedy(t *testing.T) {
	agent := codexAgent()
	agent.HooksDisabled = true
	agent.HooksDisabledRemedy = "set `hooks = true` under `[features]`"

	findings := Diagnose(agent, activity(nil), Adoption{}, time.Now())

	got := findingWith(t, findings, "hook execution is turned off")
	if got.Severity != SeverityBlocker {
		t.Errorf("severity=%s want BLOCKER", got.Severity)
	}
	if got.Remedy != agent.HooksDisabledRemedy {
		t.Errorf("remedy=%q want %q", got.Remedy, agent.HooksDisabledRemedy)
	}
	assertNoFindingWith(t, findings, "none has run")
	assertNoFindingWith(t, findings, "has no Gortex lifecycle hooks configured")
}

// TestHooksTurnedOffWithNothingConfigured keeps the missing-install case
// ahead of the feature switch: there is nothing for the switch to stop.
func TestHooksTurnedOffWithNothingConfigured(t *testing.T) {
	agent := codexAgent()
	agent.Configured = map[string]int{}
	agent.HooksDisabled = true
	agent.HooksDisabledRemedy = "set `hooks = true` under `[features]`"

	findings := Diagnose(agent, activity(nil), Adoption{}, time.Now())

	// Both facts matter: there is nothing installed, AND installing would not
	// help until execution is switched back on.
	findingWith(t, findings, "has no Gortex lifecycle hooks configured")
	off := findingWith(t, findings, "hook execution turned off")
	if off.Severity != SeverityBlocker {
		t.Errorf("severity=%s want BLOCKER", off.Severity)
	}
}

// TestDuplicateHookEventIsAWarning — an event declared in two files of one
// layer runs twice, because the agent merges the files. Nothing else on the
// machine names that except a startup warning inside the agent.
func TestDuplicateHookEventIsAWarning(t *testing.T) {
	agent := codexAgent()
	agent.DuplicateHookEvents = []string{"SessionStart"}
	agent.DuplicateHookSources = []string{"/home/u/.codex/hooks.json", "/home/u/.codex/config.toml"}

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart": {Runs: 3, Emitted: 3},
	}), Adoption{}, time.Now())

	got := findingWith(t, findings, "declares SessionStart in both")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN", got.Severity)
	}
	for _, want := range []string{"hooks.json", "config.toml", "once per declaration"} {
		if !strings.Contains(got.Summary, want) {
			t.Errorf("summary should name %q, got %q", want, got.Summary)
		}
	}
	for _, want := range []string{"one file", "one Gortex declaration of SessionStart", "review moved hooks"} {
		if !strings.Contains(got.Remedy, want) {
			t.Errorf("remedy should name %q: %q", want, got.Remedy)
		}
	}
}

// TestDisjointHookSourcesAreNotADuplicate is the case that made the per-file
// version of this finding dangerous: two files, no shared event, nothing
// running twice — and a remedy phrased around the files would have deleted
// four working hooks to fix a duplicate that did not exist.
func TestDisjointHookSourcesAreNotADuplicate(t *testing.T) {
	agent := codexAgent()
	agent.DuplicateHookEvents = nil
	agent.DuplicateHookSources = []string{"/home/u/.codex/hooks.json", "/home/u/.codex/config.toml"}

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart": {Runs: 3, Emitted: 3},
	}), Adoption{}, time.Now())

	assertNoFindingWith(t, findings, "in both")
}

// TestSingleHookSourceIsNotADuplicate — the ordinary install declares its
// hooks in exactly one file. One declaring file can never be a duplicate, no
// matter what events it carries.
func TestSingleHookSourceIsNotADuplicate(t *testing.T) {
	agent := codexAgent()
	agent.DuplicateHookEvents = []string{"SessionStart"}
	agent.DuplicateHookSources = []string{"/home/u/.codex/config.toml"}

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart": {Runs: 3, Emitted: 3},
	}), Adoption{}, time.Now())

	assertNoFindingWith(t, findings, "in both")
}

// TestHooksTurnedOffSuppressesThePerEventTrustRemedy closes the gap the switch
// alone left open: `ran > 0` survives the switch being flipped, because runs
// earlier in the window still count, and the per-event rule then handed out
// the trust remedy event by event on a machine that simply has hooks off.
func TestHooksTurnedOffSuppressesThePerEventTrustRemedy(t *testing.T) {
	agent := codexAgent()
	agent.HooksDisabled = true
	agent.HooksDisabledRemedy = "set `hooks = true` under `[features]`"

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart": {Runs: 3, Emitted: 3},
	}), Adoption{}, time.Now())

	findingWith(t, findings, "hook execution is turned off")
	assertNoFindingWith(t, findings, "configured but never ran, while other hooks did")
	for _, f := range findings {
		if strings.Contains(f.Remedy, "/hooks") {
			t.Errorf("trust remedy offered while execution is turned off: %+v", f)
		}
	}
}

// TestPostToolUseSilenceUnderDenyPostureIsExpected is #630: the deny posture
// narrows the PostToolUse matcher to the Gortex MCP tools, so the enrichment
// path can never fire and zero injections is the designed steady state.
// Warning on it permanently accuses every healthy deny-mode install.
func TestPostToolUseSilenceUnderDenyPostureIsExpected(t *testing.T) {
	agent := codexAgent()
	agent.Agent = "claude-code"
	agent.PostToolUseDenyPosture = true

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 4, Emitted: 4, DaemonKnown: 4, DaemonUp: 4},
		"UserPromptSubmit": {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
		"PreToolUse":       {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
		"PostToolUse":      {Runs: 9, Emitted: 0, DaemonKnown: 9, DaemonUp: 9},
	}), Adoption{GortexCalls: 20, ShellCalls: 2}, time.Now())

	got := findingWith(t, findings, "PostToolUse ran 9 time(s) and injected context 0 times")
	if got.Severity != SeverityInfo {
		t.Errorf("severity=%s want INFO — deny-posture silence is expected, not a fault", got.Severity)
	}
	if !strings.Contains(got.Summary, "deny posture") {
		t.Errorf("summary should name the posture so the reader learns why: %q", got.Summary)
	}
	assertNoFindingWith(t, findings, "nothing to say")
}

// TestStopSilenceWithDiagnosticsOffIsExpected is #2189: with the end-of-turn
// briefing turned off the Stop hook runs and injects nothing by design. Without
// the opt-out the same silence keeps its warning, and the opt-out excuses no
// other event.
func TestStopSilenceWithDiagnosticsOffIsExpected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
		off   bool
		want  Severity
	}{
		{"briefing off", "Stop", true, SeverityInfo},
		{"briefing on", "Stop", false, SeverityWarn},
		{"briefing off, another hook silent", "UserPromptSubmit", true, SeverityWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := codexAgent()
			agent.Agent = "claude-code"
			agent.Configured = map[string]int{"SessionStart": 1, tc.event: 1}
			agent.StopDiagnosticsOff = tc.off

			findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
				"SessionStart": {Runs: 4, Emitted: 4, DaemonKnown: 4, DaemonUp: 4},
				tc.event:       {Runs: 9, Emitted: 0, DaemonKnown: 9, DaemonUp: 9},
			}), Adoption{GortexCalls: 20, ShellCalls: 2}, time.Now())

			got := findingWith(t, findings, tc.event+" ran 9 time(s) and injected context 0 times")
			if got.Severity != tc.want {
				t.Errorf("severity=%s want %s: %q", got.Severity, tc.want, got.Summary)
			}
			if tc.want == SeverityInfo {
				if !strings.Contains(got.Summary, hooks.StopDiagnosticsEnvVar) {
					t.Errorf("summary should name the setting so the reader learns why: %q", got.Summary)
				}
				assertNoFindingWith(t, findings, "nothing to say")
			}
		})
	}
}

// TestPostToolUseNeverRunUnderDenyPostureIsExpected: under the deny posture
// PostToolUse only watches Gortex tool calls, so when the window's
// transcripts show none, zero runs beside running siblings is not a broken
// entry. With no transcripts, or once they show Gortex calls, zero runs may
// mean the matcher missed them, so the warning stands; enrich keeps it too.
func TestPostToolUseNeverRunUnderDenyPostureIsExpected(t *testing.T) {
	for _, tc := range []struct {
		name        string
		agent       string
		deny        bool
		sessions    int
		gortexCalls int
		want        Severity
	}{
		{"deny, transcripts show no Gortex calls", "antigravity", true, 3, 0, SeverityInfo},
		{"deny, Gortex calls missed", "antigravity", true, 3, 25, SeverityWarn},
		{"deny, no transcripts to confirm", "antigravity", true, 0, 0, SeverityWarn},
		{"enrich", "claude-code", false, 3, 0, SeverityWarn},
		// Claude Code's scan misses plugin-prefixed Gortex tools, so its
		// zero proves nothing.
		{"deny, Claude Code transcripts", "claude-code", true, 3, 0, SeverityWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := codexAgent()
			agent.Agent = tc.agent
			agent.RequiresTrust = false
			agent.PostToolUseDenyPosture = tc.deny

			findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
				"SessionStart":     {Runs: 4, Emitted: 4, DaemonKnown: 4, DaemonUp: 4},
				"UserPromptSubmit": {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
				"PreToolUse":       {Runs: 40, Emitted: 3, DaemonKnown: 40, DaemonUp: 40},
			}), Adoption{FilesFound: tc.sessions, InWindow: tc.sessions, GortexCalls: tc.gortexCalls, ShellCalls: 9}, time.Now())

			got := findingWith(t, findings, "PostToolUse is configured but never ran")
			if got.Severity != tc.want {
				t.Errorf("severity=%s want %s", got.Severity, tc.want)
			}
			if tc.want == SeverityInfo && got.Remedy != "" {
				t.Errorf("expected silence needs no remedy, got %q", got.Remedy)
			}
		})
	}
}

// TestAntigravityStopSilenceIsExpected: Antigravity's Stop only ever emits
// the claim-check correction, so zero injections on a healthy install is the
// steady state. Claude Code's Stop carries the post-task briefing, so its
// silence keeps the warning.
func TestAntigravityStopSilenceIsExpected(t *testing.T) {
	for _, tc := range []struct {
		agent string
		want  Severity
	}{{"antigravity", SeverityInfo}, {"claude-code", SeverityWarn}} {
		t.Run(tc.agent, func(t *testing.T) {
			agent := codexAgent()
			agent.Agent = tc.agent
			agent.RequiresTrust = false
			agent.Configured["Stop"] = 1

			findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
				"SessionStart":     {Runs: 4, Emitted: 4, DaemonKnown: 4, DaemonUp: 4},
				"UserPromptSubmit": {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
				"PreToolUse":       {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
				"PostToolUse":      {Runs: 9, Emitted: 1, DaemonKnown: 9, DaemonUp: 9},
				"Stop":             {Runs: 6, Emitted: 0, DaemonKnown: 6, DaemonUp: 6},
			}), Adoption{GortexCalls: 20, ShellCalls: 2}, time.Now())

			got := findingWith(t, findings, "Stop ran 6 time(s) and injected context 0 times")
			if got.Severity != tc.want {
				t.Errorf("severity=%s want %s", got.Severity, tc.want)
			}
			if tc.want == SeverityInfo && !strings.Contains(got.Summary, "claim") && !strings.Contains(got.Summary, "correct") {
				t.Errorf("summary should say why the silence is expected: %q", got.Summary)
			}
		})
	}
}

// TestPostToolUseSilenceStillWarnsUnderEnrich is the guard the downgrade
// must not swallow: under enrich the matcher names the native read-shaped
// tools, so zero emissions genuinely means the enrichment path broke.
func TestPostToolUseSilenceStillWarnsUnderEnrich(t *testing.T) {
	agent := codexAgent()
	agent.Agent = "claude-code"
	agent.PostToolUseDenyPosture = false

	findings := Diagnose(agent, activity(map[string]hooks.EventActivity{
		"SessionStart":     {Runs: 4, Emitted: 4, DaemonKnown: 4, DaemonUp: 4},
		"UserPromptSubmit": {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
		"PreToolUse":       {Runs: 9, Emitted: 3, DaemonKnown: 9, DaemonUp: 9},
		"PostToolUse":      {Runs: 9, Emitted: 0, DaemonKnown: 9, DaemonUp: 9},
	}), Adoption{GortexCalls: 20, ShellCalls: 2}, time.Now())

	got := findingWith(t, findings, "nothing to say")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN — enrich-mode silence is real breakage", got.Severity)
	}
}

func TestDiagnose_HooksMissingRemedyOverride(t *testing.T) {
	findings := Diagnose(AgentHooks{
		Agent:              "oh-my-pi",
		Configured:         map[string]int{"SessionStart": 0, "PreToolUse": 0},
		HooksMissingRemedy: "omp plugin install github:gortexhq/ohmypi",
	}, hooks.EffectivenessSummary{}, Adoption{}, time.Now())

	got := findingWith(t, findings, "no Gortex lifecycle hooks configured")
	if got.Severity != SeverityWarn {
		t.Fatalf("severity=%s want WARN", got.Severity)
	}
	if got.Remedy != "omp plugin install github:gortexhq/ohmypi" {
		t.Fatalf("remedy=%q want %q", got.Remedy, "omp plugin install github:gortexhq/ohmypi")
	}
}

func claudeAgent() AgentHooks {
	return AgentHooks{
		Agent:             hooks.AgentClaudeCode,
		Configured:        map[string]int{"SessionStart": 2, "PreToolUse": 2, "Stop": 2},
		InstructionsPath:  "/home/u/.claude/CLAUDE.md",
		InstructionsWired: true,
	}
}

// TestClaudeStopInBothScopesIsOneSpecificFinding — Claude Code reports only
// Stop, in its own words; the layer-merge text written for Codex never shows.
func TestClaudeStopInBothScopesIsOneSpecificFinding(t *testing.T) {
	agent := claudeAgent()
	agent.DuplicateHookEvents = []string{"SessionStart", "Stop"}
	agent.DuplicateHookSources = []string{"/home/u/.claude/settings.json", "/p/.claude/settings.local.json"}
	agent.StopHookSources = agent.DuplicateHookSources

	findings := Diagnose(agent, activity(nil), Adoption{}, time.Now())
	got := findingWith(t, findings, "Stop hook declared in both user and project scope")
	if got.Severity != SeverityWarn {
		t.Errorf("severity=%s want WARN", got.Severity)
	}
	for _, want := range []string{"/home/u/.claude/settings.json", "/p/.claude/settings.local.json"} {
		if !strings.Contains(got.Summary, want) {
			t.Errorf("summary should name %q: %q", want, got.Summary)
		}
	}
	if !strings.Contains(got.Remedy, "remove the Gortex Stop entry from one of those files") {
		t.Errorf("remedy = %q", got.Remedy)
	}
	assertNoFindingWith(t, findings, "same layer")
	assertNoFindingWith(t, findings, "declares SessionStart")
}

func TestClaudeWithoutStopScopeDuplicateHasNoFinding(t *testing.T) {
	agent := claudeAgent()
	agent.DuplicateHookEvents = []string{"SessionStart", "PreToolUse"}
	agent.DuplicateHookSources = []string{"/home/u/.claude/settings.json", "/p/.claude/settings.local.json"}

	findings := Diagnose(agent, activity(nil), Adoption{}, time.Now())
	assertNoFindingWith(t, findings, "in both")
	assertNoFindingWith(t, findings, "same layer")
}
