package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/doctor"
	"github.com/zzet/gortex/internal/hooks"
	"github.com/zzet/gortex/internal/testenv"
)

const gortexPluginEnabled = `"enabledPlugins":{"gortex@gortex":true}`

// claudeProbeFindings runs doctor's Claude Code probe for a sandboxed home
// in which every tracked hook event ran and injected context once.
func claudeProbeFindings(t *testing.T, home string, files map[string]string) []doctor.Finding {
	t.Helper()
	for rel, body := range files {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runs := map[string]hooks.EventActivity{}
	for _, event := range claudecode.HookEvents {
		runs[event] = hooks.EventActivity{Runs: 1, Emitted: 1}
	}
	activity := hooks.EffectivenessSummary{
		Present:    true,
		WindowRows: len(runs),
		Attributed: true,
		ByAgent:    map[string]map[string]hooks.EventActivity{hooks.AgentClaudeCode: runs},
	}
	for _, probe := range doctorAgentProbes(home) {
		if probe.agent == hooks.AgentClaudeCode {
			return probe.run(time.Time{}, activity, time.Now()).Findings
		}
	}
	t.Fatal("doctor did not probe Claude Code")
	return nil
}

func findingContaining(findings []doctor.Finding, text string) (doctor.Finding, bool) {
	for _, f := range findings {
		if strings.Contains(f.Summary, text) {
			return f, true
		}
	}
	return doctor.Finding{}, false
}

// TestDoctorReportsClaudePluginDoubleRegistration: with the gortex plugin
// enabled, a user-level `gortex install` setup registers Gortex twice, and
// doctor names the files and how to keep one copy (#962).
func TestDoctorReportsClaudePluginDoubleRegistration(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	findings := claudeProbeFindings(t, home, map[string]string{
		".claude.json":          `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp"]}}}`,
		".claude/settings.json": `{` + gortexPluginEnabled + `,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"gortex hook"}]}]}}`,
	})
	finding, ok := findingContaining(findings, "Claude Code plugin is enabled")
	if !ok {
		t.Fatalf("doctor did not report the double registration: %+v", findings)
	}
	if finding.Severity != doctor.SeverityWarn {
		t.Errorf("severity = %s, want %s", finding.Severity, doctor.SeverityWarn)
	}
	for _, want := range []string{"gortex@gortex", filepath.Join(home, ".claude.json"), filepath.Join(home, ".claude", "settings.json")} {
		if !strings.Contains(finding.Summary, want) {
			t.Errorf("summary does not name %q: %s", want, finding.Summary)
		}
	}
	for _, want := range []string{"claude plugin disable gortex@gortex", "gortex uninstall --global", "gortex install"} {
		if !strings.Contains(finding.Remedy, want) {
			t.Errorf("remedy does not mention %q: %s", want, finding.Remedy)
		}
	}
}

// TestDoctorCountsClaudePluginHooks: `gortex install` leaves the hooks to an
// enabled plugin, so doctor must not send a plugin-only setup back to
// `gortex install` for hooks it will not write.
func TestDoctorCountsClaudePluginHooks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		settings    string
		wantMissing bool
	}{
		{"plugin off", `{}`, true},
		{"plugin on", `{` + gortexPluginEnabled + `}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			testenv.SandboxAt(t, home)
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			findings := claudeProbeFindings(t, home, map[string]string{".claude/settings.json": tc.settings})
			if _, missing := findingContaining(findings, "has no Gortex lifecycle hooks configured"); missing != tc.wantMissing {
				t.Errorf("missing-hooks warning reported = %v, want %v: %+v", missing, tc.wantMissing, findings)
			}
			if f, dup := findingContaining(findings, "Claude Code plugin is enabled"); dup {
				t.Errorf("a plugin-only setup was reported as a double registration: %s", f.Summary)
			}
		})
	}
}

// TestDoctorRemedyForProjectOnlyPlugin: with the plugin enabled in the
// project's settings only, `gortex install` writes the user-level setup
// again, so doctor must not send the user to it.
func TestDoctorRemedyForProjectOnlyPlugin(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	project := t.TempDir()
	settings := filepath.Join(project, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(`{`+gortexPluginEnabled+`}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	findings := claudeProbeFindings(t, home, map[string]string{
		".claude.json": `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp"]}}}`,
	})
	finding, ok := findingContaining(findings, "Claude Code plugin is enabled")
	if !ok {
		t.Fatalf("doctor did not report the double registration: %+v", findings)
	}
	if !strings.Contains(finding.Remedy, "claude plugin disable gortex@gortex --scope local") {
		t.Errorf("remedy does not offer turning the plugin off for this project: %s", finding.Remedy)
	}
	if strings.Contains(finding.Remedy, "`gortex install`") {
		t.Errorf("remedy sends the user to `gortex install`, which writes the duplicates again: %s", finding.Remedy)
	}
}
